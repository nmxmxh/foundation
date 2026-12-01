package httpserver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/wsrouting"
)

// subscribeWS subscribes one socket to a pattern and waits for the success frame.
func subscribeWS(t *testing.T, conn *websocket.Conn, pattern string) {
	t.Helper()
	sendEnv(t, conn, requested(wsEventSubscribe, extension.Object{"pattern": extension.String(pattern)}))
	if got := readEnv(t, conn).EventType; got != "system:websocket_subscribe:v1:success" {
		t.Fatalf("subscribe response = %q", got)
	}
}

// expectWSEvent forwards an event to one target and fails if the socket stays silent.
func expectWSEvent(t *testing.T, s *Server, conn *websocket.Conn, eventType, targetUser, targetDevice string) {
	t.Helper()
	env := requested(eventType, extension.Object{})
	env.Metadata = userMetadata(targetUser, targetDevice)
	s.forwardEventToConnections(context.Background(), env)
	if got := readEnv(t, conn).EventType; got != eventType {
		t.Fatalf("forwarded event = %q, want %q", got, eventType)
	}
}

// waitWSConnectionCount waits until the registry holds want sockets.
func waitWSConnectionCount(t *testing.T, s *Server, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for wsConnectionCount(s) != want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := wsConnectionCount(s); got != want {
		t.Fatalf("registered sockets = %d, want %d", got, want)
	}
}

// ackConnectionID reads the open ack and returns its connection_id.
func ackConnectionID(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	env := readEnv(t, conn)
	if env.EventType != "identity:connection_open:v1:ack" {
		t.Fatalf("first frame = %q, want the open ack", env.EventType)
	}
	id, _ := env.Payload.GetString("connection_id")
	if id == "" {
		t.Fatalf("ack missing connection_id: %v", env.Payload)
	}
	return id
}

// A second socket that presents a known id must not silence or remove the first one.
// The id comes from the query string, and a guest needs no token to send it.
func TestWSClientIDCannotReplaceAnotherConnection(t *testing.T) {
	for _, param := range []string{"connection_id", "deviceId"} {
		t.Run(param, func(t *testing.T) {
			srv, s := newWSTestServer(t, nil)
			victim := dialWS(t, srv, param+"=known_id")
			victimID := ackConnectionID(t, victim)
			subscribeWS(t, victim, "demo:*")

			attacker := dialWS(t, srv, param+"=known_id")
			attackerID := ackConnectionID(t, attacker)
			if victimID == attackerID {
				t.Errorf("two sockets share the connection id %q", victimID)
			}
			expectWSEvent(t, s, victim, "demo:while_open:v1:success", "", "")

			if err := attacker.Close(); err != nil {
				t.Fatalf("close attacker: %v", err)
			}
			waitWSConnectionCount(t, s, 1)
			expectWSEvent(t, s, victim, "demo:after_close:v1:success", "", "")
		})
	}
}

// A client that names a server-generated id must not take over that socket.
func TestWSClientCannotClaimServerConnectionID(t *testing.T) {
	srv, s := newWSTestServer(t, nil)
	victim := dialWS(t, srv, "")
	victimID := ackConnectionID(t, victim)
	subscribeWS(t, victim, "demo:*")

	attacker := dialWS(t, srv, "connection_id="+victimID)
	if got := ackConnectionID(t, attacker); got == victimID {
		t.Errorf("attacker received the server id of another socket: %q", got)
	}
	if err := attacker.Close(); err != nil {
		t.Fatalf("close attacker: %v", err)
	}
	waitWSConnectionCount(t, s, 1)
	expectWSEvent(t, s, victim, "demo:claimed:v1:success", "", "")
}

// The drain must close each socket, also when two sockets share a client id.
func TestDrainClosesEverySocketThatSharesADeviceID(t *testing.T) {
	srv, s := newWSTestServer(t, nil)
	clients := []*websocket.Conn{dialWS(t, srv, "deviceId=shared"), dialWS(t, srv, "deviceId=shared")}
	results := make(chan error, len(clients))
	for _, c := range clients {
		go func() { results <- readUntilClose(t, c) }()
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.DrainWebSockets(ctx); err != nil {
		t.Errorf("drain: %v", err)
	}
	for range clients {
		if err := <-results; !websocket.IsCloseError(err, websocket.CloseGoingAway) {
			t.Errorf("client saw %v, want close 1001", err)
		}
	}
}

// A reconnect with the same deviceId can arrive before the old socket ends.
// The new socket must keep its device target after the old socket ends.
func TestWSReconnectWithSameDeviceIDKeepsDelivery(t *testing.T) {
	srv, s := newWSTestServer(t, map[string]wsHandler{
		"identity:authenticate_connection:v1:requested": func(context.Context, extension.Object) (any, error) {
			return map[string]any{"user_id": "user_1"}, nil
		},
	})
	router := wsrouting.NewRouter(nil, "reconnect-server")
	s.ws.WithRouter(router)

	old := dialWS(t, srv, "deviceId=dev_re")
	_ = ackConnectionID(t, old)
	signInWS(t, old)
	fresh := dialWS(t, srv, "deviceId=dev_re")
	freshID := ackConnectionID(t, fresh)
	signInWS(t, fresh)
	subscribeWS(t, fresh, "demo:*")

	_ = old.Close()
	waitWSConnectionCount(t, s, 1)
	if got := waitForRouterCount(router, 1); got != 1 {
		t.Fatalf("router connections = %d, want 1", got)
	}
	expectWSEvent(t, s, fresh, "demo:reconnected:v1:success", "user_1", "dev_re")
	if info, ok := router.GetLocalConnectionByDevice("dev_re"); !ok || info.ConnectionID != freshID {
		t.Fatalf("device route = %+v (%v), want %q", info, ok, freshID)
	}
}

// signInWS runs the connection-auth command on one socket.
func signInWS(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	sendEnv(t, conn, requested("identity:authenticate_connection:v1:requested", extension.Object{}))
	if got := readEnv(t, conn).EventType; got != "identity:authenticate_connection:v1:success" {
		t.Fatalf("auth response = %q", got)
	}
}

// The client id stays usable as a label: the ack, the disconnect hook, and device targets carry it.
func TestWSClientConnectionIDStaysALabel(t *testing.T) {
	closed := make(chan ConnectionClosed, 1)
	srv, s := newWSTestServer(t, map[string]wsHandler{})
	s.OnConnectionClosed(func(_ context.Context, event ConnectionClosed) { closed <- event })

	conn := dialWS(t, srv, "connection_id=tab_1&deviceId=dev_label")
	ack := readEnv(t, conn)
	if got, _ := ack.Payload.GetString("client_connection_id"); got != "tab_1" {
		t.Fatalf("ack client_connection_id = %q, want tab_1", got)
	}
	serverID, _ := ack.Payload.GetString("connection_id")
	authenticateWSConn(t, s, "dev_label", "user_1")
	subscribeWS(t, conn, "demo:*")
	for _, target := range []string{"tab_1", "dev_label", serverID} {
		expectWSEvent(t, s, conn, "demo:labelled:v1:success", "user_1", target)
	}

	_ = conn.Close()
	select {
	case event := <-closed:
		if event.ConnectionID != serverID || event.ClientConnectionID != "tab_1" || event.DeviceID != "dev_label" {
			t.Fatalf("closed = %+v, want server id %q and label tab_1", event, serverID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the disconnect hook was never called")
	}
}

// A client label narrows a user target. Alone it must not deliver, because a client chooses it.
func TestWSClientLabelAloneNeverGrantsDelivery(t *testing.T) {
	for _, signedInAs := range []string{"", "user_2"} {
		t.Run("holder="+signedInAs, func(t *testing.T) {
			srv, s := newWSTestServer(t, nil)
			holder := dialWS(t, srv, "connection_id=tab_1&deviceId=dev_1")
			serverID := ackConnectionID(t, holder)
			if signedInAs != "" {
				authenticateWSConn(t, s, "dev_1", signedInAs)
			}
			subscribeWS(t, holder, "demo:*")

			for _, label := range []string{"dev_1", "tab_1"} {
				for _, user := range []string{"", "user_1"} {
					env := requested("demo:private:v1:success", extension.Object{})
					env.Metadata = userMetadata(user, label)
					s.forwardEventToConnections(context.Background(), env)
				}
			}
			// This event comes last, so it proves that the socket received none of the others.
			expectWSEvent(t, s, holder, "demo:mine:v1:success", "", serverID)
		})
	}
}

// ctxStrictRedis records each publish and fails on a context that ended, as a real client does.
type ctxStrictRedis struct {
	redis.Client
	unregistered chan error
}

func (c *ctxStrictRedis) Incr(context.Context, string) (int64, error) { return 1, nil }

func (c *ctxStrictRedis) Expire(context.Context, string, time.Duration) (bool, error) {
	return true, nil
}

func (c *ctxStrictRedis) Publish(ctx context.Context, channel string, _ []byte) error {
	if channel != "wsroute:unregister" {
		return nil
	}
	err := ctx.Err()
	if _, bounded := ctx.Deadline(); err == nil && !bounded {
		err = errors.New("publish has no deadline")
	}
	c.unregistered <- err
	return err
}

// The teardown cancels the connection context, but the route publish must still run.
func TestWSUnregisterPublishesRouteAfterTheConnectionContextEnds(t *testing.T) {
	srv, s := newWSTestServer(t, nil)
	client := &ctxStrictRedis{unregistered: make(chan error, 1)}
	s.ws.WithRouter(wsrouting.NewRouter(client, "ctx-server"))
	conn := dialWS(t, srv, "deviceId=dev_ctx")
	_ = ackConnectionID(t, conn)
	_ = conn.Close()
	select {
	case err := <-client.unregistered:
		if err != nil {
			t.Fatalf("unregister publish: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no unregister publish")
	}
}

// An unregister must not remove a registry entry that belongs to another connection.
func TestUnregisterWSConnectionKeepsAnotherEntry(t *testing.T) {
	s := newTestWSRuntimeServer(2)
	stored := &wsConnection{id: "same", conn: &failingWSConn{}}
	stale := &wsConnection{id: "same", conn: &failingWSConn{}}
	if !s.registerWSConnection(context.Background(), stored) {
		t.Fatal("register failed")
	}
	s.ws.connectionCnt.Add(1)
	s.unregisterWSConnection(context.Background(), stale)
	if got, ok := s.ws.connections.Load("same"); !ok || got != stored {
		t.Fatal("unregister removed the entry of another connection")
	}
}
