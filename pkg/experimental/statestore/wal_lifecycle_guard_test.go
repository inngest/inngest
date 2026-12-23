package statestore_test

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

const walImportPath = "github.com/inngest/inngest/pkg/experimental/statestore/wal"

// forbiddenWALPackageFuncs lists package-level wal functions that construct or
// open WAL / coordinator instances and must never be referenced from guarded
// KV or Queue production code outside pkg/experimental/statestore/shard.
var forbiddenWALPackageFuncs = map[string]bool{
	"OpenStripes":           true,
	"ShareNodeAdmission":    true,
	"NewNodeWALCoordinator": true,
	"Open":                  true,
}

// forbiddenWALMethods lists all mutating, commit, checkpoint, reclaim, and
// control methods on *wal.WAL that must never be referenced from guarded KV or
// Queue production code outside pkg/experimental/statestore/shard.
var forbiddenWALMethods = map[string]bool{
	"Append":                  true,
	"AppendSync":              true,
	"AppendBatch":             true,
	"AppendStaged":            true,
	"AppendStagedBatch":       true,
	"AppendStagedContext":     true,
	"AppendStagedSync":        true,
	"AppendStagedAutoCommit":  true,
	"AppendBatchStaged":       true,
	"AppendShardReset":        true,
	"AppendShardTruncate":     true,
	"AppendTermBarrier":       true,
	"Close":                   true,
	"PersistCommittedLSN":     true,
	"PersistCommittedAll":     true,
	"RecordCommittedLSN":      true,
	"SetCheckpoint":           true,
	"SetWALDelay":             true,
	"ForgetShard":             true,
	"UnforgetShard":           true,
	"Reclaim":                 true,
	"ReclaimGuarded":          true,
	"SealActiveSegment":       true,
	"Truncate":                true,
	"WriteCheckpoints":        true,
	"WriteCheckpointsGuarded": true,
}

// forbiddenNodeWALCoordinatorMethods documents known *wal.NodeWALCoordinator
// methods. Every method on *wal.NodeWALCoordinator is rejected unconditionally
// by receiver type (even newly added ones not yet in this map); this map also
// backs interface-indirection checks.
var forbiddenNodeWALCoordinatorMethods = map[string]bool{
	"WAL":                     true,
	"DrainLimiter":            true,
	"SetDrainRate":            true,
	"RegisterShard":           true,
	"UnregisterShard":         true,
	"ForgetShard":             true,
	"ShardResetGen":           true,
	"UpdateCheckpoint":        true,
	"UpdateCheckpointGuarded": true,
	"ResetShard":              true,
	"ResetShardCheckpoint":    true,
	"ClampShardCheckpoint":    true,
	"PinShard":                true,
	"UnpinShard":              true,
	"EffectiveSafeLSN":        true,
	"PersistCheckpoints":      true,
	"Reclaim":                 true,
	"ReclaimNow":              true,
	"SetShardAutoSync":        true,
	"IsAutoSync":              true,
	"AutoSyncCount":           true,
	"EffectiveWALDelay":       true,
	"Close":                   true,
}

// forbiddenInterfaceWALMethods lists WAL/coordinator-specific lifecycle method
// names that must not be invoked even via a local interface indirection wrapper.
var forbiddenInterfaceWALMethods = map[string]bool{
	"AppendSync":              true,
	"AppendBatch":             true,
	"AppendStaged":            true,
	"AppendStagedBatch":       true,
	"AppendStagedContext":     true,
	"AppendStagedSync":        true,
	"AppendStagedAutoCommit":  true,
	"AppendBatchStaged":       true,
	"AppendShardReset":        true,
	"AppendShardTruncate":     true,
	"AppendTermBarrier":       true,
	"PersistCommittedLSN":     true,
	"PersistCommittedAll":     true,
	"RecordCommittedLSN":      true,
	"SetCheckpoint":           true,
	"SetWALDelay":             true,
	"WriteCheckpoints":        true,
	"WriteCheckpointsGuarded": true,
	"RegisterShard":           true,
	"UnregisterShard":         true,
	"ForgetShard":             true,
	"UnforgetShard":           true,
	"UpdateCheckpoint":        true,
	"UpdateCheckpointGuarded": true,
	"ResetShard":              true,
	"ResetShardCheckpoint":    true,
	"ClampShardCheckpoint":    true,
	"PinShard":                true,
	"UnpinShard":              true,
	"SetShardAutoSync":        true,
	"ReclaimGuarded":          true,
	"PersistCheckpoints":      true,
	"ReclaimNow":              true,
	"SealActiveSegment":       true,
}

// clusterWALOwnerAllowlist lists the explicit non-KV/Queue/Idem files in
// cluster/ that legitimately own or manage shared WAL/coordinator
// infrastructure. Every other non-test cluster/*.go file — including
// kv_shard*.go, queue_group*.go, idem_*.go, follower.go, replicator.go, and any
// newly added helper file — is automatically guarded against direct WAL
// lifecycle calls.
var clusterWALOwnerAllowlist = map[string]string{
	"catchup.go":    "snapshot/WAL catchup driver (shared WAL read/reset for legacy catchup)",
	"debug.go":      "node-level debug endpoint reading NodeWALCoordinator stats",
	"metrics.go":    "node-level metrics collector reading NodeWALCoordinator stats",
	"node.go":       "node-level shared WAL and NodeWALCoordinator lifecycle owner",
	"node_queue.go": "node-level Queue shared-WAL wiring passing WAL handle to shard constructor",
	"node_wal.go":   "node-level multi-stripe WAL coordinator reclamation helper",
	"replica.go":    "cluster replica actor delegating AppendTermBarrier and reading shared WAL",
}

// fileWALMethodAllowlist grants narrow, per-method exemptions for guarded
// cluster/*.go files that perform specific node-wide shared-WAL operations
// while still forbidding all other WAL/coordinator mutations.
type fileWALMethodAllowlist struct {
	walMethods   map[string]bool
	coordMethods map[string]bool
}

var clusterFileWALMethodAllowlist = map[string]fileWALMethodAllowlist{
	"cluster/node_kv.go": {
		walMethods: map[string]bool{
			"PersistCommittedAll": true,
		},
		coordMethods: map[string]bool{
			"WAL": true,
		},
	},
	"cluster/node_queue_reopen.go": {
		coordMethods: map[string]bool{
			"DiskBelowReopenReserve": true,
		},
	},
	"cluster/queue_group.go": {
		coordMethods: map[string]bool{
			"DiskFull":            true,
			"DiskNearlyExhausted": true,
			"MaxWALPendingBytes":  true,
			"WALPendingBytes":     true,
		},
	},
}

// TestWALLifecycleGuard checks that only the shard runtime and the listed
// cluster files can change the WAL or call wal.NodeWALCoordinator directly.
func TestWALLifecycleGuard(t *testing.T) {
	// Verify every allowlisted cluster file actually exists so stale exemptions
	// cannot silently accumulate.
	for name := range clusterWALOwnerAllowlist {
		matches, err := filepath.Glob(filepath.Join("cluster", name))
		if err != nil || len(matches) != 1 {
			t.Errorf("clusterWALOwnerAllowlist entry %q does not match an existing cluster/ file", name)
		}
	}
	for rel := range clusterFileWALMethodAllowlist {
		if _, err := os.Stat(filepath.FromSlash(rel)); err != nil {
			t.Errorf("clusterFileWALMethodAllowlist entry %q does not match an existing file: %v", rel, err)
		}
	}

	files, err := collectWALLifecycleGuardFiles(".")
	if err != nil {
		t.Fatalf("collect guard files: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("TestWALLifecycleGuard found zero files to inspect")
	}

	violations, err := inspectWALLifecycleFiles(".", files)
	if err != nil {
		t.Fatalf("inspect WAL lifecycle files: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestWALLifecycleGuardDetectsForbiddenCalls(t *testing.T) {
	walPkg := loadRealWALPackage(t)

	forbiddenCases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "wal_PersistCommittedLSN",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.PersistCommittedLSN(1, 2) }
`,
			want: "PersistCommittedLSN",
		},
		{
			name: "wal_AppendStaged",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _, _ = w.AppendStaged(wal.Record{}, true) }
`,
			want: "AppendStaged",
		},
		{
			name: "wal_Append",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _, _ = w.Append(wal.Record{}) }
`,
			want: "Append",
		},
		{
			name: "wal_AppendSync",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _, _ = w.AppendSync(wal.Record{}) }
`,
			want: "AppendSync",
		},
		{
			name: "wal_AppendBatch",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _, _ = w.AppendBatch(nil) }
`,
			want: "AppendBatch",
		},
		{
			name: "wal_SetCheckpoint",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.SetCheckpoint(1, 2) }
`,
			want: "SetCheckpoint",
		},
		{
			name: "wal_UnforgetShard",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.UnforgetShard(1) }
`,
			want: "UnforgetShard",
		},
		{
			name: "wal_Reclaim",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _, _ = w.Reclaim(nil, 0) }
`,
			want: "Reclaim",
		},
		{
			name: "wal_SealActiveSegment",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.SealActiveSegment() }
`,
			want: "SealActiveSegment",
		},
		{
			name: "wal_WriteCheckpointsGuarded",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.WriteCheckpointsGuarded(nil, nil, nil) }
`,
			want: "WriteCheckpointsGuarded",
		},
		{
			name: "wal_AppendTermBarrier_direct",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _, _ = w.AppendTermBarrier(1, 2, 1, 1) }
`,
			want: "AppendTermBarrier",
		},
		{
			name: "wal_AppendShardReset_direct",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.AppendShardReset(1, 2, 3, 4) }
`,
			want: "AppendShardReset",
		},
		{
			name: "wal_AppendShardTruncate_direct",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.AppendShardTruncate(1, 2, 3, 4) }
`,
			want: "AppendShardTruncate",
		},
		{
			name: "wal_method_value_indirection",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) {
	fn := w.AppendStaged
	_, _ = fn(wal.Record{}, true)
}
`,
			want: "AppendStaged",
		},
		{
			name: "wal_method_value_passed_as_arg",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func use(fn func(uint32, uint64) error) { _ = fn(1, 2) }
func f(w *wal.WAL) { use(w.PersistCommittedLSN) }
`,
			want: "PersistCommittedLSN",
		},
		{
			name: "wal_method_expression",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) {
	fn := (*wal.WAL).SetCheckpoint
	_ = fn(w, 1, 2)
}
`,
			want: "SetCheckpoint",
		},
		{
			name: "wal_embedded_struct",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
type holder struct { *wal.WAL }
func f(h *holder) { _, _ = h.Append(wal.Record{}) }
`,
			want: "Append",
		},
		{
			name: "wal_interface_indirection",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
type sneaky interface { AppendStaged(wal.Record, bool) (wal.StagedAppend, error) }
func f(s sneaky) { _, _ = s.AppendStaged(wal.Record{}, true) }
`,
			want: "AppendStaged",
		},
		{
			name: "coord_WAL_direct",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(c *wal.NodeWALCoordinator) { _ = c.WAL() }
`,
			want: "NodeWALCoordinator",
		},
		{
			name: "coord_chained_call",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func getCoord() *wal.NodeWALCoordinator { return nil }
func f() { _ = getCoord().WAL() }
`,
			want: "NodeWALCoordinator",
		},
		{
			name: "coord_indexed_slice",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(coords []*wal.NodeWALCoordinator) { coords[0].ClampShardCheckpoint(1, 2) }
`,
			want: "ClampShardCheckpoint",
		},
		{
			name: "coord_parenthesized_receiver",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(c *wal.NodeWALCoordinator) { (c).UnregisterShard(1) }
`,
			want: "UnregisterShard",
		},
		{
			name: "coord_type_assertion",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(x any) { x.(*wal.NodeWALCoordinator).SetShardAutoSync(1, true) }
`,
			want: "SetShardAutoSync",
		},
		{
			name: "coord_embedded_struct",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
type holder struct { *wal.NodeWALCoordinator }
func f(h *holder) { h.RegisterShard(1) }
`,
			want: "RegisterShard",
		},
		{
			name: "coord_method_value",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(c *wal.NodeWALCoordinator) {
	fn := c.ForgetShard
	fn(1)
}
`,
			want: "ForgetShard",
		},
		{
			name: "coord_constructor_call",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f() { _ = wal.NewNodeWALCoordinator(nil, nil) }
`,
			want: "NewNodeWALCoordinator",
		},
		{
			name: "coord_constructor_value",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f() { fn := wal.NewNodeWALCoordinator; _ = fn }
`,
			want: "NewNodeWALCoordinator",
		},
		{
			name: "wal_Close",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) { _ = w.Close() }
`,
			want: "Close",
		},
		{
			name: "wal_SetWALDelay",
			src: `package p
import (
	"time"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)
func f(w *wal.WAL) { w.SetWALDelay(time.Millisecond) }
`,
			want: "SetWALDelay",
		},
		{
			name: "dot_import_wal_Open",
			src: `package p
import . "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f() { _, _ = Open(nil) }
`,
			want: "Open",
		},
		{
			name: "dot_import_wal_NewNodeWALCoordinator",
			src: `package p
import . "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f() { _ = NewNodeWALCoordinator(nil, nil) }
`,
			want: "NewNodeWALCoordinator",
		},
		{
			name: "dot_import_wal_func_value",
			src: `package p
import . "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f() { fn := Open; _ = fn }
`,
			want: "Open",
		},
		{
			name: "dot_import_wal_Close",
			src: `package p
import . "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *WAL) { _ = w.Close() }
`,
			want: "Close",
		},
		{
			name: "iface_AppendShardReset",
			src: `package p
type sneaky interface { AppendShardReset(uint32, uint64, uint64, uint64) error }
func f(s sneaky) { _ = s.AppendShardReset(1, 2, 3, 4) }
`,
			want: "AppendShardReset",
		},
		{
			name: "iface_AppendShardTruncate",
			src: `package p
type sneaky interface { AppendShardTruncate(uint32, uint64, uint64, uint64) error }
func f(s sneaky) { _ = s.AppendShardTruncate(1, 2, 3, 4) }
`,
			want: "AppendShardTruncate",
		},
		{
			name: "iface_AppendTermBarrier",
			src: `package p
type sneaky interface { AppendTermBarrier(uint32, uint64, uint64, uint64) (uint64, error) }
func f(s sneaky) { _, _ = s.AppendTermBarrier(1, 2, 1, 1) }
`,
			want: "AppendTermBarrier",
		},
		{
			name: "iface_SetCheckpoint",
			src: `package p
type sneaky interface { SetCheckpoint(uint32, uint64) error }
func f(s sneaky) { _ = s.SetCheckpoint(1, 2) }
`,
			want: "SetCheckpoint",
		},
		{
			name: "iface_ReclaimGuarded",
			src: `package p
type sneaky interface { ReclaimGuarded(func(uint32) uint64, int64, map[uint32]uint64) (int, error) }
func f(s sneaky) { _, _ = s.ReclaimGuarded(nil, 0, nil) }
`,
			want: "ReclaimGuarded",
		},
		{
			name: "iface_AppendSync",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
type sneaky interface { AppendSync(wal.Record) (uint64, error) }
func f(s sneaky) { _, _ = s.AppendSync(wal.Record{}) }
`,
			want: "AppendSync",
		},
		{
			name: "iface_AppendBatch",
			src: `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
type sneaky interface { AppendBatch([]wal.Record) (uint64, error) }
func f(s sneaky) { _, _ = s.AppendBatch(nil) }
`,
			want: "AppendBatch",
		},
		{
			name: "iface_SetWALDelay",
			src: `package p
import "time"
type sneaky interface { SetWALDelay(time.Duration) }
func f(s sneaky) { s.SetWALDelay(time.Millisecond) }
`,
			want: "SetWALDelay",
		},
	}

	for _, tc := range forbiddenCases {
		t.Run(tc.name, func(t *testing.T) {
			vs := checkSyntheticWALSource(t, walPkg, tc.name+".go", tc.src)
			if len(vs) == 0 {
				t.Fatalf("expected violation containing %q, got none", tc.want)
			}
			for _, v := range vs {
				if strings.Contains(v, tc.want) {
					return
				}
			}
			t.Fatalf("expected violation containing %q, got %v", tc.want, vs)
		})
	}

	t.Run("allowed_readonly_wal_queries", func(t *testing.T) {
		const src = `package p
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func f(w *wal.WAL) {
	_ = w.PersistedCommittedLSN(1)
	_ = w.ShardDurableLSN(1)
	_ = w.CommittedLSN(1)
	_ = w.Checkpoint(1)
	_ = w.Flush()
}
`
		vs := checkSyntheticWALSource(t, walPkg, "allowed.go", src)
		if len(vs) != 0 {
			t.Fatalf("expected zero violations for read-only WAL queries, got %v", vs)
		}
	})

	t.Run("node_kv_narrow_method_allowlist", func(t *testing.T) {
		const allowedSrc = `package cluster
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func ok(c *wal.NodeWALCoordinator) {
	w := c.WAL()
	_ = w.CommittedLSN(1)
	_ = w.PersistedCommittedLSN(1)
	_ = w.PersistCommittedAll()
}
`
		if vs := checkSyntheticWALSource(t, walPkg, "cluster/node_kv.go", allowedSrc); len(vs) != 0 {
			t.Fatalf("expected zero violations for allowlisted node_kv.go calls, got %v", vs)
		}

		forbiddenNodeKVCases := []struct {
			name string
			src  string
			want string
		}{
			{
				name: "AppendStaged",
				src: `package cluster
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func bad(w *wal.WAL) { _, _ = w.AppendStaged(wal.Record{}, true) }
`,
				want: "AppendStaged",
			},
			{
				name: "AppendShardTruncate",
				src: `package cluster
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func bad(w *wal.WAL) { _ = w.AppendShardTruncate(1, 2, 3, 4) }
`,
				want: "AppendShardTruncate",
			},
			{
				name: "ForgetShard",
				src: `package cluster
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func bad(w *wal.WAL) { _ = w.ForgetShard(1) }
`,
				want: "ForgetShard",
			},
			{
				name: "WriteCheckpoints",
				src: `package cluster
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func bad(w *wal.WAL) { _ = w.WriteCheckpoints(nil) }
`,
				want: "WriteCheckpoints",
			},
			{
				name: "PersistCommittedLSN",
				src: `package cluster
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func bad(w *wal.WAL) { _ = w.PersistCommittedLSN(1, 2) }
`,
				want: "PersistCommittedLSN",
			},
			{
				name: "CoordRegisterShard",
				src: `package cluster
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func bad(c *wal.NodeWALCoordinator) { c.RegisterShard(1) }
`,
				want: "RegisterShard",
			},
		}
		for _, tc := range forbiddenNodeKVCases {
			t.Run(tc.name, func(t *testing.T) {
				vs := checkSyntheticWALSource(t, walPkg, "cluster/node_kv.go", tc.src)
				if len(vs) == 0 {
					t.Fatalf("expected violation containing %q in cluster/node_kv.go, got none", tc.want)
				}
				for _, v := range vs {
					if strings.Contains(v, tc.want) {
						return
					}
				}
				t.Fatalf("expected violation containing %q in cluster/node_kv.go, got %v", tc.want, vs)
			})
		}
	})

	t.Run("new_cluster_helper_file_automatically_guarded", func(t *testing.T) {
		tmp := t.TempDir()
		writeTempGo := func(rel, content string) string {
			t.Helper()
			full := filepath.Join(tmp, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
			return filepath.Clean(full)
		}

		kvOK := writeTempGo("kvstore/ok.go", "package kvstore\n")
		queueOK := writeTempGo("queue/ok.go", "package queue\n")
		recordOK := writeTempGo("record/ok.go", "package record\n")
		topologyOK := writeTempGo("cluster/topology/ok.go", "package topology\n")
		wireOK := writeTempGo("cluster/wire/ok.go", "package wire\n")
		partgroupOK := writeTempGo("cluster/partgroup/ok.go", "package partgroup\n")
		allowlisted := writeTempGo("cluster/node.go", "package cluster\n")
		nodeKV := writeTempGo("cluster/node_kv.go", "package cluster\n")
		extraKV := writeTempGo("cluster/kv_extra.go", "package cluster\n")
		extraQueue := writeTempGo("cluster/queue_extra.go", "package cluster\n")
		testOnly := writeTempGo("cluster/kv_extra_test.go", "package cluster\n")

		files, err := collectWALLifecycleGuardFiles(tmp)
		if err != nil {
			t.Fatalf("collectWALLifecycleGuardFiles(tmp): %v", err)
		}
		got := make(map[string]bool, len(files))
		for _, f := range files {
			got[filepath.Clean(f)] = true
		}

		for _, mustInclude := range []string{kvOK, queueOK, recordOK, topologyOK, wireOK, partgroupOK, nodeKV, extraKV, extraQueue} {
			if !got[mustInclude] {
				t.Fatalf("expected %s to be automatically guarded, got %v", mustInclude, files)
			}
		}
		for _, mustExclude := range []string{allowlisted, testOnly} {
			if got[mustExclude] {
				t.Fatalf("expected %s to be excluded from guard set, got %v", mustExclude, files)
			}
		}

		// Also prove that a forbidden WAL call placed in cluster/kv_extra.go is
		// caught by the typed analyzer.
		const extraSrc = `package cluster
import . "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func helper(w *WAL) { _ = w.Close(); _, _ = Open(nil) }
`
		vs := checkSyntheticWALSource(t, walPkg, "cluster/kv_extra.go", extraSrc)
		if len(vs) < 2 {
			t.Fatalf("expected violations for Close and Open in cluster/kv_extra.go, got %v", vs)
		}

		// Prove that a forbidden WAL call placed in cluster/partgroup/bad.go is
		// caught by the typed analyzer.
		const partgroupBadSrc = `package partgroup
import "github.com/inngest/inngest/pkg/experimental/statestore/wal"
func bad(w *wal.WAL, c *wal.NodeWALCoordinator) {
	_, _ = w.AppendStaged(wal.Record{}, true)
	c.RegisterShard(1)
}
`
		pgVs := checkSyntheticWALSource(t, walPkg, "cluster/partgroup/bad.go", partgroupBadSrc)
		if len(pgVs) < 2 {
			t.Fatalf("expected violations for AppendStaged and RegisterShard in cluster/partgroup/bad.go, got %v", pgVs)
		}
	})
}

func collectWALLifecycleGuardFiles(root string) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("abs %s: %w", root, err)
	}

	seen := make(map[string]bool)
	addFile := func(p string) {
		seen[filepath.Clean(p)] = true
	}

	walkSubtree := func(sub string, skipDirs map[string]bool) error {
		dir := filepath.Join(absRoot, sub)
		count := 0
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || skipDirs[d.Name()] || (strings.HasPrefix(d.Name(), ".") && d.Name() != ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			addFile(path)
			count++
			return nil
		})
		if err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("subtree %q matched zero non-test Go files", sub)
		}
		return nil
	}

	// Standalone microbenchmark harnesses (kvbench, queuebench) are benchmark
	// drivers rather than production KV/Queue storage engines.
	if err := walkSubtree("kvstore", map[string]bool{"kvbench": true}); err != nil {
		return nil, err
	}
	if err := walkSubtree("queue", map[string]bool{"queuebench": true}); err != nil {
		return nil, err
	}
	if err := walkSubtree("record", nil); err != nil {
		return nil, err
	}
	if err := walkSubtree("cluster/topology", nil); err != nil {
		return nil, err
	}
	if err := walkSubtree("cluster/wire", nil); err != nil {
		return nil, err
	}
	if err := walkSubtree("cluster/partgroup", nil); err != nil {
		return nil, err
	}

	clusterDir := filepath.Join(absRoot, "cluster")
	clusterEntries, err := filepath.Glob(filepath.Join(clusterDir, "*.go"))
	if err != nil {
		return nil, fmt.Errorf("glob cluster/*.go: %w", err)
	}
	matchedCluster := 0
	for _, m := range clusterEntries {
		base := filepath.Base(m)
		if strings.HasSuffix(base, "_test.go") {
			continue
		}
		if _, allowed := clusterWALOwnerAllowlist[base]; allowed {
			continue
		}
		addFile(m)
		matchedCluster++
	}
	if matchedCluster == 0 {
		return nil, fmt.Errorf("cluster/*.go matched zero guarded non-test Go files")
	}

	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	sort.Strings(files)
	return files, nil
}

func inspectWALLifecycleFiles(root string, files []string) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("abs %s: %w", root, err)
	}

	targetSet := make(map[string]bool, len(files))
	dirSet := make(map[string]bool)
	for _, f := range files {
		absFile, err := filepath.Abs(f)
		if err != nil {
			return nil, fmt.Errorf("abs %s: %w", f, err)
		}
		clean := filepath.Clean(absFile)
		targetSet[clean] = true
		dirSet[filepath.Dir(clean)] = true
	}

	var patterns []string
	for dir := range dirSet {
		rel, err := filepath.Rel(absRoot, dir)
		if err != nil {
			return nil, fmt.Errorf("rel %s from %s: %w", dir, absRoot, err)
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == "." {
			patterns = append(patterns, ".")
		} else {
			patterns = append(patterns, "./"+relSlash)
		}
	}
	sort.Strings(patterns)

	fset := token.NewFileSet()
	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedTypes |
			packages.NeedSyntax |
			packages.NeedTypesInfo,
		Dir:  absRoot,
		Fset: fset,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("packages.Load(%v): %w", patterns, err)
	}

	var loadErrs []string
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			loadErrs = append(loadErrs, fmt.Sprintf("%s: %s", pkg.PkgPath, e.Error()))
		}
	}
	if len(loadErrs) > 0 {
		return nil, fmt.Errorf("type-check errors while loading guarded packages:\n  %s", strings.Join(loadErrs, "\n  "))
	}

	inspected := make(map[string]bool, len(targetSet))
	var violations []string
	for _, pkg := range pkgs {
		for i, compiled := range pkg.CompiledGoFiles {
			clean := filepath.Clean(compiled)
			if !targetSet[clean] || inspected[clean] {
				continue
			}
			inspected[clean] = true
			if i >= len(pkg.Syntax) || pkg.Syntax[i] == nil {
				return nil, fmt.Errorf("missing syntax tree for %s", clean)
			}
			relPath := relOrOriginal(absRoot, clean)
			violations = append(violations, checkTypedFileWALLifecycle(fset, relPath, pkg.Syntax[i], pkg.TypesInfo)...)
		}

		// Platform-specific build-tagged files (e.g. mmap_linux.go on darwin)
		// appear in IgnoredFiles. Verify they do not import package wal at all
		// so non-host-OS files cannot smuggle WAL lifecycle calls past the guard.
		for _, ignored := range pkg.IgnoredFiles {
			clean := filepath.Clean(ignored)
			if !targetSet[clean] || inspected[clean] {
				continue
			}
			inspected[clean] = true
			parsed, parseErr := parser.ParseFile(fset, clean, nil, parser.ImportsOnly)
			if parseErr != nil {
				return nil, fmt.Errorf("parse build-tagged file %s: %w", clean, parseErr)
			}
			for _, imp := range parsed.Imports {
				if strings.Trim(imp.Path.Value, `"`) == walImportPath {
					pos := fset.Position(imp.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: build-tagged guarded file imports %q and cannot be type-checked on this host OS",
						relOrOriginal(absRoot, clean), pos.Line, walImportPath,
					))
				}
			}
		}
	}

	var missed []string
	for clean := range targetSet {
		if !inspected[clean] {
			missed = append(missed, relOrOriginal(absRoot, clean))
		}
	}
	if len(missed) > 0 {
		sort.Strings(missed)
		return nil, fmt.Errorf("guarded files were not inspected by packages.Load:\n  %s", strings.Join(missed, "\n  "))
	}

	sort.Strings(violations)
	return violations, nil
}

func relOrOriginal(absRoot, clean string) string {
	if rel, err := filepath.Rel(absRoot, clean); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(clean)
}

func unwrapNamedType(t types.Type) *types.Named {
	if t == nil {
		return nil
	}
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, _ := t.(*types.Named)
	return named
}

func isWALNamedType(t types.Type, typeName string) bool {
	named := unwrapNamedType(t)
	return named != nil &&
		named.Obj() != nil &&
		named.Obj().Pkg() != nil &&
		named.Obj().Pkg().Path() == walImportPath &&
		named.Obj().Name() == typeName
}

// checkTypedFileWALLifecycle inspects every *ast.SelectorExpr in f using real
// go/types resolution (Selections, Uses, TypeOf). This eliminates AST-only
// bypasses including method-value indirection, method expressions, embedded
// structs, chained calls, indexed slices, parenthesized receivers, and type
// assertions.
func checkTypedFileWALLifecycle(fset *token.FileSet, path string, f *ast.File, info *types.Info) []string {
	var violations []string
	if info == nil {
		return []string{fmt.Sprintf("%s: missing go/types.Info", path)}
	}
	allow := clusterFileWALMethodAllowlist[filepath.ToSlash(path)]

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.Ident:
			// Catch both package-qualified (wal.Open) and dot-imported (Open)
			// references to forbidden wal package-level constructors/functions.
			if obj := info.Uses[node]; obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == walImportPath && obj.Parent() == obj.Pkg().Scope() {
				if forbiddenWALPackageFuncs[obj.Name()] {
					pos := fset.Position(node.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: forbidden wal package lifecycle reference %q (must go through shard.Runtime)",
						path, pos.Line, obj.Name(),
					))
				}
			}
			return true

		case *ast.SelectorExpr:
			sel := node
			pos := fset.Position(sel.Pos())

			// Method call, method value, method expression, or field selection.
			if selection, ok := info.Selections[sel]; ok && selection != nil {
				if fn, ok := selection.Obj().(*types.Func); ok {
					sig, _ := fn.Type().(*types.Signature)
					if sig != nil && sig.Recv() != nil {
						recvType := sig.Recv().Type()
						if isWALNamedType(recvType, "NodeWALCoordinator") {
							if !allow.coordMethods[fn.Name()] {
								violations = append(violations, fmt.Sprintf(
									"%s:%d: forbidden *wal.NodeWALCoordinator method reference %q (must go through shard.Runtime)",
									path, pos.Line, fn.Name(),
								))
							}
							return true
						}
						if isWALNamedType(recvType, "WAL") {
							if forbiddenWALMethods[fn.Name()] && !allow.walMethods[fn.Name()] {
								violations = append(violations, fmt.Sprintf(
									"%s:%d: forbidden *wal.WAL mutating/lifecycle method reference %q (must go through shard.Runtime)",
									path, pos.Line, fn.Name(),
								))
							}
							return true
						}
						if _, isIface := recvType.Underlying().(*types.Interface); isIface {
							if forbiddenInterfaceWALMethods[fn.Name()] || (forbiddenNodeWALCoordinatorMethods[fn.Name()] && fn.Name() != "Close" && fn.Name() != "Reclaim") {
								violations = append(violations, fmt.Sprintf(
									"%s:%d: forbidden WAL/coordinator lifecycle interface method reference %q (must go through shard.Runtime)",
									path, pos.Line, fn.Name(),
								))
							}
							return true
						}
					}
				}

				if isWALNamedType(info.TypeOf(sel.X), "NodeWALCoordinator") {
					violations = append(violations, fmt.Sprintf(
						"%s:%d: forbidden *wal.NodeWALCoordinator selection %q (must go through shard.Runtime)",
						path, pos.Line, sel.Sel.Name,
					))
					return true
				}
				return true
			}
			return true
		default:
			return true
		}
	})

	return violations
}

type walTestImporter struct {
	walPkg   *types.Package
	fallback types.Importer
}

func (im walTestImporter) Import(path string) (*types.Package, error) {
	if path == walImportPath {
		return im.walPkg, nil
	}
	for _, imp := range im.walPkg.Imports() {
		if imp.Path() == path {
			return imp, nil
		}
	}
	return im.fallback.Import(path)
}

func loadRealWALPackage(t *testing.T) *types.Package {
	t.Helper()
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedTypes | packages.NeedImports | packages.NeedDeps,
		Dir:  ".",
	}
	pkgs, err := packages.Load(cfg, "./wal")
	if err != nil {
		t.Fatalf("load ./wal package: %v", err)
	}
	if len(pkgs) != 1 || pkgs[0].Types == nil || len(pkgs[0].Errors) > 0 {
		t.Fatalf("load ./wal package failed: pkgs=%v errors=%v", pkgs, pkgs[0].Errors)
	}
	return pkgs[0].Types
}

func checkSyntheticWALSource(t *testing.T, walPkg *types.Package, filename, src string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", filename, err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Uses:       make(map[*ast.Ident]types.Object),
		Defs:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	conf := types.Config{
		Importer: walTestImporter{
			walPkg:   walPkg,
			fallback: importer.Default(),
		},
	}
	if _, err := conf.Check("p", fset, []*ast.File{f}, info); err != nil {
		t.Fatalf("type-check %s: %v", filename, err)
	}
	return checkTypedFileWALLifecycle(fset, filename, f, info)
}
