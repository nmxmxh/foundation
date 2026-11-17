package dst

import (
	"os"
	"strconv"
	"testing"
)

// Scenario builds and runs one simulation for a seed. It returns the Sim so
// that Explore can compare traces and report a failure.
type Scenario func(seed uint64) *Sim

// SeedsFromEnv returns the seeds for a test. DST_SEED replays one seed.
// DST_SEEDS sets the count. The default count is def. Seeds start at
// DST_SEED_BASE, which defaults to 1.
func SeedsFromEnv(def int) []uint64 {
	if raw := os.Getenv("DST_SEED"); raw != "" {
		if seed, err := strconv.ParseUint(raw, 10, 64); err == nil {
			return []uint64{seed}
		}
	}
	count := def
	if raw := os.Getenv("DST_SEEDS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			count = n
		}
	}
	base := uint64(1)
	if raw := os.Getenv("DST_SEED_BASE"); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
			base = n
		}
	}
	seeds := make([]uint64, count)
	for i := range seeds {
		seeds[i] = base + uint64(i)
	}
	return seeds
}

// Explore runs the scenario for each seed and fails the test on the first
// invariant violation, with a replay command. Each replayEvery-th seed runs
// twice, and the trace hashes must match. That check proves determinism.
// replayEvery <= 0 checks only the first seed.
func Explore(t testing.TB, seeds []uint64, replayEvery int, scenario Scenario) {
	t.Helper()
	for i, seed := range seeds {
		sim := scenario(seed)
		if sim.Failure() != nil {
			t.Fatal(sim.Report(t.Name()))
		}
		replay := i == 0 || (replayEvery > 0 && i%replayEvery == 0)
		if !replay {
			continue
		}
		again := scenario(seed)
		if sim.TraceHash() != again.TraceHash() || sim.Steps() != again.Steps() {
			t.Fatalf("seed %d is not deterministic: hash %x/%x steps %d/%d\nfirst tail: %v\nsecond tail: %v",
				seed, sim.TraceHash(), again.TraceHash(), sim.Steps(), again.Steps(), sim.TraceTail(), again.TraceTail())
		}
	}
}

// FindFailure runs seeds until one fails, and returns that Sim. A negative
// control uses it to prove that the harness detects a planted bug.
func FindFailure(seeds []uint64, scenario Scenario) *Sim {
	for _, seed := range seeds {
		if sim := scenario(seed); sim.Failure() != nil {
			return sim
		}
	}
	return nil
}
