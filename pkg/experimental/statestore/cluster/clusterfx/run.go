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
)

const (
	startTimeout = 15 * time.Second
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

// Run starts one State Store node and blocks until ctx is cancelled, the
// process receives SIGINT or SIGTERM, or the node is removed from the cluster
// routing table. The first OS signal initiates a graceful drain followed by
// shutdown; a second signal aborts the drain immediately.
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
	log := cfg.Logger
	if log == nil {
		log = logger.StdlibLogger(ctx)
		cfg.Logger = log
	}

	store, err := New(cfg)
	if err != nil {
		return err
	}

	startCtx, cancelStart := context.WithTimeout(ctx, startTimeout)
	err = store.Start(startCtx)
	cancelStart()
	if err != nil {
		return err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- store.runLoop(runCtx)
	}()

	var (
		runErr    error
		gotRunErr bool
	)
	select {
	case <-signals:
		log.Info("state store node stopping with graceful drain; a second signal aborts drain immediately",
			"node_id", cfg.NodeID,
		)
	case runErr = <-runErrCh:
		gotRunErr = true
	case <-ctx.Done():
	}

	cancelRun()
	if !gotRunErr {
		runErr = <-runErrCh
	}

	// A second signal queued with the first cuts the drain immediately; one
	// arriving during Stop cuts the drain as soon as it arrives.
	select {
	case <-signals:
		store.CutDrain()
	default:
	}

	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-signals:
			log.Info("state store node aborting drain immediately", "node_id", cfg.NodeID)
			store.CutDrain()
		case <-stopped:
		}
	}()

	stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), cfg.Tuning.DrainTimeout+closeTimeout)
	defer cancelStop()
	stopErr := store.Stop(stopCtx)

	return errors.Join(runErr, stopErr)
}
