package contracttest

import (
	"context"
	"fmt"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
)

// Producer is the test side of a service that emits events.
// ProduceContractEvent returns a sample envelope of the given event type.
type Producer interface {
	ProduceContractEvent(context.Context, string) (events.Envelope, error)
}

// Consumer is the test side of a service that handles events.
// ConsumeContractEvent handles one envelope and returns an error when it rejects it.
type Consumer interface {
	ConsumeContractEvent(context.Context, events.Envelope) error
}

// VerifyProducer checks that producer emits a valid envelope of exactly eventType.
func VerifyProducer(ctx context.Context, eventType string, producer Producer) error {
	if producer == nil {
		return fmt.Errorf("producer is nil")
	}
	env, err := producer.ProduceContractEvent(ctx, eventType)
	if err != nil {
		return err
	}
	if env.EventType != eventType {
		return fmt.Errorf("producer emitted %q, want %q", env.EventType, eventType)
	}
	env.Normalize()
	return env.Validate()
}

// VerifyConsumer gives a valid envelope from producer to consumer and returns the consumer error.
// Use it to prove that a consumer accepts what a producer emits.
func VerifyConsumer(ctx context.Context, eventType string, producer Producer, consumer Consumer) error {
	if consumer == nil {
		return fmt.Errorf("consumer is nil")
	}
	env, err := producer.ProduceContractEvent(ctx, eventType)
	if err != nil {
		return err
	}
	if err := events.ValidateEventType(env.EventType); err != nil {
		return err
	}
	env.Normalize()
	if err := env.Validate(); err != nil {
		return err
	}
	return consumer.ConsumeContractEvent(ctx, env)
}
