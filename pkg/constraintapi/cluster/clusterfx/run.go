package clusterfx

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service/servicefx"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

const (
	startTimeout = 15 * time.Second
	// closeTimeout is the time the close after the drain gets.
	closeTimeout = 10 * time.Second
)

// Run runs one node until ctx ends, the process gets SIGINT or SIGTERM, or
// the table replaces the node.  the first signal stops the node with a
// drain.  a second signal stops the drain at once.  the error wraps
// ErrReplaced when the node was replaced, and ErrIncompatible when the node
// cannot follow the cluster.
func Run(ctx context.Context, cfg Config) error {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	return run(ctx, cfg, signals)
}

// run is Run with the signals from a channel.  extra is added to the app.
func run(ctx context.Context, cfg Config, signals <-chan os.Signal, extra ...fx.Option) error {
	if err := cfg.defaults(); err != nil {
		return err
	}
	if shutdown, err := setupMeter(cfg.Metrics); err != nil {
		return err
	} else if shutdown != nil {
		defer shutdown()
	}
	// cancelling ctx when run returns ends the goroutines that the
	// constructors start, also when the app fails to build or start.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	log := cfg.Logger
	if log == nil {
		log = logger.StdlibLogger(ctx)
	}

	var (
		store        *Store
		services     *servicefx.Runner
		shutdownOnce sync.Once
	)
	shutdown := make(chan struct{})
	app := fx.New(
		Module(cfg),
		servicefx.Module(ctx),
		// Intercept programmatic fx.Shutdowner calls instead of calling
		// app.Wait(), because app.Wait() registers its own signal.Notify for
		// SIGINT/SIGTERM which would race with Run's signals channel and cause
		// a single SIGTERM to skip Drain().
		fx.Decorate(func(s fx.Shutdowner) fx.Shutdowner {
			return shutdownNotifier{
				Shutdowner: s,
				onShutdown: func() { shutdownOnce.Do(func() { close(shutdown) }) },
			}
		}),
		fx.Populate(&store, &services),
		fx.Options(extra...),
		fx.WithLogger(func() fxevent.Logger {
			l := &fxevent.SlogLogger{
				Logger: log.SLog(),
			}
			l.UseLogLevel(slog.LevelDebug)
			return l
		}),
		fx.StartTimeout(startTimeout),
		fx.StopTimeout(cfg.DrainTimeout+closeTimeout),
	)
	if err := app.Err(); err != nil {
		return err
	}

	startCtx, cancelStart := context.WithTimeout(ctx, app.StartTimeout())
	defer cancelStart()
	if err := app.Start(startCtx); err != nil {
		return err
	}

	select {
	case <-signals:
		log.Info("constraint store node stops with a drain, a second signal stops it at once")
	case <-shutdown:
	case <-ctx.Done():
	}
	// a second signal that came with the first one skips the drain.  one
	// that comes later stops the drain.
	select {
	case <-signals:
		store.cutDrain()
	default:
	}
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-signals:
			log.Info("constraint store node stops at once")
			store.cutDrain()
		case <-stopped:
		}
	}()

	stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), app.StopTimeout())
	defer cancelStop()
	return errors.Join(services.Err(), app.Stop(stopCtx))
}

type shutdownNotifier struct {
	fx.Shutdowner
	onShutdown func()
}

func (n shutdownNotifier) Shutdown(opts ...fx.ShutdownOption) error {
	n.onShutdown()
	return n.Shutdowner.Shutdown(opts...)
}
