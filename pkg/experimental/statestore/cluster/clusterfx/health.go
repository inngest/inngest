package clusterfx

import (
	"crypto/sha256"
	"crypto/tls"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	statusOK        = "ok"
	statusUnhealthy = "unhealthy"
	statusReady     = "ready"
	statusNotReady  = "not_ready"
)

type replicaHealth interface {
	IsOpen() bool
	NeedsCatchup() bool
	UnhealthyError() error
	ApplyStalled() bool
}

func (s *Store) replicaHealth(shardID uint32) replicaHealth {
	if s.replicaHealthFn != nil {
		return s.replicaHealthFn(shardID)
	}
	node := s.nodePtr.Load()
	if node == nil {
		return nil
	}
	rep := node.Replica(shardID)
	if rep == nil {
		return nil
	}
	return rep
}

// HealthStatus is the JSON response payload served by /health and /ready.
type HealthStatus struct {
	Status             string `json:"status"`
	NodeID             string `json:"node_id"`
	Reason             string `json:"reason,omitempty"`
	Started            bool   `json:"started"`
	Draining           bool   `json:"draining,omitempty"`
	Closed             bool   `json:"closed,omitempty"`
	IsLeader           bool   `json:"is_leader,omitempty"`
	LeaderAddr         string `json:"leader_addr,omitempty"`
	TableVersion       uint64 `json:"table_version"`
	TotalShards        int    `json:"total_shards"`
	AssignedShards     int    `json:"assigned_shards"`
	MountedShards      int    `json:"mounted_shards"`
	OpenPrimaries      int    `json:"open_primaries"`
	WALHalted          bool   `json:"wal_halted,omitempty"`
	WALStripes         int    `json:"wal_stripes,omitempty"`
	HaltedWALStripes   []int  `json:"halted_wal_stripes,omitempty"`
	DiskFull           bool   `json:"disk_full,omitempty"`
	UnhealthyShards    int    `json:"unhealthy_shards,omitempty"`
	ApplyStalledShards int    `json:"apply_stalled_shards,omitempty"`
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
	ReclaimBlockedBy   wal.ReclaimBlocker         `json:"reclaim_blocked_by,omitzero"`
	WALReclaimBlockers map[int]wal.ReclaimBlocker `json:"wal_reclaim_blockers,omitempty"`
	NodeID             string                     `json:"node_id"`
	TableVersion       uint64                     `json:"table_version"`
	Shards             []cluster.ShardDebug       `json:"shards"`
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
	QueueLatency   *cluster.QueueLatency `json:"queue_latency,omitempty"`
	NodeID         string                `json:"node_id"`
	Tenant         string                `json:"tenant"`
	ShardsIncluded int                   `json:"shards_included"`
	Summary        DebugTenantSummary    `json:"summary"`
	Snapshot       topk.TopKSnapshot     `json:"snapshot"`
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
	if st.allWALsHalted() {
		st.Status = statusUnhealthy
		st.Reason = "shared WAL is halted"
		return st
	}
	st.Status = statusOK
	return st
}

func shardWALHalted(node *cluster.Node, id uint32) bool {
	coord := node.WALCoordinatorForShard(id)
	return coord != nil && coord.WAL() != nil && coord.WAL().Halted()
}

func (st HealthStatus) allWALsHalted() bool {
	return st.WALHalted && len(st.HaltedWALStripes) == st.WALStripes
}

// ReadyStatus checks the node and all assigned shards on working WAL stripes.
// a halted stripe must not remove other stripes from service.
func (s *Store) ReadyStatus() HealthStatus {
	st := s.baseStatus()
	if rc := s.raftCoordPtr.Load(); rc != nil {
		st.MissingSeeds = rc.MissingSeeds()
	}
	node := s.nodePtr.Load()
	coord := s.currentCoord()
	switch {
	case s.closed.Load():
		st.Status = statusNotReady
		st.Reason = "node is closed"
		return st
	case s.draining.Load():
		st.Status = statusNotReady
		st.Reason = "node is draining"
		return st
	case !st.Started || node == nil || coord == nil:
		st.Status = statusNotReady
		st.Reason = "node is not started"
		return st
	case st.allWALsHalted():
		st.Status = statusNotReady
		st.Reason = "shared WAL is halted"
		return st
	case st.DiskFull:
		st.Status = statusNotReady
		st.Reason = "node disk headroom exhausted"
		return st
	}

	tbl := coord.Table()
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
	if row.BootID != node.BootID() {
		st.Status = statusNotReady
		st.Reason = "routing table names a previous process"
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
	halted := 0
	for _, sr := range assigned {
		if st.WALHalted && shardWALHalted(node, sr.ShardID) {
			halted++
			continue
		}
		rep := s.replicaHealth(sr.ShardID)
		if rep == nil {
			st.Status = statusNotReady
			st.Reason = "assigned shards not yet mounted"
			return st
		}
		if err := rep.UnhealthyError(); err != nil {
			st.Status = statusNotReady
			st.Reason = fmt.Sprintf("assigned shard %d is unhealthy: %v", sr.ShardID, err)
			return st
		}
		if rep.ApplyStalled() {
			st.Status = statusNotReady
			st.Reason = fmt.Sprintf("assigned shard %d apply is stalled", sr.ShardID)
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

	if halted > 0 && halted == len(assigned) {
		st.Status = statusNotReady
		st.Reason = "all assigned shards have halted WALs"
		return st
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
	node := s.nodePtr.Load()
	if node != nil {
		coords := node.WALCoordinators()
		st.WALStripes = len(coords)
		for i, wc := range coords {
			if w := wc.WAL(); w != nil && w.Halted() {
				st.HaltedWALStripes = append(st.HaltedWALStripes, i)
			}
		}
		st.WALHalted = len(st.HaltedWALStripes) > 0
		st.DiskFull = node.DiskFull()
	}
	coord := s.currentCoord()
	if !st.Started || coord == nil {
		return st
	}
	st.IsLeader = coord.IsLeader()
	st.LeaderAddr = coord.LeaderAddr()

	tbl := coord.Table()
	if tbl == nil {
		return st
	}
	st.TableVersion = tbl.Version
	st.TotalShards = len(tbl.Shards)

	assigned := tbl.ShardsForNode(s.cfg.NodeID)
	st.AssignedShards = len(assigned)
	if node == nil && s.replicaHealthFn == nil {
		return st
	}
	for _, sr := range assigned {
		rep := s.replicaHealth(sr.ShardID)
		if rep == nil {
			continue
		}
		st.MountedShards++
		if sr.Primary == s.cfg.NodeID && rep.IsOpen() {
			st.OpenPrimaries++
		}
		if rep.UnhealthyError() != nil || (st.WALHalted && shardWALHalted(node, sr.ShardID)) {
			st.UnhealthyShards++
		}
		if rep.ApplyStalled() {
			st.ApplyStalledShards++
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
	clusterDigests := clusternet.PasswordDigests(s.cfg.Security.AuthToken, s.cfg.Security.AcceptedAuthTokens)
	debugDigests := clusternet.PasswordDigests(s.cfg.Security.DebugAuthToken, nil)
	if !s.cfg.Observability.DisableDebugHTTP {
		mux.HandleFunc("/debug/status", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugStatus)))
		mux.HandleFunc("/debug/raft", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugRaft)))
		mux.HandleFunc("/debug/reports", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugReports)))
		mux.HandleFunc("/debug/shards", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugShards)))
		mux.HandleFunc("/debug/shard", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugShard)))
		mux.HandleFunc("/debug/table", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugTable)))
		mux.HandleFunc("/debug/topk", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugTopK)))
		mux.HandleFunc("/debug/tenant", requireDebugAccess(clusterDigests, debugDigests, debugGET(s.handleDebugTenant)))
	}
	if s.cfg.Observability.Metrics == MetricsPrometheus {
		mux.Handle("GET /metrics", metricsHandler(prometheus.DefaultGatherer))
	}
	if s.cfg.Observability.Pprof {
		mux.HandleFunc("GET /debug/pprof/", requireDebugAccess(clusterDigests, debugDigests, pprof.Index))
		mux.HandleFunc("GET /debug/pprof/cmdline", requireDebugAccess(clusterDigests, debugDigests, pprof.Cmdline))
		mux.HandleFunc("GET /debug/pprof/profile", requireDebugAccess(clusterDigests, debugDigests, pprof.Profile))
		mux.HandleFunc("GET /debug/pprof/symbol", requireDebugAccess(clusterDigests, debugDigests, pprof.Symbol))
		mux.HandleFunc("GET /debug/pprof/trace", requireDebugAccess(clusterDigests, debugDigests, pprof.Trace))
	}
	return mux
}

// requireDebugAccess guards /debug/* and /debug/pprof/* endpoints.
// Cluster AuthToken / AcceptedAuthTokens are never accepted over plain HTTP
// (r.TLS == nil) to avoid transmitting the cluster RPC secret in cleartext.
// When cluster auth is enabled without a dedicated DebugAuthToken, plain-HTTP
// /debug/* fails closed (403 Forbidden) on all addresses including loopback.
func requireDebugAccess(clusterDigests, debugDigests [][sha256.Size]byte, next http.HandlerFunc) http.HandlerFunc {
	if len(clusterDigests) == 0 && len(debugDigests) == 0 {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			digests := debugDigests
			if len(digests) == 0 {
				digests = clusterDigests
			}
			token, ok := extractDebugAuthToken(r)
			if !ok || !clusternet.MatchSecretDigest([]byte(token), digests) {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeJSON(w, http.StatusUnauthorized, debugErrorResponse{
					Error: "unauthorized",
				})
				return
			}
			next(w, r)
			return
		}

		// Plain HTTP without a dedicated DebugAuthToken fails closed whenever
		// cluster auth is enabled so /debug/* cannot be reached unauthenticated
		// via loopback sidecars/proxies and the cluster secret is never checked
		// over cleartext HTTP.
		if len(debugDigests) == 0 {
			writeJSON(w, http.StatusForbidden, debugErrorResponse{
				Error: "/debug/* is disabled over plain HTTP when cluster auth is enabled without DebugAuthToken; use 'inngest statestore debug' over TLS RPC, configure --debug-auth-token-file / DebugAuthToken for loopback HTTP, or configure HTTPServerTLS",
			})
			return
		}

		// Plain HTTP with DebugAuthToken is restricted to loopback and requires
		// the dedicated debug token (never accepting cluster auth tokens).
		if !clusternet.IsLoopbackAddr(r.RemoteAddr) {
			writeJSON(w, http.StatusForbidden, debugErrorResponse{
				Error: "/debug/* over plain HTTP is loopback-only when debug auth is enabled; use 'inngest statestore debug' over TLS RPC, call from loopback with --debug-auth-token-file / DebugAuthToken, or configure HTTPServerTLS",
			})
			return
		}
		token, ok := extractDebugAuthToken(r)
		if !ok || !clusternet.MatchSecretDigest([]byte(token), debugDigests) || clusternet.MatchSecretDigest([]byte(token), clusterDigests) {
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
	var blocker wal.ReclaimBlocker
	coords := node.WALCoordinators()
	var blockers map[int]wal.ReclaimBlocker
	for i, coord := range coords {
		if coord.WAL() == nil {
			continue
		}
		b := coord.WAL().ReclaimBlockedBy()
		if b.Reason == "" {
			continue
		}
		if blocker.Reason == "" {
			blocker = b
		}
		if len(coords) > 1 {
			if blockers == nil {
				blockers = make(map[int]wal.ReclaimBlocker)
			}
			blockers[i] = b
		}
	}
	writeJSON(w, http.StatusOK, DebugShardsResponse{
		ReclaimBlockedBy:   blocker,
		WALReclaimBlockers: blockers,
		NodeID:             s.cfg.NodeID,
		TableVersion:       tableVersion,
		Shards:             shards,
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
		QueueLatency:   node.TenantQueueLatency(opts, shardID),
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

	opts.WatchID = strings.TrimSpace(q.Get("watch_id"))
	opts.LatencyGroup = strings.TrimSpace(q.Get("group_by"))
	if requireTenant && opts.LatencyGroup != "" {
		return topk.TopKOptions{}, -1, errors.New("group_by requires /debug/topk")
	}
	if err := topk.ValidateLatencyGroup(opts.LatencyGroup, opts.WatchID); err != nil {
		return topk.TopKOptions{}, -1, err
	}
	opts.IncludeLatency = opts.WatchID != "" || opts.LatencyGroup != "" || parseBoolQuery(q.Get("latency"))
	opts.FunctionID = strings.TrimSpace(q.Get("function_id"))
	opts.AppID = strings.TrimSpace(q.Get("app_id"))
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

	if s.cfg.Security.HTTPServerTLS != nil {
		ln = tls.NewListener(ln, tcp.CloneTLSConfig(s.cfg.Security.HTTPServerTLS))
	}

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
