package runtimehost

import (
	"bytes"
	"context"
	"encoding/binary"
	"sync"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/runtime-sdk/go/runtimehost/generated"
)

type benchmarkProcessExchange struct{}

var benchmarkProcessOutput [1024]byte

func (benchmarkProcessExchange) Exchange(_ context.Context, _ string, raw []byte) error {
	buffer, err := NewBuffer(raw)
	if err != nil {
		return err
	}
	if err := buffer.SetOutputBytesFast(benchmarkProcessOutput[:]); err != nil {
		return err
	}
	_, err = buffer.AddEpoch(generated.IDX_OUTPUT_WRITTEN, 1)
	return err
}

func (benchmarkProcessExchange) Close() error   { return nil }
func (benchmarkProcessExchange) Restart() error { return nil }

func benchmarkBuffer(b *testing.B) *Buffer {
	b.Helper()
	buffer, err := NewBuffer(make([]byte, generated.BUFFER_TOTAL_BYTES))
	if err != nil {
		b.Fatalf("NewBuffer() error = %v", err)
	}
	buffer.Initialize(1)
	return buffer
}

func BenchmarkBufferSetInputBytes1KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{17}, int(generated.INPUT_MAX_BYTES))
	b.ReportAllocs()

	for b.Loop() {
		if err := buffer.SetInputBytes(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBufferSetInputBytesFast1KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{17}, int(generated.INPUT_MAX_BYTES))
	buffer.Reset()
	buffer.Initialize(1)
	b.ReportAllocs()

	for b.Loop() {
		if err := buffer.SetInputBytesFast(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBufferInputBytesOwned1KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{17}, int(generated.INPUT_MAX_BYTES))
	if err := buffer.SetInputBytes(payload); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()

	for b.Loop() {
		got, err := buffer.InputBytes()
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(payload) {
			b.Fatalf("input length = %d, want %d", len(got), len(payload))
		}
	}
}

func BenchmarkBufferInputBytesView1KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{17}, int(generated.INPUT_MAX_BYTES))
	if err := buffer.SetInputBytes(payload); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()

	for b.Loop() {
		got, err := buffer.InputBytesView()
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(payload) {
			b.Fatalf("input length = %d, want %d", len(got), len(payload))
		}
	}
}

func BenchmarkBufferSetOutputBytes2KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{29}, int(generated.OUTPUT_MAX_BYTES))
	b.ReportAllocs()

	for b.Loop() {
		if err := buffer.SetOutputBytes(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBufferSetOutputBytesFast2KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{29}, int(generated.OUTPUT_MAX_BYTES))
	buffer.Reset()
	buffer.Initialize(1)
	b.ReportAllocs()

	for b.Loop() {
		if err := buffer.SetOutputBytesFast(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBufferOutputBytesOwned2KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{29}, int(generated.OUTPUT_MAX_BYTES))
	if err := buffer.SetOutputBytes(payload); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()

	for b.Loop() {
		got, err := buffer.OutputBytes()
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(payload) {
			b.Fatalf("output length = %d, want %d", len(got), len(payload))
		}
	}
}

func BenchmarkBufferOutputBytesView2KB(b *testing.B) {
	buffer := benchmarkBuffer(b)
	payload := bytes.Repeat([]byte{29}, int(generated.OUTPUT_MAX_BYTES))
	if err := buffer.SetOutputBytes(payload); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()

	for b.Loop() {
		got, err := buffer.OutputBytesView()
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(payload) {
			b.Fatalf("output length = %d, want %d", len(got), len(payload))
		}
	}
}

func BenchmarkBufferEpochAdd(b *testing.B) {
	buffer := benchmarkBuffer(b)
	b.ReportAllocs()

	for b.Loop() {
		if _, err := buffer.AddEpoch(generated.IDX_RUNTIME_TICK, 1); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBufferDiagnosticsText(b *testing.B) {
	buffer := benchmarkBuffer(b)
	if err := buffer.SetDiagnosticsText("runtime diagnostics are bounded and inspectable"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()

	for b.Loop() {
		if got := buffer.DiagnosticsText(); got == "" {
			b.Fatal("empty diagnostics")
		}
	}
}

func benchmarkProcessPool() *ProcessPool {
	return &ProcessPool{
		exchangeTimeout: DefaultProcessExchangeTimeout,
		allWorkers: []*processWorker{{
			testExchange: benchmarkProcessExchange{},
		}},
		bufferPool: sync.Pool{New: newPooledBuffer},
	}
}

func BenchmarkProcessPoolExecuteOwned1KB(b *testing.B) {
	pool := benchmarkProcessPool()
	request := ProcessRequest{UnitID: "runtime.bench", Input: []byte("input")}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		response, err := pool.Execute(context.Background(), request)
		if err != nil || len(response.Output) != 1024 {
			b.Fatalf("Execute() output=%d err=%v", len(response.Output), err)
		}
	}
}

func BenchmarkProcessPoolExecuteInto1KB(b *testing.B) {
	pool := benchmarkProcessPool()
	request := ProcessRequest{UnitID: "runtime.bench", Input: []byte("input")}
	dst := make([]byte, generated.OUTPUT_MAX_BYTES)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		response, err := pool.ExecuteInto(context.Background(), request, dst)
		if err != nil || len(response.Output) != 1024 {
			b.Fatalf("ExecuteInto() output=%d err=%v", len(response.Output), err)
		}
	}
}

func BenchmarkRuntimeNativeGPUDescriptorValidate(b *testing.B) {
	descriptor := RuntimeNativeGPUDescriptor{
		ID:         "camera.frame.42",
		Kind:       RuntimeNativeGPUKindTexture,
		Platform:   RuntimeNativeGPUPlatformAppleIOSurface,
		Width:      1920,
		Height:     1080,
		Format:     "bgra8",
		SchemaName: "media/v1/frame.capnp",
		Producer:   "camera.plugin",
		Fallback:   RuntimeNativeGPUFallbackCopyToWebGPU,
	}
	b.ReportAllocs()

	for b.Loop() {
		if err := descriptor.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBufferReadFrameAllocCopy4KB(b *testing.B) {
	frame := makeRuntimeBufferFrame()
	dst := make([]byte, generated.BUFFER_TOTAL_BYTES)
	reader := bytes.NewReader(frame)
	b.ReportAllocs()

	for b.Loop() {
		reader.Reset(frame)
		updated, err := readFrame(reader)
		if err != nil {
			b.Fatal(err)
		}
		copy(dst, updated)
	}
}

func BenchmarkBufferReadFrameInto4KB(b *testing.B) {
	frame := makeRuntimeBufferFrame()
	dst := make([]byte, generated.BUFFER_TOTAL_BYTES)
	reader := bytes.NewReader(frame)
	b.ReportAllocs()

	for b.Loop() {
		reader.Reset(frame)
		if err := readFrameInto(reader, dst); err != nil {
			b.Fatal(err)
		}
	}
}

func makeRuntimeBufferFrame() []byte {
	frame := make([]byte, 4+generated.BUFFER_TOTAL_BYTES)
	binary.LittleEndian.PutUint32(frame[:4], generated.BUFFER_TOTAL_BYTES)
	for index := 4; index < len(frame); index++ {
		frame[index] = byte(index)
	}
	return frame
}

func makeContendedSelectionPool(workerCount, idleIdx int) (*ProcessPool, func()) {
	workers := make([]*processWorker, workerCount)
	for i := range workers {
		workers[i] = &processWorker{index: i, testExchange: benchmarkProcessExchange{}}
	}
	pool := &ProcessPool{
		exchangeTimeout: DefaultProcessExchangeTimeout,
		allWorkers:      workers,
		bufferPool:      sync.Pool{New: newPooledBuffer},
	}
	for i := range workers {
		if i == idleIdx {
			continue
		}
		workers[i].mu.Lock()
		if workerCount <= 64 {
			pool.busyMask.Or(uint64(1) << uint(i))
		}
	}
	cleanup := func() {
		for i := range workers {
			if i == idleIdx {
				continue
			}
			if workerCount <= 64 {
				pool.busyMask.And(^(uint64(1) << uint(i)))
			}
			workers[i].mu.Unlock()
		}
	}
	return pool, cleanup
}

// benchmarkLinearSelect reproduces the pre-busyMask linear TryLock scan on the
// same pool fixture so before/after comparisons run in one benchmark session.
func benchmarkLinearSelect(p *ProcessPool, preferredIndex int) int {
	n := len(p.allWorkers)
	for offset := 0; offset < n; offset++ {
		idx := (preferredIndex + offset) % n
		if p.allWorkers[idx].mu.TryLock() {
			p.allWorkers[idx].mu.Unlock()
			return idx
		}
	}
	return -1
}

func benchmarkBusyMaskSelect(p *ProcessPool, preferredIndex int) int {
	validMask := poolValidMask(len(p.allWorkers))
	idle := (^p.busyMask.Load()) & validMask
	for idle != 0 {
		idx := nextIdleBitFrom(idle, preferredIndex)
		idle &^= uint64(1) << uint(idx)
		if p.allWorkers[idx].mu.TryLock() {
			bit := uint64(1) << uint(idx)
			p.busyMask.Or(bit)
			p.allWorkers[idx].mu.Unlock()
			p.busyMask.And(^bit)
			return idx
		}
	}
	return -1
}

func BenchmarkProcessPoolSelectContended16_Linear(b *testing.B) {
	pool, cleanup := makeContendedSelectionPool(16, 15)
	defer cleanup()
	b.ReportAllocs()
	for b.Loop() {
		if got := benchmarkLinearSelect(pool, 0); got != 15 {
			b.Fatalf("got %d want 15", got)
		}
	}
}

func BenchmarkProcessPoolSelectContended16_BusyMask(b *testing.B) {
	pool, cleanup := makeContendedSelectionPool(16, 15)
	defer cleanup()
	b.ReportAllocs()
	for b.Loop() {
		if got := benchmarkBusyMaskSelect(pool, 0); got != 15 {
			b.Fatalf("got %d want 15", got)
		}
	}
}

func BenchmarkProcessPoolSelectContended64_Linear(b *testing.B) {
	pool, cleanup := makeContendedSelectionPool(64, 63)
	defer cleanup()
	b.ReportAllocs()
	for b.Loop() {
		if got := benchmarkLinearSelect(pool, 0); got != 63 {
			b.Fatalf("got %d want 63", got)
		}
	}
}

func BenchmarkProcessPoolSelectContended64_BusyMask(b *testing.B) {
	pool, cleanup := makeContendedSelectionPool(64, 63)
	defer cleanup()
	b.ReportAllocs()
	for b.Loop() {
		if got := benchmarkBusyMaskSelect(pool, 0); got != 63 {
			b.Fatalf("got %d want 63", got)
		}
	}
}

func BenchmarkProcessPoolSelectContended64_Parallel_Linear(b *testing.B) {
	pool, cleanup := makeContendedSelectionPool(64, 63)
	defer cleanup()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = benchmarkLinearSelect(pool, 0)
		}
	})
}

func BenchmarkProcessPoolSelectContended64_Parallel_BusyMask(b *testing.B) {
	pool, cleanup := makeContendedSelectionPool(64, 63)
	defer cleanup()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = benchmarkBusyMaskSelect(pool, 0)
		}
	})
}

func BenchmarkDispatchDecideLocalityTiers(b *testing.B) {
	descriptors := make([]DispatchLaneDescriptor, 32)
	stats := make([]DispatchLaneStats, 32)
	for i := range descriptors {
		descriptors[i] = DispatchLaneDescriptor{
			LaneID:         uint16(i),
			UnitClassMask:  1,
			Jurisdiction:   0,
			MaxConcurrency: 4,
		}
		stats[i] = DispatchLaneStats{
			EwmaNs:         uint64(1_000 + i*100),
			MaxConcurrency: 4,
			LastTickSeen:   100,
		}
	}
	req := DispatchRequest{RequiredClassMask: 1, Jurisdiction: 0, DeadlineNs: 50_000}
	tiers := []uint64{0x0000_000F, 0x0000_00F0, ^uint64(0)}
	b.ReportAllocs()
	for b.Loop() {
		lane, ok := DecideWithLocalityTiers(100, descriptors, stats, req, tiers)
		if !ok || lane != 0 {
			b.Fatalf("got lane=%d ok=%v", lane, ok)
		}
	}
}
