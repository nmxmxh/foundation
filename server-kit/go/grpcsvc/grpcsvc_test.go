package grpcsvc

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	testprotos "github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi/testprotos"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

const bufSize = 1024 * 1024

func TestDispatchOverBufconn(t *testing.T) {
	conn, cleanup := startTestServer(t, ServerOptions{AuthToken: "secret", MaxMessageBytes: 64 * 1024})
	defer cleanup()

	res, err := Dispatch(context.Background(), conn, Envelope{
		EventType:     "order:create:v1:requested",
		Payload:       extension.Object{"id": extension.String("ord_1")},
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	})
	if err != nil {
		t.Fatalf("Dispatch() error = %v", err)
	}
	if id, _ := res.Payload.GetString("id"); res.EventType != "order:create:v1:success" || id != "ord_1" {
		t.Fatalf("unexpected response: %+v", res)
	}
}

func TestDispatchRequiresAuth(t *testing.T) {
	listener := bufconn.Listen(bufSize)
	router := testRouter(t)
	server := NewServer(router, ServerOptions{AuthToken: "secret"})
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	conn, err := grpc.NewClient("bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(jsonCodec{})),
	)
	if err != nil {
		t.Fatalf("DialContext() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	_, err = Dispatch(context.Background(), conn, Envelope{EventType: "order:create:v1:requested"})
	if err == nil {
		t.Fatalf("expected unauthorized dispatch to fail")
	}
}

func TestServeStopsWhenContextIsCanceled(t *testing.T) {
	listener := bufconn.Listen(bufSize)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() {
		done <- Serve(ctx, listener, testRouter(t), ServerOptions{})
	}()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
	case <-time.After(time.Second):
		_ = listener.Close()
		t.Fatal("Serve did not stop after context cancellation")
	}

	var svc RuntimeServiceServer = &runtimeService{}
	svc.mustEmbedRuntimeServiceServer()
}

func TestDispatchRejectsOversizedMessage(t *testing.T) {
	conn, cleanup := startTestServer(t, ServerOptions{AuthToken: "secret", MaxMessageBytes: 256})
	defer cleanup()

	_, err := Dispatch(context.Background(), conn, Envelope{
		EventType: "order:create:v1:requested",
		Payload:   extension.Object{"body": extension.String(string(make([]byte, 1024)))},
	})
	if err == nil {
		t.Fatalf("expected oversized message to fail")
	}
}

func TestDispatchFrameOverBufconn(t *testing.T) {
	conn, cleanup := startTestServer(t, ServerOptions{AuthToken: "secret", MaxMessageBytes: 64 * 1024})
	defer cleanup()

	res, err := DispatchFrame(context.Background(), conn, Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	})
	if err != nil {
		t.Fatalf("DispatchFrame() error = %v", err)
	}
	if res.EventType != "order:create:v1:frame:success" || !bytes.Equal(res.Payload, []byte(`{"id":"ord_1"}`)) {
		t.Fatalf("unexpected response: %+v", res)
	}
	if res.CorrelationID != "corr_1" || res.SchemaVersion != "1.0" {
		t.Fatalf("frame identity was not preserved: %+v", res)
	}
}

func TestClientDispatchMethodsOverBufconn(t *testing.T) {
	conn, cleanup := startTestServer(t, ServerOptions{AuthToken: "secret", MaxMessageBytes: 64 * 1024})
	defer cleanup()
	client := NewClient(conn, ClientOptions{MaxMessageBytes: 64 * 1024})

	res, err := client.Dispatch(context.Background(), Envelope{
		EventType:     "order:create:v1:requested",
		Payload:       extension.Object{"id": extension.String("ord_2")},
		CorrelationID: "corr_2",
	})
	if err != nil {
		t.Fatalf("client Dispatch() error = %v", err)
	}
	if id, _ := res.Payload.GetString("id"); res.EventType != "order:create:v1:success" || id != "ord_2" {
		t.Fatalf("unexpected response: %+v", res)
	}

	frame, err := client.DispatchFrame(context.Background(), Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_2"}`),
		CorrelationID: "corr_2",
	})
	if err != nil {
		t.Fatalf("client DispatchFrame() error = %v", err)
	}
	if frame.EventType != "order:create:v1:frame:success" || frame.CorrelationID != "corr_2" {
		t.Fatalf("unexpected frame response: %+v", frame)
	}
	if _, err := client.DispatchFrame(context.Background(), Frame{EventType: ""}); err == nil {
		t.Fatalf("expected client frame validation error")
	}
}

func TestDispatchCrossLaneRefinementPreservesIdentityPayloadAndErrorClass(t *testing.T) {
	ctx := context.Background()
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_refine"}`),
		CorrelationID: "corr_refine",
		SchemaVersion: "1.0",
	}
	router := testRouter(t)
	directClient := NewDirectFrameClient(router, ServerOptions{})
	boundClient, err := NewBoundFrameClient(router, req.EventType, ServerOptions{})
	if err != nil {
		t.Fatalf("NewBoundFrameClient() error = %v", err)
	}
	conn, cleanup := startTestServer(t, ServerOptions{AuthToken: "secret", MaxMessageBytes: 64 * 1024})
	defer cleanup()
	grpcClient := NewClient(conn, ClientOptions{MaxMessageBytes: 64 * 1024})

	want, err := router.DispatchFrame(ctx, req)
	if err != nil {
		t.Fatalf("router.DispatchFrame() error = %v", err)
	}
	frameLanes := map[string]func() (Frame, error){
		"direct_client": func() (Frame, error) { return directClient.DispatchFrame(ctx, req) },
		"bound_client":  func() (Frame, error) { return boundClient.DispatchFrameTrusted(ctx, req) },
		"grpc_frame":    func() (Frame, error) { return DispatchFrame(ctx, conn, req) },
		"grpc_client":   func() (Frame, error) { return grpcClient.DispatchFrame(ctx, req) },
	}
	for name, dispatch := range frameLanes {
		got, err := dispatch()
		if err != nil {
			t.Fatalf("%s dispatch error = %v", name, err)
		}
		if got.EventType != want.EventType ||
			got.CorrelationID != want.CorrelationID ||
			got.SchemaVersion != want.SchemaVersion ||
			!bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("%s broke frame refinement: got=%+v want=%+v", name, got, want)
		}
	}

	env, err := Dispatch(ctx, conn, Envelope{
		EventType:     "order:create:v1:requested",
		Payload:       extension.Object{"id": extension.String("ord_refine")},
		CorrelationID: "corr_refine",
		SchemaVersion: "1.0",
	})
	if err != nil {
		t.Fatalf("json compatibility dispatch error = %v", err)
	}
	if env.EventType != "order:create:v1:success" ||
		env.CorrelationID != "corr_refine" ||
		env.SchemaVersion != "1.0" ||
		func() bool { id, _ := env.Payload.GetString("id"); return id != "ord_refine" }() {
		t.Fatalf("json compatibility lane broke visible semantics: %+v", env)
	}

	missing := Frame{EventType: "order:missing:v1:frame", CorrelationID: "corr_refine"}
	errorLanes := map[string]error{
		"router":        firstFrameError(router.DispatchFrame(ctx, missing)),
		"direct_client": firstFrameError(directClient.DispatchFrame(ctx, missing)),
		"grpc_frame":    firstFrameError(DispatchFrame(ctx, conn, missing)),
	}
	for name, err := range errorLanes {
		if got := dispatchErrorClass(err); got != "missing_frame_handler" {
			t.Fatalf("%s error class = %q err=%v", name, got, err)
		}
	}
	if _, err := Dispatch(ctx, conn, Envelope{EventType: "order:missing:v1:requested"}); dispatchErrorClass(err) != "missing_handler" {
		t.Fatalf("json compatibility missing handler class err=%v", err)
	}
}

func TestRouterValidationAndDirectFrameErrors(t *testing.T) {
	var nilRouter *Router
	if err := nilRouter.Register("order:create:v1:requested", func(context.Context, Envelope) (Envelope, error) { return Envelope{}, nil }); err == nil {
		t.Fatalf("expected nil router register error")
	}
	if err := nilRouter.RegisterFrame("order:create:v1:frame", func(context.Context, Frame) (Frame, error) { return Frame{}, nil }); err == nil {
		t.Fatalf("expected nil router register frame error")
	}
	if _, err := nilRouter.DispatchFrame(context.Background(), Frame{EventType: "order:create:v1:frame"}); err == nil {
		t.Fatalf("expected nil router dispatch frame error")
	}

	router := NewRouter()
	if err := router.Register("", func(context.Context, Envelope) (Envelope, error) { return Envelope{}, nil }); err == nil {
		t.Fatalf("expected blank handler registration error")
	}
	if err := router.Register("order:create:v1:requested", nil); err == nil {
		t.Fatalf("expected nil handler registration error")
	}
	handler := func(context.Context, Envelope) (Envelope, error) { return Envelope{}, nil }
	if err := router.Register("order:create:v1:requested", handler); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	if err := router.Register("order:create:v1:requested", handler); err == nil {
		t.Fatalf("expected duplicate handler registration error")
	}

	if err := router.RegisterFrame("", func(context.Context, Frame) (Frame, error) { return Frame{}, nil }); err == nil {
		t.Fatalf("expected blank frame handler registration error")
	}
	if err := router.RegisterFrame("order:create:v1:frame", nil); err == nil {
		t.Fatalf("expected nil frame handler registration error")
	}
	frameHandler := func(context.Context, Frame) (Frame, error) { return Frame{EventType: "ok"}, nil }
	if err := router.RegisterFrame("order:create:v1:frame", frameHandler); err != nil {
		t.Fatalf("RegisterFrame() error = %v", err)
	}
	if err := router.RegisterFrame("order:create:v1:frame", frameHandler); err == nil {
		t.Fatalf("expected duplicate frame handler registration error")
	}
	if _, err := router.DispatchFrame(context.Background(), Frame{EventType: "missing"}); err == nil {
		t.Fatalf("expected missing frame handler error")
	}

	if _, err := (*DirectFrameClient)(nil).DispatchFrame(context.Background(), Frame{EventType: "order:create:v1:frame"}); err == nil {
		t.Fatalf("expected nil direct client error")
	}
	client := NewDirectFrameClient(router, ServerOptions{MaxCorrelationBytes: 3})
	if _, err := client.DispatchFrame(context.Background(), Frame{EventType: "order:create:v1:frame", CorrelationID: "too-long"}); err == nil {
		t.Fatalf("expected correlation bound error")
	}
	bound, err := NewBoundFrameClient(router, "order:create:v1:frame", ServerOptions{MaxCorrelationBytes: 3})
	if err != nil {
		t.Fatalf("NewBoundFrameClient() error = %v", err)
	}
	if _, err := bound.DispatchFrame(context.Background(), Frame{EventType: "missing"}); err == nil {
		t.Fatalf("expected bound client event mismatch")
	}
	if _, err := bound.DispatchFrame(context.Background(), Frame{EventType: "order:create:v1:frame", CorrelationID: "too-long"}); err == nil {
		t.Fatalf("expected bound client correlation bound error")
	}
	if _, err := NewBoundFrameClient(router, "missing", ServerOptions{}); err == nil {
		t.Fatalf("expected missing bound route error")
	}
}

func TestDispatchHandlersDecodeRouterAndInterceptorPaths(t *testing.T) {
	service := &runtimeService{router: NewRouter()}
	if _, err := dispatchHandler(service, context.Background(), func(any) error { return nil }, nil); err == nil {
		t.Fatalf("expected missing envelope handler error")
	}
	if _, err := dispatchFrameHandler(service, context.Background(), func(any) error { return nil }, nil); err == nil {
		t.Fatalf("expected missing frame handler error")
	}
	if _, err := dispatchHandler(&runtimeService{}, context.Background(), func(v any) error {
		*(v.(*Envelope)) = Envelope{EventType: "order:create:v1:requested"}
		return nil
	}, nil); err == nil {
		t.Fatalf("expected nil router dispatch error")
	}
	if _, err := dispatchHandler(service, context.Background(), func(any) error { return context.Canceled }, nil); err == nil {
		t.Fatalf("expected decode error")
	}

	if err := service.router.Register("order:create:v1:requested", func(context.Context, Envelope) (Envelope, error) {
		return Envelope{EventType: "ok"}, nil
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	called := false
	out, err := dispatchHandler(service, context.Background(), func(v any) error {
		*(v.(*Envelope)) = Envelope{EventType: "order:create:v1:requested"}
		return nil
	}, func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		called = info.FullMethod == dispatchMethod
		return handler(ctx, req)
	})
	if err != nil || !called || out.(Envelope).EventType != "ok" {
		t.Fatalf("intercepted dispatch out=%+v called=%v err=%v", out, called, err)
	}
}

func TestCodecValidationHelpers(t *testing.T) {
	if _, err := (binaryFrameCodec{}).Marshal("not-frame"); err == nil {
		t.Fatalf("expected marshal type error")
	}
	if err := (binaryFrameCodec{}).Unmarshal(nil, (*Frame)(nil)); err == nil {
		t.Fatalf("expected unmarshal target error")
	}
	if _, err := UnmarshalFrameView([]byte{0}); err == nil {
		t.Fatalf("expected truncated view error")
	}
	if first(nil) != "" || first([]string{"a", "b"}) != "a" {
		t.Fatalf("first helper failed")
	}
}

func TestFrameCodecRejectsTruncatedInput(t *testing.T) {
	var frame Frame
	if err := (binaryFrameCodec{}).Unmarshal([]byte{0, 0, 0, 8, 1}, &frame); err == nil {
		t.Fatalf("expected truncated binary frame to fail")
	}
}

func TestFrameCodecRejectsTrailingBytes(t *testing.T) {
	raw := AppendMarshalFrame(nil, Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	})
	raw = append(raw, 0)

	var frame Frame
	if err := (binaryFrameCodec{}).Unmarshal(raw, &frame); err == nil {
		t.Fatalf("expected trailing bytes to fail")
	}
	if _, err := UnmarshalFrameView(raw); err == nil {
		t.Fatalf("expected trailing bytes to fail for borrowed view")
	}
}

func TestFrameCodecReusesStableCorrelationStorage(t *testing.T) {
	codec := binaryFrameCodec{}
	firstFrame := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	secondFrame := firstFrame
	secondFrame.CorrelationID = "corr_2"
	raw := AppendMarshalFrame(nil, firstFrame)
	rawChanged := AppendMarshalFrame(nil, secondFrame)

	var out Frame
	if err := codec.Unmarshal(raw, &out); err != nil {
		t.Fatalf("first unmarshal failed: %v", err)
	}
	firstCorrelation := out.CorrelationID
	if err := codec.Unmarshal(raw, &out); err != nil {
		t.Fatalf("second unmarshal failed: %v", err)
	}
	if out.CorrelationID != firstCorrelation {
		t.Fatalf("stable correlation changed: %q != %q", out.CorrelationID, firstCorrelation)
	}
	if err := codec.Unmarshal(rawChanged, &out); err != nil {
		t.Fatalf("changed unmarshal failed: %v", err)
	}
	if out.CorrelationID != "corr_2" {
		t.Fatalf("changed correlation = %q, want corr_2", out.CorrelationID)
	}
}

func TestDirectFrameClientValidatesEnvelopeBoundsBeforeDispatch(t *testing.T) {
	client := NewDirectFrameClient(testRouter(t), ServerOptions{
		MaxEventTypeBytes:   len("order:create:v1:frame") - 1,
		MaxCorrelationBytes: 64,
	})
	_, err := client.DispatchFrame(context.Background(), Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	})
	if err == nil {
		t.Fatalf("expected oversized event type to fail")
	}
}

func TestUnmarshalFrameViewSharesBackingBytes(t *testing.T) {
	raw := AppendMarshalFrame(nil, Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	})
	view, err := UnmarshalFrameView(raw)
	if err != nil {
		t.Fatalf("UnmarshalFrameView() error = %v", err)
	}
	if !bytes.Equal(view.EventType, []byte("order:create:v1:frame")) {
		t.Fatalf("event type = %q", string(view.EventType))
	}
	if !bytes.Equal(view.CorrelationID, []byte("corr_1")) || !bytes.Equal(view.SchemaVersion, []byte("1.0")) {
		t.Fatalf("frame view identity was not preserved: correlation=%q schema=%q", view.CorrelationID, view.SchemaVersion)
	}
	if len(view.Payload) == 0 || &view.Payload[0] != &raw[4+len("order:create:v1:frame")+4] {
		t.Fatalf("payload does not share backing frame bytes")
	}
}

func TestFrameStringTableBoundsControlVocabulary(t *testing.T) {
	table := newFrameStringTable(1)
	if got := table.internBytes(nil); got != "" {
		t.Fatalf("empty interned string = %q", got)
	}
	if got := table.internBytes([]byte("schema-v1")); got != "schema-v1" {
		t.Fatalf("interned string = %q", got)
	}
	if got := len(table.values.Load().(map[string]string)); got != 1 {
		t.Fatalf("intern table size = %d, want 1", got)
	}
	if got := table.internBytes([]byte("schema-v1")); got != "schema-v1" {
		t.Fatalf("reused interned string = %q", got)
	}
	if got := table.internBytes([]byte("overflow")); got != "overflow" {
		t.Fatalf("overflow string = %q", got)
	}
	if got := len(table.values.Load().(map[string]string)); got != 1 {
		t.Fatalf("bounded intern table size = %d, want 1", got)
	}
}

func BenchmarkDispatchOverBufconn(b *testing.B) {
	conn, cleanup := startTestServer(b, ServerOptions{AuthToken: "secret", MaxMessageBytes: 64 * 1024})
	defer cleanup()

	req := Envelope{
		EventType:     "order:create:v1:requested",
		Payload:       extension.Object{"id": extension.String("ord_1")},
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	b.ReportAllocs()

	for b.Loop() {
		if _, err := Dispatch(context.Background(), conn, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDispatchFrameOverBufconn(b *testing.B) {
	conn, cleanup := startTestServer(b, ServerOptions{AuthToken: "secret", MaxMessageBytes: 64 * 1024})
	defer cleanup()

	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	b.ReportAllocs()

	for b.Loop() {
		if _, err := DispatchFrame(context.Background(), conn, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkClientDispatchFrameOverBufconn(b *testing.B) {
	conn, cleanup := startTestServer(b, ServerOptions{AuthToken: "secret", MaxMessageBytes: 64 * 1024})
	defer cleanup()
	client := NewClient(conn, ClientOptions{MaxMessageBytes: 64 * 1024})

	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	b.ReportAllocs()

	for b.Loop() {
		if _, err := client.DispatchFrame(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRouterDispatchFrameDirect(b *testing.B) {
	router := testRouter(b)
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	b.ReportAllocs()

	for b.Loop() {
		if _, err := router.DispatchFrame(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDirectFrameClientDispatch(b *testing.B) {
	client := NewDirectFrameClient(testRouter(b), ServerOptions{})
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	b.ReportAllocs()

	for b.Loop() {
		if _, err := client.DispatchFrame(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBoundFrameClientDispatch(b *testing.B) {
	client, err := NewBoundFrameClient(testRouter(b), "order:create:v1:frame", ServerOptions{})
	if err != nil {
		b.Fatal(err)
	}
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	b.ReportAllocs()

	for b.Loop() {
		if _, err := client.DispatchFrame(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBoundFrameClientDispatchTrusted(b *testing.B) {
	client, err := NewBoundFrameClient(testRouter(b), "order:create:v1:frame", ServerOptions{})
	if err != nil {
		b.Fatal(err)
	}
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	b.ReportAllocs()

	for b.Loop() {
		if _, err := client.DispatchFrameTrusted(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBinaryFrameCodecRoundTrip(b *testing.B) {
	codec := binaryFrameCodec{}
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	var out Frame
	b.ReportAllocs()

	for b.Loop() {
		raw, err := codec.Marshal(req)
		if err != nil {
			b.Fatal(err)
		}
		if err := codec.Unmarshal(raw, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBinaryFrameAppendRoundTrip(b *testing.B) {
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	var out Frame
	buf := make([]byte, 0, 256)
	b.ReportAllocs()

	for b.Loop() {
		buf = AppendMarshalFrame(buf[:0], req)
		if err := (binaryFrameCodec{}).Unmarshal(buf, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBinaryFrameAppendViewRoundTrip(b *testing.B) {
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	buf := make([]byte, 0, 256)
	var view FrameView
	b.ReportAllocs()

	for b.Loop() {
		buf = AppendMarshalFrame(buf[:0], req)
		var err error
		view, err = UnmarshalFrameView(buf)
		if err != nil {
			b.Fatal(err)
		}
		if len(view.EventType) == 0 {
			b.Fatal("empty event type")
		}
	}
}

func BenchmarkBinaryFrameAppendOnly(b *testing.B) {
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	buf := make([]byte, 0, 256)
	b.ReportAllocs()

	for b.Loop() {
		buf = AppendMarshalFrame(buf[:0], req)
	}
	_ = buf
}

func BenchmarkBinaryFrameViewReadOnly(b *testing.B) {
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	buf := AppendMarshalFrame(make([]byte, 0, 256), req)
	var view FrameView
	b.ReportAllocs()

	for b.Loop() {
		var err error
		view, err = UnmarshalFrameView(buf)
		if err != nil {
			b.Fatal(err)
		}
		if len(view.EventType) == 0 {
			b.Fatal("empty event type")
		}
	}
}

func BenchmarkBinaryFrameReadFieldOnly(b *testing.B) {
	req := Frame{
		EventType:     "order:create:v1:frame",
		Payload:       []byte(`{"id":"ord_1"}`),
		CorrelationID: "corr_1",
		SchemaVersion: "1.0",
	}
	buf := AppendMarshalFrame(make([]byte, 0, 256), req)
	var offset int
	b.ReportAllocs()

	for b.Loop() {
		var err error
		_, offset, err = readField(buf, 0)
		if err != nil {
			b.Fatal(err)
		}
	}
	_ = offset
}

func BenchmarkGeneratedProtoMarshalAppendRoundTrip(b *testing.B) {
	req := &testprotos.TestRequest{
		Metadata: &testprotos.Metadata{
			CorrelationId: "corr_1",
			RequestId:     "req_1",
		},
		WorkspaceId: "wrk_1",
		ContentType: "application/octet-stream",
		Size:        16,
		Hash:        "sha256:abc",
	}
	opts := proto.MarshalOptions{}
	buf := make([]byte, 0, opts.Size(req))
	var out testprotos.TestRequest
	b.ReportAllocs()

	for b.Loop() {
		buf = buf[:0]
		raw, err := opts.MarshalAppend(buf, req)
		if err != nil {
			b.Fatal(err)
		}
		out.Reset()
		if err := proto.Unmarshal(raw, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGeneratedProtoUnmarshalReset(b *testing.B) {
	req := &testprotos.TestRequest{
		Metadata: &testprotos.Metadata{
			CorrelationId: "corr_1",
			RequestId:     "req_1",
		},
		WorkspaceId: "wrk_1",
		ContentType: "application/octet-stream",
		Size:        16,
		Hash:        "sha256:abc",
	}
	raw, err := proto.Marshal(req)
	if err != nil {
		b.Fatal(err)
	}
	var out testprotos.TestRequest
	b.ReportAllocs()

	for b.Loop() {
		out.Reset()
		if err := proto.Unmarshal(raw, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGeneratedProtoUnmarshalMergeReuse(b *testing.B) {
	req := &testprotos.TestRequest{
		Metadata: &testprotos.Metadata{
			CorrelationId: "corr_1",
			RequestId:     "req_1",
		},
		WorkspaceId: "wrk_1",
		ContentType: "application/octet-stream",
		Size:        16,
		Hash:        "sha256:abc",
	}
	raw, err := proto.Marshal(req)
	if err != nil {
		b.Fatal(err)
	}
	opts := proto.UnmarshalOptions{Merge: true}
	out := testprotos.TestRequest{Metadata: &testprotos.Metadata{}}
	b.ReportAllocs()

	for b.Loop() {
		if err := opts.Unmarshal(raw, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func firstFrameError(_ Frame, err error) error {
	return err
}

func dispatchErrorClass(err error) string {
	if err == nil {
		return "ok"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no grpc frame handler"):
		return "missing_frame_handler"
	case strings.Contains(msg, "no grpc handler"):
		return "missing_handler"
	case strings.Contains(msg, "correlation id too large"):
		return "correlation_bounds"
	case strings.Contains(msg, "event type is required"):
		return "invalid_event_type"
	default:
		return "other"
	}
}

type testingTB interface {
	Helper()
	Fatalf(string, ...any)
}

func startTestServer(tb testingTB, opts ServerOptions) (*grpc.ClientConn, func()) {
	tb.Helper()
	listener := bufconn.Listen(bufSize)
	router := testRouter(tb)
	server := NewServer(router, opts)
	go func() { _ = server.Serve(listener) }()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	conn, err := Dial(ctx, "bufnet", ClientOptions{
		AuthToken:       opts.AuthToken,
		MaxMessageBytes: opts.MaxMessageBytes,
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		},
	})
	cancel()
	if err != nil {
		tb.Fatalf("Dial() error = %v", err)
	}
	return conn, func() {
		_ = conn.Close()
		server.Stop()
		_ = listener.Close()
	}
}

func testRouter(tb testingTB) *Router {
	tb.Helper()
	router := NewRouter()
	if err := router.Register("order:create:v1:requested", func(_ context.Context, req Envelope) (Envelope, error) {
		return Envelope{
			EventType:     "order:create:v1:success",
			Payload:       req.Payload,
			CorrelationID: req.CorrelationID,
			SchemaVersion: req.SchemaVersion,
		}, nil
	}); err != nil {
		tb.Fatalf("Register() error = %v", err)
	}
	if err := router.RegisterFrame("order:create:v1:frame", func(_ context.Context, req Frame) (Frame, error) {
		return Frame{
			EventType:     "order:create:v1:frame:success",
			Payload:       req.Payload,
			CorrelationID: req.CorrelationID,
			SchemaVersion: req.SchemaVersion,
		}, nil
	}); err != nil {
		tb.Fatalf("RegisterFrame() error = %v", err)
	}
	return router
}

// TE-20 regression for a defect repaired on 2026-08-25.
//
// binaryFrameCodec.Marshal accepted a *Frame in intent only. The inner type
// assertion declared its own ok, shadowing the outer one, so the `ok = true`
// that followed set a variable that went out of scope immediately and the
// caller was told "expects grpcsvc.Frame, got *grpcsvc.Frame". gRPC hands a
// codec a pointer to the message, so this was the shape that mattered most,
// and it was the one shape no test exercised — every existing test and
// benchmark passes a Frame by value, where the outer assertion succeeds and the
// broken branch never runs. ineffassign had been reporting it as an ineffectual
// assignment the whole time.

func TestBinaryCodecMarshalsFrameByPointer(t *testing.T) {
	codec := binaryFrameCodec{}
	frame := Frame{
		EventType:     "media:process_asset:v1:requested",
		Payload:       []byte("payload"),
		CorrelationID: "corr-1",
		SchemaVersion: "1.0",
	}

	byValue, err := codec.Marshal(frame)
	if err != nil {
		t.Fatalf("Marshal(Frame) error = %v", err)
	}

	byPointer, err := codec.Marshal(&frame)
	if err != nil {
		t.Fatalf("Marshal(*Frame) error = %v; the pointer form is what gRPC passes", err)
	}

	if string(byValue) != string(byPointer) {
		t.Fatalf("value and pointer marshals differ:\n value=%q\n   ptr=%q", byValue, byPointer)
	}

	// And the bytes must still round-trip.
	var out Frame
	if err := codec.Unmarshal(byPointer, &out); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if out.EventType != frame.EventType || string(out.Payload) != string(frame.Payload) ||
		out.CorrelationID != frame.CorrelationID || out.SchemaVersion != frame.SchemaVersion {
		t.Fatalf("round trip mismatch: got %+v want %+v", out, frame)
	}
}

// TestBinaryCodecRejectsUnsupportedTypes keeps the refusal path honest: fixing
// the pointer case must not make the codec accept anything at all.

func TestBinaryCodecRejectsUnsupportedTypes(t *testing.T) {
	codec := binaryFrameCodec{}
	for _, v := range []any{nil, "frame", 42, (*Frame)(nil), struct{}{}} {
		if _, err := codec.Marshal(v); err == nil {
			t.Fatalf("Marshal(%T) accepted an unsupported value", v)
		}
	}
}

func TestAuthInterceptorRefusesEveryWrongTokenWithUnauthenticated(t *testing.T) {
	interceptor := authUnaryInterceptor("secret")
	called := 0
	handler := func(context.Context, any) (any, error) { called++; return "ok", nil }
	cases := []struct {
		name   string
		header []string
		allow  bool
	}{
		{name: "no metadata"},
		{name: "empty header", header: []string{""}},
		{name: "wrong token", header: []string{"Bearer public"}},
		{name: "correct prefix only", header: []string{"Bearer secre"}},
		{name: "token with suffix", header: []string{"Bearer secret2"}},
		{name: "no scheme", header: []string{"secret"}},
		{name: "right token", header: []string{"Bearer secret"}, allow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.header != nil {
				ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", tc.header[0]))
			}
			before := called
			_, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{}, handler)
			if tc.allow {
				if err != nil || called != before+1 {
					t.Fatalf("right token: err=%v called=%d", err, called-before)
				}
				return
			}
			if called != before {
				t.Fatalf("handler ran for %s", tc.name)
			}
			if got := status.Code(err); got != codes.Unauthenticated {
				t.Fatalf("code = %v, want Unauthenticated", got)
			}
		})
	}
}
