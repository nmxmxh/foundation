//go:build sustained

package hermes

import (
	"fmt"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"
)

func fillHighEntropyFloat64(dst []float64, seed uint64) {
	state := seed
	for i := range dst {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		z ^= z >> 31
		// Keep finite bounded values with dense mantissa bit entropy.
		bits := (uint64(0x3ff) << 52) | (z & ((1 << 52) - 1))
		v := math.Float64frombits(bits) - 1.5
		if z&1 == 0 {
			v = -v
		}
		dst[i] = v
	}
}

func fillHighEntropyBytes(dst []byte, seed uint64) {
	state := seed
	for i := range dst {
		state += 0x9e3779b97f4a7c15
		b := byte((state >> 56) ^ (state >> 24))
		// Exclude delimiter bytes '\n' and ',' so scan runs full buffer length.
		if b == '\n' || b == ',' {
			b ^= 0x55
		}
		dst[i] = b
	}
}

// BenchmarkSustainedHermesEntropy compares zero vs high-entropy scans across sizes.
func BenchmarkSustainedHermesEntropy(b *testing.B) {
	sizes := []struct {
		label string
		bytes int
	}{
		{"64KiB", 64 * 1024},
		{"1MiB", 1024 * 1024},
		{"16MiB", 16 * 1024 * 1024},
	}
	for _, sz := range sizes {
		rows := sz.bytes / 8
		zeros := make([]float64, rows)
		prng := make([]float64, rows)
		fillHighEntropyFloat64(prng, 0x20261208)

		b.Run("Float64Sum/Zero/"+sz.label, func(b *testing.B) {
			vec := Float64Vector{values: zeros}
			b.SetBytes(int64(sz.bytes))
			b.ReportAllocs()
			for b.Loop() {
				if got := vec.Sum(); got != 0 {
					b.Fatalf("unexpected sum %v", got)
				}
			}
		})

		b.Run("Float64Sum/PRNG/"+sz.label, func(b *testing.B) {
			vec := Float64Vector{values: prng}
			b.SetBytes(int64(sz.bytes))
			b.ReportAllocs()
			var sink float64
			for b.Loop() {
				sink += vec.Sum()
			}
			if math.IsNaN(sink) {
				b.Fatal("unexpected NaN")
			}
		})

		zeroBytes := make([]byte, sz.bytes)
		prngBytes := make([]byte, sz.bytes)
		fillHighEntropyBytes(prngBytes, 0x20261208)

		b.Run("ScanDelim/Zero/"+sz.label, func(b *testing.B) {
			b.SetBytes(int64(sz.bytes))
			b.ReportAllocs()
			for b.Loop() {
				if idx := scanDelimiter2Kernel(zeroBytes, ',', '\n'); idx != -1 {
					b.Fatalf("unexpected match at %d", idx)
				}
			}
		})

		b.Run("ScanDelim/PRNG/"+sz.label, func(b *testing.B) {
			b.SetBytes(int64(sz.bytes))
			b.ReportAllocs()
			for b.Loop() {
				if idx := scanDelimiter2Kernel(prngBytes, ',', '\n'); idx != -1 {
					b.Fatalf("unexpected match at %d", idx)
				}
			}
		})
	}
}

// TestSustainedHermesParallelSum sweeps concurrent goroutines under sustained load.
func TestSustainedHermesParallelSum(t *testing.T) {
	const rows = 2 * 1024 * 1024 // 16 MiB
	prng := make([]float64, rows)
	fillHighEntropyFloat64(prng, 0x99887766)
	vec := Float64Vector{values: prng}

	for _, workers := range []int{1, 2, 4, 6, 8} {
		if workers > runtime.NumCPU()*2 {
			continue
		}
		window := 500 * time.Millisecond
		var ops int64
		var wg sync.WaitGroup
		stop := make(chan struct{})
		mu := sync.Mutex{}
		started := time.Now()
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var local int64
				var sink float64
				for {
					select {
					case <-stop:
						mu.Lock()
						ops += local
						mu.Unlock()
						_ = sink
						return
					default:
						sink += vec.Sum()
						local++
					}
				}
			}()
		}
		time.Sleep(window)
		close(stop)
		wg.Wait()
		elapsed := time.Since(started)
		gbPerSec := (float64(ops) * float64(rows*8)) / (elapsed.Seconds() * 1e9)
		t.Logf("%s", fmt.Sprintf("workers=%d ops=%d elapsed=%s bandwidth=%.2f GB/s",
			workers, ops, elapsed.Round(time.Millisecond), gbPerSec))
	}
}
