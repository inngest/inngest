package shard

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// collectShardBuggifyPointsStatic parses every non-test Go file in dir,
// verifies that:
//  1. emitTrace invokes sim.BuggifyYield(buggifyPoint) before calling sink(...)
//  2. Every r.emitTrace(...) call site passes a "shard."-prefixed literal
//  3. Every r.emitTrace(...) call has a sim.BuggifyYield("shard....") preceding
//     it on its OWN enclosing block/statement chain (never leaking out of nested
//     closures or sibling branches, and requiring a fresh yield after any prior
//     non-returning emitTrace in the same scope)
//  4. Every sim.BuggifyYield(...) call uses a "shard."-prefixed literal (except
//     the generic buggifyPoint parameter inside emitTrace itself)
//
// and returns (sorted points, static violations).
func collectShardBuggifyPointsStatic(t *testing.T, dir string) ([]string, []string) {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	sort.Strings(matches)

	fset := token.NewFileSet()
	points := make(map[string]bool)
	var violations []string
	checkedEmitTraceDef := false

	addViolation := func(pos token.Pos, format string, args ...any) {
		p := fset.Position(pos)
		violations = append(violations, fmt.Sprintf("%s:%d: %s", filepath.Base(p.Filename), p.Line, fmt.Sprintf(format, args...)))
	}

	isBuggifyYieldCall := func(call *ast.CallExpr) (string, bool) {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != "sim" || sel.Sel.Name != "BuggifyYield" {
			return "", false
		}
		if len(call.Args) != 1 {
			addViolation(call.Pos(), "sim.BuggifyYield must take 1 arg")
			return "", true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			addViolation(call.Pos(), "sim.BuggifyYield arg must be a string literal")
			return "", true
		}
		val, unqErr := strconv.Unquote(lit.Value)
		if unqErr != nil || !strings.HasPrefix(val, "shard.") {
			addViolation(call.Pos(), "sim.BuggifyYield point %q must start with \"shard.\"", val)
			return "", true
		}
		points[val] = true
		return val, true
	}

	isEmitTraceCall := func(call *ast.CallExpr) (string, bool) {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "emitTrace" {
			return "", false
		}
		if len(call.Args) < 2 {
			addViolation(call.Pos(), "emitTrace must take buggifyPoint and action")
			return "", true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			addViolation(call.Pos(), "emitTrace first arg must be a string literal")
			return "", true
		}
		val, unqErr := strconv.Unquote(lit.Value)
		if unqErr != nil || !strings.HasPrefix(val, "shard.") {
			addViolation(call.Pos(), "emitTrace point %q must start with \"shard.\"", val)
			return "", true
		}
		points[val] = true
		return val, true
	}

	var stmtTerminates func(s ast.Stmt) bool
	stmtTerminates = func(s ast.Stmt) bool {
		switch st := s.(type) {
		case *ast.ReturnStmt:
			return true
		case *ast.BranchStmt:
			return st.Tok == token.CONTINUE || st.Tok == token.BREAK || st.Tok == token.GOTO
		case *ast.BlockStmt:
			if len(st.List) == 0 {
				return false
			}
			return stmtTerminates(st.List[len(st.List)-1])
		case *ast.IfStmt:
			return st.Else != nil && stmtTerminates(st.Body) && stmtTerminates(st.Else)
		}
		return false
	}

	var walkStmts func(stmts []ast.Stmt, inYield bool, scopeName string) (outYield bool, emitted bool)
	walkExprs := func(node ast.Node, scopeName string) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			if fl, ok := n.(*ast.FuncLit); ok {
				// Closures are checked independently: outer yields do not cover
				// closure bodies, and closure yields do not leak to outer scopes.
				walkStmts(fl.Body.List, false, scopeName+".funcLit")
				return false
			}
			return true
		})
	}

	walkStmts = func(stmts []ast.Stmt, inYield bool, scopeName string) (bool, bool) {
		hasYield := inYield
		anyEmitted := false
		for _, stmt := range stmts {
			switch st := stmt.(type) {
			case *ast.ExprStmt:
				if call, ok := st.X.(*ast.CallExpr); ok {
					if _, isY := isBuggifyYieldCall(call); isY {
						hasYield = true
						continue
					}
					if pt, isE := isEmitTraceCall(call); isE {
						if !hasYield {
							addViolation(call.Pos(), "(%s) emitTrace(%q) must be preceded by a sim.BuggifyYield(\"shard....\") in its enclosing block/statement chain", scopeName, pt)
						}
						hasYield = false
						anyEmitted = true
						continue
					}
				}
				walkExprs(st.X, scopeName)

			case *ast.BlockStmt:
				nextYield, blkEmitted := walkStmts(st.List, hasYield, scopeName)
				hasYield = nextYield
				if blkEmitted {
					anyEmitted = true
				}

			case *ast.IfStmt:
				if st.Init != nil {
					walkExprs(st.Init, scopeName)
				}
				walkExprs(st.Cond, scopeName)
				thenYield, thenEmitted := walkStmts(st.Body.List, hasYield, scopeName)
				thenTerm := stmtTerminates(st.Body)
				if st.Else == nil {
					if !thenTerm && thenEmitted {
						hasYield = hasYield && thenYield
						anyEmitted = true
					}
				} else {
					var elseYield, elseEmitted bool
					elseTerm := stmtTerminates(st.Else)
					switch el := st.Else.(type) {
					case *ast.BlockStmt:
						elseYield, elseEmitted = walkStmts(el.List, hasYield, scopeName)
					default:
						elseYield, elseEmitted = walkStmts([]ast.Stmt{el}, hasYield, scopeName)
					}
					switch {
					case thenTerm && elseTerm:
						// Both branches terminate.
					case thenTerm:
						hasYield = elseYield
						if elseEmitted {
							anyEmitted = true
						}
					case elseTerm:
						hasYield = thenYield
						if thenEmitted {
							anyEmitted = true
						}
					default:
						hasYield = thenYield && elseYield
						if thenEmitted || elseEmitted {
							anyEmitted = true
						}
					}
				}

			case *ast.ForStmt:
				if st.Init != nil {
					walkExprs(st.Init, scopeName)
				}
				walkExprs(st.Cond, scopeName)
				if st.Post != nil {
					walkExprs(st.Post, scopeName)
				}
				_, bodyEmitted := walkStmts(st.Body.List, hasYield, scopeName)
				if bodyEmitted {
					hasYield = false
					anyEmitted = true
				}

			case *ast.RangeStmt:
				walkExprs(st.X, scopeName)
				_, bodyEmitted := walkStmts(st.Body.List, hasYield, scopeName)
				if bodyEmitted {
					hasYield = false
					anyEmitted = true
				}

			case *ast.SwitchStmt:
				if st.Init != nil {
					walkExprs(st.Init, scopeName)
				}
				walkExprs(st.Tag, scopeName)
				for _, cc := range st.Body.List {
					clause := cc.(*ast.CaseClause)
					_, caseEmitted := walkStmts(clause.Body, hasYield, scopeName)
					if caseEmitted && !stmtTerminates(&ast.BlockStmt{List: clause.Body}) {
						hasYield = false
						anyEmitted = true
					}
				}

			case *ast.TypeSwitchStmt:
				if st.Init != nil {
					walkExprs(st.Init, scopeName)
				}
				for _, cc := range st.Body.List {
					clause := cc.(*ast.CaseClause)
					_, caseEmitted := walkStmts(clause.Body, hasYield, scopeName)
					if caseEmitted && !stmtTerminates(&ast.BlockStmt{List: clause.Body}) {
						hasYield = false
						anyEmitted = true
					}
				}

			case *ast.SelectStmt:
				for _, cc := range st.Body.List {
					clause := cc.(*ast.CommClause)
					_, caseEmitted := walkStmts(clause.Body, hasYield, scopeName)
					if caseEmitted && !stmtTerminates(&ast.BlockStmt{List: clause.Body}) {
						hasYield = false
						anyEmitted = true
					}
				}

			case *ast.LabeledStmt:
				nextYield, lblEmitted := walkStmts([]ast.Stmt{st.Stmt}, hasYield, scopeName)
				hasYield = nextYield
				if lblEmitted {
					anyEmitted = true
				}

			default:
				walkExprs(stmt, scopeName)
			}
		}
		return hasYield, anyEmitted
	}

	for _, path := range matches {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, parseErr := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, parseErr, "parse %s", path)

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			// Verify emitTrace itself invokes sim.BuggifyYield before sink(...).
			if fn.Name.Name == "emitTrace" {
				checkedEmitTraceDef = true
				var yieldPos, sinkPos token.Pos
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "sim" && sel.Sel.Name == "BuggifyYield" {
							if !yieldPos.IsValid() {
								yieldPos = call.Pos()
							}
						}
					}
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "sink" {
						if !sinkPos.IsValid() {
							sinkPos = call.Pos()
						}
					}
					return true
				})
				if !yieldPos.IsValid() || !sinkPos.IsValid() || yieldPos >= sinkPos {
					addViolation(fn.Pos(), "emitTrace must invoke sim.BuggifyYield BEFORE sink")
				}
				continue
			}

			walkStmts(fn.Body.List, false, fn.Name.Name)
		}
	}

	if !checkedEmitTraceDef {
		violations = append(violations, "did not find emitTrace definition")
	}
	out := make([]string, 0, len(points))
	for p := range points {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, violations
}

// TestShardBuggifyCoverage checks that each emitTrace call has a yield point.
// the simulation must reach each point to exercise concurrent operations there.
func TestShardBuggifyCoverage(t *testing.T) {
	pkgDir := shardPkgDir(t)
	expectedPoints, violations := collectShardBuggifyPointsStatic(t, pkgDir)
	require.Empty(t, violations, "static Buggify AST check found violations:\n%s", strings.Join(violations, "\n"))
	require.NotEmpty(t, expectedPoints)

	var (
		hitMu sync.Mutex
		hits  = make(map[string]int, len(expectedPoints))
	)
	sim.SetPointHook(func(name string) {
		if strings.HasPrefix(name, "shard.") {
			hitMu.Lock()
			hits[name]++
			hitMu.Unlock()
		}
	})
	defer sim.SetPointHook(nil)

	ctx := context.Background()

	// 1. Primary Stage + Finish (standalone AutoPersist + PersistCommit + Checkpoint + Reclaim + Close).
	{
		env := newTestRuntimeEnv(t, 1001, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
			c.ApplyNeedsPersistedCommit = true
			c.CommitTracking = false
			c.LocalCommitPolicy = LocalCommitPersist
			c.ApplyMode = ApplyModeBackground
		})
		err := env.rt.WithEngine(func(Engine) error {
			_, err := env.eng.Put(ctx, env.rt, mapOp{Key: "k1", Val: "v1"})
			return err
		})
		require.NoError(t, err)
		_, err = env.eng.Put(ctx, env.rt, mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, err)
		// Also exercise StageWithHook with a non-nil hook so shard.stage.before_hook is covered.
		{
			raw := encodeMapOps(mapOp{Key: "k2h", Val: "v2h"})
			env.eng.orderMu.Lock()
			st, sErr := env.rt.StageWithHook(raw, func(id RecordID) error {
				env.eng.mu.Lock()
				env.eng.enqueueStagedLocked(id.LSN, id, true, raw, []mapOp{{Key: "k2h", Val: "v2h"}})
				env.eng.mu.Unlock()
				return nil
			})
			env.eng.orderMu.Unlock()
			require.NoError(t, sErr)
			require.NoError(t, env.rt.Finish(ctx, st))
		}
		require.NoError(t, env.rt.PersistCommit(env.rt.CommittedLSN()))
		require.Eventually(t, func() bool {
			return env.rt.AppliedLSN() >= env.rt.CommittedLSN()
		}, 5*time.Second, time.Millisecond)

		// Checkpoint direct + Reclaim deferred + Reclaim publish floor.
		_, err = env.rt.Checkpoint(ctx, true)
		require.NoError(t, err)
		env.eng.mu.Lock()
		env.eng.deferNextCheckpoints = 1
		env.eng.mu.Unlock()
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.NoError(t, env.rt.ReclaimWAL(ctx))

		// Reclaim abort_stale: bump stageGen inside Checkpoint hook.
		_, err = env.eng.Put(ctx, env.rt, mapOp{Key: "k3", Val: "v3"})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return env.rt.AppliedLSN() >= 3 }, 5*time.Second, time.Millisecond)
		env.eng.mu.Lock()
		env.eng.onCheckpointHook = func() {
			env.rt.stageGen.Add(1)
		}
		env.eng.mu.Unlock()
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		env.eng.mu.Lock()
		env.eng.onCheckpointHook = nil
		env.eng.mu.Unlock()

		// RecordReadError validation + fatal.
		require.Equal(t, ClassCallerValidation, env.rt.RecordReadError(errMapValidation))
		require.Equal(t, ClassFatalStorage, env.rt.RecordReadError(errMapFatalStorage))

		require.NoError(t, env.rt.Close())
	}

	// 2. Follower AppendReplicated + budget reject + AdvanceCommit + Apply (persisted_commit,
	//    partial, transient, stalled, need_persisted_commit, persist_and_spill, fatal) + Truncate +
	//    Fence + Unfence + UnfenceFollower + AppendTermBarrier + EscalateStuckFenced.
	{
		env := newTestRuntimeEnv(t, 1002, mapEngineConfig{
			Mode:              VisibilityApplied,
			BudgetBytes:       256,
			PartialApplyLimit: 1,
			ArenaMaxOps:       2,
		}, func(c *RuntimeConfig) {
			c.StartFenced = true
			c.CommitTracking = true
			c.ApplyNeedsPersistedCommit = true
			c.ApplyMode = ApplyModeManual
			c.StalledThreshold = 2
		})

		require.NoError(t, env.rt.UnfenceFollower(1))
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{{Type: wal.RecShardReset, ShardID: env.shardID, Term: 1}}))
		h0 := uint64(0)
		p1 := encodeMapOps(mapOp{Key: "a", Val: "1"}, mapOp{Key: "b", Val: "2"})
		h1 := wal.NextPrefixHash(h0, 1, 1, wal.RecKVOp, p1)
		rec1 := wal.Record{Type: wal.RecKVOp, ShardID: env.shardID, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1}
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec1}))

		// Budget reject on oversized batch.
		bigP := encodeMapOps(mapOp{Key: "big", Val: strings.Repeat("x", 512)})
		hBig := wal.NextPrefixHash(h1, 1, 2, wal.RecKVOp, bigP)
		err := env.rt.AppendReplicated([]wal.Record{{Type: wal.RecKVOp, ShardID: env.shardID, Term: 1, LSN: 2, PrefixHash: hBig, Payload: bigP}})
		_, isOv := IsOverload(err)
		require.True(t, isOv)

		// AdvanceCommit -> StepApply hits persisted_commit + partial apply on 2-op record!
		env.rt.AdvanceCommit(1)
		prog, retry, err := env.rt.StepApply(ctx)
		require.NoError(t, err)
		require.False(t, prog)
		require.False(t, retry)

		// Transient error twice -> hits shard.apply.transient + shard.apply.stalled!
		env.eng.mu.Lock()
		env.eng.applyErrQueue = []error{errMapTransient, errMapTransient}
		env.eng.mu.Unlock()
		var retries int
		_, _, _, _ = env.rt.runApplyLoop(ctx, 1, env.rt.ResetGen(), true, &retries)
		_, _, _, _ = env.rt.runApplyLoop(ctx, 1, env.rt.ResetGen(), true, &retries)

		// Trigger res.Stalled path via a tiny wrapper engine returning Stalled:true once.
		{
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			wfs := sim.NewSimFS(sim.NewRand(1018))
			efs := sim.NewSimFS(sim.NewRand(1019))
			w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			baseEng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
			stallEng := &stallOnceEngine{mapEngine: baseEng, stallNext: true}
			rt, err := OpenRuntime(ctx, RuntimeConfig{
				ShardID: 48, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
				Engine: stallEng, WAL: w, WALCoord: coord, Clock: clk,
				CommitTracking: true, ApplyMode: ApplyModeManual,
			})
			require.NoError(t, err)
			p := encodeMapOps(mapOp{Key: "s", Val: "1"})
			h1 := wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, p)
			require.NoError(t, rt.AppendReplicated([]wal.Record{{Type: wal.RecKVOp, ShardID: 48, Term: 1, LSN: 1, PrefixHash: h1, Payload: p}}))
			rt.AdvanceCommit(1)
			_, retry, err := rt.StepApply(ctx)
			require.NoError(t, err)
			require.True(t, retry)
			require.NoError(t, rt.Close())
			require.NoError(t, coord.Close())
		}

		// Complete LSN 1 apply.
		_, _, err = env.rt.StepApply(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(1), env.rt.AppliedLSN())

		// Append LSN 2 (1 op -> exceeds ArenaMaxOps=2) -> triggers NeedPersistedCommit + persist_and_spill!
		p2 := encodeMapOps(mapOp{Key: "c", Val: "3"})
		h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecKVOp, p2)
		rec2 := wal.Record{Type: wal.RecKVOp, ShardID: env.shardID, Term: 1, LSN: 2, PrefixHash: h2, Payload: p2}
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec2}))
		env.rt.AdvanceCommit(2)
		_, _, err = env.rt.StepApply(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(2), env.rt.AppliedLSN())

		// Append uncommitted LSN 3 via two-phase StageReplicated/WaitReplicatedDurable/CompleteReplicated,
		// Fence, Truncate back to LSN 2, Unfence primary, AppendTermBarrier.
		p3 := encodeMapOps(mapOp{Key: "d", Val: "4"})
		h3 := wal.NextPrefixHash(h2, 1, 3, wal.RecKVOp, p3)
		rec3 := wal.Record{Type: wal.RecKVOp, ShardID: env.shardID, Term: 1, LSN: 3, PrefixHash: h3, Payload: p3}
		st3, err := env.rt.StageReplicated([]wal.Record{rec3})
		require.NoError(t, err)
		require.NoError(t, env.rt.WaitReplicatedDurable(st3))
		require.NoError(t, env.rt.CompleteReplicated(st3))
		_, _, _, err = env.rt.Fence()
		require.NoError(t, err)
		require.NoError(t, env.rt.Truncate(1, 2, h2))
		require.NoError(t, env.rt.Unfence(2))
		_, err = env.rt.AppendTermBarrier(2)
		require.NoError(t, err)

		// Fatal apply error hits shard.apply.fatal.
		p4 := encodeMapOps(mapOp{Key: "e", Val: "5"})
		_, st4, err := func() (uint64, Staged, error) {
			st, sErr := env.rt.Stage(p4)
			if sErr != nil {
				return 0, Staged{}, sErr
			}
			require.NoError(t, env.eng.Add(st.ID.LSN, st.Record.Payload))
			return st.ID.LSN, st, env.rt.wal.WaitDurable(st.Append)
		}()
		require.NoError(t, err)
		env.rt.AdvanceCommit(st4.ID.LSN)
		env.eng.mu.Lock()
		env.eng.applyErrQueue = []error{errMapFatalStorage}
		env.eng.mu.Unlock()
		_, _, err = env.rt.StepApply(ctx)
		require.ErrorIs(t, err, errMapFatalStorage)

		// Fence + EscalateStuckFenced hits escalate.before_marker / after_marker / latched / before_forget / forgotten.
		_, _, _, err = env.rt.Fence()
		require.NoError(t, err)
		esc, err := env.rt.EscalateStuckFenced()
		require.NoError(t, err)
		require.True(t, esc)

		require.NoError(t, env.rt.Close())
	}

	// 3. Snapshot Install: WipeForInstall + ResetFromSnapshot (all install.* points) + AbortSnapshotInstall.
	{
		env := newTestRuntimeEnv(t, 1003, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		require.NoError(t, env.rt.WipeForInstall())
		require.NoError(t, env.rt.AbortSnapshotInstall())

		require.NoError(t, env.rt.WipeForInstall())
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"snap": "ok"}, true))
		require.NoError(t, env.rt.ResetFromSnapshot(ctx, 3, 5, 0x123456))
		require.NoError(t, env.rt.Close())
	}

	// 4. Recovery branches: install_marker, quarantine_marker, quarantine_detect + quarantine_done,
	//    missing_prefix_r, missing_prefix_reset, missing_prefix_wal, missing_prefix_first_lsn.
	{
		// 4a. Install marker on startup.
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(1004))
		efs := sim.NewSimFS(sim.NewRand(1005))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
		require.NoError(t, eng.WriteInstallMarker())
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 41, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
			Engine: eng, WAL: w, WALCoord: coord, Clock: clk, ApplyMode: ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.NeedsCatchup())
		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
	}
	{
		// 4b. Quarantine marker on startup.
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(1006))
		efs := sim.NewSimFS(sim.NewRand(1007))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
		require.NoError(t, eng.WriteQuarantineMarker())
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 42, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
			Engine: eng, WAL: w, WALCoord: coord, Clock: clk, ApplyMode: ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.NeedsCatchup())
		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
	}
	{
		// 4c. WAL behind engine (D < K) -> quarantine_detect + quarantine_done.
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(1008))
		efs := sim.NewSimFS(sim.NewRand(1009))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
		require.NoError(t, writeJSONAtomic(efs, mapCkptFileName, mapCkptTmpName, mapCkptFile{
			CoveredLSN: 5,
			Data:       map[string]string{"k": "v"},
		}))
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 43, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
			Engine: eng, WAL: w, WALCoord: coord, Clock: clk, ApplyMode: ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.NeedsCatchup())
		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
	}
	{
		// 4d. missing_prefix_r (R > K + 1).
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(1010))
		efs := sim.NewSimFS(sim.NewRand(1011))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		p := encodeMapOps(mapOp{Key: "k", Val: "v"})
		for lsn := uint64(1); lsn <= 3; lsn++ {
			sa, aErr := w.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 44, Term: 1, Payload: p}, true)
			require.NoError(t, aErr)
			require.NoError(t, w.WaitDurable(sa))
		}
		require.NoError(t, w.WriteCheckpoints(map[uint32]uint64{44: 3}))
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 44, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
			Engine: eng, WAL: w, WALCoord: coord, Clock: clk, ApplyMode: ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.NeedsCatchup())
		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
	}
	{
		// 4e. missing_prefix_reset (resetAnchor.LSN > K).
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(1012))
		efs := sim.NewSimFS(sim.NewRand(1013))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		require.NoError(t, w.AppendShardReset(45, 1, 5, 0xabcdef))
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 45, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
			Engine: eng, WAL: w, WALCoord: coord, Clock: clk, ApplyMode: ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.NeedsCatchup())
		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
	}
	{
		// 4f. missing_prefix_wal (per-shard WAL reclaimed past K+1 while R == 0).
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(1014))
		efs := sim.NewSimFS(sim.NewRand(1015))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(512))
		require.NoError(t, err)
		bigP := encodeMapOps(mapOp{Key: "k", Val: strings.Repeat("z", 300)})
		for range 5 {
			sa, aErr := w.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 46, Term: 1, Payload: bigP}, true)
			require.NoError(t, aErr)
			require.NoError(t, w.WaitDurable(sa))
		}
		require.NoError(t, w.SealActiveSegment())
		reclaimed, err := w.Reclaim(func(uint32) uint64 { return 5 }, 0)
		require.NoError(t, err)
		require.Positive(t, reclaimed)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 46, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
			Engine: eng, WAL: w, WALCoord: coord, Clock: clk, ApplyMode: ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.NeedsCatchup())
		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
	}
	{
		// 4g. missing_prefix_first_lsn (non-per-shard WAL where OldestRetainedLSN > K+1 while R == 0).
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(1016))
		efs := sim.NewSimFS(sim.NewRand(1017))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(512))
		require.NoError(t, err)
		bigP := encodeMapOps(mapOp{Key: "k", Val: strings.Repeat("w", 300)})
		for range 5 {
			sa, aErr := w.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 47, Term: 1, Payload: bigP}, true)
			require.NoError(t, aErr)
			require.NoError(t, w.WaitDurable(sa))
		}
		require.NoError(t, w.SealActiveSegment())
		reclaimed, err := w.Reclaim(func(uint32) uint64 { return 5 }, 0)
		require.NoError(t, err)
		require.Positive(t, reclaimed)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 47, RecordType: wal.RecKVOp, VisibilityMode: VisibilityApplied,
			Engine: eng, WAL: w, WALCoord: coord, Clock: clk, ApplyMode: ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.NeedsCatchup())
		require.NoError(t, rt.Close())
		require.NoError(t, coord.Close())
	}

	{
		// 5. demoted primary rollback with TruncateWAL and RebuildFromWAL.
		env := newTestRuntimeEnv(t, 1018, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		var anchor Staged
		for i := 1; i <= 3; i++ {
			st, sErr := env.rt.StageWithHook(encodeMapOps(mapOp{Key: fmt.Sprintf("b%d", i), Val: "v"}), func(id RecordID) error {
				env.rt.AdvancePrimaryAppliedLSN(id.LSN)
				return nil
			})
			require.NoError(t, sErr)
			require.NoError(t, env.w.WaitDurable(st.Append))
			if i == 1 {
				anchor = st
			}
		}
		env.rt.AdvanceCommit(1)
		_, _, _, fErr := env.rt.Fence()
		require.NoError(t, fErr)
		var events []TraceEvent
		env.rt.SetTraceSink(func(ev TraceEvent) {
			events = append(events, ev)
		})
		require.NoError(t, env.rt.TruncateWAL(anchor.Record.Term, 1, anchor.Record.PrefixHash))
		require.NoError(t, env.rt.RebuildFromWAL(ctx, 1, func([]wal.Record, uint64) error { return nil }))
		env.rt.SetTraceSink(nil)
		require.Len(t, events, 2)
		require.Equal(t, "TruncateWAL", events[0].Action)
		require.Equal(t, uint64(1), events[0].Watermarks.D)
		require.Equal(t, "RebuildFromWAL", events[1].Action)
		require.Equal(t, uint64(1), events[1].Watermarks.A)
		require.NoError(t, events[1].Watermarks.CheckLSNOrder())
	}

	{
		// 6. KeepData escalation (private WAL copy + kept.json) followed by
		// WipeForInstall (wipe.started + removeKept) and ResetFromSnapshot (endWipe).
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(1019))
		engFS := sim.NewSimFS(sim.NewRand(1020))
		w, wErr := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, wErr)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := &keepMapEngine{mapEngine: newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})}
		rt, rErr := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        1019,
			Engine:         eng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			VisibilityMode: VisibilityApplied,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Term:           1,
		})
		require.NoError(t, rErr)
		defer rt.Close()
		st, sErr := eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, sErr)
		require.NoError(t, w.WaitDurable(st.Append))
		rt.AdvanceCommit(1)
		require.NoError(t, rt.PersistCommit(1))
		require.NoError(t, rt.DrainApply(ctx))
		_, _, _, fErr := rt.Fence()
		require.NoError(t, fErr)
		esc, eErr := rt.EscalateStuckFenced()
		require.NoError(t, eErr)
		require.True(t, esc)
		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, eng.StageSnapshotFiles(2, map[string]string{"k1": "v2"}, true))
		require.NoError(t, rt.ResetFromSnapshot(ctx, 2, 2, 12345))
	}

	// Verify 100% of static "shard.*" Buggify points were hit dynamically!
	hitMu.Lock()
	var missing []string
	for _, p := range expectedPoints {
		if hits[p] == 0 {
			missing = append(missing, p)
		}
	}
	hitMu.Unlock()

	if len(missing) > 0 {
		t.Fatalf("unhit shard.* Buggify points (%d/%d missing): %v", len(missing), len(expectedPoints), missing)
	}
	t.Logf("100%% shard.* Buggify coverage verified: %d/%d points hit", len(expectedPoints), len(expectedPoints))
}

func TestShardBuggifyCoverageDetectsMissingYield(t *testing.T) {
	// Sanity-check that collectShardBuggifyPointsStatic itself catches:
	//  1. emitTrace with no preceding sim.BuggifyYield
	//  2. sim.BuggifyYield hidden inside a nested closure before outer emitTrace
	//  3. two consecutive emitTrace calls with only one early yield
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "MissingYield",
			src: `package shard
import "github.com/inngest/inngest/pkg/experimental/statestore/sim"
func (r *Runtime) emitTrace(buggifyPoint, action string) {
	sim.BuggifyYield(buggifyPoint)
	sink()
}
func (r *Runtime) badMissing() {
	r.emitTrace("shard.bad.missing_yield", "BadTransition")
}
`,
			want: "shard.bad.missing_yield",
		},
		{
			name: "YieldHiddenInClosure",
			src: `package shard
import "github.com/inngest/inngest/pkg/experimental/statestore/sim"
func (r *Runtime) emitTrace(buggifyPoint, action string) {
	sim.BuggifyYield(buggifyPoint)
	sink()
}
func (r *Runtime) badClosure() {
	fn := func() {
		sim.BuggifyYield("shard.bad.inner")
	}
	_ = fn
	r.emitTrace("shard.bad.outer_emit", "BadOuter")
}
`,
			want: "shard.bad.outer_emit",
		},
		{
			name: "SecondEmitWithoutInterveningYield",
			src: `package shard
import "github.com/inngest/inngest/pkg/experimental/statestore/sim"
func (r *Runtime) emitTrace(buggifyPoint, action string) {
	sim.BuggifyYield(buggifyPoint)
	sink()
}
func (r *Runtime) badDoubleEmit() {
	sim.BuggifyYield("shard.bad.first")
	r.emitTrace("shard.bad.one", "One")
	r.emitTrace("shard.bad.two", "Two")
}
`,
			want: "shard.bad.two",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.go"), []byte(tc.src), 0o600))
			_, violations := collectShardBuggifyPointsStatic(t, dir)
			require.NotEmpty(t, violations, "expected static check violation for %s", tc.name)
			require.Contains(t, strings.Join(violations, "\n"), tc.want)
		})
	}
}

type stallOnceEngine struct {
	*mapEngine
	stallNext bool
}

func (s *stallOnceEngine) Staging() Staging { return s }

func (s *stallOnceEngine) Apply(upTo uint64) ApplyResult {
	if s.stallNext {
		s.stallNext = false
		return ApplyResult{Stalled: true}
	}
	return s.mapEngine.Apply(upTo)
}
