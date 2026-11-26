package database

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// gcRecorder is a DBTX-free flush target: it records committed batches.
type gcRecorder struct {
	mu      sync.Mutex
	batches [][]int
	gate    chan struct{} // When set, each flush waits for one token.
	entered chan struct{} // When set, each flush signals here before the gate.
	poison  int           // A batch holding this value fails.
}

func (r *gcRecorder) flush(_ context.Context, _ DBTX, batch []int) error {
	if r.entered != nil {
		r.entered <- struct{}{}
	}
	if r.gate != nil {
		<-r.gate
	}
	if r.poison != 0 && slices.Contains(batch, r.poison) {
		return RejectGroupFlush(errors.New("poisoned item"))
	}
	r.mu.Lock()
	r.batches = append(r.batches, slices.Clone(batch))
	r.mu.Unlock()
	return nil
}

func (r *gcRecorder) committed() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var all []int
	for _, b := range r.batches {
		all = append(all, b...)
	}
	slices.Sort(all)
	return all
}

func newTestCommitter(t *testing.T, r *gcRecorder, opts GroupCommitOptions) *GroupCommitter[int] {
	t.Helper()
	g, err := NewGroupCommitter(&roleFakeDB{}, r.flush, opts)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGroupCommitterValidation(t *testing.T) {
	if _, err := NewGroupCommitter[int](nil, (&gcRecorder{}).flush, GroupCommitOptions{}); err == nil {
		t.Fatal("nil db accepted")
	}
	if _, err := NewGroupCommitter[int](&roleFakeDB{}, nil, GroupCommitOptions{}); err == nil {
		t.Fatal("nil flush accepted")
	}
	got := normalizeGroupCommitOptions(GroupCommitOptions{Writers: 1000})
	if got.MaxBatch != 256 || got.Writers != maxGroupWriters || got.QueueSize != 4096 || got.FlushTimeout != 5*time.Second || got.DefiniteFailure == nil {
		t.Fatalf("normalized options = %+v", got)
	}
	explicit := GroupCommitOptions{MaxBatch: 3, Writers: 2, QueueSize: 5, FlushTimeout: time.Second}
	if got := normalizeGroupCommitOptions(explicit); got.MaxBatch != 3 || got.Writers != 2 || got.QueueSize != 5 || got.FlushTimeout != time.Second {
		t.Fatalf("explicit options changed to %+v", got)
	}
}

func TestGroupCommitterCommitsEveryItemOnce(t *testing.T) {
	r := &gcRecorder{}
	g := newTestCommitter(t, r, GroupCommitOptions{MaxBatch: 8, Writers: 2})
	var wg sync.WaitGroup
	for i := 1; i <= 500; i++ {
		wg.Add(1)
		go func(v int) {
			defer wg.Done()
			if err := g.Submit(context.Background(), v); err != nil {
				t.Errorf("Submit(%d) = %v", v, err)
			}
		}(i)
	}
	wg.Wait()
	if err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	all := r.committed()
	if len(all) != 500 || all[0] != 1 || all[499] != 500 || len(slices.Compact(slices.Clone(all))) != 500 {
		t.Fatalf("committed %d items, want 1..500 once each", len(all))
	}
	for _, b := range r.batches {
		if len(b) > 8 {
			t.Fatalf("batch of %d exceeds MaxBatch 8", len(b))
		}
	}
	if s := g.Stats(); s.Items != 500 || s.Failures != 0 || s.Commits != int64(len(r.batches)) {
		t.Fatalf("stats = %+v, batches %d", s, len(r.batches))
	}
}

func TestGroupCommitterBatchesWhileWriterIsBusy(t *testing.T) {
	r := &gcRecorder{gate: make(chan struct{}), entered: make(chan struct{}, 64)}
	g := newTestCommitter(t, r, GroupCommitOptions{MaxBatch: 64, Writers: 1})
	done := make(chan error, 11)
	go func() { done <- g.Submit(context.Background(), 1) }()
	<-r.entered // Writer holds item 1 at the gate.
	for i := 2; i <= 11; i++ {
		go func(v int) { done <- g.Submit(context.Background(), v) }(i)
	}
	gcWaitFor(t, func() bool { return g.Stats().Queued == 10 })
	r.gate <- struct{}{} // Commit {1}.
	r.gate <- struct{}{} // Commit {2..11} as one batch.
	for range 11 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(r.batches) != 2 || len(r.batches[0]) != 1 || len(r.batches[1]) != 10 {
		t.Fatalf("batches = %v, want [1] then the ten queued items", r.batches)
	}
	close(r.gate)
	_ = g.Close(context.Background())
}

func TestGroupCommitterPoisonFailsOnlyItsItem(t *testing.T) {
	r := &gcRecorder{gate: make(chan struct{}), entered: make(chan struct{}, 64), poison: 7}
	g := newTestCommitter(t, r, GroupCommitOptions{MaxBatch: 64, Writers: 1})
	errs := make(map[int]error)
	var mu sync.Mutex
	var wg sync.WaitGroup
	submit := func(v int) {
		defer wg.Done()
		err := g.Submit(context.Background(), v)
		mu.Lock()
		errs[v] = err
		mu.Unlock()
	}
	wg.Add(1)
	go submit(1)
	<-r.entered
	for i := 2; i <= 10; i++ {
		wg.Add(1)
		go submit(i)
	}
	gcWaitFor(t, func() bool { return g.Stats().Queued == 9 })
	close(r.gate)
	wg.Wait()
	for v, err := range errs {
		if (v == 7) != (err != nil) {
			t.Fatalf("item %d error = %v; only item 7 must fail", v, err)
		}
	}
	if s := g.Stats(); s.Fallbacks != 1 || s.Failures != 1 || s.Items != 9 {
		t.Fatalf("stats = %+v", s)
	}
	_ = g.Close(context.Background())
}

func TestGroupCommitterCloseDrainsAndRejects(t *testing.T) {
	r := &gcRecorder{gate: make(chan struct{}), entered: make(chan struct{}, 64)}
	g := newTestCommitter(t, r, GroupCommitOptions{MaxBatch: 1, Writers: 1})
	var acked atomic.Int32
	for i := 1; i <= 20; i++ {
		go func(v int) {
			if g.Submit(context.Background(), v) == nil {
				acked.Add(1)
			}
		}(i)
	}
	<-r.entered // The writer holds one item; the other 19 must be queued before Close.
	gcWaitFor(t, func() bool { return g.Stats().Queued == 19 })
	closed := make(chan error, 1)
	go func() { closed <- g.Close(context.Background()) }()
	gcWaitFor(t, func() bool {
		g.mu.RLock()
		defer g.mu.RUnlock()
		return g.closed
	})
	if err := g.Submit(context.Background(), 99); !errors.Is(err, ErrGroupCommitClosed) {
		t.Fatalf("Submit after Close = %v", err)
	}
	close(r.gate)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	gcWaitFor(t, func() bool { return acked.Load() == 20 })
	if got := len(r.committed()); got != 20 {
		t.Fatalf("Close drained %d items, want 20", got)
	}
	// A second Close is a no-op.
	if err := g.Close(nil); err != nil { //nolint:staticcheck // nil ctx is accepted.
		t.Fatal(err)
	}
}

func TestGroupCommitterContextBounds(t *testing.T) {
	r := &gcRecorder{gate: make(chan struct{}), entered: make(chan struct{}, 64)}
	g := newTestCommitter(t, r, GroupCommitOptions{MaxBatch: 1, Writers: 1, QueueSize: 1})
	go func() { _ = g.Submit(context.Background(), 1) }() // Held by the writer.
	<-r.entered
	go func() { _ = g.Submit(context.Background(), 2) }() // Fills the queue.
	gcWaitFor(t, func() bool { return g.Stats().Queued == 1 })

	// Full queue: Submit waits for room, bounded by ctx.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := g.Submit(ctx, 3); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("full queue Submit = %v", err)
	}
	// Close bounded by ctx while the writer is held.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer closeCancel()
	if err := g.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("held Close = %v", err)
	}
	close(r.gate)
	if err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestGroupCommitterQueuedSubmitContextEnds(t *testing.T) {
	r := &gcRecorder{gate: make(chan struct{}), entered: make(chan struct{}, 64)}
	g := newTestCommitter(t, r, GroupCommitOptions{Writers: 1, MaxBatch: 1})
	go func() { _ = g.Submit(context.Background(), 1) }() // Holds the writer.
	<-r.entered
	// Item 5 waits in the queue and its context ends before its batch forms:
	// it is dropped unwritten.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := g.Submit(ctx, 5); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued Submit = %v", err)
	}
	close(r.gate)
	if err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.committed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("committed %v, want only [1]", got)
	}
	if s := g.Stats(); s.Abandoned != 1 {
		t.Fatalf("stats = %+v, want one abandoned item", s)
	}
	if err := g.Submit(nil, 6); !errors.Is(err, ErrGroupCommitClosed) { //nolint:staticcheck // nil ctx is accepted.
		t.Fatalf("nil ctx Submit after Close = %v", err)
	}
}

func TestGroupCommitterInFlightContextEndCanCommit(t *testing.T) {
	r := &gcRecorder{gate: make(chan struct{}), entered: make(chan struct{}, 64)}
	g := newTestCommitter(t, r, GroupCommitOptions{Writers: 1})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- g.Submit(ctx, 9) }()
	<-r.entered // The batch is in flight.
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight Submit = %v", err)
	}
	close(r.gate)
	_ = g.Close(context.Background())
	if got := r.committed(); !slices.Equal(got, []int{9}) {
		t.Fatalf("committed %v; an in-flight item still commits", got)
	}
}

// A batch error can describe another caller's row (for example, a unique
// violation names the key). It must never reach a caller: each row retries
// alone, and each caller sees only its own row's error.
func TestGroupCommitterBatchErrorNeverReachesOtherCallers(t *testing.T) {
	r := &gcRecorder{gate: make(chan struct{}), entered: make(chan struct{}, 64)}
	leaky := func(ctx context.Context, tx DBTX, batch []int) error {
		if slices.Contains(batch, 2) {
			return RejectGroupFlush(errors.New("duplicate key: tenant-b secret"))
		}
		return r.flush(ctx, tx, batch)
	}
	g, err := NewGroupCommitter(&roleFakeDB{}, leaky, GroupCommitOptions{Writers: 1})
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan error, 1)
	go func() { hold <- g.Submit(context.Background(), 1) }()
	<-r.entered
	errs := make(chan error, 2)
	go func() { errs <- g.Submit(context.Background(), 2) }()
	go func() { errs <- g.Submit(context.Background(), 3) }()
	gcWaitFor(t, func() bool { return g.Stats().Queued == 2 })
	close(r.gate)
	if err := <-hold; err != nil {
		t.Fatal(err)
	}
	var leaked int
	for range 2 {
		if err := <-errs; err != nil {
			leaked++
		}
	}
	if leaked != 1 {
		t.Fatalf("%d callers saw the batch error; only the owner of item 2 may", leaked)
	}
	_ = g.Close(context.Background())
}

func gcWaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 2s")
		}
		time.Sleep(time.Millisecond)
	}
}

// txCountingDB counts transactions so the ImplicitTransaction path can be told apart.
type txCountingDB struct {
	roleFakeDB
	begins atomic.Int32
}

func (d *txCountingDB) BeginTx(context.Context) (Tx, error) {
	d.begins.Add(1)
	return gcFakeTx{DBTX: &d.roleFakeDB}, nil
}

type gcFakeTx struct{ DBTX }

func (gcFakeTx) Commit(context.Context) error   { return nil }
func (gcFakeTx) Rollback(context.Context) error { return nil }

func TestGroupCommitterImplicitTransactionSkipsTransaction(t *testing.T) {
	for _, single := range []bool{false, true} {
		db := &txCountingDB{}
		r := &gcRecorder{}
		g, err := NewGroupCommitter(db, r.flush, GroupCommitOptions{Writers: 1, ImplicitTransaction: single})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.Submit(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
		_ = g.Close(context.Background())
		if want := map[bool]int32{false: 1, true: 0}[single]; db.begins.Load() != want {
			t.Fatalf("ImplicitTransaction=%v began %d transactions, want %d", single, db.begins.Load(), want)
		}
	}
}

func TestIsDefiniteFailure(t *testing.T) {
	server := &pgconn.PgError{Code: "23505", Message: "duplicate key"}
	cases := []struct {
		err  error
		want bool
	}{
		{server, true},
		{fmt.Errorf("%w: %w", ErrLockTimeout, &pgconn.PgError{Code: "55P03"}), true},
		{RejectGroupFlush(errors.New("bad input")), true},
		{fmt.Errorf("%w: %w", ErrQueryTimeout, context.DeadlineExceeded), false},
		{errors.New("connection reset"), false},
		{nil, false},
	}
	for _, c := range cases {
		if got := IsDefiniteFailure(c.err); got != c.want {
			t.Fatalf("IsDefiniteFailure(%v) = %v, want %v", c.err, got, c.want)
		}
	}
	if RejectGroupFlush(nil) != nil {
		t.Fatal("RejectGroupFlush(nil) must stay nil")
	}
}

// An ambiguous batch failure (the commit can have happened) must never retry
// items alone: that is how a timed-out batch became double debits. Every
// caller gets ErrGroupCommitOutcomeUnknown without the raw error text.
func TestGroupCommitterAmbiguousFailureNeverRetries(t *testing.T) {
	var flushes atomic.Int32
	entered := make(chan struct{}, 8)
	gate := make(chan struct{})
	flush := func(_ context.Context, _ DBTX, batch []int) error {
		flushes.Add(1)
		if batch[0] == 1 {
			entered <- struct{}{}
			<-gate
			return nil
		}
		return fmt.Errorf("%w: tenant-b row r-7 timed out", ErrQueryTimeout)
	}
	g, err := NewGroupCommitter(&roleFakeDB{}, flush, GroupCommitOptions{Writers: 1})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Submit(context.Background(), 1) }()
	<-entered
	errs := make(chan error, 3)
	for v := 2; v <= 4; v++ {
		go func(v int) { errs <- g.Submit(context.Background(), v) }(v)
	}
	gcWaitFor(t, func() bool { return g.Stats().Queued == 3 })
	close(gate)
	for range 3 {
		err := <-errs
		if !errors.Is(err, ErrGroupCommitOutcomeUnknown) || !errors.Is(err, ErrQueryTimeout) {
			t.Fatalf("ambiguous failure error = %v", err)
		}
		if strings.Contains(err.Error(), "tenant-b") {
			t.Fatalf("raw ambiguous error text reached a caller: %v", err)
		}
	}
	_ = g.Close(context.Background())
	if n := flushes.Load(); n != 2 {
		t.Fatalf("%d flushes; an ambiguous batch must not retry items alone", n)
	}
	if s := g.Stats(); s.Unknown != 3 || s.Fallbacks != 0 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestOutcomeUnknownKeepsOnlyClass(t *testing.T) {
	for _, class := range []error{context.Canceled, context.DeadlineExceeded} {
		if err := outcomeUnknown(fmt.Errorf("x: %w", class)); !errors.Is(err, class) || !errors.Is(err, ErrGroupCommitOutcomeUnknown) {
			t.Fatalf("outcomeUnknown(%v) = %v", class, err)
		}
	}
	if err := outcomeUnknown(errors.New("connection reset by peer at row secret")); err != ErrGroupCommitOutcomeUnknown { //nolint:errorlint // exact sentinel expected.
		t.Fatalf("unclassified ambiguous error = %v, want the bare sentinel", err)
	}
}

func TestGroupCommitterRetryAloneAmbiguous(t *testing.T) {
	// The batch fails definitely, then one item fails ambiguously when alone.
	flush := func(_ context.Context, _ DBTX, batch []int) error {
		if len(batch) > 1 {
			return RejectGroupFlush(errors.New("batch rejected"))
		}
		if batch[0] == 3 {
			return context.DeadlineExceeded
		}
		return nil
	}
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	first := true
	var mu sync.Mutex
	wrapped := func(ctx context.Context, tx DBTX, batch []int) error {
		mu.Lock()
		isFirst := first
		first = false
		mu.Unlock()
		if isFirst {
			entered <- struct{}{}
			<-gate
		}
		return flush(ctx, tx, batch)
	}
	g, err := NewGroupCommitter(&roleFakeDB{}, wrapped, GroupCommitOptions{Writers: 1})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Submit(context.Background(), 1) }()
	<-entered
	errs := make(map[int]chan error)
	for v := 2; v <= 4; v++ {
		ch := make(chan error, 1)
		errs[v] = ch
		go func(v int, ch chan error) { ch <- g.Submit(context.Background(), v) }(v, ch)
	}
	gcWaitFor(t, func() bool { return g.Stats().Queued == 3 })
	close(gate)
	if err := <-errs[3]; !errors.Is(err, ErrGroupCommitOutcomeUnknown) {
		t.Fatalf("item 3 = %v, want unknown outcome", err)
	}
	for _, v := range []int{2, 4} {
		if err := <-errs[v]; err != nil {
			t.Fatalf("item %d = %v", v, err)
		}
	}
	_ = g.Close(context.Background())
}

func TestGroupCommitterFailGroupBatchSkipsRetry(t *testing.T) {
	var flushes atomic.Int32
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	flush := func(_ context.Context, _ DBTX, batch []int) error {
		flushes.Add(1)
		if batch[0] == 1 {
			entered <- struct{}{}
			<-gate
			return nil
		}
		return FailGroupBatch(ErrPoolAcquireTimeout)
	}
	g, err := NewGroupCommitter(&roleFakeDB{}, flush, GroupCommitOptions{Writers: 1})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Submit(context.Background(), 1) }()
	<-entered
	errs := make(chan error, 3)
	for v := 2; v <= 4; v++ {
		go func(v int) { errs <- g.Submit(context.Background(), v) }(v)
	}
	gcWaitFor(t, func() bool { return g.Stats().Queued == 3 })
	close(gate)
	for range 3 {
		if err := <-errs; !errors.Is(err, ErrPoolAcquireTimeout) {
			t.Fatalf("batch failure error = %v", err)
		}
	}
	_ = g.Close(context.Background())
	if n := flushes.Load(); n != 2 {
		t.Fatalf("%d flushes; a whole-batch failure must not retry items alone", n)
	}
	if FailGroupBatch(nil) != nil || !IsDefiniteFailure(FailGroupBatch(errors.New("x"))) {
		t.Fatal("FailGroupBatch marker broken")
	}
}
