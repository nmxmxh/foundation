package registry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/bootstrap"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/domainerr"
	eventcontract "github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/graceful"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/intelligence"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/protoapi"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"google.golang.org/protobuf/proto"
)

// ConcurrencyOptions defines event registration throttling.
type ConcurrencyOptions = bootstrap.ConcurrencyOptions

// ErrDuplicateEventType reports a second registration for an event type that is
// already claimed.
//
// Registration used to be a plain map assignment, so a second claim silently
// replaced the first and which handler served the event was decided by
// registration order. That is a bad failure because it is invisible: the
// displaced handler still compiles, still looks wired, and is simply never
// called. It has already cost one production behaviour — a service registered a
// ranked read path and an unranked one under the same event name, and the
// unranked one won, which made an entire ranking subsystem unreachable from the
// client while every test of that subsystem passed.
//
// Registration is therefore first-claim-wins and reports the conflict. Callers
// that cannot handle an error should still surface it (see VerifyRoutes) rather
// than discard it, because the alternative is choosing a handler by accident.
var ErrDuplicateEventType = errors.New("event_type is already registered")

// ErrRouteWithoutHandler reports an advertised HTTP route whose event type has
// no registered handler — a published URL that can only answer 404.
var ErrRouteWithoutHandler = errors.New("http route has no registered handler")

// registeredMethod has a typed handler, an object handler, or both.
// With both, the typed handler serves protobuf and the object handler serves JSON.
// An object handler with a binding serves both formats: see BindMessages.
type registeredMethod struct {
	handler      bootstrap.HandlerFunc
	typedHandler bootstrap.TypedHandlerFunc
	binding      *protoapi.Binding
	requestPool  *sync.Pool
}

// DispatchInput is one request for DispatchInput: the payload as an object or as encoded bytes, and its metadata.
type DispatchInput struct {
	Payload extension.Object
	// PayloadBytes is borrowed. On HTTP it can point into the request scratch arena,
	// which is reset when the handler returns. Decode it during dispatch.
	// Copy it before you keep it, send it to a goroutine, or queue it.
	PayloadBytes     []byte
	PayloadEncoding  string
	ResponseEncoding string
	Metadata         extension.Object
}

// DispatchResult is the handler output: an object, encoded bytes, or a stream for a streaming route.
type DispatchResult struct {
	Payload         extension.Object
	PayloadBytes    []byte
	PayloadEncoding string
	Stream          any
}

// MetricsSnapshot reports registry load: handlers, dispatch workers, unknown event count, and payload queue use.
type MetricsSnapshot struct {
	RegisteredHandlers   uint64 `json:"registered_handlers"`
	DispatchWorkers      int    `json:"dispatch_workers"`
	UnknownEvents        uint64 `json:"unknown_events"`
	PayloadQueueCapacity int    `json:"payload_queue_capacity"`
	PayloadQueueLength   int    `json:"payload_queue_length"`
}

// ServiceRegistry routes request events to registered domain handlers.
type ServiceRegistry struct {
	mu      sync.RWMutex
	methods map[string]registeredMethod
	// kinds records how each event type was claimed ("typed"/"untyped"), so a
	// rejected duplicate can name what already holds the slot.
	kinds           map[string]string
	redis           redis.Client
	handler         *graceful.Handler
	log             logger.Logger
	dispatchWorkers int
	intelligence    *intelligence.Injector
	unknownEvents   atomic.Uint64
	payloadCh       chan []byte // set by Listen for metrics visibility
}

// Options configures NewWithOptions. DispatchWorkers of zero or less becomes 1.
// Intelligence, when set, extracts signals into metadata before each dispatch.
type Options struct {
	DispatchWorkers int
	Intelligence    *intelligence.Injector
}

// New creates a new ServiceRegistry.
func New(redisClient redis.Client, gh *graceful.Handler, l logger.Logger) *ServiceRegistry {
	return NewWithOptions(redisClient, gh, l, Options{})
}

// NewWithOptions creates a new ServiceRegistry with configurable dispatch worker sizing.
func NewWithOptions(redisClient redis.Client, gh *graceful.Handler, l logger.Logger, opts Options) *ServiceRegistry {
	if l == nil {
		l = logger.Default()
	}
	dispatchWorkers := opts.DispatchWorkers
	if dispatchWorkers <= 0 {
		dispatchWorkers = 1
	}
	return &ServiceRegistry{
		methods:         map[string]registeredMethod{},
		kinds:           map[string]string{},
		redis:           redisClient,
		handler:         gh,
		log:             l.With("component", "service_registry"),
		dispatchWorkers: dispatchWorkers,
		intelligence:    opts.Intelligence,
	}
}

// Register adds an untyped handler with the default limits: 64 concurrent calls and a 250 ms acquire timeout.
func (r *ServiceRegistry) Register(eventType string, handler bootstrap.HandlerFunc) error {
	return r.RegisterWithOptions(eventType, handler, ConcurrencyOptions{
		MaxConcurrent:  64,
		RequestsPerSec: 0,
		AcquireTimeout: 250 * time.Millisecond,
	})
}

// RegisterWithOptions adds an untyped handler with its own concurrency limits.
// The event type must be valid and end with ":requested".
// A second registration for the same event type returns ErrDuplicateEventType.
func (r *ServiceRegistry) RegisterWithOptions(eventType string, handler bootstrap.HandlerFunc, opts ConcurrencyOptions) error {
	if strings.TrimSpace(eventType) == "" {
		return errors.New("event_type is required")
	}
	if handler == nil {
		return fmt.Errorf("handler is required for %s", eventType)
	}
	if !strings.HasSuffix(eventType, ":requested") {
		return fmt.Errorf("event_type %q must end with :requested", eventType)
	}
	if err := eventcontract.ValidateEventType(eventType); err != nil {
		return err
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 64
	}

	controller := bootstrap.NewHandlerExecutionController(opts)
	wrapped := controller.Wrap(handler)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.claim(eventType, "untyped"); err != nil {
		return err
	}
	r.methods[eventType] = registeredMethod{handler: wrapped}
	r.log.Info("registered handler", "event_type", eventType)
	return nil
}

// claim reserves an event type, reporting a conflict rather than overwriting.
// Callers must hold r.mu.
func (r *ServiceRegistry) claim(eventType, kind string) error {
	existing, taken := r.methods[eventType]
	if !taken {
		r.kinds[eventType] = kind
		return nil
	}
	existingKind := r.kinds[eventType]
	if existingKind == "" {
		if existing.typedHandler != nil {
			existingKind = "typed"
		} else {
			existingKind = "untyped"
		}
	}
	// Logged as well as returned: the historical failure mode is a caller that
	// discards the error, and a silent overwrite is exactly what this exists to
	// stop being silent.
	r.log.Error("duplicate handler registration rejected",
		"event_type", eventType, "registered_kind", existingKind, "rejected_kind", kind)
	return fmt.Errorf("%w: %s (already registered as %s, rejected %s)",
		ErrDuplicateEventType, eventType, existingKind, kind)
}

// RegisterTypedWithOptions adds a protobuf handler. binding decodes requests and encodes responses.
// The rules of RegisterWithOptions apply, and the binding must be valid.
func (r *ServiceRegistry) RegisterTypedWithOptions(eventType string, binding protoapi.Binding, handler bootstrap.TypedHandlerFunc, opts ConcurrencyOptions) error {
	if strings.TrimSpace(eventType) == "" {
		return errors.New("event_type is required")
	}
	if handler == nil {
		return fmt.Errorf("typed handler is required for %s", eventType)
	}
	if !strings.HasSuffix(eventType, ":requested") {
		return fmt.Errorf("event_type %q must end with :requested", eventType)
	}
	if err := eventcontract.ValidateEventType(eventType); err != nil {
		return err
	}
	if err := binding.Validate(); err != nil {
		return err
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 64
	}

	currentBinding := binding
	controller := bootstrap.NewHandlerExecutionController(opts)
	wrapped := controller.WrapTyped(handler)
	var requestPool *sync.Pool
	if currentBinding.AllowsProtobufDecodeReuse() {
		requestPool = &sync.Pool{
			New: func() any {
				msg, err := currentBinding.NewRequest()
				if err != nil {
					return nil
				}
				return msg
			},
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.claim(eventType, "typed"); err != nil {
		return err
	}
	r.methods[eventType] = registeredMethod{
		typedHandler: wrapped,
		binding:      &currentBinding,
		requestPool:  requestPool,
	}
	r.log.Info("registered typed handler", "event_type", eventType)
	return nil
}

// RegisterTypedWithJSON adds a protobuf handler that keeps an older JSON answer.
// jsonHandler serves a caller that asks for JSON. handler serves a caller that asks for protobuf.
// Use it only when outside callers depend on a JSON shape that the message does not have.
func (r *ServiceRegistry) RegisterTypedWithJSON(eventType string, binding protoapi.Binding, handler bootstrap.TypedHandlerFunc, jsonHandler bootstrap.HandlerFunc, opts ConcurrencyOptions) error {
	if jsonHandler == nil {
		return fmt.Errorf("json handler is required for %s", eventType)
	}
	if err := r.RegisterTypedWithOptions(eventType, binding, handler, opts); err != nil {
		return err
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 64
	}
	wrapped := bootstrap.NewHandlerExecutionController(opts).Wrap(jsonHandler)
	r.mu.Lock()
	defer r.mu.Unlock()
	method := r.methods[eventType]
	method.handler = wrapped
	r.methods[eventType] = method
	return nil
}

// BindMessages gives a registered object handler its protobuf messages, so it serves both formats.
// JSON callers see no change. A protobuf request reaches the handler as an object of the fields
// that the caller set. The answer is encoded as the response message.
//
// An answer that does not fit the message is sent as JSON and logged as an error, because
// protobuf would lose the field. Such an entry means that the .proto file is wrong.
func (r *ServiceRegistry) BindMessages(eventType string, binding protoapi.Binding) error {
	if err := binding.Validate(); err != nil {
		return fmt.Errorf("invalid protobuf binding for %s: %w", eventType, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	method, ok := r.methods[eventType]
	if !ok {
		return fmt.Errorf("%s has no registered handler", eventType)
	}
	if method.typedHandler != nil || method.binding != nil {
		return fmt.Errorf("%s has its messages already", eventType)
	}
	method.binding = &binding
	r.methods[eventType] = method
	return nil
}

// BindRoutes gives each object handler the messages that its route names, so both formats are served.
// It skips a route without messages, a route with its own HTTP handler, and a typed handler.
func (r *ServiceRegistry) BindRoutes(routes []HTTPRoute) error {
	for _, route := range routes {
		if route.Handler != nil || route.RequestType == nil || route.ResponseType == nil {
			continue
		}
		r.mu.RLock()
		method, registered := r.methods[route.EventType]
		r.mu.RUnlock()
		if !registered || method.binding != nil {
			continue
		}
		request, response := route.RequestType.ProtoReflect().Type(), route.ResponseType.ProtoReflect().Type()
		if err := r.BindMessages(route.EventType, protoapi.Binding{
			Request:  func() proto.Message { return request.New().Interface() },
			Response: func() proto.Message { return response.New().Interface() },
		}); err != nil {
			return err
		}
	}
	return nil
}

// VerifyRoutes reports advertised HTTP routes that have no registered handler.
//
// This closes the other half of the same seam. A project declares its HTTP
// surface in one place (Services.AllHandlers, from which the route table is
// derived) and installs handlers in another; nothing previously reconciled the
// two. A route published without a handler resolves to handler_not_found — a 404
// on a URL the server advertised in its own catalogue and OpenAPI document.
//
// Call it once after registration and before serving. The inverse direction is
// deliberately not an error: a handler with no route is normal for events driven
// by the worker lane or the bus rather than by HTTP.
func (r *ServiceRegistry) VerifyRoutes(routes []HTTPRoute) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var missing []string
	seen := make(map[string]struct{}, len(routes))
	for _, route := range routes {
		eventType := strings.TrimSpace(route.EventType)
		// A route without an event type is served directly by its own handler
		// and has nothing to reconcile against.
		if eventType == "" {
			continue
		}
		// Nor does a route carrying its own http.HandlerFunc: the server mounts
		// that function directly and never consults the registry, so there is no
		// registration to find and none is needed. Such a route still declares an
		// event_type — HTTPRoute.Validate requires one, and the lifecycle
		// catalogue keys documentation off it — and that event_type is frequently
		// a terminal (:success/:failed) state that Register rejects outright.
		// Reconciling those reported a 404 that cannot happen and demanded a
		// registration that cannot be made, which failed startup on a surface
		// that in fact served correctly.
		if route.Handler != nil {
			continue
		}
		if _, duplicate := seen[eventType]; duplicate {
			continue
		}
		seen[eventType] = struct{}{}
		if _, ok := r.methods[eventType]; !ok {
			missing = append(missing, eventType)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("%w: %s", ErrRouteWithoutHandler, strings.Join(missing, ", "))
}

// Listen starts the Redis subscription and dispatches events to registered handlers.
// The caller must ensure the Redis client is healthy before calling Listen;
// connection failures will surface as PSubscribe errors.
func (r *ServiceRegistry) Listen(ctx context.Context, patterns ...string) error {
	if r.redis == nil {
		return errors.New("redis client is required for Listen")
	}
	if len(patterns) == 0 {
		return errors.New("at least one pattern is required")
	}

	channels, cancel, err := r.redis.PSubscribe(ctx, patterns...)
	if err != nil {
		return err
	}

	r.log.InfoContext(ctx, "listening for events", "patterns", patterns, "dispatch_workers", r.dispatchWorkers)

	payloadCh := make(chan []byte, 256)
	r.mu.Lock()
	r.payloadCh = payloadCh
	r.mu.Unlock()
	uniqueChannels := make(map[<-chan []byte]struct{}, len(channels))
	for _, ch := range channels {
		uniqueChannels[ch] = struct{}{}
	}

	for ch := range uniqueChannels {
		go func(ch <-chan []byte) {
			for {
				select {
				case <-ctx.Done():
					return
				case payload, ok := <-ch:
					if !ok {
						return
					}
					if ctx.Err() != nil {
						return
					}
					select {
					case payloadCh <- payload:
					case <-ctx.Done():
						return
					}
				}
			}
		}(ch)
	}

	for workerIndex := 0; workerIndex < r.dispatchWorkers; workerIndex++ {
		go func(workerIndex int) {
			for {
				select {
				case <-ctx.Done():
					return
				case payload := <-payloadCh:
					if ctx.Err() != nil {
						return
					}
					r.dispatchEnvelope(ctx, payload)
				}
			}
		}(workerIndex)
	}

	go func() {
		<-ctx.Done()
		cancel()
	}()

	return nil
}

func (r *ServiceRegistry) dispatchEnvelope(ctx context.Context, payload []byte) {
	env, err := eventcontract.Decode(payload)
	if err != nil {
		r.log.ErrorContext(ctx, "failed to decode event envelope", "error", err)
		return
	}

	r.mu.RLock()
	method, ok := r.methods[env.EventType]
	r.mu.RUnlock()

	if !ok {
		r.unknownEvents.Add(1)
		r.log.DebugContext(ctx, "unknown event type ignored", "event_type", env.EventType)
		return
	}
	if env.PayloadEncoding != protoapi.PayloadEncodingProtobuf {
		if err := env.MaterializePayload(); err != nil {
			r.log.ErrorContext(ctx, "failed to materialize event payload", "event_type", env.EventType, "error", err)
			return
		}
	}

	if err := env.MaterializeMetadata(); err != nil {
		r.log.ErrorContext(ctx, "failed to materialize event metadata", "event_type", env.EventType, "error", err)
		return
	}

	// The envelope was just decoded from raw bytes: we own the data.
	// Skip Clone() to avoid redundant allocations on every dispatch.
	metaObject := env.Metadata
	if metaObject == nil {
		metaObject = extension.Object{}
	}
	if env.CorrelationID != "" {
		metaObject = metadata.SetCorrelationID(metaObject, env.CorrelationID)
	}
	payloadObject := env.Payload

	ctx = metadata.NewContextObject(ctx, metaObject)
	if r.intelligence != nil {
		ctx, metaObject, _ = r.intelligence.Inject(ctx, intelligence.Input{
			EventType:    env.EventType,
			Payload:      payloadObject,
			PayloadBytes: env.PayloadBytes,
			Metadata:     metaObject,
		})
	}

	if method.servesTyped(env.PayloadEncoding) {
		req, pooled, err := method.decodeRequest(env.PayloadEncoding, payloadObject, env.PayloadBytes, metaObject)
		if err != nil {
			r.log.ErrorContext(ctx, "failed to decode typed payload", "event_type", env.EventType, "error", err)
			return
		}
		_, err = method.typedHandler(ctx, req)
		method.releaseRequest(req, pooled)
		if err != nil && r.handler != nil {
			r.handler.Error(ctx, strings.TrimSuffix(env.EventType, ":requested"), "event processing failed", err, metaObject, "")
		}
		return
	}

	// Object handler
	if env.PayloadEncoding == protoapi.PayloadEncodingProtobuf {
		if method.binding == nil {
			r.log.ErrorContext(ctx, "handler does not support protobuf payload dispatch", "event_type", env.EventType)
			return
		}
		payloadObject, err = method.binding.DecodeRequestFields(env.PayloadBytes)
		if err != nil {
			r.log.ErrorContext(ctx, "failed to decode protobuf payload", "event_type", env.EventType, "error", err)
			return
		}
	}
	_, err = method.handler(ctx, payloadObject)
	if err != nil && r.handler != nil {
		r.handler.Error(ctx, strings.TrimSuffix(env.EventType, ":requested"), "event processing failed", err, metaObject, "")
	}
}

// MetricsSnapshot returns the current registry load.
func (r *ServiceRegistry) MetricsSnapshot() MetricsSnapshot {
	r.mu.RLock()
	registered := len(r.methods)
	var queueCap, queueLen int
	if r.payloadCh != nil {
		queueCap = cap(r.payloadCh)
		queueLen = len(r.payloadCh)
	}
	r.mu.RUnlock()
	return MetricsSnapshot{
		RegisteredHandlers:   uint64(registered),
		DispatchWorkers:      r.dispatchWorkers,
		UnknownEvents:        r.unknownEvents.Load(),
		PayloadQueueCapacity: queueCap,
		PayloadQueueLength:   queueLen,
	}
}

// DispatchInput runs the handler for eventType. It reports false when no handler is registered.
// The metadata goes into ctx first, so the handler reads it with metadata.FromContext.
func (r *ServiceRegistry) DispatchInput(ctx context.Context, eventType string, input DispatchInput) (DispatchResult, bool, error) {
	if err := eventcontract.ValidateEventType(eventType); err != nil {
		return DispatchResult{}, false, err
	}

	r.mu.RLock()
	method, ok := r.methods[eventType]
	r.mu.RUnlock()
	if !ok {
		return DispatchResult{}, false, nil
	}

	input.PayloadEncoding = normalizeEncoding(input.PayloadEncoding)
	if input.Payload == nil {
		input.Payload = extension.Object{}
	}
	if input.Metadata == nil {
		input.Metadata = extension.Object{}
	}
	ctx = metadata.NewContextObject(ctx, input.Metadata)
	if r.intelligence != nil {
		ctx, input.Metadata, _ = r.intelligence.Inject(ctx, intelligence.Input{
			EventType:    eventType,
			Payload:      input.Payload,
			PayloadBytes: input.PayloadBytes,
			Metadata:     input.Metadata,
		})
	}

	input.ResponseEncoding = normalizeResponseEncoding(input.ResponseEncoding, input.PayloadEncoding)
	if method.servesTyped(input.ResponseEncoding) {
		request, pooled, err := method.decodeRequest(input.PayloadEncoding, input.Payload, input.PayloadBytes, input.Metadata)
		if err != nil {
			return DispatchResult{}, true, domainerr.Validation("invalid_payload", err.Error()).WithCause(err)
		}
		response, err := method.typedHandler(ctx, request)
		if err != nil {
			method.releaseRequest(request, pooled)
			return DispatchResult{}, true, err
		}
		result := DispatchResult{
			PayloadEncoding: input.ResponseEncoding,
		}
		if input.ResponseEncoding == protoapi.PayloadEncodingProtobuf {
			payloadBytes, err := method.binding.EncodeResponseBytes(response)
			if err != nil {
				method.releaseRequest(request, pooled)
				return DispatchResult{}, true, err
			}
			method.releaseRequest(request, pooled)
			result.PayloadBytes = payloadBytes
			result.PayloadEncoding = protoapi.PayloadEncodingProtobuf
			return result, true, nil
		}
		responseObject, err := method.binding.EncodeResponseObject(response)
		if err != nil {
			method.releaseRequest(request, pooled)
			return DispatchResult{}, true, err
		}
		method.releaseRequest(request, pooled)
		result.Payload = responseObject
		return result, true, nil
	}

	if input.PayloadEncoding == protoapi.PayloadEncodingProtobuf {
		if method.binding == nil {
			return DispatchResult{}, true, fmt.Errorf("handler %q does not support protobuf payload dispatch", eventType)
		}
		fields, err := method.binding.DecodeRequestFields(input.PayloadBytes)
		if err != nil {
			return DispatchResult{}, true, domainerr.Validation("invalid_payload", err.Error()).WithCause(err)
		}
		input.Payload = fields
	}
	response, err := method.handler(ctx, input.Payload)
	if err != nil {
		return DispatchResult{}, true, err
	}

	result := DispatchResult{
		PayloadEncoding: protoapi.PayloadEncodingJSON,
	}
	switch typed := response.(type) {
	case extension.Object:
		result.Payload = typed
	case map[string]any:
		// A plain map is a payload, not a stream handle. Without this an untyped
		// handler returning map[string]any was misclassified as Stream and the
		// HTTP/WS response path silently dropped it (200 with empty body).
		result.Payload = extension.ObjectFromMap(typed)
	default:
		// Stream handles (channels) and other handler-owned response objects.
		result.Stream = response
		return result, true, nil
	}
	if input.ResponseEncoding == protoapi.PayloadEncodingProtobuf && method.binding != nil {
		payloadBytes, err := method.binding.EncodeResponseFields(withoutLabels(*method.binding, eventType, result.Payload))
		if err != nil {
			r.log.ErrorContext(ctx, "answer does not fit its protobuf message, sent as JSON", "event_type", eventType, "error", err)
			return result, true, nil
		}
		result.Payload, result.PayloadBytes, result.PayloadEncoding = nil, payloadBytes, protoapi.PayloadEncodingProtobuf
	}
	return result, true, nil
}

// withoutLabels leaves out the domain, event and state that bootstrap.BuildServiceHandlers adds to every answer,
// where the message has no field for them. The envelope carries the same facts.
// Any state other than the added "success" stays, so a message that lacks the field is still reported.
func withoutLabels(binding protoapi.Binding, eventType string, payload extension.Object) extension.Object {
	if event, _ := payload.GetString("event"); event != eventType {
		return payload
	}
	out := maps.Clone(payload)
	for _, label := range []string{"domain", "event", "state"} {
		value, _ := payload.GetString(label)
		if (label == "state" && value != "success") || binding.ResponseHas(label) {
			continue
		}
		delete(out, label)
	}
	return out
}

// RegisteredEventTypes returns the registered event types, in no fixed order.
func (r *ServiceRegistry) RegisteredEventTypes() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.methods))
	for eventType := range r.methods {
		out = append(out, eventType)
	}
	return out
}

func normalizeEncoding(value string) string {
	switch value {
	case "", protoapi.PayloadEncodingJSON:
		return protoapi.PayloadEncodingJSON
	case protoapi.PayloadEncodingProtobuf:
		return protoapi.PayloadEncodingProtobuf
	default:
		return value
	}
}

func normalizeResponseEncoding(value, requestEncoding string) string {
	if value == "" {
		return normalizeEncoding(requestEncoding)
	}
	return normalizeEncoding(value)
}

// servesTyped reports whether the typed handler serves a caller that uses encoding.
func (m registeredMethod) servesTyped(encoding string) bool {
	return m.typedHandler != nil && m.binding != nil &&
		(m.handler == nil || normalizeEncoding(encoding) == protoapi.PayloadEncodingProtobuf)
}

func (m registeredMethod) decodeRequest(encoding string, payload extension.Object, payloadBytes []byte, metadata extension.Object) (proto.Message, bool, error) {
	if normalizeEncoding(encoding) != protoapi.PayloadEncodingProtobuf || m.requestPool == nil || m.binding == nil {
		msg, err := protoapi.DecodeObjectByEncoding(*m.binding, encoding, payload, payloadBytes, metadata)
		return msg, false, err
	}
	request, ok := m.requestPool.Get().(proto.Message)
	if !ok || request == nil {
		var err error
		request, err = m.binding.NewRequest()
		if err != nil {
			return nil, false, err
		}
	}
	msg, err := m.binding.DecodeRequestBytesIntoObject(request, payloadBytes, metadata, protoapi.DecodeRequestBytesIntoOptions{
		CompleteMessage: true,
	})
	if err != nil {
		proto.Reset(request)
		m.requestPool.Put(request)
		return nil, false, err
	}
	return msg, true, nil
}

func (m registeredMethod) releaseRequest(request proto.Message, pooled bool) {
	if !pooled || request == nil || m.requestPool == nil {
		return
	}
	m.requestPool.Put(request)
}
