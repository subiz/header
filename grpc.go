package header

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/subiz/header/common"
	"github.com/subiz/log"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	CtxKey            = "pcontext"
	CallerHostnameKey = "caller-hostname"
	CallerStackKey    = "caller-stack"
)

var hostname string

func init() {
	hostname, _ = os.Hostname()
}

// WithShardRedirect creates a dial option that learns on "correct_addr" reponse
// header to send requests to correct shard
// see https://www.notion.so/Shard-service-c002bcb0b00c47669bce547be646cd9f
// for the overall design
func WithShardRedirect() grpc.DialOption {
	lock := &sync.Mutex{}
	// GRPC connections to all shard workers, mapping host (user-3.user:2000) to connection
	conn := make(map[string]*grpc.ClientConn)
	// list of current shard worker addresses (order is important)
	addrs := []string{}
	memoryM := map[string]string{}
	var maxHost int

	learn := func(pkey, correctHost string, newAddrs []string) {
		lock.Lock()
		defer lock.Unlock()
		if len(newAddrs) > 0 {
			addrs = newAddrs
			return
		}

		if correctHost == "" {
			return
		}

		newMem := map[string]string{}
		maps.Copy(newMem, memoryM)
		newMem[pkey] = correctHost
		memoryM = newMem

		chs := strings.Split(correctHost, ":")
		var newMaxHost int
		var port string
		host := chs[0] // learn from
		if len(chs) == 2 {
			port = ":" + chs[1] // learn from
		}
		host = strings.Split(host, ".")[0]
		sp := strings.Split(host, "-")
		// convo-al-0.convo-al
		if len(sp) >= 2 && sp[len(sp)-2] != "stg" {
			// learn
			ordinal := sp[len(sp)-1]
			name := strings.Join(sp[0:len(sp)-1], "-")
			pari64, _ := strconv.ParseInt(ordinal, 10, 0)
			newMaxHost = int(pari64) + 1
			if maxHost < newMaxHost {
				maxHost = newMaxHost
				newHosts := make([]string, maxHost)
				for i := range maxHost {
					// convo-al-${i}.convo:{port}
					newHosts[i] = name + "-" + strconv.Itoa(i) + "." + name + port
				}
				addrs = newHosts
			}
		}
	}

	f := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		// looking for shard key in header or account_id field in parameter
		md, _ := metadata.FromOutgoingContext(ctx)
		pkey := strings.Join(md["shard_key"], "")
		if pkey == "" {
			pkey = getAccountId(ctx, req)
		}

		// Staging accounts always go straight to the -stg-0 pod, even after the
		// production shard addresses are learned: a production pod running an
		// older build rejects a new method (Unimplemented) before its shard
		// interceptor can forward the call to staging.
		if pkey != "" && IsStagging(pkey) && !isNormalService(cc.Target()) {
			host := staggingTarget(cc.Target())
			co, ok := conn[host]
			if !ok {
				lock.Lock()
				if co, ok = conn[host]; !ok {
					co = DialGrpc(host)
					// copy on write
					copyConn := make(map[string]*grpc.ClientConn)
					maps.Copy(copyConn, conn)
					copyConn[host] = co
					conn = copyConn
				}
				lock.Unlock()
			}
			var header metadata.MD // variable to store header and trailer
			opts = append([]grpc.CallOption{grpc.Header(&header)}, opts...)
			return co.Invoke(ctx, method, req, reply, opts...)
		}

		// has data learned from last request
		if len(addrs) > 0 && pkey != "" {
			host := memoryM[pkey]
			// finding the shard number
			if host == "" {
				// guest host
				shardNumber := int(crc32.ChecksumIEEE([]byte(pkey))) % len(addrs)
				host = addrs[shardNumber]
			}

			co, ok := conn[host]
			if !ok {
				lock.Lock()
				if co, ok = conn[host]; !ok {
					co = DialGrpc(host)
					// copy on write
					copyConn := make(map[string]*grpc.ClientConn)
					maps.Copy(copyConn, conn)
					copyConn[host] = co
					conn = copyConn
				}
				lock.Unlock()
			}
			var header metadata.MD // variable to store header and trailer
			opts = append([]grpc.CallOption{grpc.Header(&header)}, opts...)
			err := co.Invoke(ctx, method, req, reply, opts...)
			shardaddrs := header.Get("shard_addrs")
			var correctHost string
			if pkey != "" {
				if len(header["correct_addr"]) > 0 {
					correctHost = header.Get("correct_addr")[0]
				}
			}
			learn(pkey, correctHost, shardaddrs)
			return err
		}

		// no sharding parameter, perform the request anyway
		var header metadata.MD
		opts = append([]grpc.CallOption{grpc.Header(&header)}, opts...)
		err := invoker(ctx, method, req, reply, cc, opts...)

		shardaddrs := header.Get("shard_addrs")
		var correctHost string
		if pkey != "" {
			if len(header["correct_addr"]) > 0 {
				correctHost = header.Get("correct_addr")[0]
			}
		}
		learn(pkey, correctHost, shardaddrs)
		return err
	}
	return grpc.WithChainUnaryInterceptor(f)
}

func ToGrpcCtx(pctx *common.Context) context.Context {
	data, err := proto.Marshal(pctx)
	if err != nil {
		// maybe invalid unicode character
		panic(fmt.Sprintf("unable to marshal cred, %v ", pctx))
	}
	cred64 := base64.StdEncoding.EncodeToString(data)

	// Get caller function name instead of full stack for performance
	var stackTrace []string
	for i := 1; i <= 3; i++ { // Get 3 callers: 1, 2, 3
		pc, _, _, ok := runtime.Caller(i)
		if !ok {
			break
		}
		if fn := runtime.FuncForPC(pc); fn != nil {
			stackTrace = append(stackTrace, fn.Name())
		} else {
			stackTrace = append(stackTrace, "unknown")
		}
	}
	callerName := strings.Join(stackTrace, " -> ")
	if callerName == "" {
		callerName = "unknown"
	}

	return metadata.NewOutgoingContext(
		context.Background(),
		metadata.Pairs(CtxKey, cred64, CallerHostnameKey, hostname, CallerStackKey, callerName),
	)
}

func FromGrpcCtx(ctx context.Context) *common.Context {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		md, ok = metadata.FromOutgoingContext(ctx)
		if !ok {
			return nil
		}
	}
	cred64 := strings.Join(md[CtxKey], "")
	if cred64 == "" {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(cred64)
	if err != nil {
		panic(fmt.Sprintf("%v, %s: %s", err, "wrong base64 ", cred64))
	}

	pctx := &common.Context{}
	if err = proto.Unmarshal(data, pctx); err != nil {
		panic(fmt.Sprintf("%v, %s: %s", err, "unable to unmarshal cred ", cred64))
	}
	return pctx
}

func RecoverInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (ret any, err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = log.EServer(e, log.M{"_function_name": info.FullMethod})
			} else {
				err = log.EServiceUnavailable(nil, log.M{"base": r, "_function_name": info.FullMethod})
			}
		}
	}()
	return handler(ctx, req)
}

func WithErrorStack() grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req any, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = log.EServer(err, log.M{"grpc_code": codes.Canceled.String(), "_function_name": method})
			}
		}()

		err = invoker(ctx, method, req, reply, cc, opts...)
		if err == nil {
			return nil
		}

		grpcerr, ok := status.FromError(err)
		if !ok {
			// very strange error
			return log.EServiceUnavailable(err, log.M{"grpc_code": "nono", "_function_name": method}) // report
		}

		ourerr := log.UnmarshalError([]byte(grpcerr.Message()))
		if ourerr != nil {
			// The stack inside ourerr was frozen on the server. Append this
			// caller's stack so the trace spans both processes: the interceptor
			// runs synchronously on the calling goroutine, so log.Stack() here
			// reaches up through the generated client stub to the call site.
			clientStack := log.Stack()
			if ourerr.XHiddenAttrs == nil {
				ourerr.XHiddenAttrs = map[string]*log.ErrorAttribute{}
			}
			if s := ourerr.XHiddenAttrs["stack"]; s != nil && s.Value != "" {
				s.Value = s.Value + " | " + clientStack
			} else {
				ourerr.XHiddenAttrs["stack"] = &log.ErrorAttribute{Value: clientStack, Type: "string"}
			}
			return ourerr
		}

		switch grpcerr.Code() {
		case codes.Unavailable:
			return log.EServiceUnavailable(err, log.M{"grpc_code": grpcerr.Code().String(), "_function_name": method}) // report
		default:
			// good grpc err but not our error
			// codes.Internal
			// only the head of the input: a request can be megabytes
			input, _ := json.Marshal(req)
			cred := FromGrpcCtx(ctx).GetCredential()
			return log.EServer(err, log.M{"grpc_code": grpcerr.Code().String(), "cred": cred, "input": log.Substring(string(input), 0, 1000), "_function_name": method}) // report
		}
	})
}

// forward proxy a GRPC calls to another host, header and trailer are preserved
// parameters:
//
//	host: host address which will be redirected to
//	method: the full RPC method string, i.e., /package.service/method.
//	returnedType: type of returned value
//	in: value of input (in request) parameter
//
// this method returns output just like a normal GRPC call
func forward(cc *grpc.ClientConn, method string, returnedType reflect.Type, ctx context.Context, in any, extraHeader metadata.MD) (any, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	extraHeader = metadata.Join(extraHeader, md)
	outctx := metadata.NewOutgoingContext(context.Background(), extraHeader)

	out := reflect.New(returnedType).Interface()
	var header, trailer metadata.MD
	err := cc.Invoke(outctx, method, in, out, grpc.Header(&header), grpc.Trailer(&trailer))
	grpc.SendHeader(ctx, header)
	grpc.SetTrailer(ctx, trailer)

	return out, err
}

// NewStatefulSetShardInterceptor create a shard interceptor compatible with kubernetes
// statefulset, each pod is a shard, shard number is extract from pod ordinal number
func newStatefulSetShardInterceptor(grpcport, shards int) grpc.UnaryServerInterceptor {
	hostname, _ := os.Hostname()
	sp := strings.Split(hostname, "-")
	if len(sp) < 2 {
		panic("invalid hostname" + hostname)
	}
	ordinal := sp[len(sp)-1]
	pari64, _ := strconv.ParseInt(ordinal, 10, 0)
	ordinal_num := int(pari64)

	hosts := make([]string, 0)
	for i := range shards {
		// convo-${i}.convo:{port}
		hosts = append(hosts, sp[0]+"-"+strconv.Itoa(i)+"."+sp[0]+":"+strconv.Itoa(grpcport))
	}

	return NewServerShardInterceptor(hosts, ordinal_num)
}

// NewShardInterceptor makes a GRPC server intercepter that can be used for sharding
// see https://www.notion.so/Shard-service-c002bcb0b00c47669bce547be646cd9f
// for more details about the design
func NewServerShardInterceptor(serviceAddrs []string, id int) grpc.UnaryServerInterceptor {
	// holds the current maximum number of shards
	numShard := len(serviceAddrs)

	// in order to proxy (forward) the request to another grpc host,
	// we must have an output object of the request's method (so we can marshal the response).
	// we are going to build a map of returning type for all methods of the server. And do it
	// only once time for each method name right before the first request.
	returnedTypeM := make(map[string]reflect.Type)

	// GRPC connections to shard workers
	// mapping worker address (user-2.user:8080) to a GRPC connection
	lock := &sync.Mutex{}
	conn := make(map[string]*grpc.ClientConn)

	return func(ctx context.Context, in any, sinfo *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (out any, err error) {
		defer func() {
			if r := recover(); r != nil {
				if e, ok := r.(error); ok {
					err = log.EServer(e, log.M{"_function_name": sinfo.FullMethod})
				} else {
					err = log.EServiceUnavailable(nil, log.M{"base": r, "_function_name": sinfo.FullMethod})
				}
			}
		}()

		// looking for shard_key in header or in account_id parameter
		md, _ := metadata.FromIncomingContext(ctx)
		pkey := strings.Join(md["shard_key"], "")

		if pkey == "" {
			pkey = getAccountId(ctx, in)
			if pkey == "" {
				// no sharding parameter, perform the request anyway
				return handler(ctx, in)
			}
		}

		// find the correct shard
		parindex := int(crc32.ChecksumIEEE([]byte(pkey))) % numShard
		// process if this is the correct shard
		if int(parindex) == id {
			return handler(ctx, in)
		}

		// the request have been proxied two times. We give up to prevent looping
		redirectOfRedirect := len(strings.Join(md["shard_redirected_2"], "")) > 0
		if redirectOfRedirect {
			return nil, status.Errorf(codes.Internal, "Sharding inconsistent")
		}

		// the request just have been proxied and still
		// doesn't arrived to the correct host
		// this happend when total_shards is not consistent between servers. We will wait for
		// 5 secs and then proxy one more time. Hoping that the consistent will be resolved
		justRedirect := len(strings.Join(md["shard_redirected"], "")) > 0
		extraHeader := metadata.New(nil) // header that send to the redirected server
		if justRedirect {
			// mark the the request have been proxied twice
			extraHeader.Set("shard_redirected_2", "true")
			time.Sleep(5 * time.Second)
		} else {
			// mark the the request have been proxied once
			extraHeader.Set("shard_redirected", "true")
		}

		header := metadata.New(nil)
		header.Set("shard_addrs", serviceAddrs...)
		grpc.SendHeader(ctx, header)

		// use cache host connection or create a new one
		host := serviceAddrs[parindex]
		lock.Lock()
		cc, ok := conn[host]

		if !ok {
			cc = DialGrpc(host)
			conn[host] = cc
		}

		// making a map of returning type for all methods of the server
		returntype := returnedTypeM[sinfo.FullMethod]
		if returntype == nil {
			returntype = getReturnType(sinfo.Server, sinfo.FullMethod)
			returnedTypeM[sinfo.FullMethod] = returntype
		}
		lock.Unlock()
		return forward(cc, sinfo.FullMethod, returntype, ctx, in, extraHeader)
	}
}

// NewShardInterceptor2 makes a GRPC server intercepter that can be used for sharding
// see https://www.notion.so/Shard-service-c002bcb0b00c47669bce547be646cd9f
// for more details about the design
func NewServerShardInterceptor2(shards, grpcport int) grpc.UnaryServerInterceptor {
	hostname, _ := os.Hostname()
	sp := strings.Split(hostname, "-")
	if len(sp) < 2 {
		// fmt.Println("invalid hostname: " + hostname)
		sp = []string{"", "stg", "0"} // fake staging
	}

	if shards < 1 {
		shards = 1
	}
	hosts := make([]string, shards)
	for i := range shards {
		// convo-${i}.convo:{port}
		hosts[i] = sp[0] + "-" + strconv.Itoa(i) + "." + sp[0] + ":" + strconv.Itoa(grpcport)
	}

	ordinal := sp[len(sp)-1]
	pari64, _ := strconv.ParseInt(ordinal, 10, 0)
	ordinal_num := int(pari64)
	servicename := strings.Join(sp[:len(sp)-1], "-")
	if len(sp) > 2 && sp[len(sp)-2] == "stg" {
		ordinal = "stg-0"
		// is staging node
		servicename = strings.Join(sp[:len(sp)-2], "-")
		ordinal_num = shards // point to the last node
	}
	// convo-stg-0.convo:{port}
	hosts = append(hosts, sp[0]+"-stg-0."+servicename+":"+strconv.Itoa(grpcport))

	// verify host
	invalid := false
	for i, host := range hosts {
		if strings.HasPrefix(host, "-stg-0.:") || strings.HasPrefix(host, "-0.:") {
			invalid = true
			hosts[i] = fmt.Sprintf("127.0.0.1:%d", grpcport)
		}
	}
	if invalid {
		// local environment
		ordinal_num = shards
	}

	// in order to proxy (forward) the request to another grpc host,
	// we must have an output object of the request's method (so we can marshal the response).
	// we are going to build a map of returning type for all methods of the server. And do it
	// only once time for each method name right before the first request.
	returnedTypeM := make(map[string]reflect.Type)

	// GRPC connections to shard workers
	// mapping worker address (user-2.user:8080) to a GRPC connection
	lock := &sync.Mutex{}
	conn := make(map[string]*grpc.ClientConn)

	return func(ctx context.Context, in any, sinfo *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (out any, err error) {
		var host string
		defer func() {
			if r := recover(); r != nil {
				if e, ok := r.(error); ok {
					err = log.EServer(e, log.M{"_function_name": sinfo.FullMethod, "hosts": strings.Join(hosts, ","), "host": host})
				} else {
					debug.PrintStack() // prints stack trace to know where panic happened
					err = log.EServiceUnavailable(nil, log.M{"base": r, "_function_name": sinfo.FullMethod})
				}
			}
		}()

		// looking for shard_key in header or in account_id parameter
		md, _ := metadata.FromIncomingContext(ctx)
		pkey := strings.Join(md["shard_key"], "")

		if pkey == "" {
			pkey = getAccountId(ctx, in)
			if pkey == "" {
				// no sharding parameter, perform the request anyway
				return handler(ctx, in)
			}
		}

		// find the correct shard
		parindex := GetAccShard(pkey, shards)
		// process if this is the correct shard
		if int(parindex) == ordinal_num {
			return handler(ctx, in)
		}

		// the request have been proxied two times. We give up to prevent looping
		redirectOfRedirect := len(strings.Join(md["shard_redirected_2"], "")) > 0
		if redirectOfRedirect {
			return nil, status.Errorf(codes.Internal, "Sharding inconsistent")
		}

		// the request just have been proxied and still
		// doesn't arrived to the correct host
		// this happend when total_shards is not consistent between servers. We will wait for
		// 5 secs and then proxy one more time. Hoping that the consistent will be resolved
		justRedirect := len(strings.Join(md["shard_redirected"], "")) > 0
		extraHeader := metadata.New(nil)
		host = hosts[parindex]

		if justRedirect {
			// mark the the request have been proxied twice
			extraHeader.Set("shard_redirected_2", "true")
			header := metadata.New(nil)
			header.Set("correct_addr", host)
			grpc.SendHeader(ctx, header)
			time.Sleep(5 * time.Second)
		} else {
			// mark the the request have been proxied once
			extraHeader.Set("shard_redirected", "true")
			header := metadata.New(nil)
			header.Set("correct_addr", host)
			grpc.SendHeader(ctx, header)
		}

		// use cache host connection or create a new one
		lock.Lock()
		cc, ok := conn[host]

		if !ok {
			cc = DialGrpc(host)
			conn[host] = cc
		}

		// making a map of returning type for all methods of the server
		returntype := returnedTypeM[sinfo.FullMethod]
		if returntype == nil {
			returntype = getReturnType(sinfo.Server, sinfo.FullMethod)
			returnedTypeM[sinfo.FullMethod] = returntype
		}
		lock.Unlock()
		return forward(cc, sinfo.FullMethod, returntype, ctx, in, extraHeader)
	}
}

// getReturnType returns the return types for a GRPC method
// the method name should be full method name (i.e., /package.service/method)
// For example, with handler
//
//	(s *server) func Goodbye() string {}
//	(s *server) func Ping(_ context.Context, _ *pb.Ping) (*pb.Pong, error) {}
//	(s *server) func Hello(_ context.Context, _ *pb.Empty) (*pb.String, error) {}
func getReturnType(server any, fullmethod string) reflect.Type {
	t := reflect.TypeOf(server)
	for method := range t.Methods() {
		methodType := method.Type

		if !strings.HasSuffix(fullmethod, "/"+method.Name) {
			continue
		}

		if methodType.NumOut() != 2 || methodType.NumIn() < 2 {
			continue
		}

		// the first parameter should context and the second one should be a pointer
		if methodType.In(1).Name() != "Context" || methodType.In(2).Kind() != reflect.Pointer {
			continue
		}

		// the first output should be a pointer and the second one should be an error
		if methodType.Out(0).Kind() != reflect.Pointer || methodType.Out(1).Name() != "error" {
			continue
		}

		return methodType.Out(0).Elem()

	}
	return nil
}

func getAccountId(ctx context.Context, message any) string {
	msgrefl := message.(proto.Message).ProtoReflect()
	accIdDesc := msgrefl.Descriptor().Fields().ByName("account_id")
	accid := ""
	if accIdDesc == nil {
		accid = ""
	} else {
		accid = msgrefl.Get(accIdDesc).String()
	}

	if accid == "" {
		accid = FromGrpcCtx(ctx).GetAccountId()
	}

	return accid
}

var prommetrics *grpcprom.ClientMetrics

func init() {
	prommetrics = grpcprom.NewClientMetrics(grpcprom.WithClientCounterOptions())
	prometheus.MustRegister(prommetrics)

	return
	conf := &ServerConfig{}
	if dat, _ := os.ReadFile(".server_config"); len(dat) > 0 {
		json.Unmarshal(dat, conf)
	}
}

// otelStatsDisabled reports whether the OpenTelemetry gRPC stats handler
// (tracing + otel metrics) should be turned off for this process. Set the
// standard OTEL_SDK_DISABLED=true to opt out — useful for high-throughput
// services where the per-RPC span/attribute allocation is not worth it.
// Defaults to enabled so other services keep their stats handlers unchanged.
func otelStatsDisabled() bool {
	return strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true")
}

func DialGrpc(service string, opts ...grpc.DialOption) *grpc.ClientConn {
	opts = append([]grpc.DialOption{}, opts...)
	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	// opts = append(opts, sgrpc.WithCache())
	opts = append(opts, grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(50*1024*1024)))
	opts = append(opts, WithErrorStack())
	opts = append(opts, grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"round_robin"}`))
	opts = append(opts, grpc.WithKeepaliveParams(keepalive.ClientParameters{
		Time:    time.Duration(60) * time.Second,
		Timeout: time.Duration(20) * time.Second,
	}))
	opts = append(opts, grpc.WithChainUnaryInterceptor(prommetrics.UnaryClientInterceptor()))
	if !otelStatsDisabled() {
		opts = append(opts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	}

	for {
		conn, err := grpc.NewClient(service, opts...)
		if err != nil {
			fmt.Println("CANNOT CONNECT TO", service, ". Err", err, ". Retry in 5s...")
			time.Sleep(5 * time.Second)
			continue
		}
		return conn
	}
}

func NewUnstgShardServer(port, shards int) *grpc.Server {
	opts := []grpc.ServerOption{
		grpc.KeepaliveParams(
			keepalive.ServerParameters{
				MaxConnectionAge: time.Duration(20) * time.Second,
			}),
		grpc.ChainUnaryInterceptor(newStatefulSetShardInterceptor(port, shards)),
	}
	if !otelStatsDisabled() {
		opts = append(opts, grpc.StatsHandler(otelgrpc.NewServerHandler()))
	}
	return grpc.NewServer(opts...)
}

func NewShardServer2(port, shards int) *grpc.Server {
	opts := []grpc.ServerOption{
		grpc.KeepaliveParams(
			keepalive.ServerParameters{
				MaxConnectionAge: time.Duration(20) * time.Second,
			},
		),
		grpc.ChainUnaryInterceptor(NewServerShardInterceptor2(shards, port)),
	}
	if !otelStatsDisabled() {
		opts = append(opts, grpc.StatsHandler(otelgrpc.NewServerHandler()))
	}
	return grpc.NewServer(opts...)
}

func NewServer() *grpc.Server {
	opts := []grpc.ServerOption{
		grpc.UnaryInterceptor(RecoverInterceptor),
		grpc.KeepaliveParams(
			keepalive.ServerParameters{
				MaxConnectionAge: time.Duration(20) * time.Second,
			},
		),
	}
	if !otelStatsDisabled() {
		opts = append(opts, grpc.StatsHandler(otelgrpc.NewServerHandler()))
	}
	return grpc.NewServer(opts...)
}

type ServiceConfiguration struct {
	PortStr   string // must fill using port
	Name      string `json:"name,omitempty"`
	Port      int64  `json:"port,omitempty"`
	NumShards int64  `json:"num_shards,omitempty"` // must >= 1
}

type ServerConfig struct {
	Services            map[string]ServiceConfiguration `json:"services,omitempty"`
	StaggingAccounts    map[string]bool                 `json:"stagging_accounts,omitempty"`
	ProductionAccounts  map[string]bool                 `json:"production_accounts,omitempty"`
	DevelopmentAccounts map[string]bool                 `json:"development_accounts,omitempty"`
	XAccounts           map[string]bool                 `json:"x_accounts,omitempty"`
}

// the correct hostname shoule be {name}-{number}, for example user-1, convo-4, convo-stg-0
// other hostname like yourname, mymac.local, 192.168.71.102.non-exists.ptr.local, will be treated as local-stg-0
func GetHostShard(shard int) int {
	hostname, _ := os.Hostname()
	sp := strings.Split(hostname, "-")
	if len(sp) < 2 {
		// not statefulset hostname, eg: mymac
		sp = []string{"local", "stg", "0"} // fake staging
	}
	ordinal := sp[len(sp)-1]
	pari64, err := strconv.ParseInt(ordinal, 10, 0)
	if err != nil {
		// not statefulset hostname, eg: 192.168.71.102.non-exists.ptr.local
		sp = []string{"local", "stg", "0"} // fake staging
		pari64 = 0
	}
	ordinal_num := int(pari64)
	if len(sp) > 2 && sp[len(sp)-2] == "stg" {
		return shard
	}
	return ordinal_num
}

func GetAccShard(accid string, shard int) int {
	if IsStagging(accid) {
		return shard
	}

	return int(crc32.ChecksumIEEE([]byte(accid))) % shard
}

func IsStagging(accid string) bool {
	return accid == "" || accid == "acpxkgumifuoofoosble" || accid == "acqsulrowbxiugvginhw"
}

// target: convo-0.convo:18021 -> convo-stg-0.convo:18021
func staggingTarget(target string) string {
	if target == "" {
		return ""
	}
	targets := strings.Split(target, ":")
	port := ""
	host := target
	if len(targets) > 1 {
		host = targets[0]
		port = ":" + targets[1]
	}

	hosts := strings.Split(host, ".")
	service := host
	if len(host) > 1 {
		service = hosts[len(hosts)-1]
	}
	return service + "-stg-0." + service + port
}

func isNormalService(target string) bool {
	return strings.Contains(target, "account") ||
		strings.Contains(target, "bizbot") ||
		strings.Contains(target, "counter") ||
		strings.Contains(target, "email") ||
		strings.Contains(target, "fabikon") ||
		strings.Contains(target, "zaloperson") ||
		strings.Contains(target, "googlekon") ||
		strings.Contains(target, "zalokon") ||
		strings.Contains(target, "mailkon") ||
		strings.Contains(target, "map") ||
		strings.Contains(target, "numreg") ||
		strings.Contains(target, "realtime") ||
		strings.Contains(target, "scheduler") ||
		strings.Contains(target, "speex") ||
		strings.Contains(target, "tim")
}

func GetCallerStack(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		md, ok = metadata.FromOutgoingContext(ctx)
		if !ok {
			return ""
		}
	}

	return strings.Join(md[CallerHostnameKey], "")
}

func GetCallerHostname(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		md, ok = metadata.FromOutgoingContext(ctx)
		if !ok {
			return ""
		}
	}

	return strings.Join(md[CallerHostnameKey], "")
}
