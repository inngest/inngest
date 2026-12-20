// Package admin provides the operator debug RPC server, cluster-aware admin
// client, and tabular/JSON renderers for statestore cluster nodes.
package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
)

const errNoRaftCoordinator = "raft coordinator not configured"

// StatusRequest asks one node for its operational status and optional Raft view.
type StatusRequest struct{}

// StatusResponse is the JSON payload returned by MsgAdminStatus.
type StatusResponse struct {
	Status       cluster.NodeStatus `json:"status"`
	TableVersion uint64             `json:"table_version"`
	RaftLeader   string             `json:"raft_leader,omitempty"`
	RaftTerm     uint64             `json:"raft_term,omitempty"`
	RaftState    string             `json:"raft_state,omitempty"`
	RaftMembers  []raftcoord.Member `json:"raft_members,omitempty"`
	MembersError string             `json:"members_error,omitempty"`
	Error        string             `json:"error,omitempty"`
}

// RaftDebugRequest asks one node for its HashiCorp Raft state and membership.
type RaftDebugRequest struct{}

// RaftDebugResponse is the JSON payload returned by MsgAdminDebugRaft.
type RaftDebugResponse struct {
	NodeID       string              `json:"node_id"`
	Configured   bool                `json:"configured"`
	RaftStats    raftcoord.RaftStats `json:"raft_stats"`
	Members      []raftcoord.Member  `json:"members,omitempty"`
	Leader       string              `json:"leader,omitempty"`
	MembersError string              `json:"members_error,omitempty"`
	Error        string              `json:"error,omitempty"`
}

// ReportsDebugRequest asks one node for its coordinator heartbeat reports and,
// optionally, a non-mutating discovery probe against configured join seeds.
type ReportsDebugRequest struct {
	Discover bool `json:"discover,omitempty"`
}

// ReportsDebugResponse is the JSON payload returned by MsgAdminDebugReports.
type ReportsDebugResponse struct {
	NodeID     string                    `json:"node_id"`
	Configured bool                      `json:"configured"`
	Reports    raftcoord.ReportsDebug    `json:"reports"`
	Discovery  *raftcoord.DiscoveryDebug `json:"discovery,omitempty"`
	Error      string                    `json:"error,omitempty"`
}

// ShardDebugRequest asks one node for the live debug state of one shard replica.
type ShardDebugRequest struct {
	ShardID uint32 `json:"shard_id"`
}

// ShardDebugResponse is the JSON payload returned by MsgAdminDebugShard.
type ShardDebugResponse struct {
	NodeID string             `json:"node_id"`
	Found  bool               `json:"found"`
	Shard  cluster.ShardDebug `json:"shard"`
	Error  string             `json:"error,omitempty"`
}

// ShardsDebugRequest asks one node for all mounted shard replicas (optionally
// filtered by Kind: "run", "idem", or "kv"). By default each shard's
// TopKSummary omits heavy-hitter lists to keep multi-shard responses compact;
// set Detailed to include Top-5 heavy-hitter lists per shard.
type ShardsDebugRequest struct {
	Kind     string `json:"kind,omitempty"`
	Detailed bool   `json:"detailed,omitempty"`
}

// ShardsDebugResponse is the JSON payload returned by MsgAdminDebugShards.
type ShardsDebugResponse struct {
	NodeID       string               `json:"node_id"`
	TableVersion uint64               `json:"table_version"`
	Shards       []cluster.ShardDebug `json:"shards"`
	Error        string               `json:"error,omitempty"`
}

// ReadyRequest asks one node for its readiness evaluation and diagnostics.
type ReadyRequest struct{}

// ReadyResponse is the JSON payload returned by MsgAdminDebugReady.
type ReadyResponse struct {
	NodeID  string             `json:"node_id"`
	Ready   bool               `json:"ready"`
	Reason  string             `json:"reason,omitempty"`
	Details map[string]any     `json:"details,omitempty"`
	Status  cluster.NodeStatus `json:"status"`
	Error   string             `json:"error,omitempty"`
}

// TopKRequest asks for rolling heavy-hitter traffic, unique key estimates, and
// payload histograms. When ShardID <= 0 (including omitted 0 or -1), all open
// primary shards are sampled.
type TopKRequest struct {
	LatencyGroup   string `json:"latency_group,omitempty"`
	IncludeLatency bool   `json:"include_latency,omitempty"`
	WatchID        string `json:"watch_id,omitempty"`
	FunctionID     string `json:"function_id,omitempty"`
	AppID          string `json:"app_id,omitempty"`
	TopN           int    `json:"top_n,omitempty"`
	ShardID        int    `json:"shard_id,omitempty"`
	Tenant         string `json:"tenant,omitempty"`
	Kind           string `json:"kind,omitempty"`
	SingleNode     bool   `json:"single_node,omitempty"`
	PrimariesOnly  bool   `json:"primaries_only,omitempty"`
}

// TopKResponse is the JSON payload returned by MsgAdminDebugTopK.
type TopKResponse struct {
	NodeID         string            `json:"node_id"`
	ShardsIncluded int               `json:"shards_included"`
	Snapshot       topk.TopKSnapshot `json:"snapshot"`
	Error          string            `json:"error,omitempty"`
}

// TenantRequest asks for rolling traffic diagnostics scoped to one tenant.
// When ShardID <= 0 (including omitted 0 or -1), all open primary shards are
// sampled.
type TenantRequest struct {
	IncludeLatency bool   `json:"include_latency,omitempty"`
	WatchID        string `json:"watch_id,omitempty"`
	FunctionID     string `json:"function_id,omitempty"`
	AppID          string `json:"app_id,omitempty"`
	Tenant         string `json:"tenant"`
	TopN           int    `json:"top_n,omitempty"`
	ShardID        int    `json:"shard_id,omitempty"`
	Kind           string `json:"kind,omitempty"`
	SingleNode     bool   `json:"single_node,omitempty"`
	PrimariesOnly  bool   `json:"primaries_only,omitempty"`
}

// TenantSummary aggregates tenant-scoped traffic metrics and hot keys derived
// from a tenant-filtered TopKSnapshot. Total* counters report guaranteed
// observed counts while Total*Error fields report the Space-Saving upper-bound
// error so the true total lies in [Total, Total + TotalError].
type TenantSummary struct {
	Tenant               string                    `json:"tenant"`
	WindowSeconds        float64                   `json:"window_seconds"`
	TotalOps             int64                     `json:"total_ops"`
	TotalOpsError        int64                     `json:"total_ops_error,omitempty"`
	TotalReads           int64                     `json:"total_reads"`
	TotalWrites          int64                     `json:"total_writes"`
	TotalErrors          int64                     `json:"total_errors"`
	TotalErrorsError     int64                     `json:"total_errors_error,omitempty"`
	TotalReadBytes       int64                     `json:"total_read_bytes"`
	TotalReadBytesError  int64                     `json:"total_read_bytes_error,omitempty"`
	TotalWriteBytes      int64                     `json:"total_write_bytes"`
	TotalWriteBytesError int64                     `json:"total_write_bytes_error,omitempty"`
	MaxPayloadBytes      int64                     `json:"max_payload_bytes"`
	EstRPS               float64                   `json:"est_rps"`
	EstWriteBytesPerSec  float64                   `json:"est_write_bytes_per_sec"`
	EstReadBytesPerSec   float64                   `json:"est_read_bytes_per_sec"`
	EstErrorRPS          float64                   `json:"est_error_rps"`
	LastErrReason        string                    `json:"last_err_reason,omitempty"`
	ByKind               []topk.TenantTrafficEntry `json:"by_kind,omitempty"`
	// PayloadBytesBins contains the shard-wide payload size histogram across the
	// scanned shards (all tenants), since payload bins are tracked per shard.
	PayloadBytesBins [16]int64          `json:"payload_bytes_bins"`
	TopHotKeys       []topk.HotKeyEntry `json:"top_hot_keys,omitempty"`
}

// TenantResponse is the JSON payload returned by MsgAdminDebugTenant.
type TenantResponse struct {
	QueueLatency   *cluster.QueueLatency `json:"queue_latency,omitempty"`
	NodeID         string                `json:"node_id"`
	Tenant         string                `json:"tenant"`
	ShardsIncluded int                   `json:"shards_included"`
	Snapshot       topk.TopKSnapshot     `json:"snapshot"`
	Summary        TenantSummary         `json:"summary"`
	Error          string                `json:"error,omitempty"`
}

// Server handles diagnostics for one node.
type Server struct {
	node    *cluster.Node
	coord   *raftcoord.RaftCoordinator
	readyFn func() (bool, map[string]any)
}

// NewServer constructs an Admin Debug RPC server for node. Both coord and
// readyFn are optional and nil-safe.
func NewServer(
	node *cluster.Node,
	coord *raftcoord.RaftCoordinator,
	readyFn func() (bool, map[string]any),
) *Server {
	return &Server{
		node:    node,
		coord:   coord,
		readyFn: readyFn,
	}
}

// Register wires this server into its node via Node.SetAdminDebugHandler.
func (s *Server) Register() {
	if s == nil || s.node == nil {
		return
	}
	s.node.SetAdminDebugHandler(s.Handle)
}

// Handle dispatches admin RPCs for this node.
func (s *Server) Handle(ctx context.Context, msgType uint8, payload []byte) (uint8, []byte, error) {
	if s == nil || s.node == nil {
		return msgType, cluster.EncodeErrorResp(cluster.ErrReplicaClosed), nil
	}

	switch msgType {
	case cluster.MsgAdminPrepareRestart:
		return marshalAdminResp(msgType, s.prepareRestart(ctx, payload))
	case cluster.MsgAdminStatus:
		return marshalAdminResp(msgType, s.handleStatus())
	case cluster.MsgAdminDebugRaft:
		return marshalAdminResp(msgType, s.handleDebugRaft())
	case cluster.MsgAdminDebugReports:
		return marshalAdminResp(msgType, s.handleDebugReports(ctx, payload))
	case cluster.MsgAdminDebugShard:
		return marshalAdminResp(msgType, s.handleDebugShard(payload))
	case cluster.MsgAdminDebugShards:
		return marshalAdminResp(msgType, s.handleDebugShards(payload))
	case cluster.MsgAdminDebugReady:
		return marshalAdminResp(msgType, s.handleDebugReady())
	case cluster.MsgAdminDebugTopK:
		return marshalAdminResp(msgType, s.handleDebugTopK(payload))
	case cluster.MsgAdminWatchLatency:
		return marshalAdminResp(msgType, s.handleWatchLatency(payload))
	case cluster.MsgAdminDebugTenant:
		return marshalAdminResp(msgType, s.handleDebugTenant(payload))
	default:
		return msgType, cluster.EncodeErrorResp(fmt.Errorf("%w: unsupported admin debug msgID %d", cluster.ErrInvalidMessage, msgType)), nil
	}
}

func (s *Server) handleStatus() StatusResponse {
	st := s.node.Status()
	resp := StatusResponse{
		Status:       st,
		TableVersion: st.TableVersion,
	}
	if s.coord != nil {
		rs := s.coord.RaftStats()
		resp.RaftLeader = s.coord.Leader()
		resp.RaftTerm = rs.Term
		resp.RaftState = rs.State
		resp.RaftMembers = rs.Members
		resp.MembersError = rs.MembersError
		if resp.TableVersion == 0 && rs.FSMTableVersion > 0 {
			resp.TableVersion = rs.FSMTableVersion
		}
	}
	return resp
}

func (s *Server) handleDebugRaft() RaftDebugResponse {
	resp := RaftDebugResponse{
		NodeID: s.node.ID(),
	}
	if s.coord == nil {
		resp.Error = errNoRaftCoordinator
		return resp
	}
	rs := s.coord.RaftStats()
	resp.Configured = true
	resp.RaftStats = rs
	resp.Members = rs.Members
	resp.Leader = s.coord.Leader()
	resp.MembersError = rs.MembersError
	return resp
}

func (s *Server) handleDebugReports(ctx context.Context, payload []byte) ReportsDebugResponse {
	var req ReportsDebugRequest
	if err := decodeJSONReq(payload, &req); err != nil {
		return ReportsDebugResponse{
			NodeID: s.node.ID(),
			Error:  fmt.Sprintf("decode reports request: %v", err),
		}
	}
	resp := ReportsDebugResponse{
		NodeID: s.node.ID(),
	}
	if s.coord == nil {
		resp.Error = errNoRaftCoordinator
		return resp
	}
	resp.Configured = true
	resp.Reports = s.coord.DebugReports()
	if req.Discover {
		disc := s.coord.DiscoverRound(ctx)
		resp.Discovery = &disc
	}
	return resp
}

func (s *Server) handleDebugShard(payload []byte) ShardDebugResponse {
	var req ShardDebugRequest
	if err := decodeJSONReq(payload, &req); err != nil {
		return ShardDebugResponse{
			NodeID: s.node.ID(),
			Error:  fmt.Sprintf("decode shard request: %v", err),
		}
	}
	nodeID := s.node.ID()
	sd, ok := s.node.ShardDebug(req.ShardID)
	if !ok {
		return ShardDebugResponse{
			NodeID: nodeID,
			Found:  false,
			Error:  fmt.Sprintf("node %s has no replica of shard %d", nodeID, req.ShardID),
		}
	}
	return ShardDebugResponse{
		NodeID: nodeID,
		Found:  true,
		Shard:  sd,
	}
}

func (s *Server) handleDebugShards(payload []byte) ShardsDebugResponse {
	var req ShardsDebugRequest
	if err := decodeJSONReq(payload, &req); err != nil {
		return ShardsDebugResponse{
			NodeID: s.node.ID(),
			Error:  fmt.Sprintf("decode shards request: %v", err),
		}
	}
	if err := validateShardKind(req.Kind); err != nil {
		return ShardsDebugResponse{
			NodeID: s.node.ID(),
			Error:  err.Error(),
		}
	}
	st := s.node.Status()
	var shards []cluster.ShardDebug
	if req.Detailed {
		shards = s.node.AllShardsDebug()
	} else {
		shards = s.node.AllShardsDebugLite()
	}
	if req.Kind != "" {
		filtered := make([]cluster.ShardDebug, 0, len(shards))
		for _, sd := range shards {
			if sd.Kind == req.Kind {
				filtered = append(filtered, sd)
			}
		}
		shards = filtered
	}
	return ShardsDebugResponse{
		NodeID:       st.NodeID,
		TableVersion: st.TableVersion,
		Shards:       shards,
	}
}

func (s *Server) handleDebugReady() ReadyResponse {
	st := s.node.Status()
	resp := ReadyResponse{
		NodeID: st.NodeID,
		Status: st,
	}
	if s.readyFn != nil {
		ready, details := s.readyFn()
		resp.Ready = ready
		resp.Details = details
		if !ready {
			if details != nil {
				if r, ok := details["reason"].(string); ok && r != "" {
					resp.Reason = r
				}
			}
			if resp.Reason == "" {
				resp.Reason = "node reported not ready"
			}
		}
		return resp
	}

	shards := s.node.AllShardsDebugLite()
	ready, reason, details := defaultReadiness(st, shards, s.coord)
	resp.Ready = ready
	resp.Reason = reason
	resp.Details = details
	return resp
}

func (s *Server) handleDebugTopK(payload []byte) TopKResponse {
	var req TopKRequest
	if err := decodeJSONReq(payload, &req); err != nil {
		return TopKResponse{
			NodeID: s.node.ID(),
			Error:  fmt.Sprintf("decode topk request: %v", err),
		}
	}
	if err := validateShardKind(req.Kind); err != nil {
		return TopKResponse{
			NodeID: s.node.ID(),
			Error:  err.Error(),
		}
	}
	if err := topk.ValidateLatencyGroup(req.LatencyGroup, req.WatchID); err != nil {
		return TopKResponse{NodeID: s.node.ID(), Error: err.Error()}
	}
	shardArg := -1
	if req.ShardID > 0 {
		shardArg = req.ShardID
	}
	opts := topk.TopKOptions{
		IncludeLatency: req.IncludeLatency || req.WatchID != "" || req.LatencyGroup != "",
		LatencyGroup:   req.LatencyGroup,
		WatchID:        req.WatchID,
		FunctionID:     req.FunctionID,
		AppID:          req.AppID,
		TopN:           req.TopN,
		Tenant:         req.Tenant,
		ShardKind:      req.Kind,
	}
	snap, count, err := s.node.TopKWithMode(opts, shardArg, req.PrimariesOnly)
	if err != nil {
		return TopKResponse{
			NodeID: s.node.ID(),
			Error:  err.Error(),
		}
	}
	return TopKResponse{
		NodeID:         s.node.ID(),
		ShardsIncluded: count,
		Snapshot:       snap,
	}
}

func (s *Server) handleDebugTenant(payload []byte) TenantResponse {
	var req TenantRequest
	if err := decodeJSONReq(payload, &req); err != nil {
		return TenantResponse{
			NodeID: s.node.ID(),
			Error:  fmt.Sprintf("decode tenant request: %v", err),
		}
	}
	tenant := strings.TrimSpace(req.Tenant)
	if tenant == "" {
		return TenantResponse{
			NodeID: s.node.ID(),
			Error:  "tenant is required",
		}
	}
	if err := validateShardKind(req.Kind); err != nil {
		return TenantResponse{
			NodeID: s.node.ID(),
			Tenant: tenant,
			Error:  err.Error(),
		}
	}
	shardArg := -1
	if req.ShardID > 0 {
		shardArg = req.ShardID
	}
	opts := topk.TopKOptions{
		IncludeLatency: req.IncludeLatency || req.WatchID != "", WatchID: req.WatchID,
		FunctionID: req.FunctionID,
		AppID:      req.AppID,
		TopN:       req.TopN,
		Tenant:     tenant,
		ShardKind:  req.Kind,
	}
	snap, count, err := s.node.TopKWithMode(opts, shardArg, req.PrimariesOnly)
	if err != nil {
		return TenantResponse{
			NodeID: s.node.ID(),
			Tenant: tenant,
			Error:  err.Error(),
		}
	}
	return TenantResponse{
		NodeID:         s.node.ID(),
		Tenant:         tenant,
		ShardsIncluded: count,
		Snapshot:       snap,
		Summary:        BuildTenantSummary(tenant, snap),
		QueueLatency:   s.node.TenantQueueLatency(opts, shardArg),
	}
}

func haltedWALStripes(st *cluster.NodeStatus) []int {
	if !st.WAL.Halted {
		return nil
	}
	if len(st.WALStripes) == 0 {
		return []int{0}
	}
	var halted []int
	for i, w := range st.WALStripes {
		if w.Halted {
			halted = append(halted, i)
		}
	}
	return halted
}

func defaultReadiness(
	st cluster.NodeStatus,
	shards []cluster.ShardDebug,
	coord *raftcoord.RaftCoordinator,
) (bool, string, map[string]any) {
	expectedPrimaries := 0
	for _, n := range st.PrimariesByKind {
		expectedPrimaries += n
	}

	var unhealthy []uint32
	var applyStalled []uint32
	var unopenedPrimaries []uint32
	halted := haltedWALStripes(&st)
	haltedShards := 0
	availablePrimaries := st.OpenPrimaries
	assignedPrimaries := expectedPrimaries
	for _, sd := range shards {
		if sd.WALHalted || slices.Contains(halted, sd.WALStripe) {
			haltedShards++
			if sd.Role == "primary" {
				assignedPrimaries--
				if sd.Open {
					availablePrimaries--
				}
			}
			continue
		}
		if sd.UnhealthyErr != "" {
			unhealthy = append(unhealthy, sd.ShardID)
		}
		if sd.ApplyStalled {
			applyStalled = append(applyStalled, sd.ShardID)
		}
		if sd.Role == "primary" && (!sd.Open || sd.Fenced) {
			unopenedPrimaries = append(unopenedPrimaries, sd.ShardID)
		}
	}

	details := map[string]any{
		"closed":             st.Closed,
		"table_version":      st.TableVersion,
		"total_shards":       st.TotalShards,
		"mounted_shards":     st.MountedShards,
		"open_primaries":     st.OpenPrimaries,
		"expected_primaries": expectedPrimaries,
		"wal_halted":         st.WAL.Halted,
		"disk_full":          st.DiskFull,
	}
	if len(halted) > 0 {
		details["wal_stripes"] = max(1, len(st.WALStripes))
		details["halted_wal_stripes"] = halted
	}
	if len(unhealthy) > 0 {
		details["unhealthy_shards"] = unhealthy
	}
	if len(applyStalled) > 0 {
		details["apply_stalled_shards"] = applyStalled
	}
	if len(unopenedPrimaries) > 0 {
		details["unopened_primaries"] = unopenedPrimaries
	}

	var raftLeader string
	var raftMembersErr string
	if coord != nil {
		raftLeader = coord.Leader()
		details["raft_leader"] = raftLeader
		if members, err := coord.Members(); err != nil {
			raftMembersErr = err.Error()
			details["raft_members_error"] = raftMembersErr
		} else {
			voters := 0
			for _, m := range members {
				if m.Voter {
					voters++
				}
			}
			details["raft_voters"] = voters
			details["raft_members"] = len(members)
		}
	}

	switch {
	case st.Closed:
		return false, "node is closed", details
	case st.WAL.Halted && len(halted) >= len(st.WALStripes):
		return false, "shared WAL is halted", details
	case haltedShards > 0 && haltedShards == len(shards):
		return false, "all assigned shards have halted WALs", details
	case st.DiskFull:
		return false, "disk full", details
	case st.TableVersion == 0:
		return false, "routing table not initialized", details
	case st.TotalShards > 0 && st.MountedShards == 0:
		return false, "no shards mounted", details
	case len(unhealthy) > 0:
		return false, fmt.Sprintf("shard %d is unhealthy", unhealthy[0]), details
	case len(applyStalled) > 0:
		return false, fmt.Sprintf("shard %d apply is stalled", applyStalled[0]), details
	case len(unopenedPrimaries) > 0:
		return false, fmt.Sprintf("primary shard %d is not open", unopenedPrimaries[0]), details
	case availablePrimaries < assignedPrimaries:
		return false, fmt.Sprintf("%d of %d primary shards are open", availablePrimaries, assignedPrimaries), details
	case coord != nil && raftMembersErr != "":
		return false, fmt.Sprintf("raft membership unreadable: %s", raftMembersErr), details
	case coord != nil && raftLeader == "":
		return false, "raft has no leader", details
	default:
		return true, "", details
	}
}

func decodeJSONReq(payload []byte, dst any) error {
	if len(payload) == 0 {
		return nil
	}
	return json.Unmarshal(payload, dst)
}

func marshalAdminResp(msgID uint8, resp any) (uint8, []byte, error) {
	b, err := json.Marshal(resp)
	if err != nil {
		return msgID, cluster.EncodeErrorResp(err), nil
	}
	return msgID, b, nil
}

func validateShardKind(kind string) error {
	if kind == "" {
		return nil
	}
	if _, err := cluster.ParseShardKind(kind); err != nil {
		return fmt.Errorf("invalid shard kind %q (valid: run, idem, kv, queue)", kind)
	}
	return nil
}
