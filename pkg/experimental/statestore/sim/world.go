package sim

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"time"
)

// NodeEnv bundles the deterministic virtual resources owned by a single
// simulated storage/cluster node: its skewed/drifting NodeClock, crashable
// SimFS, and derived per-node Rand stream.
type NodeEnv struct {
	ID      string
	Zone    string
	Clock   *NodeClock
	FS      *SimFS
	Rand    *Rand
	handler MessageHandler
}

// FaultKind classifies deterministic fault events injected by SimWorld.
type FaultKind string

const (
	FaultPartitionOneWay FaultKind = "partition_one_way"
	FaultPartition       FaultKind = "partition"
	FaultHealAll         FaultKind = "heal_all"
	FaultZoneBrownout    FaultKind = "zone_brownout"
	FaultStallLink       FaultKind = "stall_link"
	FaultUnstallLink     FaultKind = "unstall_link"
	FaultKillNode        FaultKind = "kill_node"
	FaultRestartNode     FaultKind = "restart_node"
	FaultDiskCrash       FaultKind = "disk_crash"
	FaultOSPause         FaultKind = "os_pause"
	FaultClockSkew       FaultKind = "clock_skew"
)

// FaultEvent describes a single scheduled or executed fault injection.
type FaultEvent struct {
	At       time.Duration
	Kind     FaultKind
	NodeA    string
	NodeB    string
	ZoneA    string
	ZoneB    string
	Duration time.Duration
	Jitter   time.Duration
	Crash    PowerLossMode
}

// SimWorld coordinates a complete single-threaded deterministic cluster
// simulation: shared discrete-event SimClock, seeded root Rand, SimNet, and
// per-node NodeEnvs (NodeClock + SimFS + derived Rand), plus a deterministic
// event transcript for exact seed-reproducibility verification.
type SimWorld struct {
	mu         sync.Mutex
	seed       uint64
	Clock      *SimClock
	Rand       *Rand
	Net        *SimNet
	nodes      map[string]*NodeEnv
	nodeOrder  []string
	transcript []string
	onKill     func(nodeID string)
	onRestart  func(nodeID string)
}

// NewSimWorld creates a fresh deterministic simulation world rooted at seed.
func NewSimWorld(seed uint64, startWall time.Time) *SimWorld {
	if startWall.IsZero() {
		startWall = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	root := NewRand(seed)
	clock := NewSimClock(startWall)
	net := NewSimNet(clock, root.Derive("net"))
	return &SimWorld{
		seed:  seed,
		Clock: clock,
		Rand:  root,
		Net:   net,
		nodes: make(map[string]*NodeEnv),
	}
}

// Seed returns the root seed for reproducing this world.
func (w *SimWorld) Seed() uint64 { return w.seed }

// SetLifecycleHooks registers callbacks invoked when FaultKillNode or
// FaultRestartNode fires, allowing cluster tests to stop/boot simulated nodes.
func (w *SimWorld) SetLifecycleHooks(onKill, onRestart func(nodeID string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onKill = onKill
	w.onRestart = onRestart
}

// AddNode provisions a deterministic NodeEnv (NodeClock + SimFS + derived Rand)
// and registers its network handler on SimNet.
// If nodeID already exists, its existing Clock, FS, and Rand are preserved
// while updating Zone, handler, and SimNet registration.
func (w *SimWorld) AddNode(nodeID, zone string, handler MessageHandler) *NodeEnv {
	w.mu.Lock()
	defer w.mu.Unlock()
	if existing, exists := w.nodes[nodeID]; exists {
		existing.Zone = zone
		existing.handler = handler
		w.Net.RegisterNode(nodeID, zone, handler)
		w.recordLocked("add_node %s zone=%s", nodeID, zone)
		return existing
	}
	env := &NodeEnv{
		ID:      nodeID,
		Zone:    zone,
		Clock:   w.Clock.NodeClock(nodeID),
		FS:      NewSimFS(w.Rand.Derive("fs:" + nodeID)),
		Rand:    w.Rand.Derive("node:" + nodeID),
		handler: handler,
	}
	w.nodes[nodeID] = env
	w.nodeOrder = append(w.nodeOrder, nodeID)
	sort.Strings(w.nodeOrder)
	w.Net.RegisterNode(nodeID, zone, handler)
	w.recordLocked("add_node %s zone=%s", nodeID, zone)
	return env
}

// Node returns the NodeEnv for nodeID, or nil if unknown.
func (w *SimWorld) Node(nodeID string) *NodeEnv {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nodes[nodeID]
}

// NodeIDs returns registered node IDs in deterministic sorted order.
func (w *SimWorld) NodeIDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.nodeOrder...)
}

// Record appends a deterministic event line to the world transcript.
func (w *SimWorld) Record(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.recordLocked(format, args...)
}

func (w *SimWorld) recordLocked(format string, args ...any) {
	w.transcript = append(w.transcript, fmt.Sprintf("@%d %s", w.Clock.MonoNow(), fmt.Sprintf(format, args...)))
}

// TranscriptHash returns a hex-encoded SHA-256 digest of the recorded
// transcript so tests can assert bit-for-bit identical simulation runs for the
// same seed.
func (w *SimWorld) TranscriptHash() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := sha256.New()
	for _, line := range w.transcript {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Transcript returns a copy of all recorded lines for failure diagnostics.
func (w *SimWorld) Transcript() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.transcript...)
}

// ScheduleFault enqueues a FaultEvent to execute at ev.At from now on SimClock.
func (w *SimWorld) ScheduleFault(ev FaultEvent) {
	w.Clock.AfterFunc(ev.At, func() {
		w.ApplyFault(ev)
	})
}

// ApplyFault executes a FaultEvent immediately and records it in the transcript.
func (w *SimWorld) ApplyFault(ev FaultEvent) {
	w.mu.Lock()
	onKill := w.onKill
	onRestart := w.onRestart
	nodeA := w.nodes[ev.NodeA]
	w.recordLocked("fault %s a=%s b=%s z=(%s,%s) dur=%v crash=%d",
		ev.Kind, ev.NodeA, ev.NodeB, ev.ZoneA, ev.ZoneB, ev.Duration, ev.Crash)
	w.mu.Unlock()

	switch ev.Kind {
	case FaultPartitionOneWay:
		w.Net.PartitionOneWay(ev.NodeA, ev.NodeB)
	case FaultPartition:
		w.Net.Partition(ev.NodeA, ev.NodeB)
	case FaultHealAll:
		w.Net.HealAll()
	case FaultZoneBrownout:
		w.Net.SetZoneDelay(ev.ZoneA, ev.ZoneB, ev.Duration, ev.Jitter)
	case FaultStallLink:
		w.Net.StallLink(ev.NodeA, ev.NodeB)
	case FaultUnstallLink:
		w.Net.UnstallLink(ev.NodeA, ev.NodeB)
	case FaultKillNode:
		w.Net.KillNode(ev.NodeA)
		if onKill != nil {
			onKill(ev.NodeA)
		}
	case FaultRestartNode:
		var h MessageHandler
		if nodeA != nil {
			h = nodeA.handler
		}
		w.Net.RestartNode(ev.NodeA, h)
		if onRestart != nil {
			onRestart(ev.NodeA)
		}
	case FaultDiskCrash:
		if nodeA != nil {
			nodeA.FS.Crash(ev.Crash)
		}
	case FaultOSPause:
		if nodeA != nil {
			nodeA.Clock.InjectPause(ev.Duration)
		}
	case FaultClockSkew:
		if nodeA != nil {
			nodeA.Clock.SetWallSkew(ev.Duration)
		}
	}
}
