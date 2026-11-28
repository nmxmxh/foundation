package httpserver

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/kernellane"
)

// Two servers with ReusePort bind one address, which is what lets a new process
// start before the old one drains. Without ReusePort the second bind must fail,
// so the option, not the platform, is what made the first case pass.
func TestListenReusePortAllowsASecondBindOnTheSameAddress(t *testing.T) {
	ctx := context.Background()
	if !kernellane.ReusePortSupported(ctx) {
		t.Skip("SO_REUSEPORT is not supported on this platform")
	}

	first := newSmokeServer(t)
	first.cfg.ReusePort = true
	l1, err := first.listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("first listen: %v", err)
	}
	defer closeOrFail(t, l1)
	addr := l1.Addr().String()

	second := newSmokeServer(t)
	second.cfg.ReusePort = true
	l2, err := second.listen(ctx, addr)
	if err != nil {
		t.Fatalf("second listen with ReusePort on %s: %v", addr, err)
	}
	defer closeOrFail(t, l2)

	plain := newSmokeServer(t)
	if l3, err := plain.listen(ctx, addr); err == nil {
		closeOrFail(t, l3)
		t.Fatalf("a listener without ReusePort bound %s; the option is not what allowed the second bind", addr)
	}
}

// Connections still arrive and are served through a ReusePort listener.
func TestRunServesThroughAReusePortListener(t *testing.T) {
	s := newSmokeServer(t)
	s.cfg.ReusePort = true

	var lc net.ListenConfig
	probe, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe port: %v", err)
	}
	tcpAddr, ok := probe.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("probe address is %T, want *net.TCPAddr", probe.Addr())
	}
	port := tcpAddr.Port
	closeOrFail(t, probe)
	s.cfg.Port = port

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	var conn net.Conn
	dialer := net.Dialer{Timeout: 100 * time.Millisecond}
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, err = dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatalf("dial ReusePort server: %v", err)
	}
	closeOrFail(t, conn)

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}

func closeOrFail(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}
