package clusterfx

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service/servicefx"
)

const (
	closeTimeout = 10 * time.Second

	// DefaultPprofMutexProfileFraction enables 1-in-10 mutex contention
	// sampling when standalone clusterfx.Run starts with Observability.Pprof.
	DefaultPprofMutexProfileFraction = 10
	// DefaultPprofBlockProfileRate samples goroutine blocking events >= 100us
	// when standalone clusterfx.Run starts with Observability.Pprof.
	DefaultPprofBlockProfileRate = 100_000
)

func enablePprofContentionProfiles() func() {
	prevMutex := runtime.SetMutexProfileFraction(DefaultPprofMutexProfileFraction)
	runtime.SetBlockProfileRate(DefaultPprofBlockProfileRate)
	return func() {
		runtime.SetMutexProfileFraction(prevMutex)
		runtime.SetBlockProfileRate(0)
	}
}

// Run starts one state store node and waits for cancellation or removal.
// during startup, SIGINT or SIGTERM cancels the context but does not
// interrupt WAL reads.  after startup, the first signal starts a graceful
// drain and the second signal stops it.
func Run(ctx context.Context, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	cfg = cfg.withDefaults()
	cfg.Admission.ApplyProcessGoMemLimit = true
	if cfg.Observability.Pprof {
		restorePprof := enablePprofContentionProfiles()
		defer restorePprof()
	}
	if shutdown, err := setupMeter(cfg.Observability.Metrics); err != nil {
		return err
	} else if shutdown != nil {
		defer shutdown()
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	return run(ctx, cfg, signals)
}

func run(ctx context.Context, cfg Config, signals <-chan os.Signal) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	cfg = cfg.withDefaults()
	if cfg.Logger == nil {
		cfg.Logger = logger.StdlibLogger(ctx)
	}

	store, err := New(cfg)
	if err != nil {
		return err
	}

	return runStore(ctx, cfg, signals, store.task(), store.CutDrain)
}

func runStore(ctx context.Context, cfg Config, signals <-chan os.Signal, task servicefx.Task, cutDrain func()) error {
	log := cfg.Logger

	// shard reconciliation checks ctx after WAL replay.  a fixed deadline
	// prevents the node from starting if replay takes longer.
	runCtx, cancelRun := context.WithCancel(ctx)
	signalDone := make(chan os.Signal, 1)
	go func() {
		select {
		case sig := <-signals:
			cancelRun()
			signalDone <- sig
		case <-runCtx.Done():
			signalDone <- nil
		}
	}()

	startErr := task.Start(runCtx)
	var runErr error
	if startErr == nil {
		runErr = task.Run(runCtx)
	}
	cancelRun()
	sig := <-signalDone
	if startErr != nil {
		if sig != nil && errors.Is(startErr, context.Canceled) {
			return nil
		}
		return startErr
	}
	if sig != nil {
		log.Info("state store received shutdown signal, a second signal cancels checkpointing and drain",
			"node_id", cfg.NodeID, "signal", sig.String(),
		)
	}

	// check for a second signal before Stop so a queued signal skips the drain.
	select {
	case <-signals:
		cutDrain()
	default:
	}

	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-signals:
			log.Info("state store canceling shutdown checkpoints and drain", "node_id", cfg.NodeID)
			cutDrain()
		case <-stopped:
		}
	}()

	stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), cfg.Tuning.DrainTimeout+closeTimeout)
	defer cancelStop()
	stopErr := task.Stop(stopCtx)

	return errors.Join(runErr, stopErr)
}
