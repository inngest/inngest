package clusterfx

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/pprof"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/prometheus/client_golang/prometheus"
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
	// MissingSeeds names each Join seed or seed address that did not answer
	// in the last Raft discovery round.  it is empty once the node is in a
	// Raft cluster.
	MissingSeeds []string `json:"missing_seeds,omitempty"`
}

// DebugRaftSummary is a compact Raft leader and term summary included in
// GET /debug/status when an embedded Raft coordinator is present.
type DebugRaftSummary struct {
	State      string `json:"state"`
	Term       uint64 `json:"term"`
	IsLeader   bool   `json:"is_leader"`
	LeaderID   string `json:"leader_id,omitempty"`
	LeaderAddr string `json:"leader_addr,omitempty"`
	Voters     int    `json:"voters,omitempty"`
	NonVoters  int    `json:"non_voters,omitempty"`
}

// DebugStatusResponse is the JSON payload served by GET /debug/status.
type DebugStatusResponse struct {
	cluster.NodeStatus
	Raft       *DebugRaftSummary        `json:"raft,omitempty"`
	Controller *cluster.ControllerDebug `json:"controller,omitempty"`
}

// DebugRaftResponse is the JSON payload served by GET /debug/raft.
type DebugRaftResponse struct {
	raftcoord.RaftStats
	IsLeader bool `json:"is_leader"`
}

// DebugReportsResponse is the JSON payload served by GET /debug/reports.
type DebugReportsResponse struct {
	raftcoord.ReportsDebug
	Discovery *raftcoord.DiscoveryDebug `json:"discovery,omitempty"`
}

// DebugShardsResponse is the JSON payload served by GET /debug/shards.
type DebugShardsResponse struct {
	NodeID       string               `json:"node_id"`
	TableVersion uint64               `json:"table_version"`
	Shards       []cluster.ShardDebug `json:"shards"`
}

// DebugTopKResponse is the JSON payload served by GET /debug/topk.
type DebugTopKResponse struct {
	NodeID         string            `json:"node_id"`
	ShardsIncluded int               `json:"shards_included"`
	Snapshot       topk.TopKSnapshot `json:"snapshot"`
}

// DebugTenantSummary aggregates per-tenant rolling heavy-hitter totals across
// shard kinds present in the filtered Top-K snapshot. Counts report guaranteed
// observed values while *Error fields report Space-Saving upper-bound error.
type DebugTenantSummary struct {
	Ops             int64              `json:"ops"`
	OpsError        int64              `json:"ops_error,omitempty"`
	Reads           int64              `json:"reads"`
	Writes          int64              `json:"writes"`
	WriteBytes      int64              `json:"write_bytes"`
	WriteBytesError int64              `json:"write_bytes_error,omitempty"`
	ReadBytes       int64              `json:"read_bytes"`
	ReadBytesError  int64              `json:"read_bytes_error,omitempty"`
	Errors          int64              `json:"errors"`
	ErrorsError     int64              `json:"errors_error,omitempty"`
	HotKeys         []topk.HotKeyEntry `json:"hot_keys"`
}

// DebugTenantResponse is the JSON payload served by GET /debug/tenant.
type DebugTenantResponse struct {
	NodeID         string             `json:"node_id"`
	Tenant         string             `json:"tenant"`
	ShardsIncluded int                `json:"shards_included"`
	Summary        DebugTenantSummary `json:"summary"`
	Snapshot       topk.TopKSnapshot  `json:"snapshot"`
}

type debugErrorResponse struct {
	Error string `json:"error"`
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
	if rc := s.raftCoordPtr.Load(); rc != nil {
		st.MissingSeeds = rc.MissingSeeds()
	}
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
		if len(st.MissingSeeds) > 0 {
			st.Reason += "; seeds did not answer: " + strings.Join(st.MissingSeeds, ", ")
		}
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

// Handler returns the HTTP handler serving /health, /ready, JSON /debug/*
// inspection endpoints, optional /metrics, and optional /debug/pprof endpoints.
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
	authDigests := clusternet.PasswordDigests(s.cfg.AuthToken, s.cfg.AcceptedAuthTokens)
	if !s.cfg.DisableDebugHTTP {
		mux.HandleFunc("/debug/status", requireDebugAuth(authDigests, debugGET(s.handleDebugStatus)))
		mux.HandleFunc("/debug/raft", requireDebugAuth(authDigests, debugGET(s.handleDebugRaft)))
		mux.HandleFunc("/debug/reports", requireDebugAuth(authDigests, debugGET(s.handleDebugReports)))
		mux.HandleFunc("/debug/shards", requireDebugAuth(authDigests, debugGET(s.handleDebugShards)))
		mux.HandleFunc("/debug/shard", requireDebugAuth(authDigests, debugGET(s.handleDebugShard)))
		mux.HandleFunc("/debug/table", requireDebugAuth(authDigests, debugGET(s.handleDebugTable)))
		mux.HandleFunc("/debug/topk", requireDebugAuth(authDigests, debugGET(s.handleDebugTopK)))
		mux.HandleFunc("/debug/tenant", requireDebugAuth(authDigests, debugGET(s.handleDebugTenant)))
	}
	if s.cfg.Metrics == MetricsPrometheus {
		mux.Handle("GET /metrics", metricsHandler(prometheus.DefaultGatherer))
	}
	if s.cfg.Pprof {
		mux.HandleFunc("GET /debug/pprof/", requireDebugAuth(authDigests, pprof.Index))
		mux.HandleFunc("GET /debug/pprof/cmdline", requireDebugAuth(authDigests, pprof.Cmdline))
		mux.HandleFunc("GET /debug/pprof/profile", requireDebugAuth(authDigests, pprof.Profile))
		mux.HandleFunc("GET /debug/pprof/symbol", requireDebugAuth(authDigests, pprof.Symbol))
		mux.HandleFunc("GET /debug/pprof/trace", requireDebugAuth(authDigests, pprof.Trace))
	}
	return mux
}

func requireDebugAuth(digests [][sha256.Size]byte, next http.HandlerFunc) http.HandlerFunc {
	if len(digests) == 0 {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := extractDebugAuthToken(r)
		if !ok || !clusternet.MatchSecretDigest([]byte(token), digests) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, debugErrorResponse{
				Error: "unauthorized",
			})
			return
		}
		next(w, r)
	}
}

func extractDebugAuthToken(r *http.Request) (string, bool) {
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, token, ok := strings.Cut(strings.TrimSpace(auth), " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			token = strings.TrimSpace(token)
			if token != "" {
				return token, true
			}
		}
		return "", false
	}
	if tok := r.Header.Get("X-Statestore-Auth-Token"); tok != "" {
		return tok, true
	}
	return "", false
}

func debugGET(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeJSON(w, http.StatusMethodNotAllowed, debugErrorResponse{
				Error: "method not allowed",
			})
			return
		}
		fn(w, r)
	}
}

func (s *Store) handleDebugStatus(w http.ResponseWriter, _ *http.Request) {
	node := s.nodePtr.Load()
	if node == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "node not started",
		})
		return
	}
	resp := DebugStatusResponse{
		NodeStatus: node.Status(),
	}
	if ctrl := s.Controller(); ctrl != nil {
		snap := ctrl.DebugSnapshot()
		resp.Controller = &snap
	} else if resp.NodeStatus.Controller != nil {
		resp.Controller = resp.NodeStatus.Controller
	}
	if rc := s.raftCoordPtr.Load(); rc != nil {
		rs := rc.RaftStats()
		resp.Raft = &DebugRaftSummary{
			State:      rs.State,
			Term:       rs.Term,
			IsLeader:   rc.IsLeader(),
			LeaderID:   rs.LeaderID,
			LeaderAddr: rs.LeaderAddr,
			Voters:     rs.Voters,
			NonVoters:  rs.NonVoters,
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Store) handleDebugRaft(w http.ResponseWriter, _ *http.Request) {
	rc := s.raftCoordPtr.Load()
	if rc == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "raft coordinator not available on this node",
		})
		return
	}
	writeJSON(w, http.StatusOK, DebugRaftResponse{
		RaftStats: rc.RaftStats(),
		IsLeader:  rc.IsLeader(),
	})
}

func (s *Store) handleDebugReports(w http.ResponseWriter, r *http.Request) {
	rc := s.raftCoordPtr.Load()
	if rc == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "raft coordinator not available on this node",
		})
		return
	}
	resp := DebugReportsResponse{
		ReportsDebug: rc.DebugReports(),
	}
	if parseBoolQuery(r.URL.Query().Get("discover")) {
		disc := rc.DiscoverRound(r.Context())
		resp.Discovery = &disc
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Store) handleDebugShards(w http.ResponseWriter, _ *http.Request) {
	node := s.nodePtr.Load()
	if node == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "node not started",
		})
		return
	}
	shards := node.AllShardsDebug()
	if shards == nil {
		shards = []cluster.ShardDebug{}
	}
	var tableVersion uint64
	if coord := s.currentCoord(); coord != nil {
		if tbl := coord.Table(); tbl != nil {
			tableVersion = tbl.Version
		}
	}
	writeJSON(w, http.StatusOK, DebugShardsResponse{
		NodeID:       s.cfg.NodeID,
		TableVersion: tableVersion,
		Shards:       shards,
	})
}

func (s *Store) handleDebugShard(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.URL.Query().Get("id"))
	if rawID == "" {
		writeJSON(w, http.StatusBadRequest, debugErrorResponse{
			Error: "missing required query parameter: id",
		})
		return
	}
	id, err := strconv.ParseUint(rawID, 10, 32)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, debugErrorResponse{
			Error: "invalid shard id: must be an unsigned 32-bit integer",
		})
		return
	}
	node := s.nodePtr.Load()
	if node == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "node not started",
		})
		return
	}
	sd, ok := node.ShardDebug(uint32(id))
	if !ok {
		writeJSON(w, http.StatusNotFound, debugErrorResponse{
			Error: fmt.Sprintf("shard %d not mounted on node %s", id, s.cfg.NodeID),
		})
		return
	}
	writeJSON(w, http.StatusOK, sd)
}

func (s *Store) handleDebugTable(w http.ResponseWriter, _ *http.Request) {
	coord := s.currentCoord()
	if coord == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "coordinator not started",
		})
		return
	}
	tbl := coord.Table()
	if tbl == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "routing table not initialized",
		})
		return
	}
	writeJSON(w, http.StatusOK, tbl)
}

func (s *Store) handleDebugTopK(w http.ResponseWriter, r *http.Request) {
	opts, shardID, err := parseTopKQuery(r, false)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, debugErrorResponse{
			Error: err.Error(),
		})
		return
	}
	node := s.nodePtr.Load()
	if node == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "node not started",
		})
		return
	}
	snap, shardsIncluded, err := node.TopK(opts, shardID)
	if err != nil {
		writeTopKError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, DebugTopKResponse{
		NodeID:         s.cfg.NodeID,
		ShardsIncluded: shardsIncluded,
		Snapshot:       snap,
	})
}

func (s *Store) handleDebugTenant(w http.ResponseWriter, r *http.Request) {
	opts, shardID, err := parseTopKQuery(r, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, debugErrorResponse{
			Error: err.Error(),
		})
		return
	}
	node := s.nodePtr.Load()
	if node == nil {
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{
			Error: "node not started",
		})
		return
	}
	snap, shardsIncluded, err := node.TopK(opts, shardID)
	if err != nil {
		writeTopKError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, DebugTenantResponse{
		NodeID:         s.cfg.NodeID,
		Tenant:         opts.Tenant,
		ShardsIncluded: shardsIncluded,
		Summary:        summarizeTenantSnapshot(opts.Tenant, snap),
		Snapshot:       snap,
	})
}

func writeTopKError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, cluster.ErrShardNotFound):
		writeJSON(w, http.StatusNotFound, debugErrorResponse{Error: err.Error()})
	case errors.Is(err, cluster.ErrReplicaClosed):
		writeJSON(w, http.StatusServiceUnavailable, debugErrorResponse{Error: err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, debugErrorResponse{Error: err.Error()})
	}
}

func parseTopKQuery(r *http.Request, requireTenant bool) (topk.TopKOptions, int, error) {
	q := r.URL.Query()
	opts := topk.TopKOptions{
		TopN: topk.DefaultTopN,
	}

	if rawTop := strings.TrimSpace(q.Get("top")); rawTop != "" {
		v, err := strconv.Atoi(rawTop)
		if err != nil || v <= 0 {
			return topk.TopKOptions{}, -1, errors.New("invalid top parameter: must be a positive integer")
		}
		if v > topk.MaxTopN {
			v = topk.MaxTopN
		}
		opts.TopN = v
	}

	shardID := -1
	if rawShard := strings.TrimSpace(q.Get("shard")); rawShard != "" {
		v, err := strconv.Atoi(rawShard)
		if err != nil || v < -1 || v > math.MaxUint32 {
			return topk.TopKOptions{}, -1, errors.New("invalid shard parameter: must be -1 or a non-negative uint32")
		}
		shardID = v
	}

	opts.Tenant = strings.TrimSpace(q.Get("tenant"))
	if requireTenant && opts.Tenant == "" {
		return topk.TopKOptions{}, -1, errors.New("missing required query parameter: tenant")
	}

	if rawKind := strings.TrimSpace(q.Get("kind")); rawKind != "" {
		switch rawKind {
		case cluster.ShardKindRun.String(), cluster.ShardKindIdem.String(), cluster.ShardKindKV.String(), cluster.ShardKindQueue.String():
			opts.ShardKind = rawKind
		default:
			return topk.TopKOptions{}, -1, fmt.Errorf("invalid kind parameter %q: must be run, idem, kv, or queue", rawKind)
		}
	}

	return opts, shardID, nil
}

func summarizeTenantSnapshot(tenant string, snap topk.TopKSnapshot) DebugTenantSummary {
	s := admin.BuildTenantSummary(tenant, snap)
	hotKeys := s.TopHotKeys
	if hotKeys == nil {
		hotKeys = []topk.HotKeyEntry{}
	}
	return DebugTenantSummary{
		Ops:             s.TotalOps,
		OpsError:        s.TotalOpsError,
		Reads:           s.TotalReads,
		Writes:          s.TotalWrites,
		WriteBytes:      s.TotalWriteBytes,
		WriteBytesError: s.TotalWriteBytesError,
		ReadBytes:       s.TotalReadBytes,
		ReadBytesError:  s.TotalReadBytesError,
		Errors:          s.TotalErrors,
		ErrorsError:     s.TotalErrorsError,
		HotKeys:         hotKeys,
	}
}

func parseBoolQuery(raw string) bool {
	v := strings.TrimSpace(raw)
	return v == "1" || strings.EqualFold(v, "true")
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
