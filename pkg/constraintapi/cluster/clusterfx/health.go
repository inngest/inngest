package clusterfx

import (
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

// startHealth serves /health and /ready on HealthAddr.  the handlers read
// only the state of this process, so they answer also when the rest of the
// cluster is down.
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
	if s.closed.Load() {
		return "the node is closed"
	}
	members, err := s.coord.Members()
	if err != nil {
		return "the Raft membership is not readable"
	}
	voters := 0
	for _, m := range members {
		if m.Voter {
			voters++
		}
	}
	return Unready(s.node.Status(), s.node.Table(), voters, s.cfg.BootstrapExpect)
}

// Unready returns why a node is not ready, or "" when it is ready.  a node is
// ready when the table it acts on has its boot ID and shards, the node has a
// seat, it is in every in-sync set of its seats, and Raft has at least
// wantVoters voters.  zero wantVoters skips the voter check.
func Unready(st cluster.NodeStatus, tbl *cluster.Table, voters, wantVoters int) string {
	switch {
	case st.Removed:
		return "the node was replaced"
	case st.Draining:
		return "the node drains"
	case tbl == nil || tbl.Nodes[st.Name].BootID != st.BootID:
		return "the node is not registered"
	case len(tbl.Shards) == 0:
		return "the table has no shards"
	}
	seats := 0
	for i, row := range tbl.Shards {
		if !slices.Contains(row.Replicas, st.Name) {
			continue
		}
		seats++
		if !slices.Contains(row.InSync, st.Name) {
			return fmt.Sprintf("the node is not in sync in shard %d", i)
		}
	}
	if seats == 0 {
		return "the node has no seat"
	}
	if voters < wantVoters {
		return fmt.Sprintf("Raft has %d of %d voters", voters, wantVoters)
	}
	return ""
}
