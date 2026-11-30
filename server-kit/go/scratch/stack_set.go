package scratch

// StackStringSetMaxInline is the maximum unique element count held inside StackStringSet
// before spilling to a Go map (50% load factor on 128 open-addressing slots).
const StackStringSetMaxInline = 64

// StackStringSet is a zero-heap-allocation set for small-to-medium string sets (up to 64 items).
// Callers should declare it as a stack value (var set scratch.StackStringSet).
// If more than 64 unique strings are inserted, it spills safely to a Go map.
type StackStringSet struct {
	slots [128]string
	used  [128]bool
	count int
	spill map[string]struct{}
}

func hashStackString(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// Add inserts item and reports whether it was newly added.
func (s *StackStringSet) Add(item string) bool {
	if s.spill != nil {
		if _, exists := s.spill[item]; exists {
			return false
		}
		s.spill[item] = struct{}{}
		return true
	}

	idx := int(hashStackString(item) & 127)
	for step := 0; step < len(s.slots); step++ {
		if !s.used[idx] {
			if s.count >= StackStringSetMaxInline {
				s.promoteToSpill(item)
				return true
			}
			s.used[idx] = true
			s.slots[idx] = item
			s.count++
			return true
		}
		if s.slots[idx] == item {
			return false
		}
		idx = (idx + 1) & 127
	}
	// Defensive bound fallback (unreachable while count < StackStringSetMaxInline).
	s.promoteToSpill(item)
	return true
}

// Has reports whether item is present in the set.
func (s *StackStringSet) Has(item string) bool {
	if s.spill != nil {
		_, exists := s.spill[item]
		return exists
	}
	idx := int(hashStackString(item) & 127)
	for step := 0; step < len(s.slots); step++ {
		if !s.used[idx] {
			return false
		}
		if s.slots[idx] == item {
			return true
		}
		idx = (idx + 1) & 127
	}
	return false
}

// Len returns the number of unique strings in the set.
func (s *StackStringSet) Len() int {
	if s.spill != nil {
		return len(s.spill)
	}
	return s.count
}

func (s *StackStringSet) promoteToSpill(next string) {
	m := make(map[string]struct{}, s.count+8)
	for i := range s.slots {
		if s.used[i] {
			m[s.slots[i]] = struct{}{}
			s.slots[i] = ""
			s.used[i] = false
		}
	}
	m[next] = struct{}{}
	s.spill = m
	s.count = 0
}
