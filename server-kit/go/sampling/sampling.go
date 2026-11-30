package sampling

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
)

const (
	// MaxDims bounds the dimensions. Halton points lose quality in higher dimensions.
	MaxDims = 12
	// MinReplicates is the fewest independent shifts that give a usable error estimate.
	MinReplicates = 8
	// MaxEvaluations bounds one plan (CP-02).
	MaxEvaluations = 1 << 40
	// ctxCheckEvery is the number of points between two cancellation checks.
	ctxCheckEvery = 1024
)

var (
	// ErrInvalidPlan reports a plan outside its bounds.
	ErrInvalidPlan = errors.New("sampling: invalid plan")
	// ErrInvalidBlock reports a block that does not belong to the plan.
	ErrInvalidBlock = errors.New("sampling: invalid block")
	// ErrOverlap reports two different results for the same points.
	ErrOverlap = errors.New("sampling: overlapping blocks")
	// ErrNonFinite reports an integrand that returned NaN or an infinity.
	ErrNonFinite = errors.New("sampling: integrand is not finite")
	// ErrTooFewReplicates reports that too few replicates are complete for an estimate.
	ErrTooFewReplicates = errors.New("sampling: too few complete replicates")
)

var primes = [MaxDims]uint64{2, 3, 5, 7, 11, 13, 17, 19, 23, 29, 31, 37}

// Plan defines every point of an estimate. Nodes with equal plans agree on all of them.
type Plan struct {
	// Seed selects the random shifts.
	Seed uint64
	// Dims is the number of coordinates of each point.
	Dims int
	// Replicates is the number of independent shifts of the point set.
	Replicates int
	// Points is the number of points in each replicate.
	Points int
	// Antithetic evaluates each point together with its reflection 1-u.
	// It doubles the evaluations and cancels the odd part of the integrand.
	Antithetic bool
}

// Block is a contiguous range of points in one replicate. Contiguous ranges keep the
// low discrepancy of the sequence. Strided ranges can lose it.
type Block struct {
	Replicate int
	Start     int
	Count     int
}

// Partial is the result of one block.
type Partial struct {
	Block Block
	Sum   Sum
}

// Sum is a compensated sum. The zero value is empty.
type Sum struct {
	Value        float64
	Compensation float64
}

// add is Neumaier summation, which keeps the low bits of a long sum.
func (s *Sum) add(x float64) {
	t := s.Value + x
	if math.Abs(s.Value) >= math.Abs(x) {
		s.Compensation += (s.Value - t) + x
	} else {
		s.Compensation += (x - t) + s.Value
	}
	s.Value = t
}

func (s Sum) total() float64 { return s.Value + s.Compensation }

// Estimate is the merged result.
type Estimate struct {
	Mean float64
	// StdErr comes from the spread between replicate means. The spread inside a replicate
	// says nothing here, because its points are not independent.
	StdErr float64
	// Replicates is the number of complete replicates that the estimate uses.
	Replicates int
	// Complete is true when every replicate of the plan is in the estimate.
	Complete bool
}

// Validate checks the bounds of the plan.
func (p Plan) Validate() error {
	switch {
	case p.Dims < 1 || p.Dims > MaxDims:
		return fmt.Errorf("%w: dims %d, want 1 to %d", ErrInvalidPlan, p.Dims, MaxDims)
	case p.Replicates < MinReplicates:
		return fmt.Errorf("%w: replicates %d, want at least %d", ErrInvalidPlan, p.Replicates, MinReplicates)
	case p.Points < 1 || p.Points > MaxEvaluations/p.Replicates:
		return fmt.Errorf("%w: points %d", ErrInvalidPlan, p.Points)
	}
	return nil
}

// Blocks splits the plan into ranges of at most size points. Together they cover each
// point once. Give a slow node's block to another node at any time: both results are equal.
func (p Plan) Blocks(size int) ([]Block, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if size < 1 {
		return nil, fmt.Errorf("%w: size %d", ErrInvalidBlock, size)
	}
	perReplicate := (p.Points-1)/size + 1
	blocks := make([]Block, 0, perReplicate*p.Replicates)
	for replicate := range p.Replicates {
		for start := 0; start < p.Points; start += size {
			blocks = append(blocks, Block{Replicate: replicate, Start: start, Count: min(size, p.Points-start)})
		}
	}
	return blocks, nil
}

func (p Plan) owns(b Block) bool {
	return b.Replicate >= 0 && b.Replicate < p.Replicates && b.Start >= 0 && b.Count >= 1 &&
		b.Start < p.Points && b.Count <= p.Points-b.Start
}

// Run evaluates one block. The slice that integrand receives is reused, so copy it to keep it.
func (p Plan) Run(ctx context.Context, block Block, integrand func(u []float64) float64) (Partial, error) {
	if err := p.Validate(); err != nil {
		return Partial{}, err
	}
	if !p.owns(block) || integrand == nil {
		return Partial{}, ErrInvalidBlock
	}
	var shift, point [MaxDims]float64
	// #nosec G115,G404 -- owns() bounds the replicate, and a replayable stream is the contract.
	rng := rand.New(rand.NewPCG(p.Seed, uint64(block.Replicate)))
	for d := range p.Dims {
		shift[d] = rng.Float64()
	}
	partial := Partial{Block: block}
	u := point[:p.Dims]
	for i := range block.Count {
		if i%ctxCheckEvery == 0 && ctx.Err() != nil {
			return Partial{}, ctx.Err()
		}
		index := uint64(block.Start + i) // #nosec G115 -- owns() bounds the block to non-negative points.
		for d := range u {
			u[d] = shifted(radicalInverse(primes[d], index), shift[d])
		}
		value := integrand(u)
		if p.Antithetic {
			for d := range u {
				u[d] = reflect(u[d])
			}
			value = (value + integrand(u)) / 2
		}
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return Partial{}, fmt.Errorf("%w: replicate %d point %d", ErrNonFinite, block.Replicate, index)
		}
		partial.Sum.add(value)
	}
	return partial, nil
}

// radicalInverse mirrors the digits of index in the base around the radix point.
func radicalInverse(base, index uint64) float64 {
	inverse, scale := 0.0, 1.0
	for index > 0 { // At most 64 digits.
		scale /= float64(base)
		inverse += float64(index%base) * scale
		index /= base
	}
	return inverse
}

// shifted moves x by a random offset modulo 1. The result is uniform on [0, 1).
func shifted(x, offset float64) float64 {
	x += offset
	if x >= 1 {
		x--
	}
	return x
}

// reflect returns 1-u inside [0, 1).
func reflect(u float64) float64 {
	if u == 0 {
		return math.Nextafter(1, 0)
	}
	return 1 - u
}

// Estimate merges partials in any order. An exact repeat counts once.
//
// A replicate with a missing block is left out as a whole. A partial replicate would bias
// the mean when slow points have different values from fast points, which is the usual
// case. So an early estimate is unbiased only if the caller does not choose the moment
// to stop by looking at the estimate.
func (p Plan) Estimate(partials []Partial) (Estimate, error) {
	if err := p.Validate(); err != nil {
		return Estimate{}, err
	}
	sorted := slices.Clone(partials)
	slices.SortStableFunc(sorted, func(a, b Partial) int {
		return cmp.Or(cmp.Compare(a.Block.Replicate, b.Block.Replicate), cmp.Compare(a.Block.Start, b.Block.Start))
	})
	var means []float64
	for at := 0; at < len(sorted); {
		end := at
		for end < len(sorted) && sorted[end].Block.Replicate == sorted[at].Block.Replicate {
			end++
		}
		mean, complete, err := p.replicateMean(sorted[at:end])
		if err != nil {
			return Estimate{}, err
		}
		if complete {
			means = append(means, mean)
		}
		at = end
	}
	if len(means) < MinReplicates {
		return Estimate{}, fmt.Errorf("%w: %d of %d", ErrTooFewReplicates, len(means), p.Replicates)
	}
	mean, stdErr := meanAndStdErr(means)
	return Estimate{Mean: mean, StdErr: stdErr, Replicates: len(means), Complete: len(means) == p.Replicates}, nil
}

// replicateMean joins the sorted blocks of one replicate.
func (p Plan) replicateMean(parts []Partial) (mean float64, complete bool, err error) {
	var sum Sum
	next := 0
	var last Partial
	gap := false
	for i, part := range parts {
		// Partials can come from other processes, so check them again.
		if !p.owns(part.Block) {
			return 0, false, ErrInvalidBlock
		}
		if total := part.Sum.total(); math.IsNaN(total) || math.IsInf(total, 0) {
			return 0, false, ErrNonFinite
		}
		if i > 0 && part.Block == last.Block {
			if part != last {
				return 0, false, fmt.Errorf("%w: replicate %d start %d", ErrOverlap, part.Block.Replicate, part.Block.Start)
			}
			continue
		}
		if part.Block.Start < next {
			return 0, false, fmt.Errorf("%w: replicate %d start %d", ErrOverlap, part.Block.Replicate, part.Block.Start)
		}
		gap = gap || part.Block.Start > next
		next = part.Block.Start + part.Block.Count
		sum.add(part.Sum.Value)
		sum.add(part.Sum.Compensation)
		last = part
	}
	if gap || next != p.Points {
		return 0, false, nil
	}
	return sum.total() / float64(p.Points), true, nil
}

// meanAndStdErr returns the mean of independent values and its standard error.
func meanAndStdErr(values []float64) (mean, stdErr float64) {
	var m2 float64
	for i, value := range values {
		delta := value - mean
		mean += delta / float64(i+1)
		m2 += delta * (value - mean)
	}
	n := float64(len(values))
	return mean, math.Sqrt(m2 / (n - 1) / n)
}
