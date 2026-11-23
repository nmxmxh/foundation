package httpserver

import (
	"context"
	"time"

	"github.com/gorilla/websocket"
)

// WSDrainSpread is the longest time that DrainWebSockets spends to send close frames.
// Paced closes spread client reconnects across the next instance, not into one spike.
const WSDrainSpread = 5 * time.Second

// wsDrainCloseInterval is the pace for a small drain. 1,000 sockets close in 1 second.
const wsDrainCloseInterval = time.Millisecond

// wsCloseGrace is the time that a client has to answer a close frame.
// After it, the read deadline ends the reader and the socket closes.
const wsCloseGrace = 2 * time.Second

// wsDrainPoll is the interval at which DrainWebSockets checks for sockets that remain.
const wsDrainPoll = 10 * time.Millisecond

// DrainWebSockets closes every WebSocket with close code 1001 (going away).
// It then waits for each socket to unregister and for each OnConnectionClosed callback to end.
//
// http.Server.Shutdown does not close hijacked connections. Without a drain, a process exit
// drops each socket with no close frame and loses the disconnect cleanup.
// Run and Serve call it during shutdown. An application with its own http.Server must call it.
//
// New upgrades are rejected from the first call. The return value is ctx.Err()
// if sockets or callbacks remain at the deadline.
func (s *Server) DrainWebSockets(ctx context.Context) error {
	if s == nil || s.ws == nil {
		return nil
	}
	s.ws.draining.Store(true)
	conns := s.snapshotWSConnections()
	s.closeWSConnectionsPaced(ctx, conns, wsDrainSpreadFor(ctx, len(conns)))
	if err := s.waitWSUnregistered(ctx); err != nil {
		return err
	}
	return s.waitWSCleanup(ctx)
}

// wsDrainSpreadFor returns the pacing window for n sockets.
// It is the smallest of n close intervals, WSDrainSpread, and half the time to the deadline.
func wsDrainSpreadFor(ctx context.Context, n int) time.Duration {
	if n <= 1 {
		return 0
	}
	spread := min(time.Duration(n)*wsDrainCloseInterval, WSDrainSpread)
	if deadline, ok := ctx.Deadline(); ok {
		spread = min(spread, time.Until(deadline)/2)
	}
	return max(spread, 0)
}

func (s *Server) snapshotWSConnections() []*wsConnection {
	conns := make([]*wsConnection, 0, s.ws.connectionCnt.Load())
	s.ws.connections.Range(func(_, value any) bool {
		if conn, ok := value.(*wsConnection); ok {
			conns = append(conns, conn)
		}
		return true
	})
	return conns
}

// closeWSConnectionsPaced sends a close frame to each socket at an even pace across spread.
// If ctx ends first, it closes the remaining sockets at once.
func (s *Server) closeWSConnectionsPaced(ctx context.Context, conns []*wsConnection, spread time.Duration) {
	start := time.Now()
	for i, conn := range conns {
		if spread > 0 && ctx.Err() == nil {
			due := start.Add(spread * time.Duration(i) / time.Duration(len(conns)))
			if wait := time.Until(due); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
				case <-timer.C:
				}
				timer.Stop()
			}
		}
		s.closeWSGoingAway(conn)
	}
}

// waitWSUnregistered waits until no socket is registered.
// Each poll also closes a socket that registered after the snapshot.
// At the deadline it closes each remaining socket without a close handshake.
func (s *Server) waitWSUnregistered(ctx context.Context) error {
	ticker := time.NewTicker(wsDrainPoll)
	defer ticker.Stop()
	for s.ws.connectionCnt.Load() > 0 {
		select {
		case <-ctx.Done():
			for _, conn := range s.snapshotWSConnections() {
				_ = conn.conn.Close()
			}
			return ctx.Err()
		case <-ticker.C:
			for _, conn := range s.snapshotWSConnections() {
				s.closeWSGoingAway(conn)
			}
		}
	}
	return nil
}

// waitWSCleanup waits for the unregisters and OnConnectionClosed callbacks that still run.
func (s *Server) waitWSCleanup(ctx context.Context) error {
	ticker := time.NewTicker(wsDrainPoll)
	defer ticker.Stop()
	for s.ws.cleanupPending.Load() > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// closeWSGoingAway starts the close handshake for one socket. It runs once per socket.
// The reader ends when the client answers or when the grace period ends.
// Then the normal unregister path closes the socket and runs the cleanup callback.
func (s *Server) closeWSGoingAway(conn *wsConnection) {
	if conn == nil || !conn.goingAway.CompareAndSwap(false, true) {
		return
	}
	deadline := time.Now().Add(wsCloseGrace)
	msg := websocket.FormatCloseMessage(websocket.CloseGoingAway, "server shutting down")
	if err := conn.conn.WriteControl(websocket.CloseMessage, msg, deadline); err != nil {
		// The socket cannot take a close frame, so close it now.
		_ = conn.conn.Close()
		return
	}
	if err := conn.conn.SetReadDeadline(deadline); err != nil {
		_ = conn.conn.Close()
	}
}
