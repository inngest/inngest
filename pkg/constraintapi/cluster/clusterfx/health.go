package clusterfx

import (
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/prometheus/client_golang/prometheus"
)

// startHealth serves /health and /ready on HealthAddr, /metrics when Metrics
// is MetricsPrometheus, and /debug/pprof when Pprof is set.  the handlers read only the state of this process, so they
// answer also when the rest of the cluster is down.
func (s *Store) startHealth() error {
	if s.cfg.HealthAddr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", s.cfg.HealthAddr)
	if err != nil {
		return fmt.Errorf("clusterfx: listen at %s: %w", s.cfg.HealthAddr, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		switch {
		case s.closed.Load():
			http.Error(w, "the node is closed", http.StatusServiceUnavailable)
		case s.node.Removed():
			http.Error(w, "the node was replaced", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte("ok\n"))
		}
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if why := s.unready(); why != "" {
			http.Error(w, why, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	if s.cfg.Metrics == MetricsPrometheus {
		mux.Handle("GET /metrics", metricsHandler(prometheus.DefaultGatherer))
	}
	if s.cfg.Pprof {
		mux.HandleFunc("GET /debug/pprof/", pprof.Index)
		mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	}
	s.health = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = s.health.Serve(ln) }()
	return nil
}

// unready returns why this node must not get traffic yet, or "" when it is
// ready.
func (s *Store) unready() string {
	_, why := s.readiness()
	return why
}

func (s *Store) readiness() (admin.UnreadyReason, string) {
	if s.closed.Load() {
		return admin.ReasonClosed, "the node is closed"
	}
	return admin.NodeReadiness(s.node, s.coord, s.cfg.BootstrapExpect)
}
