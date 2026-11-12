package cache

import "sync"

// GenerationMemo keeps decoded values in process memory, each valid for one
// generation token of its key.
//
// It is for values that are expensive to decode and are replaced as a whole
// when their source changes: the source publishes a generation number (a Redis
// counter, a version column), and a value cached under an older generation is
// never served. Unlike Cache it stores the value itself, not a serialized copy,
// so a hit costs no decoding at all. Callers must treat returned values as
// read-only.
//
// Generation 0 means "unknown" and never hits. Keys are expected to be few and
// bounded by the caller (for example, one per tenant); the memo does not evict.
type GenerationMemo[V any] struct {
	mu      sync.RWMutex
	entries map[string]generationEntry[V]
}

type generationEntry[V any] struct {
	generation uint64
	value      V
}

// NewGenerationMemo returns an empty memo.
func NewGenerationMemo[V any]() *GenerationMemo[V] {
	return &GenerationMemo[V]{entries: make(map[string]generationEntry[V])}
}

// Get returns the value stored for key under exactly this generation.
func (m *GenerationMemo[V]) Get(key string, generation uint64) (V, bool) {
	var zero V
	if m == nil || generation == 0 {
		return zero, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.entries[key]
	if !ok || entry.generation != generation {
		return zero, false
	}
	return entry.value, true
}

// Set stores value for key under generation, replacing whatever was there.
// A generation older than the stored one is ignored, so a slow writer that
// decoded an earlier generation cannot overwrite a newer value.
func (m *GenerationMemo[V]) Set(key string, generation uint64, value V) {
	if m == nil || generation == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if current, ok := m.entries[key]; ok && current.generation > generation {
		return
	}
	m.entries[key] = generationEntry[V]{generation: generation, value: value}
}
