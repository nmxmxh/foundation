package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	kitstartup "github.com/nmxmxh/ovasabi_foundation/server-kit/go/startup"

	"{{MODULE_PATH}}/internal/config"
	"{{MODULE_PATH}}/internal/startup"
	"{{MODULE_PATH}}/internal/worker"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		// The logger is asynchronous, so an exit can drop its last message.
		_, _ = fmt.Fprintf(os.Stderr, "worker failed: %v\n", err)
		cancel()
		os.Exit(1) //nolint:gocritic // cancel ran above
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	// server-kit owns the pools, the River client, retention, event log
	// maintenance, and the drain at shutdown. This file only registers jobs.
	return kitstartup.RunWorker(ctx, kitstartup.WorkerOptions{
		Queue:  startup.JobQueueOptions(cfg),
		Logger: startup.NewLogger(cfg.Env, cfg.LogLevel).With("component", "worker"),
		Configure: func(_ context.Context, setup *kitstartup.JobSetup) error {
			deps := &worker.Dependencies{
				DB:     setup.DB,
				Config: cfg,
				// Add your initialized services here. Close them with setup.OnStop.
			}
			worker.RegisterAll(setup.River.Workers, deps)
			setup.River.Queues = worker.DefaultQueueConfig(cfg)
			setup.River.PeriodicJobs = worker.PeriodicJobs(cfg)
			// Foundation state machine lane: for each declared Machine, append
			// statemachine.RegisterReplayAudit(setup.Engine, machine, store, opts) to
			// the periodic jobs. Each pass compares every aggregate row with its replay.
			return worker.RegisterProcessors(setup.Engine, deps)
		},
	})
}
