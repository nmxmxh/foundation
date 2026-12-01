package wsrouting

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
)

func registerDevice(t *testing.T, r *Router, connectionID, deviceID, userID string) {
	t.Helper()
	if err := r.Register(context.Background(), ConnectionInfo{ConnectionID: connectionID, DeviceID: deviceID, UserID: userID}); err != nil {
		t.Fatalf("register %s: %v", connectionID, err)
	}
}

func unregisterConnection(t *testing.T, r *Router, connectionID string) {
	t.Helper()
	if err := r.Unregister(context.Background(), connectionID); err != nil {
		t.Fatalf("unregister %s: %v", connectionID, err)
	}
}

func assertDeviceConnection(t *testing.T, r *Router, deviceID, want string) {
	t.Helper()
	got, ok, err := r.ResolveDeviceConnection(context.Background(), deviceID)
	if err != nil || got != want || ok != (want != "") {
		t.Fatalf("device %s resolves to %q (%v, %v), want %q", deviceID, got, ok, err, want)
	}
	info, ok := r.GetLocalConnectionByDevice(deviceID)
	if ok != (want != "") || (ok && info.ConnectionID != want) {
		t.Fatalf("GetLocalConnectionByDevice = %+v (%v), want %q", info, ok, want)
	}
}

// A guest that presents a known device id must not take the device route.
func TestGuestCannotTakeOrRemoveADeviceRoute(t *testing.T) {
	r := NewRouter(nil, "server-1")
	registerDevice(t, r, "victim", "device-1", "user-1")
	registerDevice(t, r, "guest", "device-1", "")
	assertDeviceConnection(t, r, "device-1", "victim")

	unregisterConnection(t, r, "guest")
	assertDeviceConnection(t, r, "device-1", "victim")
}

// The route falls back to a remaining connection when its current connection ends.
func TestDeviceRouteFallsBackToARemainingConnection(t *testing.T) {
	r := NewRouter(nil, "server-1")
	registerDevice(t, r, "first", "device-1", "user-1")
	registerDevice(t, r, "guest", "device-1", "")
	registerDevice(t, r, "second", "device-1", "user-1")
	assertDeviceConnection(t, r, "device-1", "second")

	unregisterConnection(t, r, "second")
	assertDeviceConnection(t, r, "device-1", "first")
	unregisterConnection(t, r, "first")
	assertDeviceConnection(t, r, "device-1", "guest")
	unregisterConnection(t, r, "guest")
	assertDeviceConnection(t, r, "device-1", "")
}

// A reconnect starts as a guest. It becomes the route when it signs in.
func TestDeviceRouteMovesToAReconnectThatSignsIn(t *testing.T) {
	r := NewRouter(nil, "server-1")
	ctx := context.Background()
	registerDevice(t, r, "old", "device-1", "user-1")
	registerDevice(t, r, "new", "device-1", "")
	if err := r.UpdateAuth(ctx, "new", "user-1"); err != nil {
		t.Fatalf("update auth: %v", err)
	}
	assertDeviceConnection(t, r, "device-1", "new")

	// A logout gives the route back to the connection that is still signed in.
	if err := r.UpdateAuth(ctx, "new", ""); err != nil {
		t.Fatalf("clear auth: %v", err)
	}
	assertDeviceConnection(t, r, "device-1", "old")
}

// A device target reaches each connection of one user on each delivery path.
func TestDeviceTargetReachesEveryConnection(t *testing.T) {
	r := NewRouter(nil, "server-1")
	ctx := context.Background()
	want := []string{"a", "b", "c"}
	for _, id := range want {
		registerDevice(t, r, id, "device-1", "")
	}
	target := TargetedDelivery{TargetType: "device", TargetID: "device-1"}
	check := func(path string, got []string, err error) {
		t.Helper()
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s = %v (%v), want %v", path, got, err, want)
		}
	}

	got, err := r.ResolveTargets(ctx, target)
	check("ResolveTargets", got, err)

	var each []string
	count, err := r.ForEachTarget(ctx, target, func(id string) bool {
		each = append(each, id)
		return true
	})
	check("ForEachTarget", each, err)
	if count != len(want) {
		t.Fatalf("ForEachTarget count = %d", count)
	}
	var batched []string
	count, err = r.ForEachTargetBatch(ctx, target, 2, func(ids []string) bool {
		batched = append(batched, ids...)
		return true
	})
	check("ForEachTargetBatch", batched, err)
	if count != len(want) {
		t.Fatalf("ForEachTargetBatch count = %d", count)
	}

	stopped := 0
	if _, err = r.ForEachTarget(ctx, target, func(string) bool { stopped++; return stopped < 2 }); err != nil || stopped != 2 {
		t.Fatalf("ForEachTarget visits after stop = %d (%v), want 2", stopped, err)
	}
	stopped = 0
	if _, err = r.ForEachTargetBatch(ctx, target, 1, func([]string) bool { stopped++; return stopped < 2 }); err != nil || stopped != 2 {
		t.Fatalf("ForEachTargetBatch visits after stop = %d (%v), want 2", stopped, err)
	}
}

// A device target must not reach a guest or another user while a signed-in connection holds the device.
func TestDeviceTargetReachesOnlyTheUserThatHoldsTheDevice(t *testing.T) {
	r := NewRouter(nil, "server-1")
	ctx := context.Background()
	registerDevice(t, r, "early-guest", "device-1", "")
	registerDevice(t, r, "victim-1", "device-1", "user-1")
	registerDevice(t, r, "other", "device-1", "user-2")
	registerDevice(t, r, "guest", "device-1", "")
	registerDevice(t, r, "victim-2", "device-1", "user-1")
	assertDeviceConnection(t, r, "device-1", "victim-2")

	target := TargetedDelivery{TargetType: "device", TargetID: "device-1"}
	expectTarget := func(want ...string) {
		t.Helper()
		got, err := r.ResolveTargets(ctx, target)
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("ResolveTargets = %v (%v), want %v", got, err, want)
		}
		var each, batched []string
		if _, err = r.ForEachTarget(ctx, target, func(id string) bool { each = append(each, id); return true }); err != nil {
			t.Fatalf("ForEachTarget: %v", err)
		}
		if _, err = r.ForEachTargetBatch(ctx, target, 0, func(ids []string) bool { batched = append(batched, ids...); return true }); err != nil {
			t.Fatalf("ForEachTargetBatch: %v", err)
		}
		slices.Sort(each)
		slices.Sort(batched)
		if !slices.Equal(each, want) || !slices.Equal(batched, want) {
			t.Fatalf("visited %v and %v, want %v", each, batched, want)
		}
	}
	expectTarget("victim-1", "victim-2")

	unregisterConnection(t, r, "victim-2")
	assertDeviceConnection(t, r, "device-1", "victim-1")
	unregisterConnection(t, r, "victim-1")
	expectTarget("other")
	unregisterConnection(t, r, "other")
	expectTarget("early-guest", "guest")
}

// The server must not announce that a device left while the device has another local connection.
func TestUnregisterIsPublishedOnlyForTheLastDeviceConnection(t *testing.T) {
	client := redis.NewMemoryClient("test")
	defer func() { _ = client.Close() }()
	ctx := context.Background()
	messages, stop, err := client.Subscribe(ctx, "wsroute:unregister")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer stop()

	r := NewRouter(client, "server-1")
	registerDevice(t, r, "victim", "device-1", "user-1")
	registerDevice(t, r, "guest", "device-1", "")
	registerDevice(t, r, "sentinel", "device-2", "")
	unregisterConnection(t, r, "guest")
	unregisterConnection(t, r, "sentinel") // Ordered after the guest, so it proves that nothing came before.
	expectPublish := func(want string) {
		t.Helper()
		select {
		case msg := <-messages:
			if string(msg) != want {
				t.Fatalf("published %q, want %q", msg, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no publish, want %q", want)
		}
	}
	expectPublish("device-2:server-1:unregister")
	unregisterConnection(t, r, "victim")
	expectPublish("device-1:server-1:unregister")
}

// Registrations that share a device id but not a user must each write their user route.
func TestRegisterDoesNotCoalesceDifferentUsers(t *testing.T) {
	client := &mockSingleflightRedisClient{delay: 50 * time.Millisecond}
	r := NewRouter(client, "server-1")
	errs := make(chan error, 2)
	for _, user := range []string{"", "user-1"} {
		go func() {
			errs <- r.registerRoute(context.Background(), ConnectionInfo{ConnectionID: "c" + user, DeviceID: "device-1", UserID: user})
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("register: %v", err)
		}
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	// Two device keys and one user key.
	if client.incrCount != 3 {
		t.Fatalf("Incr calls = %d, want 3", client.incrCount)
	}
}
