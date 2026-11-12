package database

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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
