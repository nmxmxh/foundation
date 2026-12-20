package grpcsvc

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	// CodecName is the gRPC codec of Envelope messages. It encodes JSON.
	CodecName = "foundation-json"
	// BinaryCodecName is the gRPC codec of Frame messages. It encodes length-prefixed binary fields.
	BinaryCodecName            = "foundation-binary"
	dispatchMethod             = "/foundation.runtime.v1.RuntimeService/Dispatch"
	dispatchFrameMethod        = "/foundation.runtime.v1.RuntimeService/DispatchFrame"
	defaultMaxEventTypeBytes   = 256
	defaultMaxCorrelationBytes = 512
	defaultFrameStringTableMax = 4096
)

// Envelope is a JSON event message on the runtime service.
type Envelope struct {
	EventType     string           `json:"event_type"`
	Payload       extension.Object `json:"payload"`
	CorrelationID string           `json:"correlation_id"`
	SchemaVersion string           `json:"schema_version"`
}

// Handler answers one Envelope.
type Handler func(context.Context, Envelope) (Envelope, error)

// FrameHandler answers one Frame.
type FrameHandler func(context.Context, Frame) (Frame, error)

// Frame is a binary event message on the runtime service. Payload is opaque bytes.
type Frame struct {
	EventType     string
	Payload       []byte
	CorrelationID string
	SchemaVersion string
}

// FrameView is a Frame decoded without a copy. Each field shares memory with the input.
// CAUTION: A FrameView is valid only while the input bytes do not change.
type FrameView struct {
	EventType     []byte
	Payload       []byte
	CorrelationID []byte
	SchemaVersion []byte
}

// Client calls the runtime service on one connection.
type Client struct {
	conn          grpc.ClientConnInterface
	envelopeOpts  []grpc.CallOption
	frameOpts     []grpc.CallOption
	maxEventBytes int
	maxCorrBytes  int
}

// DirectFrameClient dispatches frames to a Router in the same process, with no network.
type DirectFrameClient struct {
	router        *Router
	maxEventBytes int
	maxCorrBytes  int
}

// BoundFrameClient dispatches frames of one event type to its handler, with no lookup.
type BoundFrameClient struct {
	eventType    string
	handler      FrameHandler
	maxCorrBytes int
}

// Router maps event types to handlers. Register all handlers before the server starts.
type Router struct {
	handlers         map[string]Handler
	frameHandlers    map[string]FrameHandler
	frameFastEvent   string
	frameFastHandler FrameHandler
}

// ServerOptions configures NewServer. An empty AuthToken turns off the bearer token check.
type ServerOptions struct {
	AuthToken           string
	MaxMessageBytes     int
	MaxEventTypeBytes   int
	MaxCorrelationBytes int
	UnaryInterceptors   []grpc.UnaryServerInterceptor
}

// ClientOptions configures Dial and NewClient. DialOptions must give the transport credentials.
type ClientOptions struct {
	AuthToken       string
	MaxMessageBytes int
	DialOptions     []grpc.DialOption
}

func init() {
	encoding.RegisterCodec(jsonCodec{})
	encoding.RegisterCodec(binaryFrameCodec{})
}

var (
	jsonForceCodecOption         = grpc.ForceCodec(jsonCodec{})
	binaryFrameForceCodecOption  = grpc.ForceCodec(binaryFrameCodec{})
	jsonForceCodecOptions        = []grpc.CallOption{jsonForceCodecOption}
	binaryFrameForceCodecOptions = []grpc.CallOption{binaryFrameForceCodecOption}
	frameControlStrings          = newFrameStringTable(defaultFrameStringTableMax)
)

// NewRouter returns an empty router.
func NewRouter() *Router {
	return &Router{
		handlers:      map[string]Handler{},
		frameHandlers: map[string]FrameHandler{},
	}
}

// Register adds an Envelope handler. A duplicate event type is an error.
func (r *Router) Register(eventType string, handler Handler) error {
	if r == nil {
		return errors.New("grpc router is nil")
	}
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return errors.New("event type is required")
	}
	if handler == nil {
		return errors.New("handler is required")
	}
	if _, exists := r.handlers[eventType]; exists {
		return fmt.Errorf("duplicate grpc handler for %s", eventType)
	}
	r.handlers[eventType] = handler
	return nil
}

// RegisterFrame adds a Frame handler. A duplicate event type is an error.
func (r *Router) RegisterFrame(eventType string, handler FrameHandler) error {
	if r == nil {
		return errors.New("grpc router is nil")
	}
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return errors.New("event type is required")
	}
	if handler == nil {
		return errors.New("handler is required")
	}
	if _, exists := r.frameHandlers[eventType]; exists {
		return fmt.Errorf("duplicate grpc frame handler for %s", eventType)
	}
	r.frameHandlers[eventType] = handler
	r.frameFastEvent = eventType
	r.frameFastHandler = handler
	return nil
}

// DispatchFrame calls the frame handler of frame.EventType. An unknown event type is an error.
func (r *Router) DispatchFrame(ctx context.Context, frame Frame) (Frame, error) {
	if r != nil {
		if h := r.lookupFrameHandler(frame.EventType); h != nil {
			return h(ctx, frame)
		}
	}
	return Frame{}, dispatchFrameError(r, frame.EventType)
}

func (r *Router) lookupFrameHandler(eventType string) FrameHandler {
	if eventType == r.frameFastEvent {
		return r.frameFastHandler
	}
	return r.frameHandlers[eventType]
}

// NewServer returns a gRPC server with the runtime service. A non-empty AuthToken requires
// the header "authorization: Bearer <token>" on each call. A refused call gets code Unauthenticated.
func NewServer(router *Router, opts ServerOptions) *grpc.Server {
	interceptors := append([]grpc.UnaryServerInterceptor{}, opts.UnaryInterceptors...)
	if opts.AuthToken != "" {
		interceptors = append(interceptors, authUnaryInterceptor(opts.AuthToken))
	}
	interceptors = append(interceptors, envelopeGuardUnaryInterceptor(opts))
	serverOpts := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(interceptors...),
	}
	if opts.MaxMessageBytes > 0 {
		serverOpts = append(serverOpts, grpc.MaxRecvMsgSize(opts.MaxMessageBytes), grpc.MaxSendMsgSize(opts.MaxMessageBytes))
	}
	server := grpc.NewServer(serverOpts...)
	RegisterRuntimeService(server, router)
	return server
}

// Serve runs the server on listener until ctx ends, then stops it gracefully. A stop returns nil.
func Serve(ctx context.Context, listener net.Listener, router *Router, opts ServerOptions) error {
	server := NewServer(router, opts)
	go func() {
		<-ctx.Done()
		server.GracefulStop()
	}()
	err := server.Serve(listener)
	if errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}

// Dial connects to target and waits until the connection is ready or ctx ends.
// A non-empty AuthToken sends a bearer token on each call.
func Dial(ctx context.Context, target string, opts ClientOptions) (*grpc.ClientConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dialOpts := []grpc.DialOption{
		grpc.WithDefaultCallOptions(grpc.ForceCodec(jsonCodec{})),
	}
	if opts.MaxMessageBytes > 0 {
		dialOpts = append(dialOpts, grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(opts.MaxMessageBytes),
			grpc.MaxCallSendMsgSize(opts.MaxMessageBytes),
		))
	}
	if opts.AuthToken != "" {
		dialOpts = append(dialOpts, grpc.WithUnaryInterceptor(clientAuthUnaryInterceptor(opts.AuthToken)))
	}
	dialOpts = append(dialOpts, opts.DialOptions...)
	conn, err := grpc.NewClient(passthroughTarget(target), dialOpts...)
	if err != nil {
		return nil, err
	}
	if err := waitForReady(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func passthroughTarget(target string) string {
	if strings.Contains(target, "://") {
		return target
	}
	return "passthrough:///" + target
}

func waitForReady(ctx context.Context, conn *grpc.ClientConn) error {
	conn.Connect()
	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if !conn.WaitForStateChange(ctx, state) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("grpc connection did not become ready: %s", state)
		}
	}
}

// NewClient returns a client on conn with the codecs and the optional bearer token.
func NewClient(conn grpc.ClientConnInterface, opts ClientOptions) *Client {
	envelopeOpts := append([]grpc.CallOption{}, jsonForceCodecOptions...)
	frameOpts := append([]grpc.CallOption{}, binaryFrameForceCodecOptions...)
	if opts.MaxMessageBytes > 0 {
		limits := []grpc.CallOption{
			grpc.MaxCallRecvMsgSize(opts.MaxMessageBytes),
			grpc.MaxCallSendMsgSize(opts.MaxMessageBytes),
		}
		envelopeOpts = append(envelopeOpts, limits...)
		frameOpts = append(frameOpts, limits...)
	}
	return &Client{
		conn:          conn,
		envelopeOpts:  envelopeOpts,
		frameOpts:     frameOpts,
		maxEventBytes: defaultMaxEventTypeBytes,
		maxCorrBytes:  defaultMaxCorrelationBytes,
	}
}

// NewDirectFrameClient returns a client that calls router in process. It applies the size limits of opts.
func NewDirectFrameClient(router *Router, opts ServerOptions) *DirectFrameClient {
	maxEventBytes := opts.MaxEventTypeBytes
	if maxEventBytes <= 0 {
		maxEventBytes = defaultMaxEventTypeBytes
	}
	maxCorrBytes := opts.MaxCorrelationBytes
	if maxCorrBytes <= 0 {
		maxCorrBytes = defaultMaxCorrelationBytes
	}
	return &DirectFrameClient{
		router:        router,
		maxEventBytes: maxEventBytes,
		maxCorrBytes:  maxCorrBytes,
	}
}

// NewBoundFrameClient binds one event type to its frame handler. The handler must be registered.
func NewBoundFrameClient(router *Router, eventType string, opts ServerOptions) (*BoundFrameClient, error) {
	if router == nil {
		return nil, errors.New("grpc router is nil")
	}
	eventType = strings.TrimSpace(eventType)
	maxEventBytes := opts.MaxEventTypeBytes
	if maxEventBytes <= 0 {
		maxEventBytes = defaultMaxEventTypeBytes
	}
	maxCorrBytes := opts.MaxCorrelationBytes
	if maxCorrBytes <= 0 {
		maxCorrBytes = defaultMaxCorrelationBytes
	}
	if eventType == "" {
		return nil, errors.New("grpc event type is required")
	}
	if len(eventType) > maxEventBytes {
		return nil, fmt.Errorf("grpc event type too large: %d > %d", len(eventType), maxEventBytes)
	}
	handler := router.frameHandlers[eventType]
	if handler == nil {
		return nil, fmt.Errorf("no grpc frame handler for %s", eventType)
	}
	return &BoundFrameClient{
		eventType:    eventType,
		handler:      handler,
		maxCorrBytes: maxCorrBytes,
	}, nil
}

// DispatchFrame checks the frame size limits, then calls the router.
func (c *DirectFrameClient) DispatchFrame(ctx context.Context, frame Frame) (Frame, error) {
	if c != nil && c.router != nil && frameValid(frame, c.maxEventBytes, c.maxCorrBytes) {
		return c.router.DispatchFrame(ctx, frame)
	}
	return Frame{}, directFrameDispatchError(c, frame)
}

// DispatchFrame calls the bound handler. A different event type or a long correlation ID is an error.
func (c *BoundFrameClient) DispatchFrame(ctx context.Context, frame Frame) (Frame, error) {
	if c != nil && c.handler != nil && frame.EventType == c.eventType && len(frame.CorrelationID) <= c.maxCorrBytes {
		return c.handler(ctx, frame)
	}
	return Frame{}, boundFrameDispatchError(c, frame)
}

// DispatchFrameTrusted calls the bound handler with no checks.
// CAUTION: Use it only for frames that this process built.
func (c *BoundFrameClient) DispatchFrameTrusted(ctx context.Context, frame Frame) (Frame, error) {
	if c != nil && c.handler != nil {
		return c.handler(ctx, frame)
	}
	return Frame{}, boundFrameClientNilError()
}

// Dispatch sends envelope over the JSON codec and returns the answer.
func (c *Client) Dispatch(ctx context.Context, envelope Envelope, opts ...grpc.CallOption) (Envelope, error) {
	var out Envelope
	callOpts := c.envelopeOpts
	if len(opts) > 0 {
		callOpts = append(append([]grpc.CallOption{}, c.envelopeOpts...), opts...)
	}
	err := c.conn.Invoke(ctx, dispatchMethod, envelope, &out, callOpts...)
	return out, err
}

// DispatchFrame checks the frame size limits, then sends frame over the binary codec.
func (c *Client) DispatchFrame(ctx context.Context, frame Frame, opts ...grpc.CallOption) (Frame, error) {
	if err := validateFrame(frame, c.maxEventBytes, c.maxCorrBytes); err != nil {
		return Frame{}, err
	}
	var out Frame
	callOpts := c.frameOpts
	if len(opts) > 0 {
		callOpts = append(append([]grpc.CallOption{}, c.frameOpts...), opts...)
	}
	err := c.conn.Invoke(ctx, dispatchFrameMethod, frame, &out, callOpts...)
	return out, err
}

type runtimeService struct {
	router *Router
}

// RuntimeServiceServer marks the runtime service implementation for gRPC registration.
type RuntimeServiceServer interface {
	mustEmbedRuntimeServiceServer()
}

func (*runtimeService) mustEmbedRuntimeServiceServer() {}

// RegisterRuntimeService adds the runtime service, backed by router, to registrar.
func RegisterRuntimeService(registrar grpc.ServiceRegistrar, router *Router) {
	registrar.RegisterService(&grpc.ServiceDesc{
		ServiceName: "foundation.runtime.v1.RuntimeService",
		HandlerType: (*RuntimeServiceServer)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Dispatch",
			Handler:    dispatchHandler,
		}, {
			MethodName: "DispatchFrame",
			Handler:    dispatchFrameHandler,
		}},
		Streams:  []grpc.StreamDesc{},
		Metadata: "foundation/runtime/v1/runtime.proto",
	}, &runtimeService{router: router})
}

// Dispatch sends envelope on conn over the JSON codec, with no Client.
func Dispatch(ctx context.Context, conn grpc.ClientConnInterface, envelope Envelope, opts ...grpc.CallOption) (Envelope, error) {
	var out Envelope
	callOpts := jsonForceCodecOptions
	if len(opts) > 0 {
		callOpts = append(append([]grpc.CallOption{}, jsonForceCodecOptions...), opts...)
	}
	err := conn.Invoke(ctx, dispatchMethod, envelope, &out, callOpts...)
	return out, err
}

// DispatchFrame sends frame on conn over the binary codec, with no Client.
func DispatchFrame(ctx context.Context, conn grpc.ClientConnInterface, frame Frame, opts ...grpc.CallOption) (Frame, error) {
	var out Frame
	callOpts := binaryFrameForceCodecOptions
	if len(opts) > 0 {
		callOpts = append(append([]grpc.CallOption{}, binaryFrameForceCodecOptions...), opts...)
	}
	err := conn.Invoke(ctx, dispatchFrameMethod, frame, &out, callOpts...)
	return out, err
}

func dispatchHandler(service any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	var req Envelope
	if err := decode(&req); err != nil {
		return nil, err
	}
	info := &grpc.UnaryServerInfo{
		Server:     service,
		FullMethod: dispatchMethod,
	}
	handler := func(ctx context.Context, request any) (any, error) {
		svc := service.(*runtimeService)
		if svc.router == nil {
			return nil, errors.New("grpc router is nil")
		}
		req := request.(Envelope)
		h := svc.router.handlers[req.EventType]
		if h == nil {
			return nil, fmt.Errorf("no grpc handler for %s", req.EventType)
		}
		return h(ctx, req)
	}
	if interceptor == nil {
		return handler(ctx, req)
	}
	return interceptor(ctx, req, info, handler)
}

func dispatchFrameHandler(service any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	var req Frame
	if err := decode(&req); err != nil {
		return nil, err
	}
	info := &grpc.UnaryServerInfo{
		Server:     service,
		FullMethod: dispatchFrameMethod,
	}
	handler := func(ctx context.Context, request any) (any, error) {
		svc := service.(*runtimeService)
		if svc.router == nil {
			return nil, errors.New("grpc router is nil")
		}
		req := request.(Frame)
		h := svc.router.lookupFrameHandler(req.EventType)
		if h == nil {
			return nil, fmt.Errorf("no grpc frame handler for %s", req.EventType)
		}
		return h(ctx, req)
	}
	if interceptor == nil {
		return handler(ctx, req)
	}
	return interceptor(ctx, req, info, handler)
}

// authUnaryInterceptor refuses a call without the bearer token, with code Unauthenticated.
// The comparison takes the same time for every wrong token of the same length.
func authUnaryInterceptor(token string) grpc.UnaryServerInterceptor {
	want := []byte("Bearer " + token)
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok || !bearerMatches(first(md.Get("authorization")), want) {
			return nil, errUnauthenticated
		}
		return handler(ctx, req)
	}
}

var errUnauthenticated = status.Error(codes.Unauthenticated, "grpc unauthorized")

// bearerMatches compares the header with want in constant time, so the response time
// does not show how many leading bytes of a guess are correct.
func bearerMatches(header string, want []byte) bool {
	return subtle.ConstantTimeCompare([]byte(header), want) == 1
}

func clientAuthUnaryInterceptor(token string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func envelopeGuardUnaryInterceptor(opts ServerOptions) grpc.UnaryServerInterceptor {
	maxEventTypeBytes := opts.MaxEventTypeBytes
	if maxEventTypeBytes <= 0 {
		maxEventTypeBytes = defaultMaxEventTypeBytes
	}
	maxCorrelationBytes := opts.MaxCorrelationBytes
	if maxCorrelationBytes <= 0 {
		maxCorrelationBytes = defaultMaxCorrelationBytes
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		envelope, ok := req.(Envelope)
		if ok {
			if envelope.EventType == "" {
				return nil, errors.New("grpc event type is required")
			}
			if len(envelope.EventType) > maxEventTypeBytes {
				return nil, fmt.Errorf("grpc event type too large: %d > %d", len(envelope.EventType), maxEventTypeBytes)
			}
			if len(envelope.CorrelationID) > maxCorrelationBytes {
				return nil, fmt.Errorf("grpc correlation id too large: %d > %d", len(envelope.CorrelationID), maxCorrelationBytes)
			}
			return handler(ctx, req)
		}
		frame, ok := req.(Frame)
		if ok {
			if err := validateFrame(frame, maxEventTypeBytes, maxCorrelationBytes); err != nil {
				return nil, err
			}
		}
		return handler(ctx, req)
	}
}

func validateFrame(frame Frame, maxEventTypeBytes, maxCorrelationBytes int) error {
	if frame.EventType == "" {
		return errors.New("grpc event type is required")
	}
	if len(frame.EventType) > maxEventTypeBytes {
		return fmt.Errorf("grpc event type too large: %d > %d", len(frame.EventType), maxEventTypeBytes)
	}
	if len(frame.CorrelationID) > maxCorrelationBytes {
		return fmt.Errorf("grpc correlation id too large: %d > %d", len(frame.CorrelationID), maxCorrelationBytes)
	}
	return nil
}

func frameValid(frame Frame, maxEventTypeBytes, maxCorrelationBytes int) bool {
	return frame.EventType != "" &&
		len(frame.EventType) <= maxEventTypeBytes &&
		len(frame.CorrelationID) <= maxCorrelationBytes
}

//go:noinline
func dispatchFrameError(r *Router, eventType string) error {
	if r == nil {
		return errors.New("grpc router is nil")
	}
	return fmt.Errorf("no grpc frame handler for %s", eventType)
}

//go:noinline
func directFrameDispatchError(c *DirectFrameClient, frame Frame) error {
	if c == nil || c.router == nil {
		return errors.New("direct frame client router is nil")
	}
	return validateFrame(frame, c.maxEventBytes, c.maxCorrBytes)
}

//go:noinline
func boundFrameDispatchError(c *BoundFrameClient, frame Frame) error {
	if c == nil || c.handler == nil {
		return errors.New("bound frame client handler is nil")
	}
	if frame.EventType != c.eventType {
		return fmt.Errorf("bound frame client event mismatch: %s != %s", frame.EventType, c.eventType)
	}
	if len(frame.CorrelationID) > c.maxCorrBytes {
		return fmt.Errorf("grpc correlation id too large: %d > %d", len(frame.CorrelationID), c.maxCorrBytes)
	}
	return errors.New("bound frame client dispatch rejected")
}

//go:noinline
func boundFrameClientNilError() error {
	return errors.New("bound frame client handler is nil")
}

type jsonCodec struct{}

func (jsonCodec) Name() string { return CodecName }

func (jsonCodec) Marshal(v any) ([]byte, error) { return json.Marshal(v) }

func (jsonCodec) Unmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }

type binaryFrameCodec struct{}

func (binaryFrameCodec) Name() string { return BinaryCodecName }

func (binaryFrameCodec) Marshal(v any) ([]byte, error) {
	frame, ok := v.(Frame)
	if !ok {
		// isPtr, not a second ok: the inner assertion used to declare its own
		// ok, which shadowed this one. The `ok = true` that followed set the
		// shadow and died with the if-block, so the check below still read
		// false and every *Frame was rejected as the wrong type — the exact
		// input gRPC hands a codec, and the one shape no test covered.
		framePtr, isPtr := v.(*Frame)
		if isPtr && framePtr != nil {
			frame = *framePtr
			ok = true
		}
	}
	if !ok {
		return nil, fmt.Errorf("foundation binary codec expects grpcsvc.Frame, got %T", v)
	}
	return marshalFrame(frame), nil
}

func (binaryFrameCodec) Unmarshal(data []byte, v any) error {
	frame, ok := v.(*Frame)
	if !ok || frame == nil {
		return fmt.Errorf("foundation binary codec expects *grpcsvc.Frame, got %T", v)
	}
	return unmarshalFrameInto(data, frame)
}

func marshalFrame(frame Frame) []byte {
	size := 16 + len(frame.EventType) + len(frame.Payload) + len(frame.CorrelationID) + len(frame.SchemaVersion)
	out := make([]byte, size)
	offset := putStringField(out, 0, frame.EventType)
	offset = putField(out, offset, frame.Payload)
	offset = putStringField(out, offset, frame.CorrelationID)
	putStringField(out, offset, frame.SchemaVersion)
	return out
}

// AppendMarshalFrame appends the binary encoding of frame to dst and returns the result.
func AppendMarshalFrame(dst []byte, frame Frame) []byte {
	size := 16 + len(frame.EventType) + len(frame.Payload) + len(frame.CorrelationID) + len(frame.SchemaVersion)
	offset := len(dst)
	dst = slices.Grow(dst, size)[:offset+size]
	offset = putStringField(dst, offset, frame.EventType)
	offset = putField(dst, offset, frame.Payload)
	offset = putStringField(dst, offset, frame.CorrelationID)
	putStringField(dst, offset, frame.SchemaVersion)
	return dst
}

func unmarshalFrameInto(data []byte, frame *Frame) error {
	var eventType []byte
	var err error
	offset := 0
	eventType, offset, err = readField(data, offset)
	if err != nil {
		return err
	}
	frame.Payload, offset, err = readField(data, offset)
	if err != nil {
		return err
	}
	correlationID, offset, err := readField(data, offset)
	if err != nil {
		return err
	}
	schemaVersion, offset, err := readField(data, offset)
	if err != nil {
		return err
	}
	if offset != len(data) {
		return errors.New("trailing bytes in foundation binary frame")
	}
	frame.EventType = frameControlStrings.internBytes(eventType)
	frame.CorrelationID = reuseString(frame.CorrelationID, correlationID)
	frame.SchemaVersion = frameControlStrings.internBytes(schemaVersion)
	return nil
}

// UnmarshalFrameView decodes data into a FrameView without a copy. Trailing bytes are an error.
func UnmarshalFrameView(data []byte) (FrameView, error) {
	var view FrameView
	var err error
	offset := 0
	view.EventType, offset, err = readField(data, offset)
	if err != nil {
		return FrameView{}, err
	}
	view.Payload, offset, err = readField(data, offset)
	if err != nil {
		return FrameView{}, err
	}
	view.CorrelationID, offset, err = readField(data, offset)
	if err != nil {
		return FrameView{}, err
	}
	view.SchemaVersion, offset, err = readField(data, offset)
	if err != nil {
		return FrameView{}, err
	}
	if offset != len(data) {
		return FrameView{}, errors.New("trailing bytes in foundation binary frame")
	}
	return view, nil
}

func putField(out []byte, offset int, value []byte) int {
	binary.BigEndian.PutUint32(out[offset:offset+4], checkedFieldLen(len(value)))
	offset += 4
	copy(out[offset:offset+len(value)], value)
	return offset + len(value)
}

func putStringField(out []byte, offset int, value string) int {
	binary.BigEndian.PutUint32(out[offset:offset+4], checkedFieldLen(len(value)))
	offset += 4
	copy(out[offset:offset+len(value)], value)
	return offset + len(value)
}

func checkedFieldLen(size int) uint32 {
	if size < 0 || size > math.MaxUint32 {
		panic("foundation binary frame field too large")
	}
	// #nosec G115 -- guarded by MaxUint32 check above.
	return uint32(size)
}

func readField(data []byte, offset int) ([]byte, int, error) {
	if len(data)-offset < 4 {
		return nil, 0, errors.New("truncated foundation binary frame")
	}
	length := int(binary.BigEndian.Uint32(data[offset : offset+4]))
	offset += 4
	if length < 0 || len(data)-offset < length {
		return nil, 0, errors.New("invalid foundation binary frame length")
	}
	return data[offset : offset+length], offset + length, nil
}

func reuseString(current string, value []byte) string {
	if len(value) == 0 {
		return ""
	}
	if stringEqualBytes(current, value) {
		return current
	}
	return string(value)
}

func stringEqualBytes(current string, value []byte) bool {
	if len(current) != len(value) {
		return false
	}
	for i := range value {
		if current[i] != value[i] {
			return false
		}
	}
	return true
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

type frameStringTable struct {
	mu     sync.Mutex
	max    int
	values atomic.Value
}

func newFrameStringTable(max int) *frameStringTable {
	if max <= 0 {
		max = defaultFrameStringTableMax
	}
	table := &frameStringTable{max: max}
	table.values.Store(map[string]string{})
	return table
}

func (t *frameStringTable) internBytes(value []byte) string {
	if len(value) == 0 {
		return ""
	}
	values := t.values.Load().(map[string]string)
	if interned, ok := values[string(value)]; ok {
		return interned
	}

	owned := string(value)
	t.mu.Lock()
	defer t.mu.Unlock()
	values = t.values.Load().(map[string]string)
	if interned, ok := values[owned]; ok {
		return interned
	}
	if len(values) >= t.max {
		return owned
	}
	next := make(map[string]string, len(values)+1)
	maps.Copy(next, values)
	next[owned] = owned
	t.values.Store(next)
	return owned
}
