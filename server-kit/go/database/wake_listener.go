package database

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// wakeListenerRetry is how long a lost listener waits before reconnecting.
// Callers always have an idle fallback (they poll on their own schedule), so
// a slow reconnect costs latency, never correctness.
const wakeListenerRetry = 30 * time.Second

// StartWakeListener holds one dedicated PostgreSQL connection LISTENing on
// channel and turns its notifications into wakes.
//
// It exists for outbox-style workers: a transaction inserts work and fires
// pg_notify, and the worker wakes at once instead of waiting for its next poll.
// PostgreSQL delivers a notification only after the transaction commits, so a
// wake never announces work that a rollback undid.
//
// The returned channel has a buffer of one and every send is non-blocking, so
// a burst of notifications collapses into a single wake and a slow consumer is
// never blocked behind them. A wake is also sent on every (re)connect, because
// notifications sent while the connection was down are lost. The connection is
// separate from any pool: a LISTEN pins its session.
//
// stop cancels the listener and waits for it to close its connection.
func StartWakeListener(ctx context.Context, dsn, channel string) (wake <-chan struct{}, stop func()) {
	return startWakeListener(ctx, dsn, channel, connectWakeConn, wakeListenerRetry)
}

// wakeConn is the part of *pgx.Conn that the listener uses. Tests supply a fake.
type wakeConn interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	WaitForNotification(ctx context.Context) (*pgconn.Notification, error)
	Close(ctx context.Context) error
}

// wakeConnector opens one listener connection.
type wakeConnector func(ctx context.Context, dsn string) (wakeConn, error)

// connectWakeConn opens a dedicated pgx connection outside any pool.
func connectWakeConn(ctx context.Context, dsn string) (wakeConn, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err // never wrap a nil *pgx.Conn in a non-nil interface
	}
	return conn, nil
}

func startWakeListener(ctx context.Context, dsn, channel string, connect wakeConnector, retry time.Duration) (<-chan struct{}, func()) {
	signals := make(chan struct{}, 1)
	listenCtx, cancel := context.WithCancel(ctx)
	var done sync.WaitGroup
	done.Add(1)
	go func() {
		defer done.Done()
		for listenCtx.Err() == nil {
			listenSession(listenCtx, dsn, channel, connect, signals)
			timer := time.NewTimer(retry)
			select {
			case <-listenCtx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
	}()
	return signals, func() {
		cancel()
		done.Wait()
	}
}

func signalWake(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

// listenSession runs one connection until it fails or ctx ends.
func listenSession(ctx context.Context, dsn, channel string, connect wakeConnector, wake chan<- struct{}) {
	connectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	conn, err := connect(connectCtx, dsn)
	cancel()
	if err != nil {
		return
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		_ = conn.Close(closeCtx)
	}()
	setupCtx, setupCancel := context.WithTimeout(ctx, 5*time.Second)
	_, err = conn.Exec(setupCtx, "LISTEN "+pgx.Identifier{channel}.Sanitize())
	setupCancel()
	if err != nil {
		return
	}
	signalWake(wake)
	for ctx.Err() == nil {
		waitCtx, waitCancel := context.WithTimeout(ctx, 60*time.Second)
		_, err = conn.WaitForNotification(waitCtx)
		waitCancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return
		}
		signalWake(wake)
	}
}
