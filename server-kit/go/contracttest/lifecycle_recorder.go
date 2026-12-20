package contracttest

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

// LifecycleRecorder captures real envelopes and jobs during service tests.
// It can wrap an events.Bus so implementation tests verify observed runtime
// behavior instead of only checking generated contract vectors.
type LifecycleRecorder struct {
	mu     sync.Mutex
	events []events.Envelope
	jobs   []worker.Job
}

// NewLifecycleRecorder returns an empty recorder. Use WrapBus to record what a service publishes.
func NewLifecycleRecorder() *LifecycleRecorder {
	return &LifecycleRecorder{}
}

// RecordEnvelope stores a normalized copy of envelope. It is safe for concurrent use.
func (r *LifecycleRecorder) RecordEnvelope(envelope events.Envelope) {
	if r == nil {
		return
	}
	envelope.Normalize()
	r.mu.Lock()
	r.events = append(r.events, envelope)
	r.mu.Unlock()
}

// RecordJob stores a normalized copy of job. It is safe for concurrent use.
func (r *LifecycleRecorder) RecordJob(job worker.Job) {
	if r == nil {
		return
	}
	job.Normalize()
	r.mu.Lock()
	r.jobs = append(r.jobs, job)
	r.mu.Unlock()
}

// Events returns a copy of the recorded envelopes, in record order.
func (r *LifecycleRecorder) Events() []events.Envelope {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]events.Envelope, len(r.events))
	copy(out, r.events)
	return out
}

// Jobs returns a copy of the recorded jobs, in record order.
func (r *LifecycleRecorder) Jobs() []worker.Job {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]worker.Job, len(r.jobs))
	copy(out, r.jobs)
	return out
}

// Observation builds a LifecycleObservation from the recorded envelopes and all recorded jobs.
// When an event type was recorded more than once, the last envelope wins.
// It returns an error when the requested or the terminal event was not recorded.
func (r *LifecycleRecorder) Observation(requestedEventType, terminalEventType string) (LifecycleObservation, error) {
	if r == nil {
		return LifecycleObservation{}, fmt.Errorf("lifecycle recorder is nil")
	}
	requestedEventType = strings.TrimSpace(requestedEventType)
	terminalEventType = strings.TrimSpace(terminalEventType)
	if requestedEventType == "" || terminalEventType == "" {
		return LifecycleObservation{}, fmt.Errorf("requested and terminal event types are required")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	obs := LifecycleObservation{Jobs: make([]worker.Job, len(r.jobs))}
	copy(obs.Jobs, r.jobs)
	for _, envelope := range r.events {
		switch envelope.EventType {
		case requestedEventType:
			obs.Requested = envelope
		case terminalEventType:
			obs.Terminal = envelope
		default:
			continue
		}
	}
	if strings.TrimSpace(obs.Requested.EventType) == "" {
		return LifecycleObservation{}, fmt.Errorf("requested event %q was not observed", requestedEventType)
	}
	if strings.TrimSpace(obs.Terminal.EventType) == "" {
		return LifecycleObservation{}, fmt.Errorf("terminal event %q was not observed", terminalEventType)
	}
	return obs, nil
}

// Verify builds the observation and runs VerifyCommandLifecycle on it.
func (r *LifecycleRecorder) Verify(requestedEventType, terminalEventType string, opts LifecycleOptions) error {
	obs, err := r.Observation(requestedEventType, terminalEventType)
	if err != nil {
		return err
	}
	return VerifyCommandLifecycle(obs, opts)
}

// WrapBus returns a bus that records each envelope after bus publishes it without error.
// A nil bus becomes an in-memory bus.
func (r *LifecycleRecorder) WrapBus(bus events.Bus) events.Bus {
	if bus == nil {
		bus = events.NewInMemoryBus(200)
	}
	return lifecycleRecordingBus{bus: bus, recorder: r}
}

type lifecycleRecordingBus struct {
	bus      events.Bus
	recorder *LifecycleRecorder
}

func (b lifecycleRecordingBus) Publish(ctx context.Context, envelope events.Envelope) error {
	if err := b.bus.Publish(ctx, envelope); err != nil {
		return err
	}
	b.recorder.RecordEnvelope(envelope)
	return nil
}

func (b lifecycleRecordingBus) Subscribe(pattern string, subscriber events.Subscriber) {
	b.bus.Subscribe(pattern, subscriber)
}

func (b lifecycleRecordingBus) Recent(limit int) []events.Envelope {
	return b.bus.Recent(limit)
}
