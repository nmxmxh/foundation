package scratch

import (
	"errors"
	"math"
	"testing"
)

func TestWithScopeRewindsOnSuccessAndError(t *testing.T) {
	arena := New(1024)
	outer, err := arena.Alloc(64)
	if err != nil {
		t.Fatalf("outer alloc failed: %v", err)
	}
	if len(outer) != 64 {
		t.Fatalf("unexpected outer len: %d", len(outer))
	}
	before := arena.Allocated()

	if err := arena.WithScope(func() error {
		if _, allocErr := arena.Alloc(256); allocErr != nil {
			return allocErr
		}
		if arena.Allocated() <= before {
			t.Fatalf("expected inner allocation to advance head")
		}
		return nil
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := arena.Allocated(); got != before {
		t.Fatalf("expected head rewind to %d, got %d", before, got)
	}

	sentinel := errors.New("boom")
	err = WithScope(arena, func() error {
		if _, allocErr := arena.Alloc(128); allocErr != nil {
			return allocErr
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	if got := arena.Allocated(); got != before {
		t.Fatalf("expected error path rewind to %d, got %d", before, got)
	}

	// Nil safety cases.
	if err := WithScope(arena, nil); err != nil {
		t.Fatalf("nil fn should return nil, got %v", err)
	}
	if err := WithScope(nil, func() error { return nil }); err != nil {
		t.Fatalf("nil arena should still run fn, got %v", err)
	}
}

func TestTieredRegionSlabGrowthAndBounds(t *testing.T) {
	if _, err := NewTieredRegion("bad", -1, 1024); !errors.Is(err, ErrInvalidRegionLimit) {
		t.Fatalf("expected ErrInvalidRegionLimit, got %v", err)
	}
	if _, err := NewTieredRegion("bad", 1024, -1); !errors.Is(err, ErrInvalidRegionLimit) {
		t.Fatalf("expected ErrInvalidRegionLimit, got %v", err)
	}

	// Default sizing when limits are zero.
	defRegion, err := NewTieredRegion("", 0, 0)
	if err != nil {
		t.Fatalf("default region failed: %v", err)
	}
	defStats := defRegion.Stats()
	if defStats.Name != "root" || defStats.CapacityBytes != DefaultRegionSlabBytes || defStats.MaxBytes != DefaultRegionMaxBytes {
		t.Fatalf("unexpected default stats: %+v", defStats)
	}

	// Clamping slabBytes > maxTotalBytes.
	clamped, err := NewTieredRegion("clamped", 4096, 512)
	if err != nil {
		t.Fatalf("clamped region failed: %v", err)
	}
	if clamped.Stats().CapacityBytes != 512 {
		t.Fatalf("expected clamped capacity 512, got %d", clamped.Stats().CapacityBytes)
	}

	// Chained growth capped at maxTotalBytes.
	reg, err := NewTieredRegion("req", 128, 320)
	if err != nil {
		t.Fatalf("region init failed: %v", err)
	}
	if _, err := reg.Alloc(-1); !errors.Is(err, ErrNegativeAlloc) {
		t.Fatalf("expected ErrNegativeAlloc, got %v", err)
	}
	if _, err := reg.Alloc(100); err != nil {
		t.Fatalf("first alloc failed: %v", err)
	}
	if _, err := reg.Alloc(100); err != nil {
		t.Fatalf("second slab alloc failed: %v", err)
	}
	if _, err := reg.Alloc(48); err != nil {
		t.Fatalf("third clamped slab alloc failed: %v", err)
	}
	stats := reg.Stats()
	if stats.SlabCount != 3 || stats.TreeBytes != 320 {
		t.Fatalf("expected 3 slabs and 320 tree bytes, got %+v", stats)
	}

	if _, err := reg.Alloc(64); !errors.Is(err, ErrArenaFull) {
		t.Fatalf("expected ErrArenaFull at budget limit, got %v", err)
	}

	// Reset keeps only primary slab and frees overflow budget.
	reg.Reset()
	resetStats := reg.Stats()
	if resetStats.SlabCount != 1 || resetStats.TreeBytes != 128 || resetStats.AllocatedBytes != 0 {
		t.Fatalf("expected single rewound slab after Reset, got %+v", resetStats)
	}
}

func TestTieredRegionHierarchyAndWithChild(t *testing.T) {
	req, err := NewTieredRegion("request", 128, 512)
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}

	for i := range 8 {
		err := req.WithChild("", func(child *TieredRegion) error {
			if _, allocErr := child.Alloc(128); allocErr != nil {
				return allocErr
			}
			grand := child.Child("grand")
			if _, allocErr := grand.Alloc(64); allocErr != nil {
				return allocErr
			}
			if req.Stats().TreeBytes <= 128 {
				t.Fatalf("iteration %d expected child tree bytes above root", i)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithChild iteration %d failed: %v", i, err)
		}
	}

	if stats := req.Stats(); stats.TreeBytes != 128 || stats.ChildCount != 0 {
		t.Fatalf("expected child slabs reclaimed after WithChild loop, got %+v", stats)
	}

	// Persistent child freed when parent resets.
	persistent := req.Child("batch")
	if _, err := persistent.Alloc(200); err != nil {
		t.Fatalf("persistent child alloc failed: %v", err)
	}
	req.Reset()
	if stats := req.Stats(); stats.TreeBytes != 128 || stats.ChildCount != 0 {
		t.Fatalf("expected parent Reset to reclaim child slabs, got %+v", stats)
	}

	// Nil receiver guards.
	var nilReg *TieredRegion
	if nilReg.Child("x") != nil {
		t.Fatalf("expected nil child on nil parent")
	}
	if _, err := nilReg.Alloc(16); !errors.Is(err, ErrArenaFull) {
		t.Fatalf("expected ErrArenaFull on nil region, got %v", err)
	}
	if err := nilReg.WithChild("x", func(c *TieredRegion) error {
		if c != nil {
			t.Fatalf("expected nil child passed to callback")
		}
		return nil
	}); err != nil {
		t.Fatalf("unexpected error on nil WithChild: %v", err)
	}
	if err := req.WithChild("noop", nil); err != nil {
		t.Fatalf("nil fn WithChild failed: %v", err)
	}
	nilReg.Reset()
	if stats := nilReg.Stats(); stats.SlabCount != 0 {
		t.Fatalf("expected zero stats on nil region, got %+v", stats)
	}
}

func TestTieredRegionRejectsOverflowingAlloc(t *testing.T) {
	region, err := NewTieredRegion("overflow", 1024, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := region.Alloc(math.MaxInt); !errors.Is(err, ErrArenaFull) {
		t.Fatalf("err = %v, want ErrArenaFull", err)
	}
}

func TestTieredRegionResetOnEmptyChildAndNilRelease(t *testing.T) {
	region, err := NewTieredRegion("root", 1024, 4096)
	if err != nil {
		t.Fatal(err)
	}
	child := region.Child("empty")
	child.Reset() // a child has no slab until its first allocation
	if got := child.Stats().SlabCount; got != 0 {
		t.Fatalf("slabs = %d", got)
	}
	var missing *TieredRegion
	missing.releaseAllSlabs()
	if got := region.Stats().TreeBytes; got != 1024 {
		t.Fatalf("tree bytes = %d", got)
	}
}
