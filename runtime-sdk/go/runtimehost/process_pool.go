package runtimehost

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/runtime-sdk/go/runtimehost/generated"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/logger"
	"golang.org/x/sys/cpu"
)

type ProcessRequest struct {
	UnitID        string
	Input         []byte
	ContextHash   int32
	ModuleVersion int32
}

type ProcessResponse struct {
	Output      []byte
	Diagnostics string
	StatusCode  int32
	OutputEpoch int32
}

type ProcessTransportMode string

const (
	ProcessTransportAuto         ProcessTransportMode = "auto"
	ProcessTransportFFI          ProcessTransportMode = "ffi"
	ProcessTransportStdio        ProcessTransportMode = "stdio"
	ProcessTransportSharedMemory ProcessTransportMode = "shm"

	// ProcessTransportSharedMemoryEpoch is shm with the pipe removed from the
	// hot path: the crossing is a store to a shared epoch slot rather than a
	// frame write and a blocking read.
	//
	// Opt-in, and never chosen by ProcessTransportAuto. It is the faster lane
	// and the newer protocol, and a transport that silently upgrades itself
	// would move every pool onto it at once. Ask for it per pool, soak it, then
	// change the default deliberately.
	ProcessTransportSharedMemoryEpoch ProcessTransportMode = "shm-epoch"
)

type ProcessPoolOptions struct {
	Command         []string
	Env             []string
	Dir             string
	Workers         int
	Logger          logger.Logger
	Transport       ProcessTransportMode
	SharedMemoryDir string
	// ExchangeTimeout bounds every exchange with an internal deadline and is
	// the only signal that terminates a worker. Caller contexts never do:
	// their cancellation abandons the in-flight exchange instead, because a
	// disconnecting client must not respawn a healthy worker. Zero takes
	// DefaultProcessExchangeTimeout.
	ExchangeTimeout time.Duration

	// ArenaBytes requests a shared data-plane arena per worker.
	//
	// Zero means no arena, which is the right default: most units exchange
	// control-sized payloads and an arena would be unused address space. Set it
	// for units that carry bulk data — an embedding matrix, a columnar batch —
	// which otherwise cannot cross the 1 KiB control payload at all. Clamped to
	// the tiers in runtime_shared_arena.capnp.
	//
	// Requires the shared-memory transport: the arena is a second mapping beside
	// the control buffer, so a stdio worker has nowhere to put it.
	ArenaBytes uint32

	// WarmupUnitID names the unit invoked once per worker at startup, purely to
	// fault the child in. Empty uses DefaultWarmupUnitID.
	//
	// A freshly spawned kernel has none of its executable pages resident, so the
	// first exchange pays a page fault for every page of code it runs through —
	// measured as a 17x penalty on the first round trip, landing on whichever
	// caller happens to arrive first. warmMapping handles the host's own
	// mappings, but the child is a separate address space and only an exchange
	// reaches it.
	//
	// The unit does not have to exist, which is why this needs no configuration
	// to be useful: an unknown id still carries the child through frame
	// decoding, buffer validation, dispatch lookup and the reply, and a kernel
	// answers it with an in-band status code rather than an error, because a
	// client can send any id at runtime and the protocol has always required
	// that. Naming a real unit additionally warms that unit's own code, which is
	// worth doing for a pool that serves one hot unit.
	WarmupUnitID string

	// EpochWaitTuning shapes how a shm-epoch worker waits. Ignored by every
	// other transport.
	EpochWaitTuning EpochWaitTuning
}

// EpochWaitTuning sets the spin and park behaviour of the epoch doorbell.
//
// This is not a micro-optimisation knob; it decides whether the transport is
// faster or slower than the pipe it replaces, and the answer depends entirely
// on how long your kernel takes to answer.
//
// A waiter spins for SpinIterations, then parks on the peer's doorbell (a
// pipe byte) with a periodic fallback wake. When the kernel answers inside the
// spin budget the reply is caught immediately and there is no syscall at all —
// measured 3x faster than the pipe for a microsecond-scale unit. When the
// kernel is busy for far longer, the spin is wasted work that competes with
// other goroutines for the same cores.
//
// Reach for these knobs when:
//
//   - the kernel answers in microseconds and the pool is latency-critical:
//     raise SpinIterations to widen the window the spin catches.
//   - the kernel computes for milliseconds and cores are contended: set
//     SpinIterations to -1, since the spin will never catch that reply and is
//     pure waste. Measured 2026-12-10 on 6 workers with a 2 ms kernel: a
//     4096-iteration spin cut a co-located goroutine loop by 52-71% and pool
//     throughput by 5-11% (see foundation_benchmarks.md).
//
// Measure before and after. The crossover is a property of your kernel's
// service time, and BenchmarkTransportServiceTimeSweep sweeps it directly.
type EpochWaitTuning struct {
	// SpinIterations is the busy phase before the park. Zero takes the
	// default; negative disables spinning entirely.
	SpinIterations int
	// MaxSleep has no effect. It capped a sleep ladder that the doorbell
	// park replaced on 2026-08-22. The field stays for source compatibility.
	MaxSleep time.Duration
}

type ProcessPool struct {
	logger          logger.Logger
	bufferPool      sync.Pool
	allWorkers      []*processWorker
	exchangeTimeout time.Duration
	transport       ProcessTransportSupport
	_               cpu.CacheLinePad
	nextWorker      atomic.Uint32
	_               cpu.CacheLinePad
	// busyMask tracks active workers for pools of up to 64 processes.
	// Zero-value means every worker starts idle, so struct-literal test pools work automatically.
	busyMask atomic.Uint64
	_        cpu.CacheLinePad
}

type workerExchange interface {
	Exchange(context.Context, string, []byte) error
	Close() error
	Restart() error
}

type stdioExchange struct {
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

type processWorker struct {
	command []string
	env     []string
	dir     string
	index   int
	logger  logger.Logger
	mode    ProcessTransportMode
	shmDir  string
	shm     *sharedMemorySegment

	// arenaBytes is zero when this worker has no data plane.
	arenaBytes uint32
	arenaShm   *sharedMemorySegment
	arena      *Arena

	// warmupUnitID and warmupTimeout bound the throwaway exchange at startup.
	warmupUnitID  string
	warmupTimeout time.Duration

	// epochTuning shapes the doorbell wait. Only the epoch transport reads it.
	epochTuning EpochWaitTuning

	doorbellCh chan struct{}

	// childRunning is the death detection the epoch transport cannot get from
	// its doorbell. Under stdio and shm a dead kernel closes stdout and the
	// blocking read fails; with no read in the hot path, a dead kernel and a
	// slow one produce the same silent slot. A supervisor goroutine reaps the
	// child and clears this, which is the only signal that distinguishes them
	// for a SIGKILL — no in-band epoch can be written by a process that is
	// already gone.
	childRunning atomic.Bool

	// busy clears when the calling goroutine returns. After an abandoned
	// exchange that can precede the kernel finishing its work; selection
	// correctness comes from mu, never from this flag. Diagnostics only.
	busy   atomic.Bool
	health sync.RWMutex

	// settling closes when the latest abandoned exchange has ended. Until
	// then the kernel can still write the worker's arena.
	settling atomic.Pointer[chan struct{}]

	restartCount uint32
	lastError    string
	lastStarted  time.Time
	lastSuccess  time.Time
	lastFailure  time.Time

	mu           sync.Mutex
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdout       *bufio.Reader
	testExchange workerExchange

	exchangeLoopMu   sync.Mutex
	exchangeRequests chan exchangeRequest
	exchangeStop     chan struct{}
	exchangeLoopDone chan struct{}
}

type exchangeRequest struct {
	ctx     context.Context
	unitID  string
	buffer  []byte
	results chan error
}

var errWorkerBusy = errors.New("process worker busy")

// ErrExchangeAbandoned reports that the caller's context ended while its
// exchange was still in flight. The worker stays healthy and the detached
// supervisor in superviseAbandoned settles the in-flight work; callers use
// errors.Is to distinguish abandonment from a real exchange failure.
var ErrExchangeAbandoned = errors.New("native runtime exchange abandoned")

// abandonedError pairs ErrExchangeAbandoned with the caller's own context
// error, so both classify through one errors.Is chain.
type abandonedError struct{ cause error }

func (e *abandonedError) Error() string {
	if e == nil || e.cause == nil {
		return ErrExchangeAbandoned.Error()
	}
	return fmt.Sprintf("%v: %v", ErrExchangeAbandoned, e.cause)
}

func (e *abandonedError) Unwrap() []error { return []error{ErrExchangeAbandoned, e.cause} }

// resultChanPool recycles per-request completion channels. A channel serves
// exactly one request: the exchange loop sends once and exactly one receiver,
// the waiter or the abandonment supervisor, drains it before recycling. That
// pairing is why an abandoned exchange can never hand its result to a later
// caller, which the old shared results channel could not guarantee.
var resultChanPool = sync.Pool{
	New: func() any { return make(chan error, 1) },
}

func exchangeResultChan() chan error {
	return resultChanPool.Get().(chan error)
}

// recycleResultChan returns a completion channel after draining any value the
// receiver never claimed.
//
// Only capacity-one channels re-enter the pool. The pool is process-global, so
// one foreign channel poisons every worker: an unbuffered one parks the
// exchange loop on its send until a receiver that has already given up shows
// up, which surfaces as a hung exchange nowhere near its cause. Dropping the
// odd channel to the collector costs one allocation.
func recycleResultChan(ch chan error) {
	if ch == nil || cap(ch) != 1 {
		return
	}
	select {
	case <-ch:
	default:
	}
	resultChanPool.Put(ch)
}

func NewProcessPool(opts ProcessPoolOptions) (*ProcessPool, error) {
	if len(opts.Command) == 0 || strings.TrimSpace(opts.Command[0]) == "" {
		return nil, errors.New("native runtime command is required")
	}
	if opts.Workers <= 0 {
		opts.Workers = defaultProcessWorkerCount(runtime.NumCPU())
	}
	if opts.Logger == nil {
		opts.Logger, _ = logger.NewDefault()
	}
	opts.Logger = opts.Logger.With("component", "runtime_process_pool")
	if opts.ExchangeTimeout <= 0 {
		opts.ExchangeTimeout = DefaultProcessExchangeTimeout
	}
	transportSupport, err := ResolveProcessTransportSupport(opts.Transport, opts.SharedMemoryDir)
	if err != nil {
		return nil, err
	}

	pool := &ProcessPool{
		logger:          opts.Logger,
		exchangeTimeout: opts.ExchangeTimeout,
		transport:       transportSupport,
		bufferPool:      sync.Pool{New: newPooledBuffer},
	}
	if transportSupport.Fallback {
		opts.Logger.Warn("native runtime transport fallback enabled", "reason", transportSupport.Reason)
	}
	for index := 0; index < opts.Workers; index++ {
		worker := &processWorker{
			command:    append([]string(nil), opts.Command...),
			env:        append([]string(nil), opts.Env...),
			dir:        strings.TrimSpace(opts.Dir),
			index:      index + 1,
			logger:     opts.Logger.With("worker_index", index+1),
			mode:       transportSupport.Resolved,
			shmDir:     strings.TrimSpace(opts.SharedMemoryDir),
			arenaBytes: normalizeArenaBytes(opts.ArenaBytes),

			warmupUnitID: strings.TrimSpace(opts.WarmupUnitID),
			// The exchange timeout, not a shorter one. A cold child is the
			// slowest it will ever be, so a tighter bound here would time out
			// exactly the case this exists to fix.
			warmupTimeout: opts.ExchangeTimeout,
			epochTuning:   opts.EpochWaitTuning,
		}
		if err := worker.start(); err != nil {
			_ = pool.Close()
			return nil, err
		}
		pool.allWorkers = append(pool.allWorkers, worker)
	}
	return pool, nil
}

func (p *ProcessPool) Execute(ctx context.Context, req ProcessRequest) (ProcessResponse, error) {
	return p.execute(ctx, req, nil)
}

// ExecuteInto executes a runtime unit and copies the active output into dst.
// The returned Output aliases dst and remains owned by the caller. Execute
// remains the compatibility API for callers that need a newly owned slice.
func (p *ProcessPool) ExecuteInto(ctx context.Context, req ProcessRequest, dst []byte) (ProcessResponse, error) {
	if dst == nil {
		return ProcessResponse{}, errors.New("process output destination is required")
	}
	return p.execute(ctx, req, dst)
}

// ExecuteOnWorker runs a request on one specific worker.
//
// Required whenever the request references that worker's arena. The pool
// otherwise picks a worker by availability, so a caller that staged a batch into
// worker 0's arena and then executed through the pool would, half the time, run
// on a worker whose arena is empty — the descriptors read back as FREE and the
// call fails. Staging and execution must name the same worker.
func (p *ProcessPool) ExecuteOnWorker(ctx context.Context, index int, req ProcessRequest) (ProcessResponse, error) {
	if p == nil {
		return ProcessResponse{}, errors.New("process pool is nil")
	}
	if index < 0 || index >= len(p.allWorkers) {
		return ProcessResponse{}, fmt.Errorf("worker index %d out of range (%d workers)", index, len(p.allWorkers))
	}
	return p.execute(ctx, req, nil, p.allWorkers[index])
}

func (p *ProcessPool) execute(ctx context.Context, req ProcessRequest, dst []byte, pinned ...*processWorker) (ProcessResponse, error) {
	if p == nil {
		return ProcessResponse{}, errors.New("process pool is nil")
	}
	if strings.TrimSpace(req.UnitID) == "" {
		return ProcessResponse{}, errors.New("unit id is required")
	}
	// The caller's context is passed through untouched: it decides when this
	// caller gives up, never whether the worker lives. The exchange budget is
	// applied as an internal deadline in executeOnSelectedWorker.
	if ctx == nil {
		ctx = context.Background()
	}

	buffer, _ := p.bufferPool.Get().(*Buffer)
	if buffer == nil {
		return ProcessResponse{}, errors.New("process runtime buffer pool is not initialized")
	}
	raw := buffer.RawBytes()
	recycleBuffer := true
	defer func() {
		if !recycleBuffer {
			return
		}
		p.bufferPool.Put(buffer)
	}()
	buffer.Reset()
	buffer.Initialize(req.ModuleVersion)
	if err := buffer.SetHeaderInt(generated.INT_IDX_CONTEXT_HASH, req.ContextHash); err != nil {
		return ProcessResponse{}, err
	}
	if err := buffer.SetInputBytesFast(req.Input); err != nil {
		return ProcessResponse{}, err
	}
	if _, err := buffer.AddEpoch(generated.IDX_INPUT_WRITTEN, 1); err != nil {
		return ProcessResponse{}, err
	}

	if err := p.executeOnSelectedWorker(ctx, req, raw, pinned...); err != nil {
		// An abandoned exchange may still be writing this buffer inside the
		// exchange loop. Recycling it would hand live memory to the next
		// caller, so the buffer is dropped to the collector instead. One
		// control buffer per client disconnect is cheaper than a respawned
		// worker or a corrupted pool.
		recycleBuffer = !errors.Is(err, ErrExchangeAbandoned)
		return ProcessResponse{}, err
	}

	statusCode, err := buffer.HeaderInt(generated.INT_IDX_STATUS_CODE)
	if err != nil {
		return ProcessResponse{}, err
	}
	output, err := buffer.OutputBytesView()
	if err != nil {
		return ProcessResponse{}, err
	}

	ownedOutput := dst
	if ownedOutput == nil {
		ownedOutput = make([]byte, len(output))
	} else if len(ownedOutput) < len(output) {
		return ProcessResponse{}, fmt.Errorf("process output destination too small: %d < %d", len(ownedOutput), len(output))
	}
	ownedOutput = ownedOutput[:len(output)]
	copy(ownedOutput, output)
	response := ProcessResponse{
		Output:      ownedOutput,
		Diagnostics: strings.TrimSpace(buffer.DiagnosticsText()),
		StatusCode:  statusCode,
		OutputEpoch: buffer.LoadEpoch(generated.IDX_OUTPUT_WRITTEN),
	}
	_, _ = buffer.AddEpoch(generated.IDX_OUTPUT_CONSUMED, 1)

	if statusCode != 0 {
		if response.Diagnostics == "" {
			response.Diagnostics = "native runtime returned non-zero status"
		}
		return response, errors.New(response.Diagnostics)
	}
	return response, nil
}

func (p *ProcessPool) Diagnostics() ProcessPoolDiagnostics {
	if p == nil {
		return ProcessPoolDiagnostics{}
	}
	workers := make([]ProcessWorkerSnapshot, 0, len(p.allWorkers))
	for _, worker := range p.allWorkers {
		workers = append(workers, worker.snapshot())
	}
	return ProcessPoolDiagnostics{
		Transport:         p.transport,
		ExchangeTimeoutMS: int64(p.exchangeTimeout / time.Millisecond),
		Workers:           workers,
	}
}

func (p *ProcessPool) executeOnSelectedWorker(ctx context.Context, req ProcessRequest, buffer []byte, pinned ...*processWorker) error {
	workerCount := len(p.allWorkers)
	if workerCount == 0 {
		return errors.New("process pool has no workers")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// One deadline covers selection, the attempt, and any retry, so a caller
	// never waits longer than the configured exchange budget for this call.
	deadline := p.internalDeadline()
	// A pinned worker bypasses selection entirely: the request references that
	// worker's arena, so any other worker would read an empty one.
	if len(pinned) > 0 && pinned[0] != nil {
		pinIdx := -1
		if workerCount <= 64 && pinned[0].index >= 0 && pinned[0].index < workerCount && p.allWorkers[pinned[0].index] == pinned[0] {
			pinIdx = pinned[0].index
		}
		return pinned[0].executeWithMask(ctx, req.UnitID, buffer, deadline, &p.busyMask, pinIdx)
	}

	preferredIndex := p.preferredWorkerIndex(req.ContextHash)
	if workerCount <= 64 {
		validMask := poolValidMask(workerCount)
		idle := (^p.busyMask.Load()) & validMask
		for idle != 0 {
			index := nextIdleBitFrom(idle, preferredIndex)
			idle &^= uint64(1) << uint(index)
			err := p.allWorkers[index].tryExecuteWithMask(ctx, req.UnitID, buffer, deadline, &p.busyMask, index)
			switch {
			case err == nil:
				return nil
			case errors.Is(err, errWorkerBusy):
				continue
			default:
				return err
			}
		}
		return p.allWorkers[preferredIndex].executeWithMask(ctx, req.UnitID, buffer, deadline, &p.busyMask, preferredIndex)
	}

	for offset := 0; offset < workerCount; offset++ {
		index := (preferredIndex + offset) % workerCount
		err := p.allWorkers[index].tryExecute(ctx, req.UnitID, buffer, deadline)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errWorkerBusy):
			continue
		default:
			return err
		}
	}
	return p.allWorkers[preferredIndex].execute(ctx, req.UnitID, buffer, deadline)
}

func poolValidMask(workerCount int) uint64 {
	if workerCount >= 64 {
		return ^uint64(0)
	}
	if workerCount <= 0 {
		return 0
	}
	return (uint64(1) << uint(workerCount)) - 1
}

// nextIdleBitFrom returns the lowest set bit index at or above start, wrapping
// back to bit 0 when no upper bits are set.
func nextIdleBitFrom(mask uint64, start int) int {
	if upper := mask >> uint(start); upper != 0 {
		return start + bits.TrailingZeros64(upper)
	}
	return bits.TrailingZeros64(mask)
}

// internalDeadline returns when an exchange started now must terminate. Zero
// means unbounded, which only an explicitly misconfigured pool produces; New
// applies DefaultProcessExchangeTimeout to non-positive values.
func (p *ProcessPool) internalDeadline() time.Time {
	if p.exchangeTimeout <= 0 {
		return time.Time{}
	}
	return time.Now().Add(p.exchangeTimeout)
}

func (p *ProcessPool) preferredWorkerIndex(contextHash int32) int {
	if len(p.allWorkers) == 0 {
		return 0
	}
	if contextHash != 0 {
		hash := int(contextHash)
		if hash < 0 {
			hash = -hash
		}
		return hash % len(p.allWorkers)
	}
	return int(p.nextWorker.Add(1)-1) % len(p.allWorkers)
}

func (p *ProcessPool) Close() error {
	if p == nil {
		return nil
	}
	var firstErr error
	for _, worker := range p.allWorkers {
		if err := worker.close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (w *processWorker) start() error {
	w.mu.Lock()
	for range 1 { // dummy loop for defer alternative if needed, but here we just lock/unlock
	}
	defer w.mu.Unlock()
	return w.startLocked()
}

func (w *processWorker) startLocked() error {
	if w.testExchange != nil {
		return nil
	}
	if w.cmd != nil {
		return nil
	}
	env := append([]string(nil), w.env...)
	env = append(env, "OVRT_RUNTIME_TRANSPORT="+string(w.mode))
	if w.mode == ProcessTransportSharedMemory || w.mode == ProcessTransportSharedMemoryEpoch {
		if w.shm == nil {
			segment, err := newSharedMemorySegment(w.shmDir, int(generated.BUFFER_TOTAL_BYTES))
			if err != nil {
				return err
			}
			w.shm = segment
		}
		env = append(env, "OVRT_SHM_PATH="+w.shm.path)

		// The data-plane arena is a second, much larger mapping. Bulk payloads
		// live here; the control buffer carries only a descriptor id.
		if w.arenaBytes > 0 {
			if w.arenaShm == nil {
				// Mapped, like the control buffer and like the kernel's view of
				// it. The arena used to stage into a private buffer and publish
				// with a positional write, because the kernel read it with
				// pread and a mapped writer against a positional reader drifts.
				// Both ends map it now, so there is no second copy of the arena
				// to keep in step: a store lands in the page the kernel is
				// already reading. That removes an arena-sized staging
				// allocation per worker and a copy of everything staged on
				// every exchange.
				segment, arenaErr := newSharedMemorySegment(w.shmDir, int(w.arenaBytes))
				if arenaErr != nil {
					return fmt.Errorf("create arena segment: %w", arenaErr)
				}
				// Fault the mapping in before anyone waits on it. A fresh
				// mapping has no resident pages, so the first exchange takes a
				// page fault per page it touches — measured at ~374 us against
				// a ~22 us warm round trip, a 17x penalty paid by whichever
				// caller happens to arrive first. That is a latency spike with
				// no reproducible cause in production, and a benchmark run
				// straight after a build reads it as a regression. Paying it
				// here costs the same faults at a moment when nothing is
				// waiting. Before NewArenaOver, because the file is freshly
				// created and therefore all zeroes: writing a zero is a no-op
				// on its contents, and doing it afterwards would overwrite the
				// header this then goes on to validate.
				warmMapping(segment.raw)
				// NewArenaOver writes the header directly into the mapping, so
				// it is valid to any consumer the moment this returns. The old
				// staged arena needed an explicit publish here or the file was
				// all zeroes and a kernel opening it reported no arena at all.
				arena, arenaErr := NewArenaOver(segment.raw)
				if arenaErr != nil {
					_ = segment.Close()
					return fmt.Errorf("initialize arena: %w", arenaErr)
				}
				w.arenaShm = segment
				w.arena = arena
			}
			env = append(env, "OVRT_SHM_ARENA_PATH="+w.arenaShm.path)
		}
	}

	// #nosec G204 -- runtime worker command comes from trusted ProcessPoolOptions, never request input.
	cmd := exec.Command(w.command[0], w.command[1:]...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if w.dir != "" {
		cmd.Dir = w.dir
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	w.cmd = cmd
	w.stdin = stdin
	w.stdout = bufio.NewReader(stdoutPipe)
	w.recordStarted()
	w.childRunning.Store(true)
	go w.logStderr(stderrPipe)
	if w.mode == ProcessTransportSharedMemoryEpoch {
		w.doorbellCh = make(chan struct{}, 1)
		go w.doorbellLoop(w.stdout)

		// Only this transport reaps here. The others learn of a dead kernel
		// through their blocking read, and closeLocked owns Wait for them.
		go w.superviseChild(cmd)

		// Before anything is published, including the warm-up. See
		// waitForKernelReady: publishing into a kernel that has not taken its
		// baseline snapshot loses the exchange.
		if err := waitForKernelReady(w.shm.raw, defaultEpochWaitPolicy(w.warmupTimeout), w.childAlive, w.doorbellCh); err != nil {
			// Half-started teardown: without this, the running child, its
			// doorbell/supervisor goroutines, and the populated w.cmd all
			// survive the failure — and the non-nil cmd makes the NEXT
			// startLocked believe the worker is healthy and exchange against
			// a kernel that never became ready. closeLocked performs exactly
			// the reverse of what this function built (kill via supervisor,
			// pipes, segments, loop stop) and clears cmd so the retry is a
			// clean start rather than an exchange into a corpse.
			if cleanupErr := w.closeLocked(); cleanupErr != nil {
				return errors.Join(err, cleanupErr)
			}
			return err
		}
	}
	w.warmupLocked()
	return nil
}

// warmupLocked runs one throwaway exchange to fault the child in.
//
// Never fails the start. The worker is usable either way — a warm-up that does
// not complete has cost the caller nothing except the cold start it was meant
// to prevent — and refusing to start a pool because a page-fault optimisation
// did not land would trade a latency problem for an availability one.
//
// Routed through executeWithContext rather than the exchange directly, because
// the exchanges themselves ignore their context: a stdio Exchange blocks in
// readFrame until the child answers. A kernel that hangs on its first exchange
// would otherwise hang startup with no timeout at all, which is a worse failure
// than the one being fixed. The internal deadline bounds it and kills the
// child.
func (w *processWorker) warmupLocked() {
	unitID := w.warmupUnitID
	if unitID == "" {
		unitID = DefaultWarmupUnitID
	}
	timeout := w.warmupTimeout
	if timeout <= 0 {
		timeout = DefaultProcessExchangeTimeout
	}
	// Background on purpose: no caller context exists here, so termination
	// keys purely on the internal deadline below.
	ctx := context.Background()

	// A zeroed control buffer is a valid one: input length zero, no epochs set.
	// The reply is discarded — an unknown unit answers with a non-zero status
	// code, and that is a completed exchange, which is all this wants.
	buffer := make([]byte, generated.BUFFER_TOTAL_BYTES)
	if err := w.executeWithContext(ctx, unitID, buffer, time.Now().Add(timeout)); err != nil {
		w.logger.Debug("native runtime worker warmup exchange did not complete",
			"unit_id", unitID, "error", err)
	}
}

func (w *processWorker) close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closeLocked()
}

func (w *processWorker) closeLocked() error {
	w.stopExchangeLoop()
	if w.testExchange != nil {
		return w.testExchange.Close()
	}
	if w.cmd == nil {
		return nil
	}

	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	if w.cmd.Process != nil {
		killErr := w.cmd.Process.Kill()
		if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return killErr
		}
	}
	// Wait exactly once. Under the epoch transport superviseChild owns the reap,
	// and a second Wait here would race it — the loser gets "wait: no child
	// processes", which reads like a shutdown bug rather than a double reap.
	var waitErr error
	if w.mode == ProcessTransportSharedMemoryEpoch {
		waitErr = w.waitForSupervisedExit()
	} else {
		waitErr = w.cmd.Wait()
	}

	w.cmd = nil
	w.stdin = nil
	w.stdout = nil
	if w.arenaShm != nil {
		if err := w.arenaShm.Close(); err != nil && waitErr == nil {
			waitErr = err
		}
		w.arenaShm = nil
		w.arena = nil
	}
	if w.shm != nil {
		if err := w.shm.Close(); err != nil && waitErr == nil {
			waitErr = err
		}
		w.shm = nil
	}
	// The doorbell loop closed its captured channel on stdout EOF (kill
	// closes the pipe); clear the field so the next startLocked builds a
	// fresh one instead of finding a closed channel and failing its first
	// ready-wait.
	w.doorbellCh = nil

	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			return waitErr
		}
	}
	return nil
}

func (w *processWorker) restartLocked() error {
	if w.testExchange != nil {
		return w.testExchange.Restart()
	}
	if err := w.closeLocked(); err != nil {
		return err
	}
	return w.startLocked()
}

func (w *processWorker) execute(ctx context.Context, unitID string, buffer []byte, deadline time.Time) error {
	return w.executeWithMask(ctx, unitID, buffer, deadline, nil, -1)
}

func (w *processWorker) executeWithMask(ctx context.Context, unitID string, buffer []byte, deadline time.Time, busyMask *atomic.Uint64, workerIndex int) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	w.busy.Store(true)
	defer w.busy.Store(false)
	w.mu.Lock()
	if busyMask != nil && workerIndex >= 0 && workerIndex < 64 {
		bit := uint64(1) << uint(workerIndex)
		busyMask.Or(bit)
		// LIFO defer order: clear the mask bit after w.mu.Unlock() so callers
		// observing an idle bit never race against a still-held lock.
		defer busyMask.And(^bit)
	}
	defer w.mu.Unlock()

	return w.executeHeld(ctx, unitID, buffer, deadline)
}

func (w *processWorker) tryExecute(ctx context.Context, unitID string, buffer []byte, deadline time.Time) error {
	return w.tryExecuteWithMask(ctx, unitID, buffer, deadline, nil, -1)
}

func (w *processWorker) tryExecuteWithMask(ctx context.Context, unitID string, buffer []byte, deadline time.Time, busyMask *atomic.Uint64, workerIndex int) error {
	if !w.mu.TryLock() {
		return errWorkerBusy
	}
	if busyMask != nil && workerIndex >= 0 && workerIndex < 64 {
		bit := uint64(1) << uint(workerIndex)
		busyMask.Or(bit)
		// LIFO defer order: clear the mask bit after w.mu.Unlock().
		defer busyMask.And(^bit)
	}
	defer w.mu.Unlock()

	w.busy.Store(true)
	defer w.busy.Store(false)
	return w.executeHeld(ctx, unitID, buffer, deadline)
}

func (w *processWorker) executeHeld(ctx context.Context, unitID string, buffer []byte, deadline time.Time) error {
	if err := w.startLocked(); err != nil {
		w.recordFailure(err)
		return err
	}
	err := w.executeWithContext(ctx, unitID, buffer, deadline)
	if errors.Is(err, ErrExchangeAbandoned) {
		// The caller left; the worker did nothing wrong and stays up. The
		// detached supervisor owns the in-flight exchange from here.
		return err
	}
	if err != nil {
		w.recordFailure(err)
		w.logger.WarnContext(ctx, "native runtime exchange failed; restarting worker", "error", err)
		w.incrementRestart()
		if restartErr := w.restartLocked(); restartErr != nil {
			w.recordFailure(restartErr)
			return fmt.Errorf("restart native runtime worker: %w", restartErr)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.executeWithContext(ctx, unitID, buffer, deadline); err != nil {
			if !errors.Is(err, ErrExchangeAbandoned) {
				w.recordFailure(err)
			}
			return err
		}
	}
	w.recordSuccess()
	return ctx.Err()
}

// executeWithContext runs one bounded exchange attempt.
//
// Termination keys on the internal exchange deadline, never on the caller's
// context. The previous contract watched ctx.Done and killed the worker on any
// caller cancellation, so a client disconnecting mid-exchange terminated a
// healthy worker and forced a fork/exec respawn on its next user — observed in
// production as paired "exchange timed out; terminating worker" warnings and
// worker restarts. Now caller cancellation abandons the exchange instead: the
// caller gets its context error promptly, superviseAbandoned settles the
// in-flight work against the internal deadline, and only a genuine hang
// terminates the process.
func (w *processWorker) executeWithContext(ctx context.Context, unitID string, buffer []byte, deadline time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	requests, loopDone := w.ensureExchangeLoop()
	// attemptCtx lets the kill paths unblock exchanges that observe their
	// context, mirroring how a real kill breaks the pipe for those that do
	// not. Captured while w.mu is held: the supervisor must never read
	// mutable worker state after this function returns.
	attemptCtx, attemptCancel := context.WithCancel(ctx)
	process := w.currentProcess()

	var timer *time.Timer
	var deadlineC <-chan time.Time
	if !deadline.IsZero() {
		timer = acquireExchangeTimer(deadline)
		deadlineC = timer.C
	}
	result := exchangeResultChan()
	request := exchangeRequest{ctx: attemptCtx, unitID: unitID, buffer: buffer, results: result}

	select {
	case requests <- request:
	case <-attemptCtx.Done():
		recycleResultChan(result)
		releaseExchangeTimer(timer)
		attemptCancel()
		return &abandonedError{cause: context.Cause(attemptCtx)}
	case <-deadlineC:
		recycleResultChan(result)
		releaseExchangeTimer(timer)
		attemptCancel()
		return fmt.Errorf("native runtime exchange %q never started: %w", unitID, context.DeadlineExceeded)
	}

	select {
	case err := <-result:
		recycleResultChan(result)
		releaseExchangeTimer(timer)
		attemptCancel()
		return err
	case <-attemptCtx.Done():
		settled := make(chan struct{})
		w.settling.Store(&settled)
		go w.superviseAbandoned(abandonedExchange{
			results: result, timer: timer, cancel: attemptCancel,
			process: process, loopDone: loopDone, settled: settled,
		})
		return &abandonedError{cause: context.Cause(attemptCtx)}
	case <-deadlineC:
		w.logger.WarnContext(ctx, "native runtime exchange timed out; terminating worker",
			"unit_id", unitID, "error", context.DeadlineExceeded)
		attemptCancel()
		if process != nil {
			_ = process.Kill()
		}
		err := <-result
		recycleResultChan(result)
		releaseExchangeTimer(timer)
		attemptCancel()
		if err == nil {
			return context.DeadlineExceeded
		}
		return errors.Join(context.DeadlineExceeded, err)
	}
}

// abandonedExchange carries everything the detached supervisor needs to finish
// an exchange whose caller left. Every field is captured while w.mu is held.
type abandonedExchange struct {
	results  chan error
	timer    *time.Timer
	cancel   context.CancelFunc
	process  *os.Process
	loopDone <-chan struct{}
	settled  chan struct{}
}

// superviseAbandoned settles an exchange whose caller ended its context.
//
// It owns the completion channel and the deadline timer from here on. The
// captured process is killed only when the internal deadline expires, which is
// evidence of a genuinely hung kernel; a completed exchange is drained and its
// outcome recorded without disturbing the worker otherwise. If the exchange
// loop is torn down first (close or restart), teardown already killed the
// child, so the supervisor stands down without draining or killing.
//
// No restart runs here even on the kill path: a dead child surfaces through
// the next exchange's failed pipe and takes the normal restart path, so a
// hung kernel costs one respawn exactly when someone needs the worker again.
func (w *processWorker) superviseAbandoned(s abandonedExchange) {
	defer func() {
		if s.settled != nil {
			close(s.settled)
		}
	}()
	defer s.cancel()
	var err error
	killed := false
	select {
	case err = <-s.results:
		// The exchange beat the deadline; retract the pending tick.
		releaseExchangeTimer(s.timer)
		recycleResultChan(s.results)
	case <-s.loopDone:
		// Teardown closed the loop, so no send is still owed here: a request
		// left unserviced in the queue is never answered, and one the loop
		// did answer was sent before it returned. recycleResultChan drains
		// either way.
		releaseExchangeTimer(s.timer)
		recycleResultChan(s.results)
		return
	case <-timerChannel(s.timer):
		s.cancel()
		if s.process != nil {
			_ = s.process.Kill()
		}
		err = <-s.results
		killed = true
		releaseExchangeTimer(s.timer)
		recycleResultChan(s.results)
	}
	switch {
	case err == nil:
		w.recordSuccess()
	case !killed && errors.Is(err, context.Canceled):
		// Context-aware exchanges unwind with context.Canceled when the
		// caller left; that is the abandonment itself, not worker damage.
		// Recording it would poison health telemetry with disconnect noise.
		w.logger.Debug("native runtime abandoned exchange unwound with caller cancellation", "error", err)
	default:
		w.recordFailure(err)
	}
}

// currentProcess snapshots the running child for kill decisions, nil for test
// exchanges. Call it under w.mu; the result stays valid after unlock because
// os.Process methods are safe on an already-reaped process.
func (w *processWorker) currentProcess() *os.Process {
	if w.testExchange != nil || w.cmd == nil {
		return nil
	}
	return w.cmd.Process
}

// timerChannel exposes a deadline timer's tick channel. A nil timer yields a
// nil channel, which blocks forever in a select — the correct behaviour for a
// never-armed deadline.
func timerChannel(timer *time.Timer) <-chan time.Time {
	if timer == nil {
		return nil
	}
	return timer.C
}

// exchangeTimerPool recycles deadline timers. A timer re-enters the pool only
// through releaseExchangeTimer, which stops it, so Reset on checkout always
// starts from a clean state.
var exchangeTimerPool = sync.Pool{
	New: func() any {
		// Born stopped, so an unclaimed timer can never fire while it sits
		// in the pool. acquireExchangeTimer arms it with the real deadline
		// and releaseExchangeTimer owns stopping it again; the placeholder
		// duration is never observed.
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		return timer
	},
}

func acquireExchangeTimer(deadline time.Time) *time.Timer {
	timer := exchangeTimerPool.Get().(*time.Timer)
	timer.Reset(time.Until(deadline))
	return timer
}

// releaseExchangeTimer stops a deadline timer and returns it to the pool.
//
// No drain, deliberately. Since Go 1.23 a timer channel is unbuffered and Stop
// retracts any tick that has not been received, so after Stop returns nothing
// can arrive on C — the classic `if !timer.Stop() { <-timer.C }` idiom has
// nothing to receive here and would block forever rather than briefly. Reset
// carries the same guarantee, so the next acquirer cannot observe a stale tick
// whether or not this call chain consumed one.
func releaseExchangeTimer(timer *time.Timer) {
	if timer == nil {
		return
	}
	timer.Stop()
	exchangeTimerPool.Put(timer)
}

// ensureExchangeLoop starts one bounded exchange goroutine for the worker.
// Worker execution is serialized by mu, so capacity one provides backpressure
// without allocating request-specific goroutines. Completion channels come
// from resultChanPool per request, so results can never cross callers.
func (w *processWorker) ensureExchangeLoop() (chan<- exchangeRequest, <-chan struct{}) {
	w.exchangeLoopMu.Lock()
	defer w.exchangeLoopMu.Unlock()
	if w.exchangeRequests != nil {
		return w.exchangeRequests, w.exchangeLoopDone
	}
	w.exchangeRequests = make(chan exchangeRequest, 1)
	w.exchangeStop = make(chan struct{})
	w.exchangeLoopDone = make(chan struct{})
	go w.runExchangeLoop(w.exchangeRequests, w.exchangeStop, w.exchangeLoopDone)
	return w.exchangeRequests, w.exchangeLoopDone
}

func (w *processWorker) runExchangeLoop(requests <-chan exchangeRequest, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case request := <-requests:
			request.results <- w.exchange().Exchange(request.ctx, request.unitID, request.buffer)
		case <-stop:
			return
		}
	}
}

func (w *processWorker) stopExchangeLoop() {
	w.exchangeLoopMu.Lock()
	if w.exchangeRequests == nil {
		w.exchangeLoopMu.Unlock()
		return
	}
	stop := w.exchangeStop
	done := w.exchangeLoopDone
	w.exchangeRequests = nil
	w.exchangeStop = nil
	w.exchangeLoopDone = nil
	// concurrency: single owner. The nil check above runs under the same mutex
	// and the fields are cleared before this close, so a second caller returns
	// early and no goroutine can reach this line twice for one channel.
	close(stop)
	w.exchangeLoopMu.Unlock()
	<-done
}

func (w *processWorker) doorbellLoop(r *bufio.Reader) {
	// Capture the channel once: this goroutine outlives the mu-protected
	// section that spawned it, so a restart swapping in a fresh doorbellCh
	// must never race the close of the one this loop owns.
	ch := w.doorbellCh
	defer func() {
		if ch != nil {
			// concurrency: single owner. ch is captured once above, so this
			// loop closes the channel it started with and never one a restart
			// has since swapped in.
			close(ch)
		}
	}()
	// Read in chunks, not single bytes: ANY bytes on this pipe mean "the
	// kernel is alive and rang the doorbell". A chatty child writing a log
	// line would otherwise wake this loop once per character; a chunked read
	// coalesces an arbitrary burst into one ring.
	buf := make([]byte, 512)
	for {
		n, err := r.Read(buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		select {
		case ch <- struct{}{}:
		default:
			// concurrency: drop the ring when one is already pending. The
			// doorbell is a level signal, not a queue — a waiter that has not
			// yet woken will see this burst too, so a second token adds nothing.
		}
	}
}

func (w *processWorker) exchange() workerExchange {
	if w.testExchange != nil {
		return w.testExchange
	}
	// Honour the resolved transport. This used to return stdioExchange
	// unconditionally, which quietly disabled the shared-memory transport for
	// every caller: Execute routes through the exchange loop, so the shm branch
	// in executeLocked had no production caller and a pool configured for shm
	// still copied its control buffer over stdio on every exchange. The bug was
	// invisible because stdio is correct — just slower, and unable to carry an
	// arena handle.
	if w.mode == ProcessTransportSharedMemoryEpoch {
		// Deliberately not falling back either. The child was launched with
		// OVRT_RUNTIME_TRANSPORT=shm-epoch and is watching the input slot, so a
		// pipe frame would never be read and the caller would block until its
		// timeout instead of failing.
		return epochExchange{
			shm:      w.shm,
			policy:   w.epochTuning.policy(w.warmupTimeout),
			alive:    w.childAlive,
			stdin:    w.stdin,
			doorbell: w.doorbellCh,
		}
	}
	if w.mode == ProcessTransportSharedMemory {
		// Deliberately not falling back to stdio when the segment is missing.
		// The child was launched with OVRT_RUNTIME_TRANSPORT=shm and is waiting
		// on the mapping, so stdio would hang rather than degrade; a clear error
		// from Exchange is the honest outcome.
		return sharedMemoryExchange{stdin: w.stdin, stdout: w.stdout, shm: w.shm}
	}
	return stdioExchange{stdin: w.stdin, stdout: w.stdout}
}

// sharedMemoryExchange swaps the control buffer through a shared mapping and
// uses stdio only to signal the unit id and await an acknowledgement.
//
// The buffer never travels over the pipe, so the exchange cost is independent of
// its size — which is what makes an arena handle in the control buffer useful.
type sharedMemoryExchange struct {
	stdin  io.WriteCloser
	stdout *bufio.Reader
	shm    *sharedMemorySegment
}

func (x sharedMemoryExchange) Exchange(_ context.Context, unitID string, buffer []byte) error {
	if x.shm == nil {
		return errors.New("shared memory segment is not initialized")
	}
	if len(buffer) > len(x.shm.raw) {
		return fmt.Errorf("control buffer is %d bytes, shared segment is %d", len(buffer), len(x.shm.raw))
	}
	copy(x.shm.raw, buffer)
	if err := writeStringFrame(x.stdin, unitID); err != nil {
		return err
	}
	ack, err := readFrame(x.stdout)
	if err != nil {
		return err
	}
	if len(ack) > 0 {
		return fmt.Errorf("unexpected shared memory ack payload: %s", string(ack))
	}
	copy(buffer, x.shm.raw)
	return nil
}

func (x sharedMemoryExchange) Close() error {
	if x.stdin != nil {
		return x.stdin.Close()
	}
	return nil
}

func (x sharedMemoryExchange) Restart() error {
	return nil
}

func (x stdioExchange) Exchange(_ context.Context, unitID string, buffer []byte) error {
	if err := writeStringFrame(x.stdin, unitID); err != nil {
		return err
	}
	if err := writeFrame(x.stdin, buffer); err != nil {
		return err
	}
	return readFrameInto(x.stdout, buffer)
}

func (x stdioExchange) Close() error {
	if x.stdin != nil {
		return x.stdin.Close()
	}
	return nil
}

func (x stdioExchange) Restart() error {
	return nil
}

// supervisedExitTimeout bounds how long closeLocked waits on the supervisor
// goroutine's reap after the child has been killed. A variable rather than a
// const purely so tests can shrink it.
var supervisedExitTimeout = 5 * time.Second

// waitForSupervisedExit blocks until superviseChild has reaped the process.
//
// Bounded rather than open-ended: the child has already been killed by the
// caller, so this is waiting on a goroutine that is about to return, and a
// shutdown that could hang on it would be worse than one that gives up and
// reports it.
func (w *processWorker) waitForSupervisedExit() error {
	deadline := time.Now().Add(supervisedExitTimeout)
	for w.childRunning.Load() {
		if time.Now().After(deadline) {
			return fmt.Errorf("native runtime worker %d did not exit after kill", w.index)
		}
		time.Sleep(time.Millisecond)
	}
	return nil
}

// childAlive reports whether this worker's process is still running.
//
// Read on the epoch transport's parked path, so it must be cheap and must not
// take w.mu: the exchange holds that lock for its whole duration, and a
// liveness check that waited on it would deadlock against the wait it exists to
// terminate.
func (w *processWorker) childAlive() bool {
	return w.childRunning.Load()
}

// superviseChild reaps the process and records that it is gone.
//
// cmd.Wait is called here and nowhere else. It must be called exactly once, and
// calling it means closeLocked cannot: the two would race and the loser gets
// "wait: no child processes", which reads like a bug in shutdown rather than a
// double reap.
func (w *processWorker) superviseChild(cmd *exec.Cmd) {
	err := cmd.Wait()
	w.childRunning.Store(false)
	if err != nil {
		// Expected on any deliberate shutdown, so this is not a failure record —
		// it would show up as a health-degrading error on every clean Close.
		w.logger.Debug("native runtime worker exited", "error", err)
	}
}

func (w *processWorker) logStderr(stderr io.ReadCloser) {
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		w.logger.Warn("native runtime stderr", "line", scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		w.logger.Warn("native runtime stderr scan failed", "error", err)
	}
}

func writeFrame(w io.Writer, payload []byte) error {
	frameSize, err := checkedFrameSize(len(payload))
	if err != nil {
		return err
	}
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], frameSize)
	if _, err := w.Write(size[:]); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}

func writeStringFrame(w io.Writer, payload string) error {
	frameSize, err := checkedFrameSize(len(payload))
	if err != nil {
		return err
	}
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], frameSize)
	if _, err := w.Write(size[:]); err != nil {
		return err
	}
	_, err = io.WriteString(w, payload)
	return err
}

func checkedFrameSize(size int) (uint32, error) {
	if size < 0 || size > math.MaxUint32 {
		return 0, fmt.Errorf("frame too large: %d", size)
	}
	// #nosec G115 -- guarded by MaxUint32 check above.
	return uint32(size), nil
}

func readFrame(r io.Reader) ([]byte, error) {
	length, err := readFrameLength(r)
	if err != nil {
		return nil, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func readFrameInto(r io.Reader, dst []byte) error {
	length, err := readFrameLength(r)
	if err != nil {
		return err
	}
	if uint64(length) != uint64(len(dst)) {
		return fmt.Errorf("unexpected runtime buffer length: %d != %d", length, len(dst))
	}
	_, err = io.ReadFull(r, dst)
	return err
}

func readFrameLength(r io.Reader) (uint32, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(size[:]), nil
}

func defaultProcessWorkerCount(cores int) int {
	switch {
	case cores <= 1:
		return 1
	case cores <= 4:
		return 2
	case cores <= 8:
		return 4
	case cores <= 16:
		return 8
	default:
		return 12
	}
}

func resolveProcessTransportMode(requested ProcessTransportMode, sharedMemoryDir string) (ProcessTransportMode, error) {
	support, err := ResolveProcessTransportSupport(requested, sharedMemoryDir)
	if err != nil {
		return "", err
	}
	return support.Resolved, nil
}

func normalizeProcessTransportMode(mode ProcessTransportMode) ProcessTransportMode {
	switch ProcessTransportMode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case "", ProcessTransportAuto:
		return ProcessTransportAuto
	case ProcessTransportFFI:
		return ProcessTransportFFI
	case ProcessTransportStdio:
		return ProcessTransportStdio
	case ProcessTransportSharedMemory:
		return ProcessTransportSharedMemory
	case ProcessTransportSharedMemoryEpoch:
		return ProcessTransportSharedMemoryEpoch
	default:
		return mode
	}
}

func (w *processWorker) recordStarted() {
	w.health.Lock()
	defer w.health.Unlock()
	w.lastStarted = time.Now().UTC()
}

func (w *processWorker) recordSuccess() {
	w.health.Lock()
	defer w.health.Unlock()
	w.lastSuccess = time.Now().UTC()
	w.lastError = ""
}

func (w *processWorker) recordFailure(err error) {
	if err == nil {
		return
	}
	w.health.Lock()
	defer w.health.Unlock()
	w.lastFailure = time.Now().UTC()
	w.lastError = err.Error()
}

func (w *processWorker) incrementRestart() {
	w.health.Lock()
	defer w.health.Unlock()
	w.restartCount++
}

func (w *processWorker) snapshot() ProcessWorkerSnapshot {
	w.health.RLock()
	defer w.health.RUnlock()
	return ProcessWorkerSnapshot{
		Index:        w.index,
		Mode:         w.mode,
		Busy:         w.busy.Load(),
		RestartCount: w.restartCount,
		LastError:    w.lastError,
		LastStarted:  w.lastStarted,
		LastSuccess:  w.lastSuccess,
		LastFailure:  w.lastFailure,
	}
}

// normalizeArenaBytes clamps a requested arena size to the tiers the shared
// arena contract defines. Zero passes through as "no data plane".
//
// Clamped rather than rejected: a caller asking for more than the maximum wants
// as much as it can get, and failing pool construction over a sizing hint would
// take down a service that would otherwise run.
func normalizeArenaBytes(requested uint32) uint32 {
	if requested == 0 {
		return 0
	}
	if requested < generated.ARENA_MIN_BYTES {
		return generated.ARENA_MIN_BYTES
	}
	if requested > generated.ARENA_MAX_BYTES {
		return generated.ARENA_MAX_BYTES
	}
	return requested
}

// Arena exposes a worker's data plane, for tests and for callers that write
// batches before dispatching. Nil when the worker has no arena.
func (w *processWorker) Arena() *Arena { return w.arena }

// WorkerArena returns a worker's data-plane arena, or nil when the pool has none.
//
// Exposed so a caller can stage a batch into the same region the worker will
// read. Callers must serialise their own use of a given arena: it is a bump
// allocator reset per exchange, so two concurrent stagings into one arena would
// overwrite each other.
func (p *ProcessPool) WorkerArena(index int) *Arena {
	if p == nil || index < 0 || index >= len(p.allWorkers) {
		return nil
	}
	worker := p.allWorkers[index]
	worker.mu.Lock()
	defer worker.mu.Unlock()
	// The arena is created when the worker process starts, so ensure it has.
	if err := worker.startLocked(); err != nil {
		p.logger.Warn("native runtime worker failed to start; arena unavailable",
			"worker_index", index,
			"error", err,
			"transport", string(worker.mode))
		return nil
	}
	return worker.arena
}
