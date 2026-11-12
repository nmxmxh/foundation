package cache

import (
	"sync"
	"testing"
)

func TestGenerationMemoServesOnlyItsGeneration(t *testing.T) {
	m := NewGenerationMemo[[]string]()
	if _, ok := m.Get("org", 1); ok {
		t.Fatal("empty memo hit")
	}
	m.Set("org", 1, []string{"a"})
	if v, ok := m.Get("org", 1); !ok || v[0] != "a" {
		t.Fatalf("same generation missed: %v %v", v, ok)
	}
	if _, ok := m.Get("org", 2); ok {
		t.Fatal("a newer generation was served an older value")
	}
	m.Set("org", 3, []string{"c"})
	m.Set("org", 2, []string{"stale"})
	if v, ok := m.Get("org", 3); !ok || v[0] != "c" {
		t.Fatal("an older write replaced a newer value")
	}
	if _, ok := m.Get("other", 3); ok {
		t.Fatal("keys leaked into each other")
	}
	m.Set("org", 0, []string{"x"})
	if _, ok := m.Get("org", 0); ok {
		t.Fatal("generation 0 must never hit")
	}
	var nilMemo *GenerationMemo[int]
	nilMemo.Set("k", 1, 1)
	if _, ok := nilMemo.Get("k", 1); ok {
		t.Fatal("nil memo hit")
	}
}

func TestGenerationMemoConcurrentUse(t *testing.T) {
	m := NewGenerationMemo[int]()
	var wg sync.WaitGroup
	for i := 1; i <= 64; i++ {
		wg.Add(2)
		go func(g uint64) { defer wg.Done(); m.Set("k", g, int(g)) }(uint64(i))
		go func(g uint64) { defer wg.Done(); _, _ = m.Get("k", g) }(uint64(i))
	}
	wg.Wait()
	if v, ok := m.Get("k", 64); !ok || v != 64 {
		t.Fatalf("newest generation lost: %v %v", v, ok)
	}
}
