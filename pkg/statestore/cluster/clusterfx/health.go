package clusterfx

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
)

const (
	statusOK        = "ok"
	statusUnhealthy = "unhealthy"
	statusReady     = "ready"
	statusNotReady  = "not_ready"
)

// HealthStatus is the JSON response payload served by /health and /ready.
type HealthStatus struct {
	Status         string `json:"status"`
	NodeID         string `json:"node_id"`
	Reason         string `json:"reason,omitempty"`
	Started        bool   `json:"started"`
	Draining       bool   `json:"draining,omitempty"`
	Closed         bool   `json:"closed,omitempty"`
	IsLeader       bool   `json:"is_leader,omitempty"`
	LeaderAddr     string `json:"leader_addr,omitempty"`
	TableVersion   uint64 `json:"table_version"`
	TotalShards    int    `json:"total_shards"`
	AssignedShards int    `json:"assigned_shards"`
	MountedShards  int    `json:"mounted_shards"`
	OpenPrimaries  int    `json:"open_primaries"`
}

// HealthStatus computes the current liveness status of the node without
// performing any blocking network RPCs.
func (s *Store) HealthStatus() HealthStatus {
	st := s.baseStatus()
	if s.closed.Load() {
		st.Status = statusUnhealthy
		st.Reason = "node is closed"
		return st
	}
	if s.isRemoved() {
		st.Status = statusUnhealthy
		st.Reason = "node was removed from cluster"
		return st
	}
	st.Status = statusOK
	return st
}

// ReadyStatus computes the current readiness status of the node: it must be
// started, not draining or closed, have a non-empty routing table with a known
// coordinator leader, be registered in the table, and have all assigned shards
// mounted with local primaries open.
func (s *Store) ReadyStatus() HealthStatus {
	st := s.baseStatus()
	switch {
	case s.closed.Load():
		st.Status = statusNotReady
		st.Reason = "node is closed"
		return st
	case s.draining.Load():
		st.Status = statusNotReady
		st.Reason = "node is draining"
		return st
	case !st.Started || s.node == nil || s.coord == nil:
		st.Status = statusNotReady
		st.Reason = "node is not started"
		return st
	}

	tbl := s.coord.Table()
	if tbl == nil || tbl.Version == 0 || len(tbl.Shards) == 0 {
		st.Status = statusNotReady
		st.Reason = "routing table not initialized"
		return st
	}

	row, ok := tbl.Node(s.cfg.NodeID)
	if !ok {
		st.Status = statusNotReady
		st.Reason = "node not registered in routing table"
		return st
	}
	if row.Removed {
		st.Status = statusNotReady
		st.Reason = "node was removed from cluster"
		return st
	}
	if row.Drain {
		st.Status = statusNotReady
		st.Reason = "node is marked draining"
		return st
	}
	if !st.IsLeader && st.LeaderAddr == "" {
		st.Status = statusNotReady
		st.Reason = "no coordinator leader"
		return st
	}

	assigned := tbl.ShardsForNode(s.cfg.NodeID)
	for _, sr := range assigned {
		rep := s.node.Replica(sr.ShardID)
		if rep == nil {
			st.Status = statusNotReady
			st.Reason = "assigned shards not yet mounted"
			return st
		}
		if sr.Primary == s.cfg.NodeID {
			if !rep.IsOpen() {
				st.Status = statusNotReady
				st.Reason = "primary shards not yet open"
				return st
			}
		} else if !slices.Contains(sr.InSync, s.cfg.NodeID) || rep.NeedsCatchup() {
			st.Status = statusNotReady
			st.Reason = "followers not yet in sync"
			return st
		}
	}

	st.Status = statusReady
	return st
}

func (s *Store) baseStatus() HealthStatus {
	st := HealthStatus{
		NodeID:   s.cfg.NodeID,
		Started:  s.startedFlag.Load(),
		Draining: s.draining.Load(),
		Closed:   s.closed.Load(),
	}
	if !st.Started || s.coord == nil {
		return st
	}
	st.IsLeader = s.coord.IsLeader()
	st.LeaderAddr = s.coord.LeaderAddr()

	tbl := s.coord.Table()
	if tbl == nil {
		return st
	}
	st.TableVersion = tbl.Version
	st.TotalShards = len(tbl.Shards)

	assigned := tbl.ShardsForNode(s.cfg.NodeID)
	st.AssignedShards = len(assigned)
	if s.node == nil {
		return st
	}
	for _, sr := range assigned {
		rep := s.node.Replica(sr.ShardID)
		if rep == nil {
			continue
		}
		st.MountedShards++
		if sr.Primary == s.cfg.NodeID && rep.IsOpen() {
			st.OpenPrimaries++
		}
	}
	return st
}

// Handler returns the HTTP handler serving /health, /ready, optional /metrics,
// and optional /debug/pprof endpoints.
func (s *Store) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		st := s.HealthStatus()
		code := http.StatusOK
		if st.Status != statusOK {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, st)
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		st := s.ReadyStatus()
		code := http.StatusOK
		if st.Status != statusReady {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, st)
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
	return mux
}

func (s *Store) startHealth() error {
	if s.cfg.HTTPAddr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("clusterfx: listen http at %s: %w", s.cfg.HTTPAddr, err)
	}
	s.mu.Lock()
	s.httpAddr = ln.Addr().String()
	s.mu.Unlock()

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	done := make(chan struct{})
	s.healthSrv = srv
	s.healthDone = done

	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	return nil
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}

func metricsHandler(g prometheus.Gatherer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		families, err := g.Gather()
		if err != nil && len(families) == 0 {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		format := expfmt.Negotiate(r.Header)
		w.Header().Set("Content-Type", string(format))
		enc := expfmt.NewEncoder(w, format)
		for _, f := range families {
			if err := enc.Encode(f); err != nil {
				return
			}
		}
	})
}
