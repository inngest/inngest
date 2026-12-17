package admin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
)

type restartRequest struct {
	NodeID  string        `json:"node_id"`
	BootID  string        `json:"boot_id"`
	Timeout time.Duration `json:"timeout"`
}

type RestartResponse struct {
	NodeID string `json:"node_id"`
	cluster.RestartCheckpointResult
	Error string `json:"error,omitempty"`
}

func (s *Server) prepareRestart(ctx context.Context, payload []byte) RestartResponse {
	resp := RestartResponse{NodeID: s.node.ID()}
	var req restartRequest
	if err := decodeJSONReq(payload, &req); err != nil || req.Timeout <= 0 {
		resp.Error = "invalid restart checkpoint request"
		return resp
	}
	if req.NodeID != s.node.ID() || req.BootID != s.node.BootID() {
		resp.Error = "node or boot ID changed before checkpoint"
		return resp
	}
	ctx, cancel := context.WithTimeout(ctx, min(req.Timeout, time.Minute))
	defer cancel()
	result, err := s.node.PrepareForRestart(ctx)
	resp.RestartCheckpointResult = result
	if err != nil {
		resp.Error = err.Error()
	}
	return resp
}

// PrepareForRestart checkpoints the selected node without draining it.
// the boot ID prevents an old request from flushing a replacement process.
func (c *Client) PrepareForRestart(ctx context.Context, nodeID string) (RestartResponse, error) {
	tbl, err := c.Table(ctx, "")
	if err != nil {
		return RestartResponse{}, err
	}
	row, ok := tbl.Node(nodeID)
	if !ok || row.Removed {
		return RestartResponse{}, fmt.Errorf("admin: node %q is not in the cluster", nodeID)
	}
	req := restartRequest{NodeID: nodeID, BootID: row.BootID, Timeout: c.timeout()}
	resp, err := callJSON[RestartResponse](ctx, c, row.Addr, cluster.MsgAdminPrepareRestart, req, c.timeout())
	if err == nil && resp.Error != "" {
		err = errors.New(resp.Error)
	}
	return resp, err
}
