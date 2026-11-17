package dst

import (
	"context"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
)

// Faults is the fault plan for a simulated network.
type Faults struct {
	// DropRate is the probability that a send is lost.
	DropRate float64
	// DupRate is the probability that a send is delivered twice.
	DupRate float64
	// MinDelay and MaxDelay bound delivery latency. Random latency reorders
	// messages.
	MinDelay time.Duration
	MaxDelay time.Duration
}

// NetworkStats counts what the network did.
type NetworkStats struct {
	Sent       int
	Delivered  int
	Dropped    int
	Duplicated int
	Rejected   int
}

// Network is a lossy, reordering, duplicating link in front of a real bus.
// Each delivery calls Bus.Publish inside the event loop, so subscribers run
// in a known order. The synchronous InMemoryBus is what makes this possible.
type Network struct {
	sim    *Sim
	bus    events.Bus
	faults Faults
	healed bool
	stats  NetworkStats
}

// NewNetwork returns a network that delivers to bus.
func (s *Sim) NewNetwork(bus events.Bus, faults Faults) *Network {
	return &Network{sim: s, bus: bus, faults: faults}
}

// Heal removes drops and duplicates. Latency stays, so a run can check
// liveness after a partition ends.
func (n *Network) Heal() {
	n.healed = true
	n.sim.Record("net heal")
}

// Stats returns the counters.
func (n *Network) Stats() NetworkStats { return n.stats }

// Send schedules delivery of env under the fault plan.
func (n *Network) Send(env events.Envelope) {
	n.stats.Sent++
	if !n.healed && n.sim.Chance(n.faults.DropRate) {
		n.stats.Dropped++
		n.sim.Record("net drop %s %s", env.EventType, env.CorrelationID)
		return
	}
	copies := 1
	if !n.healed && n.sim.Chance(n.faults.DupRate) {
		copies = 2
		n.stats.Duplicated++
	}
	for range copies {
		delay := n.sim.Between(n.faults.MinDelay, n.faults.MaxDelay)
		n.sim.After(delay, "deliver "+env.EventType, func() { n.deliver(env) })
	}
}

func (n *Network) deliver(env events.Envelope) {
	n.sim.Record("net deliver %s %s", env.EventType, env.CorrelationID)
	if err := n.bus.Publish(context.Background(), env); err != nil {
		n.stats.Rejected++
		n.sim.Record("net reject %s %v", env.EventType, err)
		return
	}
	n.stats.Delivered++
}
