package database

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestWakeListenerLive needs a PostgreSQL DSN; it is skipped otherwise.
func TestWakeListenerLive(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set FOUNDATION_TEST_DATABASE_URL to run the live wake listener check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	channel := "foundation wake test" // needs quoting: proves the identifier is sanitized
	wake, stop := StartWakeListener(ctx, dsn, channel)
	expectWake := func(why string) {
		t.Helper()
		select {
		case <-wake:
		case <-time.After(5 * time.Second):
			t.Fatal("no wake: " + why)
		}
	}
	expectWake("the first connect must wake, since notifications before it were lost")

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(context.Background()); err != nil {
			t.Errorf("close notify connection: %v", err)
		}
	}()
	notify := func() {
		t.Helper()
		if _, err := conn.Exec(ctx, "SELECT pg_notify($1, '')", channel); err != nil {
			t.Fatal(err)
		}
	}
	notify()
	expectWake("a committed notification must wake")

	// A burst collapses into one buffered wake and never blocks the listener.
	for range 5 {
		notify()
	}
	expectWake("a burst must wake")
	time.Sleep(200 * time.Millisecond)
	for len(wake) > 0 {
		<-wake
	}
	notify()
	expectWake("the listener must still be running after a burst")

	// A rolled-back transaction never wakes.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, '')", channel); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	select {
	case <-wake:
		t.Fatal("a rolled-back notification woke the listener")
	case <-time.After(300 * time.Millisecond):
	}

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return")
	}
}

// fakeWakeConn simulates one LISTEN session without PostgreSQL.
type fakeWakeConn struct {
	execErr  error
	notes    chan error // nil error is a notification; a non-nil error ends the wait
	mu       sync.Mutex
	execSQL  []string
	closed   int
	deadline bool // return DeadlineExceeded once, as a 60-second idle wait does
}

func (c *fakeWakeConn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.execSQL = append(c.execSQL, sql)
	return pgconn.CommandTag{}, c.execErr
}

func (c *fakeWakeConn) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	c.mu.Lock()
	if c.deadline {
		c.deadline = false
		c.mu.Unlock()
		return nil, context.DeadlineExceeded
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-c.notes:
		if err != nil {
			return nil, err
		}
		return &pgconn.Notification{}, nil
	}
}

func (c *fakeWakeConn) Close(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed++
	return nil
}

func (c *fakeWakeConn) closeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// fakeConnector hands out conns in order and counts attempts.
type fakeConnector struct {
	mu       sync.Mutex
	conns    []*fakeWakeConn
	attempts int
	err      error
}

func (f *fakeConnector) connect(ctx context.Context, _ string) (wakeConn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.err != nil || len(f.conns) == 0 {
		return nil, errors.Join(f.err, errors.New("no fake connection"))
	}
	conn := f.conns[0]
	f.conns = f.conns[1:]
	return conn, ctx.Err()
}

func (f *fakeConnector) attemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

func expectWakeWithin(t *testing.T, wake <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Fatal("no wake: " + why)
	}
}

func expectNoWake(t *testing.T, wake <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-wake:
		t.Fatal("unexpected wake: " + why)
	case <-time.After(50 * time.Millisecond):
	}
}

func stopWithin(t *testing.T, stop func()) {
	t.Helper()
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not return")
	}
}

func waitFor(t *testing.T, cond func() bool, why string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out: " + why)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWakeListenerSessionLifecycle(t *testing.T) {
	first := &fakeWakeConn{notes: make(chan error, 8), deadline: true}
	second := &fakeWakeConn{notes: make(chan error, 8)}
	connector := &fakeConnector{conns: []*fakeWakeConn{first, second}}
	wake, stop := startWakeListener(context.Background(), "dsn", "foundation wake", connector.connect, time.Millisecond)

	expectWakeWithin(t, wake, "a connect must wake, since earlier notifications were lost")
	first.notes <- nil
	expectWakeWithin(t, wake, "a notification must wake, after an idle deadline")

	// A burst collapses into one buffered wake.
	for range 5 {
		first.notes <- nil
	}
	waitFor(t, func() bool { return len(first.notes) == 0 }, "listener drains the burst")
	time.Sleep(20 * time.Millisecond) // let the last received note finish its non-blocking send
	expectWakeWithin(t, wake, "a burst must wake")
	expectNoWake(t, wake, "a burst wakes once")

	// A failed wait ends the session; the listener reconnects and wakes again.
	first.notes <- errors.New("connection lost")
	expectWakeWithin(t, wake, "a reconnect must wake")
	if first.closeCount() != 1 {
		t.Fatalf("lost session closed %d times, want 1", first.closeCount())
	}
	first.mu.Lock()
	listenSQL := first.execSQL[0]
	first.mu.Unlock()
	if listenSQL != `LISTEN "foundation wake"` {
		t.Fatalf("LISTEN sql = %q, want a quoted identifier", listenSQL)
	}

	stopWithin(t, stop)
	if second.closeCount() != 1 {
		t.Fatalf("active session closed %d times on stop, want 1", second.closeCount())
	}
}

func TestWakeListenerRetriesFailedConnect(t *testing.T) {
	connector := &fakeConnector{err: errors.New("refused")}
	wake, stop := startWakeListener(context.Background(), "dsn", "ch", connector.connect, time.Millisecond)
	waitFor(t, func() bool { return connector.attemptCount() >= 3 }, "connect retries")
	expectNoWake(t, wake, "a failed connect never wakes")
	stopWithin(t, stop)
}

func TestWakeListenerFailedListenClosesConn(t *testing.T) {
	bad := &fakeWakeConn{execErr: errors.New("permission denied")}
	connector := &fakeConnector{conns: []*fakeWakeConn{bad}}
	wake, stop := startWakeListener(context.Background(), "dsn", "ch", connector.connect, time.Millisecond)
	waitFor(t, func() bool { return bad.closeCount() == 1 }, "failed LISTEN closes its connection")
	expectNoWake(t, wake, "a failed LISTEN never wakes")
	stopWithin(t, stop)
}

func TestWakeListenerStopDuringRetryWait(t *testing.T) {
	connector := &fakeConnector{err: errors.New("refused")}
	_, stop := startWakeListener(context.Background(), "dsn", "ch", connector.connect, time.Hour)
	waitFor(t, func() bool { return connector.attemptCount() == 1 }, "first connect attempt")
	stopWithin(t, stop) // must not wait for the one-hour retry timer
}

func TestConnectWakeConnRejectsBadDSN(t *testing.T) {
	conn, err := connectWakeConn(context.Background(), "postgres://%zz")
	if err == nil || conn != nil {
		t.Fatalf("connectWakeConn = %v, %v; want nil conn and error", conn, err)
	}
}

func TestStartWakeListenerStops(t *testing.T) {
	_, stop := StartWakeListener(context.Background(), "postgres://%zz", "ch")
	stopWithin(t, stop)
}
