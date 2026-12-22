package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	minQueueReopenBackoff = time.Second
	maxQueueReopenBackoff = time.Minute

	queueReopenWaiting      = "waiting"
	queueReopenReopening    = "reopening"
	queueReopenFailed       = "failed"
	queueReopenDone         = "reopened"
	queueReopenWALFull      = "wal_enospc"
	queueReopenManifestFull = "manifest_enospc"
)

// queueReopen holds per-group full-disk reopen state, guarded by Node.mu.
type queueReopen struct {
	state      string // guard 1: named reopen states
	due        bool   // guard 2: mount gate
	closedTerm uint64
	nextMono   time.Duration
	backoff    time.Duration
}

func isFullDiskErr(err error) bool {
	return errors.Is(err, coldlog.ErrNoSpace) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func isNonReopenableFullDisk(s string) bool {
	return s == queueReopenWALFull || s == queueReopenManifestFull
}

// classifyFullDisk separates reopenable coldlog/Pebble-flush ENOSPC from
// non-reopenable WAL or Pebble MANIFEST ENOSPC (restart required) and I/O errors.
func (g *QueueGroup) classifyFullDisk() (string, error) {
	err := g.rt.UnhealthyError()
	if g.wal != nil && g.wal.Halted() {
		if werr := g.wal.HaltErr(); isFullDiskErr(werr) {
			return queueReopenWALFull, werr
		}
		if isFullDiskErr(err) {
			return queueReopenWALFull, err
		}
		return "", nil
	}
	if err == nil || !isFullDiskErr(err) || errors.Is(err, syscall.EIO) {
		return "", nil
	}
	if strings.Contains(err.Error(), "MANIFEST") {
		return queueReopenManifestFull, err
	}
	if g.pebbleDB != nil {
		if bg := g.pebbleDB.ManifestError(); bg != nil {
			return queueReopenManifestFull, bg
		}
	}
	for _, p := range g.sortedPartitionsSnapshot() {
		if p.coldLog != nil && p.coldLog.HaltedErr() != nil && !isFullDiskErr(p.coldLog.HaltedErr()) {
			return "", nil
		}
	}
	return queueReopenWaiting, err
}

// reopenBlocked defers reopen while Pebble retries a failed flush (guard 4) or
// while an install or partition move is active (guard 3).
func (g *QueueGroup) reopenBlocked() bool {
	if g.rt.Installing() || (g.pebbleDB != nil && g.pebbleDB.FlushRetrying()) {
		return true
	}
	g.EvictExpiredMigrationSessions()
	g.partMigMu.Lock()
	defer g.partMigMu.Unlock()
	return len(g.partSnapReads) > 0 || len(g.partSnapInstalls) > 0
}

func (n *Node) setQueueReopenStateLocked(sid uint32, r *queueReopen, state string, cause error) {
	if r.state == state && (state == queueReopenWaiting || isNonReopenableFullDisk(state)) {
		return
	}
	r.state = state
	metrics.IncrStatestoreQueueGroupReopensCounter(context.Background(), 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName, Tags: map[string]any{"state": state},
	})
	msg := "cluster: full disk stopped a queue group"
	if isNonReopenableFullDisk(state) {
		msg = "cluster: WAL/MANIFEST full disk requires process restart"
	}
	n.log().Warn(msg, "node_id", n.cfg.NodeID, "shard_id", sid, "state", state, "closed_term", r.closedTerm, "err", cause)
}

func (n *Node) reopenFullDiskQueueGroups() {
	tbl, snap := n.currentTable(), n.replicasSnap.Load()
	if tbl == nil || snap == nil || n.walCoord == nil || (n.cfg.queueColdLogFS == nil && (n.cfg.QueueUseMemCold || n.cfg.DataDir == "")) {
		return
	}
	now, hasSpace, trigger := n.clock.MonoNow(), !n.walCoord.DiskBelowReopenReserve(), false
	schedule := func(r *queueReopen) {
		if now-r.nextMono > maxQueueReopenBackoff {
			r.backoff = 0
		}
		r.backoff = min(max(r.backoff*2, minQueueReopenBackoff), maxQueueReopenBackoff)
		r.nextMono, trigger = now+r.backoff, true
	}
	n.mu.RLock()
	hasReopens := len(n.queueReopens) > 0
	n.mu.RUnlock()
	for sid, ms := range *snap {
		if ms.queueGroup == nil {
			continue
		}
		state, cause := ms.queueGroup.classifyFullDisk()
		if state == "" && !hasReopens {
			continue
		}
		blocked := state == queueReopenWaiting && ms.queueGroup.reopenBlocked()
		healthy := state == "" && ms.queueGroup.UnhealthyError() == nil
		n.mu.Lock()
		if n.replicas[sid] != ms {
			n.mu.Unlock()
			continue
		}
		r := n.queueReopens[sid]
		if state != "" && r == nil {
			r = &queueReopen{}
			n.queueReopens[sid] = r
			hasReopens = true
		}
		switch {
		case isNonReopenableFullDisk(state):
			r.due = false
			n.setQueueReopenStateLocked(sid, r, state, cause)
		case r != nil && isNonReopenableFullDisk(r.state):
			r.due = false
		case state == queueReopenWaiting:
			if !r.due {
				n.setQueueReopenStateLocked(sid, r, queueReopenWaiting, cause)
			}
			if hasSpace && !blocked {
				if r.due {
					trigger = true
				} else if now >= r.nextMono {
					r.due = true
					schedule(r)
				}
			}
		case healthy && r != nil && r.state != queueReopenDone:
			r.due = false
			n.setQueueReopenStateLocked(sid, r, queueReopenDone, nil)
		}
		n.mu.Unlock()
	}
	if hasReopens {
		n.mu.Lock()
		for sid, r := range n.queueReopens {
			if n.replicas[sid] != nil {
				continue
			}
			if sr, ok := tbl.Shard(sid); !ok || !slices.Contains(sr.Replicas, n.cfg.NodeID) {
				delete(n.queueReopens, sid)
			} else if (r.state == queueReopenFailed || r.state == queueReopenReopening || r.state == queueReopenWaiting) && hasSpace {
				if r.due {
					trigger = true
				} else if now >= r.nextMono {
					r.due = true
					schedule(r)
				}
			}
		}
		n.mu.Unlock()
	}
	if trigger {
		n.triggerAsyncReconcile(tbl)
	}
}

func (n *Node) closeForQueueReopen(ms *mountedShard) bool {
	if ms.queueGroup == nil {
		return false
	}
	n.mu.Lock()
	r := n.queueReopens[ms.shardID]
	due := r != nil && r.due
	if due {
		r.due = false
	}
	n.mu.Unlock()
	if !due {
		return false
	}
	state, cause := ms.queueGroup.classifyFullDisk()
	if state != queueReopenWaiting || ms.queueGroup.reopenBlocked() {
		return false
	}
	n.unmountShard(ms, false)
	n.mu.Lock()
	n.queueReopens[ms.shardID] = r
	r.due, r.closedTerm = true, max(r.closedTerm, ms.replica.CurrentTerm())
	n.setQueueReopenStateLocked(ms.shardID, r, queueReopenReopening, cause)
	n.mu.Unlock()
	return true
}

func (n *Node) takeQueueReopenMount(sid uint32) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if r := n.queueReopens[sid]; r != nil && r.state != queueReopenDone && !isNonReopenableFullDisk(r.state) {
		due := r.due
		r.due = false
		return due
	}
	return true
}

func (n *Node) noteQueueReopenFailed(sid uint32, err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if r := n.queueReopens[sid]; r != nil {
		n.setQueueReopenStateLocked(sid, r, queueReopenFailed, err)
	}
}

func (n *Node) queueReopenClosedTerm(sid uint32) uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if r := n.queueReopens[sid]; r != nil && n.coord != nil {
		return r.closedTerm
	}
	return 0
}
