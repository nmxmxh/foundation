package eventlog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/worker"
)

func envOf(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestMaintenanceConfigFromEnv(t *testing.T) {
	if _, err := MaintenanceConfigFromEnv(nil); err == nil {
		t.Fatal("nil getenv must fail")
	}
	cfg, err := MaintenanceConfigFromEnv(envOf(nil))
	if err != nil || cfg.Enabled {
		t.Fatalf("no archive dir must leave maintenance off: %+v, %v", cfg, err)
	}
	cfg, err = MaintenanceConfigFromEnv(envOf(map[string]string{EnvArchiveDir: " /data/eventlog "}))
	if err != nil || !cfg.Enabled || cfg.Interval != time.Hour || cfg.Options.Retention != DefaultRetention ||
		cfg.Options.ArchiveUnpublished || cfg.Options.Archive.(DirArchiveSink).Root != "/data/eventlog" {
		t.Fatalf("defaults = %+v, %v", cfg, err)
	}
	cfg, err = MaintenanceConfigFromEnv(envOf(map[string]string{
		EnvArchiveDir: "/a", EnvRetention: "48h", EnvMaintenanceTick: "15m", EnvArchiveUnpublished: "true",
	}))
	if err != nil || cfg.Options.Retention != 48*time.Hour || cfg.Interval != 15*time.Minute || !cfg.Options.ArchiveUnpublished {
		t.Fatalf("explicit = %+v, %v", cfg, err)
	}
	for name, env := range map[string]map[string]string{
		"bad retention":   {EnvArchiveDir: "/a", EnvRetention: "1 day"},
		"short retention": {EnvArchiveDir: "/a", EnvRetention: "5m"},
		"short interval":  {EnvArchiveDir: "/a", EnvMaintenanceTick: "1s"},
		"bad interval":    {EnvArchiveDir: "/a", EnvMaintenanceTick: "hourly"},
		"bad unpublished": {EnvArchiveDir: "/a", EnvArchiveUnpublished: "maybe"},
	} {
		if _, err := MaintenanceConfigFromEnv(envOf(env)); err == nil {
			t.Errorf("%s: must fail, never fall back to a default", name)
		}
	}
}

type recordingMaintenanceLogger struct {
	calls int
	msg   string
}

func (r *recordingMaintenanceLogger) InfoContext(_ context.Context, msg string, _ ...any) {
	r.calls++
	r.msg = msg
}

func TestMaintenanceProcessor(t *testing.T) {
	if _, err := NewMaintenanceProcessor(nil, MaintenanceOptions{DiscardWithoutArchive: true}, nil); !errors.Is(err, ErrStoreRequired) {
		t.Fatalf("nil db error = %v", err)
	}
	if _, err := NewMaintenanceProcessor(&scriptDB{}, MaintenanceOptions{}, nil); !errors.Is(err, ErrArchiveSinkRequired) {
		t.Fatalf("no sink error = %v", err)
	}
	day := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	db := &scriptDB{chunks: [][]ArchivedEvent{archivedOn(day, 1, 2)}}
	p, err := NewMaintenanceProcessor(db, MaintenanceOptions{DiscardWithoutArchive: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind() != MaintenanceJobKind || p.Queue() != MaintenanceQueue || p.MaxAttempts() != maintenanceMaxAttempts {
		t.Fatalf("processor identity = %s/%s/%d", p.Kind(), p.Queue(), p.MaxAttempts())
	}
	if err := p.Handle(context.Background(), worker.Job{}); err != nil || len(db.deleted) != 1 {
		t.Fatalf("Handle() = %v, deleted = %v", err, db.deleted)
	}
	recLog := &recordingMaintenanceLogger{}
	loggedDB := &scriptDB{chunks: [][]ArchivedEvent{archivedOn(day, 3, 4)}}
	loggedProc, err := NewMaintenanceProcessor(loggedDB, MaintenanceOptions{DiscardWithoutArchive: true}, recLog)
	if err != nil {
		t.Fatal(err)
	}
	if err := loggedProc.Handle(context.Background(), worker.Job{}); err != nil || recLog.calls != 1 || recLog.msg != "event log maintenance" {
		t.Fatalf("Handle() with logger = %v, calls=%d msg=%q", err, recLog.calls, recLog.msg)
	}
	boom := errors.New("boom")
	failing, _ := NewMaintenanceProcessor(&scriptDB{tableErr: boom}, MaintenanceOptions{DiscardWithoutArchive: true}, nil)
	if err := failing.Handle(context.Background(), worker.Job{}); !errors.Is(err, boom) {
		t.Fatalf("Handle() error = %v, want boom so River retries", err)
	}
}

// Each tick needs its own key. A constant key would let the engine's replay
// guard treat every later tick as a duplicate and skip it.
func TestMaintenanceJobKeysChangePerPeriod(t *testing.T) {
	at := time.Date(2026, 11, 11, 10, 20, 0, 0, time.UTC)
	a := maintenanceJob(at, time.Hour)
	b := maintenanceJob(at.Add(30*time.Minute), time.Hour)
	c := maintenanceJob(at.Add(time.Hour), time.Hour)
	if a.IdempotencyKey != b.IdempotencyKey || a.IdempotencyKey == c.IdempotencyKey {
		t.Fatalf("keys = %q %q %q; want one key per hour", a.IdempotencyKey, b.IdempotencyKey, c.IdempotencyKey)
	}
	if a.Kind() != MaintenanceJobKind || !strings.HasPrefix(a.CorrelationID, "eventlog-maintenance-") {
		t.Fatalf("job = %+v", a)
	}
	if MaintenancePeriodicJob(time.Second) == nil || MaintenancePeriodicJob(time.Hour) == nil {
		t.Fatal("periodic job must be built")
	}
}

func TestRegisterMaintenance(t *testing.T) {
	jobs, err := RegisterMaintenance(nil, &scriptDB{}, envOf(nil))
	if err != nil || jobs != nil {
		t.Fatalf("disabled = %v, %v; want no jobs and no error", jobs, err)
	}
	enabled := envOf(map[string]string{EnvArchiveDir: t.TempDir()})
	if _, err := RegisterMaintenance(nil, &scriptDB{}, enabled); err == nil {
		t.Fatal("enabled without an engine must fail")
	}
	if _, err := RegisterMaintenance(worker.NewEngine(nil, nil), nil, enabled); !errors.Is(err, ErrStoreRequired) {
		t.Fatalf("enabled without a db error = %v", err)
	}
	if _, err := RegisterMaintenance(worker.NewEngine(nil, nil), &scriptDB{}, envOf(map[string]string{EnvArchiveDir: "/a", EnvRetention: "x"})); err == nil {
		t.Fatal("bad env must fail registration")
	}
	engine := worker.NewEngine(nil, nil)
	jobs, err = RegisterMaintenance(engine, &scriptDB{}, enabled)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("enabled = %v, %v", jobs, err)
	}
	workers := river.NewWorkers()
	if err := engine.AddToWorkers(workers); err != nil {
		t.Fatal(err)
	}
	if _, ok := engine.RiverQueueConfig(nil)[MaintenanceQueue]; !ok {
		t.Fatal("the maintenance queue must get workers even when the app map lacks it")
	}
}

func TestMaintainArchiveUnpublishedQuery(t *testing.T) {
	m := maintainer{opts: MaintenanceOptions{ArchiveUnpublished: true}}
	if m.settled() != `$1::int > 0` {
		t.Fatalf("settled() = %q", m.settled())
	}
	m.opts.ArchiveUnpublished = false
	if m.settled() != settledPredicate {
		t.Fatalf("settled() = %q", m.settled())
	}
}
