package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/latency"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
)

type WatchResult struct {
	cluster.LatencyWatch
	Nodes      int               `json:"nodes"`
	NodeErrors map[string]string `json:"node_errors,omitempty"`
}

type watchResponse struct {
	ID    string `json:"watch_id"`
	Error string `json:"error,omitempty"`
}

func (s *Server) handleWatchLatency(payload []byte) watchResponse {
	var req cluster.LatencyWatch
	if err := decodeJSONReq(payload, &req); err != nil {
		return watchResponse{Error: err.Error()}
	}
	if err := s.node.WatchLatency(req); err != nil {
		return watchResponse{Error: err.Error()}
	}
	return watchResponse{ID: req.ID}
}

// WatchLatency installs the same watch on every discovered node.  new
// primaries can then record samples if a shard moves between those nodes.
func (c *Client) WatchLatency(ctx context.Context, addr string, req cluster.LatencyWatch) (WatchResult, error) {
	req.Tenant = strings.TrimSpace(req.Tenant)
	if req.ID == "" {
		req.ID = uuid.NewString()
	}
	res := WatchResult{LatencyWatch: req}
	peers, _, err := c.discoverPeers(ctx, addr)
	if err != nil {
		return res, err
	}
	out := fanoutPeers(ctx, c.concurrencyLimit(), peers, func(ctx context.Context, p peerTarget) (watchResponse, error) {
		r, err := callJSON[watchResponse](ctx, c, p.Addr, cluster.MsgAdminWatchLatency, req, c.timeout())
		if err == nil && r.Error != "" {
			err = errors.New(r.Error)
		}
		if err == nil && r.ID != req.ID {
			err = errors.New("watch was not acknowledged")
		}
		return r, err
	})
	for _, o := range out {
		if o.err != nil {
			if res.NodeErrors == nil {
				res.NodeErrors = map[string]string{}
			}
			res.NodeErrors[o.peer.NodeID] = o.err.Error()
			continue
		}
		res.Nodes++
	}
	if res.Nodes == 0 {
		return res, fmt.Errorf("no nodes accepted the latency watch %v", res.NodeErrors)
	}
	return res, nil
}

func RenderWatch(w io.Writer, res WatchResult, asJSON bool) error {
	if asJSON {
		return writeJSON(w, res)
	}
	fmt.Fprintf(w, "Watching %s on %d nodes for %s\nWatch ID  %s\n", res.Tenant, res.Nodes, res.Duration, res.ID)
	for _, id := range slices.Sorted(maps.Keys(res.NodeErrors)) {
		fmt.Fprintf(w, "Failed on %s  %s\n", id, res.NodeErrors[id])
	}
	return nil
}

func renderLatency(w io.Writer, s topk.TopKSnapshot, tenant bool) error {
	if !s.LatencySupported && !s.LatencyPartial {
		return nil
	}
	rows := s.Slowest
	title := "Slowest RPCs by p99"
	if tenant {
		rows = s.Latency
		title = "RPC latency"
	}
	fmt.Fprintf(w, "\n%s in microseconds (%.1fs rolling window)\n", title, s.WindowSeconds)
	if s.LatencyPartial {
		fmt.Fprintln(w, "Partial coverage. Some samples or nodes are missing.")
	}
	if len(rows) == 0 {
		fmt.Fprintln(w, "No matching samples.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TENANT\tAPP\tFUNCTION\tKIND\tOP\tRESULT\tSAMPLED\tSAMPLES\tMEAN\tP50\tP95\tP99\tP99.9\tMAX\t>100MS")
	for _, e := range rows {
		result := "ok"
		if e.IsError {
			result = "error"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t1/%d\t", e.Tenant, e.AppID, e.FunctionID, e.ShardKind, e.Op, result, e.SampleRate)
		renderTiming(tw, e.Histogram)
	}
	return tw.Flush()
}

func renderTiming(w io.Writer, h latency.Histogram) {
	fmt.Fprintf(w, "%d\t%.1f\t%d\t%d\t%d\t%d\t%d\t%d\n", h.Count, h.MeanUS(), h.Quantile(.5), h.Quantile(.95), h.Quantile(.99), h.Quantile(.999), h.MaxUS, h.Above100MS())
}
