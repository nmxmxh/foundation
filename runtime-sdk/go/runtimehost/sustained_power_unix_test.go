//go:build (linux || darwin) && sustained

package runtimehost

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/runtime-sdk/go/runtimehost/generated"
)

const sustainedHelperEnv = "OVRT_SUSTAINED_HELPER"

type sustainedSummary struct {
	Count int     `json:"count"`
	P50Ms float64 `json:"p50Ms"`
	P95Ms float64 `json:"p95Ms"`
	P99Ms float64 `json:"p99Ms"`
	MaxMs float64 `json:"maxMs"`
	OpsS  float64 `json:"opsPerSec,omitempty"`
}

type workerSweepRow struct {
	Workers    int              `json:"workers"`
	DurationMs int64            `json:"durationMs"`
	Ops        int64            `json:"ops"`
	Throughput float64          `json:"opsPerSec"`
	ScaleEff   float64          `json:"scalingEfficiency"`
	Latency    sustainedSummary `json:"latency"`
}

type spinModeRow struct {
	Mode              string           `json:"mode"`
	SpinIterations    int              `json:"spinIterations"`
	PoolThroughput    float64          `json:"poolOpsPerSec"`
	ColocatedDispatch sustainedSummary `json:"colocatedDispatchLatency"`
}

type recoveryRow struct {
	GapMs       int64            `json:"gapMs"`
	L3ProbeMs   sustainedSummary `json:"l3ProbeMs"`
	RatioToRest float64          `json:"ratioToRestedP50"`
}

type mimickedRunRow struct {
	Strategy    string  `json:"strategy"`
	CompletedMs float64 `json:"completedMs"`
	AvgClockGHz float64 `json:"avgClockGHz"`
	ThrottlePct float64 `json:"throttlePct"`
}

type sustainedReport struct {
	MeasuredAt     string           `json:"measuredAt"`
	Rounds         int32            `json:"calibratedRounds"`
	GOOS           string           `json:"goos"`
	GOARCH         string           `json:"goarch"`
	NumCPU         int              `json:"numCPU"`
	RangesMs       []int64          `json:"rangesMs"`
	DurationRamp   []workerSweepRow `json:"durationRamp"`
	WorkerKnee     []workerSweepRow `json:"workerKnee"`
	EntropyZero    sustainedSummary `json:"entropyZero"`
	EntropyPRNG    sustainedSummary `json:"entropyPRNG"`
	SpinVsPark     []spinModeRow    `json:"spinVsPark"`
	RestedL3Ms     sustainedSummary `json:"restedL3Ms"`
	RecoveryTail   []recoveryRow    `json:"recoveryTail"`
	MimickedSystem []mimickedRunRow `json:"mimickedPowerProfile"`
}

// TestSustainedComputeKernel runs a tunable compute worker over shm-epoch.
func TestSustainedComputeKernel(t *testing.T) {
	if os.Getenv(sustainedHelperEnv) != "1" {
		t.Skip("sustained helper runs only inside parent pool tests")
	}
	path := strings.TrimSpace(os.Getenv("OVRT_SHM_PATH"))
	if path == "" {
		t.Fatal("OVRT_SHM_PATH is required")
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open shm: %v", err)
	}
	defer func() { _ = file.Close() }()

	raw, err := syscall.Mmap(int(file.Fd()), 0, int(generated.BUFFER_TOTAL_BYTES),
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		t.Fatalf("mmap: %v", err)
	}
	runSustainedHelperLoop(t, raw)
}

func runSustainedHelperLoop(t *testing.T, raw []byte) {
	t.Helper()
	inputSlot, err := epochSlot(raw, generated.IDX_INPUT_WRITTEN)
	if err != nil {
		t.Fatalf("input slot: %v", err)
	}
	outputSlot, err := epochSlot(raw, generated.IDX_OUTPUT_WRITTEN)
	if err != nil {
		t.Fatalf("output slot: %v", err)
	}
	l3Scratch := make([]uint64, 2*1024*1024) // 16 MiB per worker
	for i := range l3Scratch {
		l3Scratch[i] = uint64(i)*0x9e3779b97f4a7c15 + 1
	}
	buffer := make([]byte, generated.BUFFER_TOTAL_BYTES)
	// Park on the host's stdin doorbell, as the Rust kernel does. Without it a
	// parked wait wakes only on epochFallbackWake (5 ms). The 2026-12-08 run
	// had no doorbell and recorded a flat 5.6 ms per call at every worker count.
	doorbell := watchStdinDoorbell()
	policy := epochWaitPolicy{spinIterations: 0, timeout: 15 * time.Second}
	inputSeen := observeEpoch(inputSlot)
	if readySlot, slotErr := epochSlot(raw, generated.IDX_KERNEL_READY); slotErr == nil {
		publishEpoch(readySlot)
	}

	for {
		if _, werr := waitForEpochChange(inputSlot, inputSeen, policy, func() bool { return true }, doorbell); werr != nil {
			if errors.Is(werr, errEpochPeerLost) {
				return
			}
			continue
		}
		if !stabilizeShmSnapshot(raw, inputSlot, buffer) {
			continue
		}
		inputSeen = serveSustainedFrame(raw, buffer, l3Scratch, inputSlot, outputSlot)
	}
}

// watchStdinDoorbell turns host doorbell bytes into a level signal.
// The channel closes when the host closes stdin.
func watchStdinDoorbell() <-chan struct{} {
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		buf := make([]byte, 64)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				return
			}
			if n == 0 {
				continue
			}
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}()
	return ch
}

func stabilizeShmSnapshot(raw []byte, inputSlot *uint32, dst []byte) bool {
	for attempt := 0; attempt < 16; attempt++ {
		before := observeEpoch(inputSlot)
		copy(dst, raw)
		after := observeEpoch(inputSlot)
		if before == after && before != 0 {
			return true
		}
		time.Sleep(100 * time.Microsecond)
	}
	return false
}

func serveSustainedFrame(
	raw, buffer []byte,
	l3Scratch []uint64,
	inputSlot, outputSlot *uint32,
) uint32 {
	buf, err := NewBuffer(buffer)
	if err != nil {
		return observeEpoch(inputSlot)
	}
	input, _ := buf.InputBytes()
	rounds, _ := buf.HeaderInt(generated.INT_IDX_MODULE_VERSION)
	ctxHash, _ := buf.HeaderInt(generated.INT_IDX_CONTEXT_HASH)
	if rounds <= 0 {
		rounds = 1
	}

	var digest uint64
	computeStart := time.Now()
	if ctxHash < 0 {
		digest = executeL3Probe(l3Scratch, int(rounds))
	} else {
		digest = executeDenseMix(input, int(rounds))
	}
	computeNs := time.Since(computeStart).Nanoseconds()

	// The second word is kernel-side compute time. Probes read it, so a
	// helper wake after an idle gap does not count as recovery cost.
	var out [16]byte
	binary.LittleEndian.PutUint64(out[:8], digest)
	binary.LittleEndian.PutUint64(out[8:], uint64(computeNs))
	_ = buf.SetHeaderInt(generated.INT_IDX_STATUS_CODE, 0)
	_ = buf.SetOutputBytes(out[:])
	copy(raw[generated.OFFSET_HEADER_INTS:], buf.RawBytes()[generated.OFFSET_HEADER_INTS:])

	// Arm the input baseline before the publish, then ring the host. Like the
	// Rust kernel, the helper does not wait for the consumed ack.
	inputSeen := observeEpoch(inputSlot)
	publishEpoch(outputSlot)
	_, _ = os.Stdout.Write([]byte{1})
	return inputSeen
}

func executeDenseMix(input []byte, rounds int) uint64 {
	var acc0, acc1 uint64 = 0x243f6a8885a308d3, 0x13198a2e03707344
	f0, f1 := 1.0001, 0.9999
	for r := 0; r < rounds; r++ {
		for off := 0; off+16 <= len(input); off += 16 {
			v0 := binary.LittleEndian.Uint64(input[off : off+8])
			v1 := binary.LittleEndian.Uint64(input[off+8 : off+16])
			acc0 = (acc0 ^ v0) * 0x9e3779b97f4a7c15
			acc1 = (acc1 + v1) ^ (acc0 >> 29)
			f0 = f0*1.000001 + float64(v0&0xffff)*1e-6
			f1 = f1*0.999999 + float64(v1&0xffff)*1e-6
		}
	}
	return acc0 ^ acc1 ^ math.Float64bits(f0+f1)
}

func executeL3Probe(scratch []uint64, rounds int) uint64 {
	n := uint64(len(scratch))
	idx := uint64(13)
	var acc uint64
	for step := 0; step < rounds*4096; step++ {
		idx = (idx + 997) % n
		val := scratch[idx]
		acc ^= val
		scratch[idx] = val + 1
	}
	return acc
}

func newSustainedPool(tb testing.TB, workers int, tuning EpochWaitTuning) *ProcessPool {
	tb.Helper()
	pool, err := NewProcessPool(ProcessPoolOptions{
		Command:         []string{os.Args[0], "-test.run=TestSustainedComputeKernel", "--"},
		Env:             []string{sustainedHelperEnv + "=1"},
		Workers:         workers,
		Transport:       ProcessTransportSharedMemoryEpoch,
		ExchangeTimeout: 10 * time.Second,
		EpochWaitTuning: tuning,
	})
	if err != nil {
		tb.Fatalf("NewProcessPool(%d): %v", workers, err)
	}
	return pool
}

func parseSustainedRanges() []time.Duration {
	raw := strings.TrimSpace(os.Getenv("FOUNDATION_SUSTAINED_RANGES"))
	if raw == "" {
		if os.Getenv("FOUNDATION_SUSTAINED_SOAK") == "1" {
			return []time.Duration{250 * time.Millisecond, time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}
		}
		return []time.Duration{250 * time.Millisecond, time.Second, 3 * time.Second}
	}
	var out []time.Duration
	for _, part := range strings.Split(raw, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(part))
		if err == nil && d > 0 {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return []time.Duration{250 * time.Millisecond, time.Second}
	}
	return out
}

func fillPRNGBytes(dst []byte, seed uint64) {
	state := seed
	for off := 0; off+8 <= len(dst); off += 8 {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		z ^= z >> 31
		binary.LittleEndian.PutUint64(dst[off:off+8], z)
	}
}

func summarizeDurations(samples []time.Duration, total time.Duration) sustainedSummary {
	if len(samples) == 0 {
		return sustainedSummary{}
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	q := func(frac float64) float64 {
		idx := int(math.Ceil(frac*float64(len(sorted)))) - 1
		if idx < 0 {
			idx = 0
		}
		return math.Round(float64(sorted[idx].Microseconds())) / 1000.0
	}
	ops := 0.0
	if total > 0 {
		ops = math.Round((float64(len(samples))/total.Seconds())*100) / 100
	}
	return sustainedSummary{
		Count: len(samples),
		P50Ms: q(0.50),
		P95Ms: q(0.95),
		P99Ms: q(0.99),
		MaxMs: q(1.00),
		OpsS:  ops,
	}
}

func runPoolBurst(t *testing.T, pool *ProcessPool, workers int, unitID string, payload []byte, rounds int32, window time.Duration) ([]time.Duration, time.Duration) {
	t.Helper()
	var mu sync.Mutex
	samples := make([]time.Duration, 0, 1024)
	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()

	started := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			req := ProcessRequest{
				UnitID:        unitID,
				Input:         payload,
				ContextHash:   int32(slot + 1),
				ModuleVersion: rounds,
			}
			local := make([]time.Duration, 0, 256)
			for ctx.Err() == nil {
				t0 := time.Now()
				if _, err := pool.Execute(context.Background(), req); err != nil {
					return
				}
				local = append(local, time.Since(t0))
			}
			mu.Lock()
			samples = append(samples, local...)
			mu.Unlock()
		}(w)
	}
	wg.Wait()
	return samples, time.Since(started)
}

func calibrateRounds(t *testing.T, pool *ProcessPool, payload []byte, target time.Duration) int32 {
	t.Helper()
	rounds := int32(200)
	for attempt := 0; attempt < 5; attempt++ {
		req := ProcessRequest{UnitID: "sustained.dense", Input: payload, ContextHash: 1, ModuleVersion: rounds}
		_, _ = pool.Execute(context.Background(), req)
		t0 := time.Now()
		if _, err := pool.Execute(context.Background(), req); err != nil {
			t.Fatalf("calibrate execute: %v", err)
		}
		elapsed := time.Since(t0)
		if elapsed >= target/2 && elapsed <= target*2 {
			break
		}
		scale := float64(target) / math.Max(float64(elapsed), float64(50*time.Microsecond))
		next := int32(math.Round(float64(rounds) * scale))
		if next < 20 {
			next = 20
		}
		if next > 50000 {
			next = 50000
		}
		rounds = next
	}
	return rounds
}

func TestSustainedPowerAndColocation(t *testing.T) {
	if os.Getenv(sustainedHelperEnv) == "1" {
		return
	}
	ranges := parseSustainedRanges()
	zeroPayload := make([]byte, generated.INPUT_MAX_BYTES)
	prngPayload := make([]byte, generated.INPUT_MAX_BYTES)
	fillPRNGBytes(prngPayload, 0x20261208)

	// 1. Duration ramp on 4 workers.
	pool4 := newSustainedPool(t, 4, EpochWaitTuning{SpinIterations: -1, MaxSleep: 50 * time.Microsecond})
	rounds := calibrateRounds(t, pool4, prngPayload, 2*time.Millisecond)
	durationRamp := make([]workerSweepRow, 0, len(ranges))
	rangeMs := make([]int64, 0, len(ranges))
	for _, d := range ranges {
		rangeMs = append(rangeMs, d.Milliseconds())
		time.Sleep(250 * time.Millisecond)
		samples, elapsed := runPoolBurst(t, pool4, 4, "sustained.dense", prngPayload, rounds, d)
		sum := summarizeDurations(samples, elapsed)
		durationRamp = append(durationRamp, workerSweepRow{
			Workers: 4, DurationMs: elapsed.Milliseconds(), Ops: int64(len(samples)),
			Throughput: sum.OpsS, ScaleEff: 1.0, Latency: sum,
		})
	}
	_ = pool4.Close()

	// 2. Worker-count power-knee sweep across P-cores and E-cores.
	workerCounts := []int{1, 2, 4, 6, 8, 12}
	workerKnee := make([]workerSweepRow, 0, len(workerCounts))
	var baseThroughput float64
	for _, w := range workerCounts {
		p := newSustainedPool(t, w, EpochWaitTuning{SpinIterations: -1, MaxSleep: 50 * time.Microsecond})
		_, _ = runPoolBurst(t, p, w, "sustained.dense", prngPayload, rounds, 150*time.Millisecond)
		samples, elapsed := runPoolBurst(t, p, w, "sustained.dense", prngPayload, rounds, 2*time.Second)
		_ = p.Close()
		sum := summarizeDurations(samples, elapsed)
		if w == 1 {
			baseThroughput = sum.OpsS
		}
		eff := 1.0
		if baseThroughput > 0 {
			eff = math.Round((sum.OpsS/(baseThroughput*float64(w)))*1000) / 1000
		}
		workerKnee = append(workerKnee, workerSweepRow{
			Workers: w, DurationMs: elapsed.Milliseconds(), Ops: int64(len(samples)),
			Throughput: sum.OpsS, ScaleEff: eff, Latency: sum,
		})
	}

	// 3. Zero vs PRNG payload comparison on sustained 4-worker pool.
	pEntropy := newSustainedPool(t, 4, EpochWaitTuning{SpinIterations: -1, MaxSleep: 50 * time.Microsecond})
	var zeroAll, prngAll []time.Duration
	var zeroTotal, prngTotal time.Duration
	for round := 0; round < 4; round++ {
		if round%2 == 0 {
			s, d := runPoolBurst(t, pEntropy, 4, "sustained.dense", zeroPayload, rounds, 400*time.Millisecond)
			zeroAll, zeroTotal = append(zeroAll, s...), zeroTotal+d
			s2, d2 := runPoolBurst(t, pEntropy, 4, "sustained.dense", prngPayload, rounds, 400*time.Millisecond)
			prngAll, prngTotal = append(prngAll, s2...), prngTotal+d2
		} else {
			s2, d2 := runPoolBurst(t, pEntropy, 4, "sustained.dense", prngPayload, rounds, 400*time.Millisecond)
			prngAll, prngTotal = append(prngAll, s2...), prngTotal+d2
			s, d := runPoolBurst(t, pEntropy, 4, "sustained.dense", zeroPayload, rounds, 400*time.Millisecond)
			zeroAll, zeroTotal = append(zeroAll, s...), zeroTotal+d
		}
	}
	_ = pEntropy.Close()

	// 4. Spin vs Park TDP interference on co-located dispatch latency.
	spinModes := []spinModeRow{
		measureSpinInterference(t, "park", -1, prngPayload, rounds),
		measureSpinInterference(t, "spin-4096", 4096, prngPayload, rounds),
	}

	// 5. Recovery tail: L3 probe after 1s 8-worker dense burst.
	restedL3, recoveryTail := measureRecoveryTail(t, prngPayload, rounds)

	// 6. Mimicked B200-style power-capped GPU dispatch simulation.
	mimicked := simulateMimickedPowerProfile()

	report := sustainedReport{
		MeasuredAt:     time.Now().UTC().Format(time.RFC3339),
		Rounds:         rounds,
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		NumCPU:         runtime.NumCPU(),
		RangesMs:       rangeMs,
		DurationRamp:   durationRamp,
		WorkerKnee:     workerKnee,
		EntropyZero:    summarizeDurations(zeroAll, zeroTotal),
		EntropyPRNG:    summarizeDurations(prngAll, prngTotal),
		SpinVsPark:     spinModes,
		RestedL3Ms:     restedL3,
		RecoveryTail:   recoveryTail,
		MimickedSystem: mimicked,
	}
	writeSustainedJSON(t, report)
	if err := computeBoundViolation(workerKnee, runtime.NumCPU()); err != nil {
		t.Error(err)
	}
}

// computeBoundViolation rejects a knee sweep that is not compute-bound.
// More workers than cores cannot scale at full efficiency on CPU work.
// If they do, the latency is a wait, and every row of the report is invalid.
func computeBoundViolation(knee []workerSweepRow, cores int) error {
	for _, row := range knee {
		if row.Workers > cores && row.ScaleEff >= 0.95 {
			return fmt.Errorf("workers=%d on %d cores scaled at %.3f efficiency: the harness measures a wait, not compute",
				row.Workers, cores, row.ScaleEff)
		}
	}
	return nil
}

// TestComputeBoundViolationRejectsWaitBoundSweep pins the guard against the
// 2026-12-08 defect, where 12 workers on 8 cores scaled at 1.035.
func TestComputeBoundViolationRejectsWaitBoundSweep(t *testing.T) {
	waitBound := []workerSweepRow{{Workers: 1, ScaleEff: 1}, {Workers: 12, ScaleEff: 1.035}}
	if computeBoundViolation(waitBound, 8) == nil {
		t.Fatal("wait-bound sweep passed the guard")
	}
	computeBound := []workerSweepRow{{Workers: 1, ScaleEff: 1}, {Workers: 12, ScaleEff: 0.342}}
	if err := computeBoundViolation(computeBound, 8); err != nil {
		t.Fatalf("compute-bound sweep failed the guard: %v", err)
	}
}

func measureSpinInterference(t *testing.T, label string, spin int, payload []byte, rounds int32) spinModeRow {
	t.Helper()
	pool := newSustainedPool(t, 6, EpochWaitTuning{SpinIterations: spin, MaxSleep: 50 * time.Microsecond})
	defer func() { _ = pool.Close() }()

	descriptors, stats := buildDispatchTableFixture()
	req := DispatchRequest{RequiredClassMask: 0b01, Jurisdiction: 1, DeadlineNs: 50_000_000, AffinityKey: 7}
	var stop atomic.Bool
	dispatchSamples := make([]time.Duration, 0, 20000)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			t0 := time.Now()
			_, _ = Decide(100, descriptors[:], stats[:], req)
			dispatchSamples = append(dispatchSamples, time.Since(t0))
			runtime.Gosched()
		}
	}()

	samples, elapsed := runPoolBurst(t, pool, 6, "sustained.dense", payload, rounds, 1500*time.Millisecond)
	stop.Store(true)
	wg.Wait()
	poolSum := summarizeDurations(samples, elapsed)
	return spinModeRow{
		Mode:              label,
		SpinIterations:    spin,
		PoolThroughput:    poolSum.OpsS,
		ColocatedDispatch: summarizeDurations(dispatchSamples, elapsed),
	}
}

func buildDispatchTableFixture() (DispatchDescriptors, DispatchStats) {
	var d DispatchDescriptors
	var s DispatchStats
	for i := 0; i < 8; i++ {
		d[i] = DispatchLaneDescriptor{
			UnitClassMask: 0b11, AffinityBloom: 1 << uint(i), LaneID: uint16(i + 1),
			Jurisdiction: 1, MaxConcurrency: 8, Generation: 1,
		}
		s[i] = DispatchLaneStats{
			EwmaNs: uint64(500_000 + i*25_000), Inflight: uint32(i % 3), MaxConcurrency: 8, LastTickSeen: 99,
		}
	}
	return d, s
}

func measureRecoveryTail(t *testing.T, payload []byte, rounds int32) (sustainedSummary, []recoveryRow) {
	t.Helper()
	pBurst := newSustainedPool(t, 8, EpochWaitTuning{SpinIterations: -1, MaxSleep: 50 * time.Microsecond})
	pProbe := newSustainedPool(t, 1, EpochWaitTuning{SpinIterations: -1, MaxSleep: 50 * time.Microsecond})
	defer func() {
		_ = pBurst.Close()
		_ = pProbe.Close()
	}()

	time.Sleep(300 * time.Millisecond)
	restedSamples := make([]time.Duration, 0, 12)
	for i := 0; i < 12; i++ {
		restedSamples = append(restedSamples, runL3Probe(t, pProbe))
	}
	rested := summarizeDurations(restedSamples, time.Second)

	gaps := []int64{0, 20, 50, 100, 200}
	rows := make([]recoveryRow, 0, len(gaps))
	for _, gap := range gaps {
		gapSamples := make([]time.Duration, 0, 3)
		for rep := 0; rep < 3; rep++ {
			_, _ = runPoolBurst(t, pBurst, 8, "sustained.dense", payload, rounds, time.Second)
			if gap > 0 {
				time.Sleep(time.Duration(gap) * time.Millisecond)
			}
			gapSamples = append(gapSamples, runL3Probe(t, pProbe))
			time.Sleep(250 * time.Millisecond)
		}
		sum := summarizeDurations(gapSamples, time.Second)
		ratio := 1.0
		if rested.P50Ms > 0 {
			ratio = math.Round((sum.P50Ms/rested.P50Ms)*1000) / 1000
		}
		rows = append(rows, recoveryRow{GapMs: gap, L3ProbeMs: sum, RatioToRest: ratio})
	}
	return rested, rows
}

// runL3Probe returns the probe's kernel-side compute time, not its round trip.
func runL3Probe(t *testing.T, pool *ProcessPool) time.Duration {
	t.Helper()
	resp, err := pool.Execute(context.Background(), ProcessRequest{UnitID: "sustained.l3", ContextHash: -1, ModuleVersion: 8})
	if err != nil {
		t.Fatalf("l3 probe: %v", err)
	}
	if len(resp.Output) < 16 {
		t.Fatalf("l3 probe output is %d bytes, want 16", len(resp.Output))
	}
	return time.Duration(binary.LittleEndian.Uint64(resp.Output[8:16]))
}

// simulateMimickedPowerProfile models a 2-stage power-capped GPU (40ms knee,
// 100ms recovery tail) to compare serial vs heterogeneous SM co-scheduling.
//
// NOTE: This is a model, not a measurement. Its constants decide its output.
// Do not cite it as evidence for a scheduling change.
func simulateMimickedPowerProfile() []mimickedRunRow {
	type kernelJob struct {
		baseMs         float64
		powerWatts     float64
		clockSensitive float64
	}
	mma := kernelJob{baseMs: 120.0, powerWatts: 820.0, clockSensitive: 1.0}
	gemv := kernelJob{baseMs: 40.0, powerWatts: 220.0, clockSensitive: 0.25}
	const tdpWatts = 750.0
	const nominalGHz = 1.95

	simClock := func(totalWatts, activeMs float64) float64 {
		if totalWatts <= tdpWatts {
			return nominalGHz
		}
		overload := (totalWatts - tdpWatts) / tdpWatts
		step := 1.0 - 0.5*overload
		if activeMs >= 40.0 {
			step = 1.0 - 1.15*overload
		}
		return math.Max(1.30, nominalGHz*step)
	}

	// Serial: MMA saturates all SMs (hits 40ms step-down), leaving depressed
	// clock for GEMV recovery tail.
	serialMMAMs := 0.0
	clockSum := 0.0
	steps := 0
	for remaining := mma.baseMs; remaining > 0; {
		clk := simClock(mma.powerWatts, serialMMAMs)
		dt := math.Min(5.0, remaining*(nominalGHz/clk))
		progress := dt * (clk / nominalGHz)
		remaining -= progress
		serialMMAMs += dt
		clockSum += clk
		steps++
	}
	gemvStartClk := simClock(mma.powerWatts, serialMMAMs) * 0.96 // 100ms recovery penalty
	serialGemvMs := gemv.baseMs * (1.0 + gemv.clockSensitive*(nominalGHz/gemvStartClk-1.0))

	// Co-scheduled: MMA on 75% SMs (lower power) + GEMV on 25% SMs concurrently.
	coMMAPower := mma.powerWatts * 0.78
	coMMABase := mma.baseMs * 1.12
	coMMAMs := 0.0
	coClockSum := 0.0
	coSteps := 0
	for remaining := coMMABase; remaining > 0; {
		activeWatts := coMMAPower
		if coMMAMs < gemv.baseMs {
			activeWatts += gemv.powerWatts * 0.35
		}
		clk := simClock(activeWatts, coMMAMs)
		dt := math.Min(5.0, remaining*(nominalGHz/clk))
		remaining -= dt * (clk / nominalGHz)
		coMMAMs += dt
		coClockSum += clk
		coSteps++
	}

	serialTotal := serialMMAMs + serialGemvMs
	serialAvg := clockSum / float64(steps)
	coAvg := coClockSum / float64(coSteps)
	return []mimickedRunRow{
		{
			Strategy:    "modeled-serial-mma-then-gemv",
			CompletedMs: math.Round(serialTotal*100) / 100,
			AvgClockGHz: math.Round(serialAvg*1000) / 1000,
			ThrottlePct: math.Round((1.0-serialAvg/nominalGHz)*1000) / 10,
		},
		{
			Strategy:    "modeled-coscheduled-mma-plus-gemv",
			CompletedMs: math.Round(coMMAMs*100) / 100,
			AvgClockGHz: math.Round(coAvg*1000) / 1000,
			ThrottlePct: math.Round((1.0-coAvg/nominalGHz)*1000) / 10,
		},
	}
}

func writeSustainedJSON(t *testing.T, report sustainedReport) {
	t.Helper()
	outDir := strings.TrimSpace(os.Getenv("FOUNDATION_SUSTAINED_OUT_DIR"))
	if outDir == "" {
		outDir = filepath.Join("..", "..", "..", "benchmark-results")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	outPath := filepath.Join(outDir, "go_runtimehost_sustained.json")
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if err := os.WriteFile(outPath, append(encoded, '\n'), 0o644); err != nil {
		t.Fatalf("write %s: %v", outPath, err)
	}
	t.Logf("wrote %s (ranges=%v, workers=%d rows)", outPath, report.RangesMs, len(report.WorkerKnee))
}
