package scratch

import (
	"fmt"
	"testing"
)

func TestStackStringSet_InlineAndSpill(t *testing.T) {
	var set StackStringSet
	if set.Len() != 0 || set.Has("a") {
		t.Fatal("expected empty set")
	}

	// Insert up to StackStringSetMaxInline (64) items with duplicates.
	for i := range StackStringSetMaxInline {
		key := fmt.Sprintf("item_%02d", i)
		if !set.Add(key) {
			t.Fatalf("first Add(%q) = false, want true", key)
		}
		if set.Add(key) {
			t.Fatalf("duplicate Add(%q) = true, want false", key)
		}
		if !set.Has(key) {
			t.Fatalf("Has(%q) = false, want true", key)
		}
	}
	if set.Len() != StackStringSetMaxInline || set.spill != nil {
		t.Fatalf("len=%d spill=%v, expected inline max %d", set.Len(), set.spill != nil, StackStringSetMaxInline)
	}

	// Inserting item 65 promotes cleanly to spill map while retaining prior items.
	if !set.Add("item_64") {
		t.Fatal("expected item_64 to be added on spill")
	}
	if set.Add("item_00") {
		t.Fatal("expected item_00 to be detected as duplicate after spill")
	}
	if !set.Add("item_65") || set.Add("item_65") {
		t.Fatal("expected item_65 add once after spill")
	}
	if !set.Has("item_64") || !set.Has("item_00") || set.Has("missing") {
		t.Fatal("unexpected Has result after spill")
	}
	if set.Len() != StackStringSetMaxInline+2 {
		t.Fatalf("Len() = %d, want %d", set.Len(), StackStringSetMaxInline+2)
	}
}

func TestStackStringSet_FullTableDefensivePaths(t *testing.T) {
	// Exercise full-table loop exits on Has and Add defensively.
	var set StackStringSet
	for i := range set.slots {
		set.used[i] = true
		set.slots[i] = fmt.Sprintf("slot_%d", i)
	}
	set.count = len(set.slots)
	if set.Has("not_present") {
		t.Fatal("expected false for absent item on full table")
	}
	if !set.Add("overflow_item") || set.spill == nil {
		t.Fatal("expected defensive spill on full table")
	}
}

func TestStackStringSet_ZeroAllocsInline(t *testing.T) {
	keys := make([]string, 32)
	for i := range keys {
		keys[i] = fmt.Sprintf("tag_%02d", i)
	}
	allocs := testing.AllocsPerRun(50, func() {
		var set StackStringSet
		for _, k := range keys {
			set.Add(k)
			set.Add(k)
		}
		if set.Len() != 32 {
			t.Fatalf("Len = %d", set.Len())
		}
	})
	if allocs != 0 {
		t.Fatalf("StackStringSet(32) allocs = %.0f, want 0", allocs)
	}
}
