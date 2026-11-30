package sampling

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
)

// smooth has the exact integral 1 in any number of dimensions.
func smooth(u []float64) float64 {
	product := 1.0
	for d, x := range u {
		a := float64(d + 1)
		product *= (math.Abs(4*x-2) + a) / (1 + a)
	}
	return product
}

func estimate(t testing.TB, p Plan, size int, f func([]float64) float64) Estimate {
	t.Helper()
	blocks, err := p.Blocks(size)
	if err != nil {
		t.Fatal(err)
	}
	partials := make([]Partial, len(blocks))
	for i, b := range blocks {
		if partials[i], err = p.Run(context.Background(), b, f); err != nil {
			t.Fatal(err)
		}
	}
	est, err := p.Estimate(partials)
	if err != nil {
		t.Fatal(err)
	}
	return est
}

// TestBeatsPlainMonteCarlo compares the error at an equal number of evaluations.
func TestBeatsPlainMonteCarlo(t *testing.T) {
	const runs, points, replicates = 30, 1024, 16
	var plain, quasi float64
	rng := rand.New(rand.NewPCG(7, 7))
	for run := range runs {
		var sum float64
		u := make([]float64, 5)
		for range points * replicates {
			for d := range u {
				u[d] = rng.Float64()
			}
			sum += smooth(u)
		}
		plain += math.Pow(sum/(points*replicates)-1, 2)
		est := estimate(t, Plan{Seed: uint64(run), Dims: 5, Replicates: replicates, Points: points}, points, smooth)
		quasi += math.Pow(est.Mean-1, 2)
	}
	ratio := math.Sqrt(plain / quasi)
	t.Logf("rms error at %d evaluations: plain %.2e, shifted Halton %.2e, ratio %.1f",
		points*replicates, math.Sqrt(plain/runs), math.Sqrt(quasi/runs), ratio)
	if ratio < 4 {
		t.Fatalf("error ratio = %.2f, want at least 4", ratio)
	}
}

// TestStdErrIsHonest counts how often the true value is inside 3 standard errors.
func TestStdErrIsHonest(t *testing.T) {
	const runs = 400
	covered := 0
	for run := range runs {
		est := estimate(t, Plan{Seed: uint64(run), Dims: 4, Replicates: 16, Points: 128}, 128, smooth)
		if math.Abs(est.Mean-1) <= 3*est.StdErr {
			covered++
		}
	}
	// Student t with 15 degrees of freedom covers 99.1% at 3 standard errors.
	if covered < runs*97/100 {
		t.Fatalf("coverage = %d of %d, want at least 97%%", covered, runs)
	}
}

// TestNodesAgreeInAnyOrder splits work between goroutines, repeats a block, and shuffles.
func TestNodesAgreeInAnyOrder(t *testing.T) {
	plan := Plan{Seed: 3, Dims: 3, Replicates: 8, Points: 1000, Antithetic: true}
	want := estimate(t, plan, 1000, smooth)
	blocks, err := plan.Blocks(37)
	if err != nil {
		t.Fatal(err)
	}
	blocks = append(blocks, blocks[5], blocks[40]) // A straggler's block ran twice.
	partials := make([]Partial, len(blocks))
	var wg sync.WaitGroup
	for i, b := range blocks {
		wg.Go(func() {
			partial, runErr := plan.Run(t.Context(), b, smooth)
			if runErr != nil {
				t.Error(runErr)
			}
			partials[i] = partial
		})
	}
	wg.Wait()
	rand.New(rand.NewPCG(1, 1)).Shuffle(len(partials), func(i, j int) { partials[i], partials[j] = partials[j], partials[i] })
	before := slices.Clone(partials)
	got, err := plan.Estimate(partials)
	if err != nil || !got.Complete || got.Replicates != 8 || math.Abs(got.Mean-want.Mean) > 1e-13 {
		t.Fatalf("got %+v, %v, want %+v", got, err, want)
	}
	if !slices.Equal(before, partials) {
		t.Fatal("Estimate reordered the caller's slice")
	}
}

// TestIncompleteReplicatesAreLeftOut drops the block with the most extreme values.
// A merge that kept the rest of that replicate would be biased.
func TestIncompleteReplicatesAreLeftOut(t *testing.T) {
	plan := Plan{Seed: 5, Dims: 1, Replicates: 12, Points: 64}
	blocks, _ := plan.Blocks(16)
	var partials []Partial
	for _, b := range blocks {
		partial, err := plan.Run(t.Context(), b, func(u []float64) float64 { return u[0] })
		if err != nil {
			t.Fatal(err)
		}
		if b.Replicate < 3 && b.Start == 16 {
			continue // Late blocks.
		}
		partials = append(partials, partial)
	}
	est, err := plan.Estimate(partials)
	if err != nil || est.Complete || est.Replicates != 9 || math.Abs(est.Mean-0.5) > 5*est.StdErr+1e-9 {
		t.Fatalf("estimate = %+v, %v", est, err)
	}
	if _, err := plan.Estimate(partials[:8]); !errors.Is(err, ErrTooFewReplicates) {
		t.Fatalf("too few = %v", err)
	}
	tail := slices.DeleteFunc(slices.Clone(partials), func(p Partial) bool { return p.Block.Start == 48 })
	if _, err := plan.Estimate(tail); !errors.Is(err, ErrTooFewReplicates) {
		t.Fatalf("missing last blocks = %v", err)
	}
}

func TestAntitheticCancelsLinearParts(t *testing.T) {
	est := estimate(t, Plan{Dims: 3, Replicates: 8, Points: 10, Antithetic: true}, 4, func(u []float64) float64 {
		return 3*u[0] - 2*u[1] + u[2]
	})
	if math.Abs(est.Mean-1) > 1e-12 || est.StdErr > 1e-12 {
		t.Fatalf("estimate = %+v, want exactly 1", est)
	}
}

func TestPointsStayInTheUnitCube(t *testing.T) {
	plan := Plan{Seed: 9, Dims: MaxDims, Replicates: 8, Points: 5000, Antithetic: true}
	estimate(t, plan, 5000, func(u []float64) float64 {
		for d, x := range u {
			if x < 0 || x >= 1 {
				t.Fatalf("coordinate %d = %v", d, x)
			}
		}
		return 0
	})
	if got := reflect(0); got >= 1 {
		t.Fatalf("reflect(0) = %v", got)
	}
	if got := radicalInverse(2, 6); got != 0.375 {
		t.Fatalf("radicalInverse(2, 6) = %v, want 0.375", got)
	}
}

func TestCompensatedSumKeepsSmallTerms(t *testing.T) {
	var s Sum
	s.add(1)
	for range 1000 {
		s.add(1e-17)
	}
	s.add(1e100)
	s.add(-1e100)
	if got := s.total() - 1; math.Abs(got-1e-14) > 1e-15 {
		t.Fatalf("lost terms: %v", got)
	}
}

func TestInvalidInputs(t *testing.T) {
	good := Plan{Dims: 2, Replicates: 8, Points: 8}
	for _, bad := range []Plan{{Dims: 0, Replicates: 8, Points: 8}, {Dims: MaxDims + 1, Replicates: 8, Points: 8},
		{Dims: 2, Replicates: 7, Points: 8}, {Dims: 2, Replicates: 8}, {Dims: 2, Replicates: 8, Points: math.MaxInt}} {
		if _, err := bad.Blocks(1); !errors.Is(err, ErrInvalidPlan) {
			t.Errorf("Blocks(%+v) = %v", bad, err)
		}
		if _, err := bad.Run(t.Context(), Block{Count: 1}, smooth); !errors.Is(err, ErrInvalidPlan) {
			t.Errorf("Run(%+v) = %v", bad, err)
		}
		if _, err := bad.Estimate(nil); !errors.Is(err, ErrInvalidPlan) {
			t.Errorf("Estimate(%+v) = %v", bad, err)
		}
	}
	if _, err := good.Blocks(0); !errors.Is(err, ErrInvalidBlock) {
		t.Errorf("Blocks(0) = %v", err)
	}
	for _, b := range []Block{{Replicate: -1, Count: 1}, {Replicate: 8, Count: 1}, {Start: -1, Count: 1}, {Count: 0}, {Start: 8, Count: 1}, {Start: 4, Count: 5}} {
		if _, err := good.Run(t.Context(), b, smooth); !errors.Is(err, ErrInvalidBlock) {
			t.Errorf("Run(%+v) = %v", b, err)
		}
		if _, err := good.Estimate([]Partial{{Block: b}}); !errors.Is(err, ErrInvalidBlock) {
			t.Errorf("Estimate(%+v) = %v", b, err)
		}
	}
	if _, err := good.Run(t.Context(), Block{Count: 8}, nil); !errors.Is(err, ErrInvalidBlock) {
		t.Errorf("nil integrand = %v", err)
	}
	if _, err := good.Run(t.Context(), Block{Count: 8}, func([]float64) float64 { return math.NaN() }); !errors.Is(err, ErrNonFinite) {
		t.Errorf("NaN = %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := good.Run(cancelled, Block{Count: 8}, smooth); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled = %v", err)
	}
	one := Partial{Block: Block{Count: 8}, Sum: Sum{Value: 1}}
	other := Partial{Block: Block{Count: 8}, Sum: Sum{Value: 2}}
	if _, err := good.Estimate([]Partial{{Block: Block{Count: 8}, Sum: Sum{Value: math.Inf(1)}}}); !errors.Is(err, ErrNonFinite) {
		t.Errorf("remote infinity = %v", err)
	}
	inside := Partial{Block: Block{Start: 4, Count: 4}}
	for _, parts := range [][]Partial{{one, other}, {one, inside}} {
		if _, err := good.Estimate(parts); !errors.Is(err, ErrOverlap) {
			t.Errorf("Estimate(%+v) = %v", parts, err)
		}
	}
}

func BenchmarkRun(b *testing.B) {
	plan := Plan{Seed: 1, Dims: 5, Replicates: 8, Points: 4096}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := plan.Run(b.Context(), Block{Count: 4096}, smooth); err != nil {
			b.Fatal(err)
		}
	}
}
