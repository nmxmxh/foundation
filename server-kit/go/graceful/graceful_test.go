package graceful

import (
	"bytes"
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	eventcontract "github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	metautil "github.com/nmxmxh/ovasabi_foundation/server-kit/go/metadata"
	"github.com/riverqueue/river"
	"strings"
	"testing"
	"time"
)

type testCache struct {
	key   string
	value any
	ttl   time.Duration
	err   error
}

func (c *testCache) Set(_ context.Context, key string, value any, ttl time.Duration) error {
	c.key = key
	c.value = value
	c.ttl = ttl
	return c.err
}

func TestHandlerSuccessEmitsEvent(t *testing.T) {
	bus := eventcontract.NewInMemoryBus(20)
	emitter := NewInMemoryEventEmitter(bus)
	handler := NewHandler(
		WithEventEmitter(emitter),
		WithService("operations"),
		WithEventEnabled(true),
	)

	ctx := metautil.IntoContext(context.Background(), metautil.FromMap(map[string]any{
		"correlation_id": "corr_123",
	}))
	handler.Success(ctx, "operations:create_work_order:v1:requested", "done", extension.Object{"id": extension.String("wo_1")}, nil, "wo_1", nil)

	recent := bus.Recent(10)
	if len(recent) == 0 {
		t.Fatalf("expected emitted events")
	}
	last := recent[len(recent)-1]
	if last.EventType != "operations:create_work_order:v1:success" {
		t.Fatalf("unexpected event_type: %s", last.EventType)
	}
	if last.CorrelationID != "corr_123" {
		t.Fatalf("expected correlation_id propagation")
	}
}

func TestHandlerOptionsCacheAndDisabledEvents(t *testing.T) {
	cache := &testCache{}
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	handler := NewHandler(
		WithLogger(log),
		WithCache(cache),
		WithScheduler(NewInMemoryScheduler()),
		WithVersion("v2"),
		WithEventEnabled(false),
	)
	if handler.Service != "server_kit" || handler.Version != "v2" || handler.Scheduler == nil {
		t.Fatalf("handler options not applied: %+v", handler)
	}
	result := extension.Object{"value": extension.String("result")}
	success := handler.Success(context.Background(), "orders:create:v1:requested", "ok", result, nil, "order_1", &CacheInfo{Key: "orders:1"})
	if v, _ := success.Result.GetString("value"); success.Code != "ok" || v != "result" {
		t.Fatalf("unexpected success context: %+v", success)
	}
	if cache.key != "orders:1" || cache.ttl != 5*time.Minute {
		t.Fatalf("cache write mismatch: %+v", cache)
	}

	cache.err = errors.New("cache down")
	success = handler.Success(context.Background(), "orders:create:v1:requested", "ok", result, nil, "order_1", &CacheInfo{Key: "orders:2", TTL: time.Second})
	if success.Code != "ok" || cache.key != "orders:2" || cache.ttl != time.Second {
		t.Fatalf("cache error path mismatch: success=%+v cache=%+v", success, cache)
	}
}

func TestHandlerErrorEmitsFailure(t *testing.T) {
	bus := eventcontract.NewInMemoryBus(20)
	handler := NewHandler(
		WithEventEmitter(NewInMemoryEventEmitter(bus)),
		WithService("sensor"),
		WithEventEnabled(true),
	)

	handler.Error(
		context.Background(),
		"sensor:verify_proof:v1:requested",
		"verification failed",
		errors.New("signature mismatch"),
		extension.Object{"correlation_id": extension.String("corr_fail")},
		"proof_1",
	)

	recent := bus.Recent(10)
	if len(recent) == 0 {
		t.Fatalf("expected emitted failure event")
	}
	last := recent[len(recent)-1]
	if last.EventType != "sensor:verify_proof:v1:failed" {
		t.Fatalf("unexpected event_type: %s", last.EventType)
	}
}

func TestHandlerErrorHandlesNilCauseAndDisabledEvents(t *testing.T) {
	log, err := logger.NewDefault()
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	handler := NewHandler(WithLogger(log), WithEventEnabled(false))
	handler.Error(context.Background(), "orders:create:v1:requested", "failed", nil, nil, "order_1")
	if errorString(nil) != "" || errorString(errors.New("x")) != "x" {
		t.Fatalf("errorString mismatch")
	}
	if ensureTerminalState("orders:create:v1:requested", "success") != "orders:create:v1:success" {
		t.Fatalf("ensureTerminalState mismatch")
	}
}

func TestEventEmittersNilInvalidAndRedisPaths(t *testing.T) {
	if err := (*InMemoryEventEmitter)(nil).EmitEvent(context.Background(), "orders:create:v1:success", nil, nil); err != nil {
		t.Fatalf("nil in-memory emitter should no-op: %v", err)
	}
	if err := NewInMemoryEventEmitter(nil).EmitEventTx(context.Background(), nil, "orders:create:v1:success", nil, nil); err != nil {
		t.Fatalf("nil in-memory bus should no-op: %v", err)
	}
	inMemoryBus := eventcontract.NewInMemoryBus(10)
	inMemoryEmitter := NewInMemoryEventEmitter(inMemoryBus)
	if err := inMemoryEmitter.EmitEvent(context.Background(), "bad event", nil, nil); err == nil {
		t.Fatalf("expected invalid in-memory event error")
	}
	if err := inMemoryEmitter.EmitEventTx(context.Background(), nil, "orders:create:v1:success", extension.Object{"id": extension.String("o1")}, extension.Object{"correlation_id": extension.String("corr_memory")}); err != nil {
		t.Fatalf("in-memory EmitEventTx() error = %v", err)
	}
	if recent := inMemoryBus.Recent(1); len(recent) != 1 || recent[0].CorrelationID != "corr_memory" {
		t.Fatalf("unexpected in-memory event: %+v", recent)
	}
	bus := eventcontract.NewInMemoryBus(10)
	redisEmitter := NewRedisEventEmitter(bus)
	if err := NewRedisEventEmitter(nil).EmitEventTx(context.Background(), nil, "orders:create:v1:success", nil, nil); err != nil {
		t.Fatalf("nil redis bus should no-op: %v", err)
	}
	if err := redisEmitter.EmitEvent(context.Background(), "bad event", nil, nil); err == nil {
		t.Fatalf("expected invalid event error")
	}
	ctx := metautil.IntoContext(context.Background(), metautil.FromMap(map[string]any{"correlation_id": "corr_redis"}))
	if err := redisEmitter.EmitEventTx(ctx, nil, "orders:create:v1:success", extension.Object{"result": extension.String("ok")}, nil); err != nil {
		t.Fatalf("EmitEventTx() error = %v", err)
	}
	recent := bus.Recent(1)
	if len(recent) != 1 {
		t.Fatalf("unexpected redis emitter event: %+v", recent)
	}
	result, _ := recent[0].Payload.GetString("result")
	if result != "ok" || recent[0].CorrelationID != "corr_redis" {
		t.Fatalf("unexpected redis emitter event: %+v", recent)
	}
	if err := (*RedisEventEmitter)(nil).EmitEvent(context.Background(), "orders:create:v1:success", nil, nil); err != nil {
		t.Fatalf("nil redis emitter should no-op: %v", err)
	}
}

func TestEventEmittersRespectContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	bus := eventcontract.NewInMemoryBus(10)
	if err := NewInMemoryEventEmitter(bus).EmitEvent(ctx, "orders:create:v1:success", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("in-memory EmitEvent() error = %v, want context.Canceled", err)
	}
	if recent := bus.Recent(1); len(recent) != 0 {
		t.Fatalf("cancelled in-memory emit published event: %+v", recent)
	}

	if err := NewRedisEventEmitter(bus).EmitEvent(ctx, "orders:create:v1:success", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("redis EmitEvent() error = %v, want context.Canceled", err)
	}
}

func TestInMemorySchedulerStoresJobs(t *testing.T) {
	scheduler := NewInMemoryScheduler()
	err := scheduler.Schedule(context.Background(), PublishEventArgs{EventType: "governance:record_audit:v1:requested"}, time.Now().UTC())
	if err != nil {
		t.Fatalf("schedule failed: %v", err)
	}

	err = scheduler.ScheduleTxWithOpts(
		context.Background(),
		nil,
		PublishEventArgs{EventType: "governance:record_audit:v1:success"},
		time.Now().UTC(),
		&river.InsertOpts{Queue: "governance_audit", MaxAttempts: 5},
	)
	if err != nil {
		t.Fatalf("schedule tx with opts failed: %v", err)
	}

	if len(scheduler.Jobs()) != 2 {
		t.Fatalf("expected 2 scheduled jobs")
	}
}

func TestPublishEventArgsAndHelpers(t *testing.T) {
	if got := (PublishEventArgs{}).Kind(); got != "publish_event" {
		t.Fatalf("Kind() = %q", got)
	}
	if got := pickCorrelation(extension.Object{"correlation_id": extension.String("corr")}); got != "corr" {
		t.Fatalf("pickCorrelation = %q", got)
	}
	if got := pickCorrelation(nil); got != "" {
		t.Fatalf("pickCorrelation(nil) = %q", got)
	}
	if got := pickIdempotency(extension.Object{"idempotency_key": extension.String("idem_1")}); got != "idem_1" {
		t.Fatalf("pickIdempotency = %q", got)
	}

	scheduler := NewInMemoryScheduler()
	runAt := time.Now().Add(time.Minute)
	if err := scheduler.ScheduleTx(context.Background(), nil, PublishEventArgs{}, runAt); err != nil {
		t.Fatalf("ScheduleTx() error = %v", err)
	}
	if got := scheduler.Jobs()[0].RunAt; !got.Equal(runAt.UTC()) {
		t.Fatalf("RunAt = %v, want %v", got, runAt.UTC())
	}
	if err := scheduler.ScheduleTxWithOpts(context.Background(), nil, PublishEventArgs{}, runAt, &river.InsertOpts{}); err != nil {
		t.Fatalf("ScheduleTxWithOpts empty opts error = %v", err)
	}
	if err := scheduler.ScheduleTxWithOpts(context.Background(), nil, PublishEventArgs{}, runAt, nil); err != nil {
		t.Fatalf("ScheduleTxWithOpts nil opts error = %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := scheduler.Schedule(cancelled, PublishEventArgs{}, runAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("Schedule cancelled error = %v, want context.Canceled", err)
	}
	if err := scheduler.ScheduleTxWithOpts(cancelled, nil, PublishEventArgs{}, runAt, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ScheduleTxWithOpts cancelled error = %v, want context.Canceled", err)
	}
}

func TestRiverConstructorsAndValidationBranches(t *testing.T) {
	emitter := NewRiverEventEmitter(nil)
	if emitter == nil {
		t.Fatalf("expected river emitter")
	}
	if err := emitter.EmitEvent(context.Background(), "bad event", nil, nil); err == nil {
		t.Fatalf("expected river event error before client use")
	}
	if err := emitter.EmitEventTx(context.Background(), nil, "bad event", nil, nil); err == nil {
		t.Fatalf("expected river tx event error before client use")
	}
	scheduler := NewRiverScheduler(nil)
	if scheduler == nil {
		t.Fatalf("expected river scheduler")
	}
	if err := emitter.EmitEvent(context.Background(), "orders:create:v1:success", nil, nil); !errors.Is(err, ErrRiverClientRequired) {
		t.Fatalf("EmitEvent nil client error = %v, want ErrRiverClientRequired", err)
	}
	if err := emitter.EmitEventTx(context.Background(), nil, "orders:create:v1:success", nil, nil); !errors.Is(err, ErrRiverClientRequired) {
		t.Fatalf("EmitEventTx nil client error = %v, want ErrRiverClientRequired", err)
	}
	runAt := time.Now().UTC()
	if err := scheduler.Schedule(context.Background(), PublishEventArgs{}, runAt); !errors.Is(err, ErrRiverClientRequired) {
		t.Fatalf("Schedule nil client error = %v, want ErrRiverClientRequired", err)
	}
	if err := scheduler.ScheduleTx(context.Background(), nil, PublishEventArgs{}, runAt); !errors.Is(err, ErrRiverClientRequired) {
		t.Fatalf("ScheduleTx nil client error = %v, want ErrRiverClientRequired", err)
	}
	if err := scheduler.ScheduleTxWithOpts(context.Background(), nil, PublishEventArgs{}, runAt, nil); !errors.Is(err, ErrRiverClientRequired) {
		t.Fatalf("ScheduleTxWithOpts nil client error = %v, want ErrRiverClientRequired", err)
	}
}

func TestHandlerSuccessRespectsCancelledContext(t *testing.T) {
	bus := eventcontract.NewInMemoryBus(10)
	emitter := NewInMemoryEventEmitter(bus)
	handler := NewHandler(
		WithEventEmitter(emitter),
		WithEventEnabled(true),
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	handler.Success(ctx, "orders:create:v1:requested", "done", extension.Object{"value": extension.String("result")}, nil, "o1", nil)

	if len(bus.Recent(10)) != 0 {
		t.Fatalf("expected no events on cancelled context")
	}
}

func TestHandlerErrorRespectsCancelledContext(t *testing.T) {
	bus := eventcontract.NewInMemoryBus(10)
	emitter := NewInMemoryEventEmitter(bus)
	handler := NewHandler(
		WithEventEmitter(emitter),
		WithEventEnabled(true),
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	handler.Error(ctx, "orders:create:v1:requested", "failed", errors.New("boom"), nil, "o1")

	if len(bus.Recent(10)) != 0 {
		t.Fatalf("expected no events on cancelled context")
	}
}

func TestSuccessContextToObject(t *testing.T) {
	sc := &SuccessContext{
		Code:      "ok",
		Message:   "done",
		Result:    extension.Object{"id": extension.Int(42)},
		Timestamp: time.Unix(0, 0).UTC(),
	}
	obj := sc.ToObject()
	if code, _ := obj.GetString("code"); code != "ok" {
		t.Fatalf("code = %q", code)
	}
	nested, ok := obj["result"].ObjectValue()
	if !ok {
		t.Fatalf("result should be object: %+v", obj)
	}
	id, _ := nested["id"].IntValue()
	if id != 42 {
		t.Fatalf("nested id = %d", id)
	}
}

// stubTx satisfies pgx.Tx through interface embedding; the emitter only
// checks for a non-nil transaction, so no method is ever invoked.
type stubTx struct{ pgx.Tx }

type failingEmitter struct{}

func (failingEmitter) EmitEvent(context.Context, string, extension.Object, extension.Object) error {
	return errors.New("emitter down")
}

func (failingEmitter) EmitEventTx(context.Context, pgx.Tx, string, extension.Object, extension.Object) error {
	return errors.New("emitter down")
}

func TestToObjectNilReceiversAndPickIdempotency(t *testing.T) {
	if got := (*SuccessContext)(nil).ToObject(); len(got) != 0 {
		t.Fatalf("nil SuccessContext.ToObject() = %+v", got)
	}
	if got := (*ErrorContext)(nil).ToObject(); len(got) != 0 {
		t.Fatalf("nil ErrorContext.ToObject() = %+v", got)
	}
	if got := pickIdempotency(nil); got != "" {
		t.Fatalf("pickIdempotency(nil) = %q", got)
	}
}

func TestErrorContextToObjectFields(t *testing.T) {
	ec := &ErrorContext{Code: "error", Message: "failed", Cause: "boom", Service: "svc"}
	obj := ec.ToObject()
	if code, _ := obj.GetString("code"); code != "error" {
		t.Fatalf("code = %q", code)
	}
	if service, _ := obj.GetString("service"); service != "svc" {
		t.Fatalf("service = %q", service)
	}
}

func TestRedisEmitterRejectsTransactionalEmit(t *testing.T) {
	emitter := NewRedisEventEmitter(eventcontract.NewInMemoryBus(4))
	err := emitter.EmitEventTx(context.Background(), stubTx{}, "orders:create:v1:success", nil, nil)
	if !errors.Is(err, ErrEmitTxUnsupported) {
		t.Fatalf("EmitEventTx(tx) error = %v, want ErrEmitTxUnsupported", err)
	}
}

func TestRiverEmitterRespectsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	emitter := NewRiverEventEmitter(nil)
	if err := emitter.EmitEvent(ctx, "orders:create:v1:success", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("EmitEvent error = %v, want context.Canceled", err)
	}
	if err := emitter.EmitEventTx(ctx, nil, "orders:create:v1:success", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("EmitEventTx error = %v, want context.Canceled", err)
	}
}

func TestHandlerWarnsWhenEmitFails(t *testing.T) {
	var out bytes.Buffer
	log, err := logger.New(logger.Config{
		Environment: "development",
		LogLevel:    "debug",
		Format:      logger.FormatJSON,
		ServiceName: "svc",
		Component:   "graceful",
		Output:      &out,
	})
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	handler := NewHandler(WithLogger(log), WithEventEmitter(failingEmitter{}), WithEventEnabled(true))
	handler.Success(context.Background(), "orders:create:v1:requested", "ok", nil, nil, "o1", nil)
	handler.Error(context.Background(), "orders:create:v1:requested", "bad", errors.New("boom"), nil, "o1")
	got := out.String()
	if !strings.Contains(got, "success event emit failed") {
		t.Fatalf("missing success emit warning in %q", got)
	}
	if !strings.Contains(got, "failure event emit failed") {
		t.Fatalf("missing failure emit warning in %q", got)
	}
}

// The River lanes check context and event type before they touch the client.
// A zero client value proves the guards run first: Insert is never reached.
func TestRiverLanesRejectCancelledContextBeforeInsert(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	emitter := NewRiverEventEmitter(nil)
	if err := emitter.EmitEvent(ctx, "orders:create:v1:success", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("EmitEvent cancelled = %v", err)
	}
	if err := emitter.EmitEventTx(ctx, nil, "orders:create:v1:success", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("EmitEventTx cancelled = %v", err)
	}

	scheduler := NewRiverScheduler(&river.Client[pgx.Tx]{})
	runAt := time.Now().UTC()
	if err := scheduler.Schedule(ctx, PublishEventArgs{}, runAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("Schedule cancelled = %v", err)
	}
	if err := scheduler.ScheduleTx(ctx, nil, PublishEventArgs{}, runAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("ScheduleTx cancelled = %v", err)
	}
	if err := scheduler.ScheduleTxWithOpts(ctx, nil, PublishEventArgs{}, runAt, &river.InsertOpts{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ScheduleTxWithOpts cancelled = %v", err)
	}
}

func TestPickHelpersUseMetadataLayout(t *testing.T) {
	t.Parallel()
	nested := metautil.EnvelopeMetadata{CorrelationID: "corr-x", IdempotencyKey: "idem-x"}.ToObject()
	if pickCorrelation(nested) != "corr-x" || pickIdempotency(nested) != "idem-x" {
		t.Fatalf("pick helpers disagree with metadata.ToObject: %+v", nested)
	}
	camel := extension.Object{"correlationId": extension.String("corr-camel")}
	if got := pickCorrelation(camel); got != "corr-camel" {
		t.Fatalf("camelCase correlation = %q", got)
	}
}
