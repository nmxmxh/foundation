package scratch

import "hash/maphash"

// StackIndexMax is the most rows that a StackIndex holds (50% load on 128 slots).
// Callers with more rows use a Go map.
const StackIndexMax = 64

const stackIndexSlots = 128

// StackIndex finds duplicates among at most StackIndexMax rows without heap memory.
// The caller owns the keys, and the index holds only row numbers, so it is 136 bytes.
// Declare it as a local value: var index scratch.StackIndex.
type StackIndex struct {
	slots [stackIndexSlots]uint8
	count int
}

var stackIndexSeed = maphash.MakeSeed()

// StackHash hashes one key for a StackIndex. The seed is random for each process,
// so a client cannot choose keys that collide.
func StackHash(key string) uint64 {
	return maphash.String(stackIndexSeed, key)
}

// FindOrInsert returns the row that equal accepts, or registers the next row.
// Rows count from zero in insertion order. The caller must append its key for
// each inserted row before the next call.
// A full index returns row -1 for an unknown key.
func (x *StackIndex) FindOrInsert(hash uint64, equal func(row int) bool) (row int, found bool) {
	slot := hash % stackIndexSlots
	for range stackIndexSlots {
		entry := x.slots[slot]
		if entry == 0 {
			if x.count >= StackIndexMax {
				return -1, false
			}
			x.count++
			x.slots[slot] = uint8(x.count) // #nosec G115 -- count is at most StackIndexMax (64).
			return x.count - 1, false
		}
		if row := int(entry) - 1; equal(row) {
			return row, true
		}
		slot = (slot + 1) % stackIndexSlots
	}
	return -1, false
}

// Len returns the number of registered rows.
func (x *StackIndex) Len() int { return x.count }
