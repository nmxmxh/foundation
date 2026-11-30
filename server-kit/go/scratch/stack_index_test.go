package scratch

import (
	"fmt"
	"testing"
	"unsafe"
)

func indexAdd(x *StackIndex, keys []string, key string) ([]string, int, bool) {
	row, found := x.FindOrInsert(StackHash(key), func(row int) bool { return keys[row] == key })
	if !found && row >= 0 {
		keys = append(keys, key)
	}
	return keys, row, found
}

func TestStackIndexMatchesMap(t *testing.T) {
	var index StackIndex
	var keys []string
	want := map[string]int{}
	for i := range 4 * StackIndexMax {
		key := fmt.Sprintf("k%d", (i*7)%(StackIndexMax+8))
		var row int
		var found bool
		keys, row, found = indexAdd(&index, keys, key)
		wantRow, seen := want[key]
		switch {
		case seen && (!found || row != wantRow):
			t.Fatalf("%s = (%d, %v), want row %d", key, row, found, wantRow)
		case !seen && len(want) < StackIndexMax:
			if found || row != len(want) {
				t.Fatalf("%s = (%d, %v), want a new row %d", key, row, found, len(want))
			}
			want[key] = row
		case !seen && (found || row != -1):
			t.Fatalf("full index accepted %s as (%d, %v)", key, row, found)
		}
	}
	if index.Len() != StackIndexMax {
		t.Fatalf("len = %d", index.Len())
	}
}

// TestStackIndexSurvivesCollisions gives each key the same hash.
func TestStackIndexSurvivesCollisions(t *testing.T) {
	var index StackIndex
	for i := range StackIndexMax {
		if row, found := index.FindOrInsert(1, func(int) bool { return false }); found || row != i {
			t.Fatalf("insert %d = (%d, %v)", i, row, found)
		}
	}
	if row, found := index.FindOrInsert(1, func(row int) bool { return row == 63 }); !found || row != 63 {
		t.Fatalf("last row = (%d, %v)", row, found)
	}
	for i := range index.slots { // A full table must still end.
		index.slots[i] = 1
	}
	if row, found := index.FindOrInsert(1, func(int) bool { return false }); found || row != -1 {
		t.Fatalf("full table = (%d, %v)", row, found)
	}
}

func TestStackIndexBudget(t *testing.T) {
	if size := unsafe.Sizeof(StackIndex{}); size > 136 {
		t.Fatalf("StackIndex is %d bytes, want at most 136", size)
	}
	names := make([]string, 48)
	for i := range names {
		names[i] = fmt.Sprintf("field_%03d", i%40)
	}
	keys := make([]string, 0, StackIndexMax)
	if allocs := testing.AllocsPerRun(100, func() {
		var index StackIndex
		keys = keys[:0]
		for _, name := range names {
			keys, _, _ = indexAdd(&index, keys, name)
		}
	}); allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}

func BenchmarkStackIndexVsMap(b *testing.B) {
	for _, n := range []int{5, 13, 24, 48, 64} {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("field_%03d", i)
		}
		keys := make([]string, 0, StackIndexMax)
		b.Run(fmt.Sprintf("index/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var index StackIndex
				keys = keys[:0]
				for _, name := range names {
					if _, found := index.FindOrInsert(StackHash(name), func(row int) bool { return keys[row] == name }); !found {
						keys = append(keys, name)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("map/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				seen := make(map[string]struct{}, n)
				keys = keys[:0]
				for _, name := range names {
					if _, found := seen[name]; !found {
						seen[name] = struct{}{}
						keys = append(keys, name)
					}
				}
			}
		})
	}
}
