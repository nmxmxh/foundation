package scratch

import (
	"errors"
	"fmt"
)

const (
	// DefaultRegionSlabBytes defines the default slab size for TieredRegion instances.
	DefaultRegionSlabBytes = DefaultCapacity
	// DefaultRegionMaxBytes defines the default total byte ceiling per region tree.
	DefaultRegionMaxBytes = 4 * 1024 * 1024
)

var (
	// ErrInvalidRegionLimit indicates a negative or invalid region size bound.
	ErrInvalidRegionLimit = errors.New("scratch: region limit must be non-negative")
)

type regionBudget struct {
	committedBytes int
	maxBytes       int
}

// RegionStats summarizes slab count and byte usage for a TieredRegion.
type RegionStats struct {
	Name           string
	SlabCount      int
	AllocatedBytes int
	CapacityBytes  int
	TreeBytes      int
	MaxBytes       int
	ChildCount     int
}

// TieredRegion manages bounded hierarchical byte arenas across chained slabs.
type TieredRegion struct {
	name      string
	slabBytes int
	budget    *regionBudget
	slabs     []*Arena
	children  []*TieredRegion
}

// NewTieredRegion creates a bounded hierarchical region with slabBytes and maxTotalBytes.
func NewTieredRegion(name string, slabBytes, maxTotalBytes int) (*TieredRegion, error) {
	if slabBytes < 0 || maxTotalBytes < 0 {
		return nil, ErrInvalidRegionLimit
	}
	if maxTotalBytes == 0 {
		maxTotalBytes = DefaultRegionMaxBytes
	}
	if slabBytes == 0 {
		slabBytes = DefaultRegionSlabBytes
	}
	if slabBytes > maxTotalBytes {
		slabBytes = maxTotalBytes
	}
	if name == "" {
		name = "root"
	}

	// slabBytes is at most maxTotalBytes here, so the first slab always fits.
	return &TieredRegion{
		name:      name,
		slabBytes: slabBytes,
		budget:    &regionBudget{committedBytes: slabBytes, maxBytes: maxTotalBytes},
		slabs:     []*Arena{New(slabBytes)},
	}, nil
}

// Child creates a bounded child region sharing the parent byte ceiling.
func (r *TieredRegion) Child(name string) *TieredRegion {
	if r == nil {
		return nil
	}
	if name == "" {
		name = fmt.Sprintf("%s.child.%d", r.name, len(r.children))
	}
	child := &TieredRegion{
		name:      name,
		slabBytes: r.slabBytes,
		budget:    r.budget,
	}
	r.children = append(r.children, child)
	return child
}

// WithChild runs fn inside a child region and frees all child slabs on exit.
func (r *TieredRegion) WithChild(name string, fn func(child *TieredRegion) error) error {
	if fn == nil {
		return nil
	}
	if r == nil {
		return fn(nil)
	}
	child := r.Child(name)
	defer r.detachChild(child)
	return fn(child)
}

// Alloc returns an 8-byte aligned pointer-free slice from the current slab or a new slab.
func (r *TieredRegion) Alloc(size int) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: region is nil", ErrArenaFull)
	}
	if size < 0 {
		return nil, ErrNegativeAlloc
	}
	if n := len(r.slabs); n > 0 {
		if buf, err := r.slabs[n-1].Alloc(size); err == nil {
			return buf, nil
		}
	}
	aligned := align8(size)
	if aligned < size {
		return nil, fmt.Errorf("%w: size overflow", ErrArenaFull)
	}
	slab, err := r.growSlab(aligned)
	if err != nil {
		return nil, err
	}
	return slab.Alloc(size)
}

func (r *TieredRegion) growSlab(minBytes int) (*Arena, error) {
	needed := max(minBytes, r.slabBytes)
	remaining := r.budget.maxBytes - r.budget.committedBytes
	if remaining < minBytes || minBytes == 0 && remaining == 0 {
		return nil, fmt.Errorf("%w: region %q needs %d bytes, remaining %d of %d",
			ErrArenaFull, r.name, minBytes, remaining, r.budget.maxBytes)
	}
	if needed > remaining {
		needed = remaining
	}
	slab := New(needed)
	r.budget.committedBytes += needed
	r.slabs = append(r.slabs, slab)
	return slab, nil
}

// Reset reclaims all descendant regions and rewinds this region to its primary slab.
func (r *TieredRegion) Reset() {
	if r == nil {
		return
	}
	for _, child := range r.children {
		child.releaseAllSlabs()
	}
	r.children = r.children[:0]

	if len(r.slabs) == 0 {
		return
	}
	r.slabs[0].Reset()
	for i := 1; i < len(r.slabs); i++ {
		r.budget.committedBytes -= r.slabs[i].Capacity()
		r.slabs[i] = nil
	}
	r.slabs = r.slabs[:1]
}

func (r *TieredRegion) releaseAllSlabs() {
	if r == nil {
		return
	}
	for _, child := range r.children {
		child.releaseAllSlabs()
	}
	r.children = nil
	for _, slab := range r.slabs {
		r.budget.committedBytes -= slab.Capacity()
	}
	r.slabs = nil
}

func (r *TieredRegion) detachChild(target *TieredRegion) {
	target.releaseAllSlabs()
	for i, child := range r.children {
		if child == target {
			r.children = append(r.children[:i], r.children[i+1:]...)
			return
		}
	}
}

// Stats returns current slab, byte, and child metrics for this region.
func (r *TieredRegion) Stats() RegionStats {
	if r == nil {
		return RegionStats{}
	}
	allocated := 0
	capacity := 0
	for _, slab := range r.slabs {
		allocated += slab.Allocated()
		capacity += slab.Capacity()
	}
	return RegionStats{
		Name:           r.name,
		SlabCount:      len(r.slabs),
		AllocatedBytes: allocated,
		CapacityBytes:  capacity,
		TreeBytes:      r.budget.committedBytes,
		MaxBytes:       r.budget.maxBytes,
		ChildCount:     len(r.children),
	}
}
