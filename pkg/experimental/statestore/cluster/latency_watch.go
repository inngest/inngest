package cluster

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
)

const (
	MaxLatencyWatches       = 4
	MaxLatencyWatchDuration = 10 * time.Minute
)

// LatencyWatch selects RPCs for full collection.  a new ID separates
// repeated watches of the same tenant in one rolling window.
type LatencyWatch struct {
	ID         string        `json:"watch_id"`
	Tenant     string        `json:"tenant"`
	FunctionID string        `json:"function_id,omitempty"`
	AppID      string        `json:"app_id,omitempty"`
	Duration   time.Duration `json:"duration_ns"`
}

type activeWatch struct {
	LatencyWatch
	until                  time.Duration
	account, function, app uuid.UUID
}

type latencyWatches struct {
	entries []activeWatch
}

// WatchLatency publishes an immutable list so RPCs can check it without
// taking a lock.  overlapping watches would count a request more than once.
func (n *Node) WatchLatency(w LatencyWatch) error {
	if w.Duration <= 0 || w.Duration > MaxLatencyWatchDuration {
		return errors.New("watch duration must be positive and at most 10m")
	}
	if strings.TrimSpace(w.Tenant) == "" || len(w.Tenant) > 256 {
		return errors.New("watch requires a tenant of at most 256 bytes")
	}
	if id, err := uuid.Parse(w.ID); err != nil || id == uuid.Nil || w.ID != id.String() {
		return errors.New("invalid watch ID")
	}
	if w.FunctionID != "" && !validScopeID(w.FunctionID) || w.AppID != "" && !validScopeID(w.AppID) {
		return errors.New("watch requires canonical function and app UUIDs")
	}
	for {
		prev := n.watches.Load()
		now := n.clock.MonoNow()
		next := &latencyWatches{entries: make([]activeWatch, 0, MaxLatencyWatches)}
		if prev != nil {
			for _, e := range prev.entries {
				if now >= e.until {
					continue
				}
				if e.LatencyWatch == w {
					return nil
				}
				if e.ID == w.ID || (e.Tenant == w.Tenant &&
					(e.FunctionID == "" || w.FunctionID == "" || e.FunctionID == w.FunctionID) &&
					(e.AppID == "" || w.AppID == "" || e.AppID == w.AppID)) {
					return errors.New("an overlapping latency watch is already active")
				}
				next.entries = append(next.entries, e)
			}
		}
		if len(next.entries) >= MaxLatencyWatches {
			return errors.New("latency watch limit reached")
		}
		watch := activeWatch{LatencyWatch: w, until: now + w.Duration}
		if validScopeID(w.Tenant) {
			watch.account, _ = uuid.Parse(w.Tenant)
		}
		watch.function, _ = uuid.Parse(w.FunctionID)
		watch.app, _ = uuid.Parse(w.AppID)
		next.entries = append(next.entries, watch)
		if n.watches.CompareAndSwap(prev, next) {
			return nil
		}
	}
}

func validScopeID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && id.String() == s
}

func (n *Node) matchWatch(out *clientRPCOutcome) *activeWatch {
	list := n.watches.Load()
	if list == nil {
		return nil
	}
	now := n.clock.MonoNow()
	active := false
	var tenant string
	formatted := false
	for i := range list.entries {
		e := &list.entries[i]
		if e.until <= now {
			continue
		}
		active = true
		if e.function != uuid.Nil && e.function != out.attribution.FunctionID || e.app != uuid.Nil && e.app != out.attribution.AppID {
			continue
		}
		if !out.hasKVKey && out.attribution.AccountID != uuid.Nil {
			if e.account == out.attribution.AccountID {
				return e
			}
			continue
		}
		if !formatted {
			tenant = out.tenant
			if out.hasKVKey {
				tenant = topk.FormatTenantBytes(out.kvKey.Tenant)
			} else if tenant == "" && out.hasQueueScope {
				var b [32]byte
				copy(b[:], out.queueScope[:])
				tenant = topk.FormatTenantBytes(b)
			}
			formatted = true
		}
		if e.Tenant == tenant {
			return e
		}
	}
	if !active {
		n.watches.CompareAndSwap(list, nil)
	}
	return nil
}
