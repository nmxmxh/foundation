package startup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/healthcheck"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/resilience"
)

var smallHermes = hermes.RuntimeStoreOptions{IndexedFields: []string{"state"}, MaxRecordsPerScope: 16, MaxBytesPerScope: 1 << 20}

func memoryStore(t *testing.T) *hermes.ProjectedRuntimeStore {
	t.Helper()
	store, err := OpenRuntimeStore(context.Background(), StoreOptions{Driver: database.DriverMemory, Hermes: smallHermes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

// testRedis fails each call after limit calls.
type testRedis struct {
	redis.Client
	limit int
	keys  []string
}

func (r *testRedis) call(key string) error {
	r.keys = append(r.keys, key)
	if len(r.keys) > r.limit {
		return errPlanned
	}
	return nil
}
func (r *testRedis) Incr(_ context.Context, key string) (int64, error) { return 1, r.call(key) }
func (r *testRedis) Expire(_ context.Context, key string, _ time.Duration) (bool, error) {
	return true, r.call(key)
}
func (r *testRedis) Get(context.Context, string) ([]byte, error)           { return nil, errPlanned }
func (r *testRedis) Set(context.Context, string, any, time.Duration) error { return errPlanned }

func (r *testRedis) XReadGroupPending(context.Context, string, string, string, int64) ([]redis.StreamMessage, error) {
	return nil, errPlanned
}

func (r *testRedis) XReadGroup(context.Context, string, string, string, int64) ([]redis.StreamMessage, error) {
	return nil, errPlanned
}

func TestOpenRuntimeStoreReportsErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := OpenRuntimeStore(ctx, StoreOptions{Driver: database.DriverPostgres, DatabaseURL: "://bad"}); err == nil {
		t.Error("an invalid database URL was accepted")
	}
}

func TestCacheStateStore(t *testing.T) {
	ctx := context.Background()
	db, err := database.Connect(ctx, "", database.DriverMemory)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, driver := range []string{"", " OFF "} {
		if got, err := CacheStateStore(ctx, db, StateCacheOptions{Driver: driver}, nil); err != nil || got != db {
			t.Errorf("driver %q: %v, %v", driver, got, err)
		}
	}
	if _, err := CacheStateStore(ctx, db, StateCacheOptions{Driver: "disk"}, nil); err == nil {
		t.Error("an unknown cache driver was accepted")
	}
	if _, err := CacheStateStore(ctx, nil, StateCacheOptions{Driver: "memory"}, nil); err == nil {
		t.Error("a nil store was accepted")
	}

	if _, err := db.UpsertRecord(ctx, database.DomainRecord{Domain: "d", Collection: "c", OrganizationID: "o", RecordID: "r"}); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]StateCacheOptions{
		"memory":               {Driver: "memory"},
		"redis without client": {Driver: "redis"},
		"redis outage":         {Driver: "redis", Redis: &testRedis{}},
	} {
		opts.TTL, opts.NegativeTTL, opts.Prefix = time.Minute, time.Second, "app"
		cached, err := CacheStateStore(ctx, db, opts, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for range 2 { // The second read uses the cache, or reports a second failure.
			if _, found, err := cached.GetRecord(ctx, "d", "c", "o", "r"); err != nil || !found {
				t.Errorf("%s: read failed: %v, found %v", name, err, found)
			}
		}
	}
}

func TestParseProjectionScope(t *testing.T) {
	if got, err := parseProjectionScope(" d : c : o "); err != nil || got != (projectionScope{"d", "c", "o"}) {
		t.Errorf("scope = %+v, %v", got, err)
	}
	for _, raw := range []string{"", "d:c", "d:c:o:x", "d::o"} {
		if _, err := parseProjectionScope(raw); err == nil {
			t.Errorf("scope %q was accepted", raw)
		}
	}
}

func TestProjectionScopesTolerateBadInput(t *testing.T) {
	projected := memoryStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	scopes := []string{"bad", "d:c:o"}
	WarmProjectionScopes(ctx, projected, scopes, nil)
	TailProjectionEnvelopes(ctx, projected, &testRedis{}, scopes, nil)
	TailProjectionEnvelopes(ctx, projected, nil, scopes, nil)
	cancel()
	// A canceled context makes each warm fail. Neither call may panic or block.
	WarmProjectionScopes(ctx, projected, []string{"d:c:other"}, nil)
	TailProjectionEnvelopes(ctx, projected, &testRedis{}, []string{"d:c:other"}, nil)
}

func TestRunTailerRestartsUntilTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	runTailer(ctx, func(context.Context) error {
		if runs++; runs == 3 {
			cancel()
		}
		return errPlanned
	}, time.Millisecond, "d:c:o", loggerOrDefault(nil))
	if runs != 3 {
		t.Fatalf("runs = %d", runs)
	}

	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	runTailer(ctx, func(context.Context) error { return errPlanned }, time.Hour, "d:c:o", loggerOrDefault(nil))
}

func TestRegisterHealthChecks(t *testing.T) {
	checker := healthcheck.New(healthcheck.Config{ServiceName: "test", DefaultTimeout: time.Second})
	RegisterHealthChecks(checker, memoryStore(t), &testRedis{limit: 2})
	got := checker.RunChecks(context.Background(), false)
	if len(got.Checks) != 3 {
		t.Fatalf("checks = %+v", got.Checks)
	}
	empty := healthcheck.New(healthcheck.Config{ServiceName: "test"})
	RegisterHealthChecks(empty, nil, nil)
	if n := len(empty.RunChecks(context.Background(), false).Checks); n != 0 {
		t.Fatalf("nil dependencies added %d checks", n)
	}
}

func TestRegisterResilience(t *testing.T) {
	RegisterResilience(nil, nil, nil)
	runtime, err := resilience.New(context.Background(), resilience.DefaultConfig("test"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runtime.Close(context.Background()) }()
	plain, err := database.Connect(context.Background(), "", database.DriverMemory)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	RegisterResilience(runtime, plain, nil)
	if runtime.GetCircuitBreaker("database") == nil || runtime.GetCircuitBreaker("hermes") != nil {
		t.Error("a store without Hermes must add the database only")
	}
	RegisterResilience(runtime, memoryStore(t), &testRedis{})
	if runtime.GetCircuitBreaker("hermes") == nil || runtime.GetCircuitBreaker("redis") == nil {
		t.Error("hermes or redis is missing")
	}
}

func TestRedisProbeReportsEachError(t *testing.T) {
	for limit, wantErr := range []bool{true, true, false} {
		client := &testRedis{limit: limit}
		if err := redisProbe(client, "key")(context.Background()); errors.Is(err, errPlanned) != wantErr {
			t.Errorf("limit %d: err = %v", limit, err)
		}
	}
}
