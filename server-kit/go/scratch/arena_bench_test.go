package scratch

import (
	"fmt"
	"slices"
	"sync"
	"testing"
)

type BenchItem struct {
	ID        uint64
	Timestamp int64
	Score     float64
	Flags     uint32
}

var sinkByte byte
var sinkByteSlice []byte
var sinkItemSlice []BenchItem
var sinkInt int

func BenchmarkHeapAlloc_64B(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		sinkByteSlice = make([]byte, 64)
	}
}

func BenchmarkSyncPool_64B(b *testing.B) {
	pool := &sync.Pool{
		New: func() any {
			buf := make([]byte, 64)
			return &buf
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		bufPtr := pool.Get().(*[]byte)
		sinkByteSlice = *bufPtr
		pool.Put(bufPtr)
	}
}

func BenchmarkScratchArena_64B(b *testing.B) {
	arena := New(64 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if arena.Available() < 64 {
			arena.Reset()
		}
		buf, _ := arena.Alloc(64)
		sinkByteSlice = buf
	}
}

func BenchmarkScratchArena_AllocAligned64B(b *testing.B) {
	arena := New(64 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if arena.Available() < 128 {
			arena.Reset()
		}
		buf, _ := arena.AllocAligned(64, 64)
		sinkByteSlice = buf
	}
}

func BenchmarkHeapAlloc_4KB(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		sinkByteSlice = make([]byte, 4096)
	}
}

func BenchmarkSyncPool_4KB(b *testing.B) {
	pool := &sync.Pool{
		New: func() any {
			buf := make([]byte, 4096)
			return &buf
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		bufPtr := pool.Get().(*[]byte)
		sinkByteSlice = *bufPtr
		pool.Put(bufPtr)
	}
}

func BenchmarkScratchArena_4KB(b *testing.B) {
	arena := New(256 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if arena.Available() < 4096 {
			arena.Reset()
		}
		buf, _ := arena.Alloc(4096)
		sinkByteSlice = buf
	}
}

func BenchmarkHeapAlloc_SliceStruct(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		sinkItemSlice = make([]BenchItem, 32)
	}
}

func BenchmarkScratchArena_SliceStruct(b *testing.B) {
	arena := New(256 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if arena.Available() < int(32*32) { // 32 items * 32 bytes
			arena.Reset()
		}
		items, _ := AllocSlice[BenchItem](arena, 32)
		sinkItemSlice = items
	}
}

func BenchmarkScopeUnwind(b *testing.B) {
	arena := New(64 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		// Frame scope: sub-routine allocates scratch memory then unwinds
		scope := arena.Scope()
		buf, _ := arena.Alloc(128)
		sinkByteSlice = buf
		scope.End()
	}
}

// calleeDynamicHeap allocates dynamic return data on the heap.
func calleeDynamicHeap(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i)
	}
	return out
}

// calleeDynamicArena extends directly into the caller's ScratchArena.
func calleeDynamicArena(a *Arena, n int) ([]byte, error) {
	out, err := a.Alloc(n)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i] = byte(i)
	}
	return out, nil
}

func BenchmarkCallerAllocates_HeapReturn(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		sinkByteSlice = calleeDynamicHeap(256)
	}
}

func BenchmarkCallerAllocates_ArenaReturn(b *testing.B) {
	arena := New(64 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if arena.Available() < 256 {
			arena.Reset()
		}
		buf, _ := calleeDynamicArena(arena, 256)
		sinkByteSlice = buf
	}
}

func BenchmarkWithScope_128B(b *testing.B) {
	arena := New(64 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		_ = arena.WithScope(func() error {
			buf, err := arena.Alloc(128)
			sinkByteSlice = buf
			return err
		})
	}
}

func BenchmarkTieredRegion_WarmSlab_256B(b *testing.B) {
	region, err := NewTieredRegion("bench", 64*1024, 1024*1024)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if region.Stats().AllocatedBytes+256 > 64*1024 {
			region.Reset()
		}
		buf, _ := region.Alloc(256)
		sinkByteSlice = buf
	}
}

//go:noinline
func consumeBytesStack(buf []byte) byte {
	buf[0] = 1
	buf[len(buf)-1] = 2
	return buf[0] ^ buf[len(buf)-1]
}

//go:noinline
func consumeItemsStack(items []BenchItem) int {
	items[0].ID = 1
	items[len(items)-1].ID = 2
	return int(items[0].ID + items[len(items)-1].ID)
}

//go:noinline
func calleeDynamicInto(dst []byte, n int) []byte {
	dst = dst[:n]
	for i := range dst {
		dst[i] = byte(i)
	}
	return dst
}

func BenchmarkStackAlloc_64B(b *testing.B) {
	b.ReportAllocs()
	var acc byte
	for i := 0; b.Loop(); i++ {
		var buf [64]byte
		acc ^= consumeBytesStack(buf[:])
	}
	sinkByte = acc
}

func BenchmarkStackAlloc_SliceStruct(b *testing.B) {
	b.ReportAllocs()
	var total int
	for i := 0; b.Loop(); i++ {
		var items [32]BenchItem
		total += consumeItemsStack(items[:])
	}
	sinkInt = total
}

func BenchmarkCallerAllocates_StackReturn(b *testing.B) {
	b.ReportAllocs()
	var acc byte
	for i := 0; b.Loop(); i++ {
		var buf [256]byte
		out := calleeDynamicInto(buf[:0], 256)
		acc ^= out[0] ^ out[len(out)-1]
	}
	sinkByte = acc
}

func BenchmarkSetDedup(b *testing.B) {
	for _, n := range []int{2, 4, 8, 16, 32, 64} {
		inputs := make([]string, n*2)
		for i := range inputs {
			inputs[i] = fmt.Sprintf("key_item_%02d", i%n)
		}

		b.Run(fmt.Sprintf("HeapMap/N=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			total := 0
			for i := 0; b.Loop(); i++ {
				seen := make(map[string]struct{}, n)
				count := 0
				for _, item := range inputs {
					if _, ok := seen[item]; ok {
						continue
					}
					seen[item] = struct{}{}
					count++
				}
				total += count
			}
			sinkInt = total
		})

		b.Run(fmt.Sprintf("StackArray16/N=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			total := 0
			for i := 0; b.Loop(); i++ {
				var stack [16]string
				seen := stack[:0]
				var spill map[string]struct{}
				count := 0
				for _, item := range inputs {
					if spill != nil {
						if _, ok := spill[item]; ok {
							continue
						}
						spill[item] = struct{}{}
						count++
						continue
					}
					if slices.Contains(seen, item) {
						continue
					}
					if len(seen) < len(stack) {
						seen = append(seen, item)
						count++
						continue
					}
					spill = make(map[string]struct{}, len(inputs))
					for _, prev := range seen {
						spill[prev] = struct{}{}
					}
					spill[item] = struct{}{}
					count++
				}
				total += count
			}
			sinkInt = total
		})
	}
}
