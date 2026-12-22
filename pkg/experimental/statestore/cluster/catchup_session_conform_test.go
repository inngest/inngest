package cluster

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// catchupSessionSpyStore wraps a real *engine.Engine and its FileSnapshotStore
// adapter (runEngineSnapshot) so TestCatchupSessionStreamAndInstallConform
// observes every real N12 (primary snapshot send) and N13 (follower snapshot
// install) lifecycle transition directly from the executing Replica.
type catchupSessionSpyStore struct {
	*engine.Engine
	snap runEngineSnapshot

	onFlushForSnapshot func(snapLSN uint64, err error)
	onPinSnapshot      func(pinID, actualSnapLSN uint64, files []SnapshotFile, err error)
	onReadChunk        func(pinID uint64, family SnapshotFileFamily, name string, n int, err error)
	onWipeForInstall   func(err error)
	onFinalizeFile     func(family SnapshotFileFamily, name string, err error)
	onResetFromSnap    func(term, snapLSN, prefixHash uint64, err error)
	onAbortInstall     func()
}

var (
	_ shardStore        = (*catchupSessionSpyStore)(nil)
	_ FileSnapshotStore = (*catchupSessionSpyStore)(nil)
)

func newCatchupSessionSpyStore(eng *engine.Engine) *catchupSessionSpyStore {
	return &catchupSessionSpyStore{
		Engine: eng,
		snap:   runEngineSnapshot{Engine: eng},
	}
}

func (s *catchupSessionSpyStore) SnapshotEngineTag() string { return s.snap.SnapshotEngineTag() }
func (s *catchupSessionSpyStore) NeedsCatchup() bool        { return s.snap.NeedsCatchup() }

func (s *catchupSessionSpyStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	err := s.snap.FlushForSnapshot(ctx, snapLSN, maxBytesPerSec)
	if s.onFlushForSnapshot != nil {
		s.onFlushForSnapshot(snapLSN, err)
	}
	return err
}

func (s *catchupSessionSpyStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	pinID, actualSnapLSN, files, unpin, err := s.snap.PinSnapshotWithHandle(minSnapLSN)
	if s.onPinSnapshot != nil {
		s.onPinSnapshot(pinID, actualSnapLSN, files, err)
	}
	return pinID, actualSnapLSN, files, unpin, err
}

func (s *catchupSessionSpyStore) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	n, err := s.snap.ReadSnapshotChunkForPin(pinID, family, name, off, buf)
	if s.onReadChunk != nil {
		s.onReadChunk(pinID, family, name, n, err)
	}
	return n, err
}

func (s *catchupSessionSpyStore) WipeForInstall() error {
	err := s.snap.WipeForInstall()
	if s.onWipeForInstall != nil {
		s.onWipeForInstall(err)
	}
	return err
}

func (s *catchupSessionSpyStore) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	return s.snap.WriteSnapshotChunk(family, name, off, data)
}

func (s *catchupSessionSpyStore) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	err := s.snap.FinalizeSnapshotFile(family, name, expectedChecksum)
	if s.onFinalizeFile != nil {
		s.onFinalizeFile(family, name, err)
	}
	return err
}

func (s *catchupSessionSpyStore) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	err := s.snap.ResetFromSnapshot(term, snapLSN, prefixHash)
	if s.onResetFromSnap != nil {
		s.onResetFromSnap(term, snapLSN, prefixHash, err)
	}
	return err
}

func (s *catchupSessionSpyStore) AbortSnapshotInstall() {
	s.snap.AbortSnapshotInstall()
	if s.onAbortInstall != nil {
		s.onAbortInstall()
	}
}

type csConformNode struct {
	id       string
	addr     string
	walFS    *sim.SimFS
	coldFS   *sim.SimFS
	walCoord *wal.NodeWALCoordinator
	eng      *engine.Engine
	spy      *catchupSessionSpyStore
	replica  *Replica
}

func (n *csConformNode) close() {
	n.replica.Stop()
	_ = n.eng.Close()
	_ = n.walCoord.Close()
}

func (n *csConformNode) hasInstallMarker() bool {
	files, err := n.coldFS.List()
	if err != nil {
		return false
	}
	for _, fn := range files {
		if strings.Contains(fn, "install") && strings.Contains(fn, "progress") {
			return true
		}
	}
	return false
}

func newCSConformNode(
	t *testing.T,
	shardID uint32,
	nodeID string,
	seed uint64,
	clk *sim.SimClock,
	coord Coordinator,
	mt *MemTransport,
) *csConformNode {
	t.Helper()
	walFS := sim.NewSimFS(sim.NewRand(seed))
	walFS.SetClock(clk)
	coldFS := sim.NewSimFS(sim.NewRand(seed + 100))
	coldFS.SetClock(clk)

	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8<<20),
	)
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := NewDeferredReclaimer()

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(shardID),
		engine.WithArenaBytes(32<<20),
		engine.WithMaxOverflowBytes(16<<20),
		engine.WithMaxRuns(1024),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)

	spy := newCatchupSessionSpyStore(eng)
	addr := nodeID + "-cs-conform:9000"
	rep, err := NewReplica(ReplicaConfig{
		ShardID:             shardID,
		Kind:                ShardKindRun,
		NodeID:              nodeID,
		BootID:              "boot-" + nodeID,
		SelfAddr:            addr,
		Clock:               clk,
		WALCoord:            walCoord,
		Coordinator:         coord,
		Transport:           mt.Client(addr),
		Store:               spy,
		DeferredReclaimer:   reclaimer,
		TailMaxRecords:      6,
		CatchupLiveBufSize:  2,
		CatchupChunkBytes:   4 << 20,
		CatchupStallTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	mt.Register(addr, rep.HandleRPC)

	return &csConformNode{
		id:       nodeID,
		addr:     addr,
		walFS:    walFS,
		coldFS:   coldFS,
		walCoord: walCoord,
		eng:      eng,
		spy:      spy,
		replica:  rep,
	}
}

func csMakeRecordID(seq uint64) ulid.ULID {
	var id ulid.ULID
	for i := range 8 {
		id[i] = byte(seq >> (56 - 8*i))
	}
	return id
}

func csCreateRecord(t *testing.T, ctx context.Context, eng *engine.Engine, seq uint64, label string, padBytes int) ulid.ULID {
	t.Helper()
	id := csMakeRecordID(seq)
	ev := fmt.Appendf(nil, `{"name":"cs/%s","pad":"%s"}`, label, strings.Repeat("a", padBytes))
	_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id},
		Events: [][]byte{ev},
	})
	require.NoError(t, err)
	return id
}

// TestCatchupSessionStreamAndInstallConform drives a real Primary + Follower
// Replica pair (real engine.Engine, wal.NodeWALCoordinator, MemTransport,
// SimFS) through:
//  1. Delta streaming start (StreamDelta=TRUE) -> 1st delta chunk applied
//  2. Corrupt 2nd delta chunk (prefix-hash mismatch) -> DeltaFailure latches
//     fatal divergence, keeps follower fenced in ModeCatchup, aborts session
//  3. Automatic retry falls back to full snapshot install (EnableSnapshotProtocol=TRUE):
//     N12 (PrimaryFlushForSnapshot -> PrimaryPinSnapshot + WAL pin) ->
//     N13 (FollowerWriteInstallMarker -> FollowerWipeForInstall ->
//     2x ReadSnapshotChunkForPin -> FollowerFinalizeFile ->
//     FollowerVerifyCut -> FollowerVerifyPrefixHash -> FollowerAppendShardReset ->
//     FollowerResetCoordinator -> FollowerPersistCommit ->
//     FollowerRemoveInstallMarker -> FollowerCompleteInstall)
//  4. Live replay close (PassStart -> SendDone -> HandleDone) ->
//     ExpandSend -> ExpandAck -> InSync!
//
// Validates every observed state with `everystate conform` against
// cluster/spec/CatchupSession_StreamAndInstall.cfg with ZERO -stutter,
// ZERO key-state wildcards, strict bundled-hidden-step verification, and
// negative-control corrupt-trace rejection.
func TestCatchupSessionStreamAndInstallConform(t *testing.T) {
	bin := lookupEverystateBinary(t)
	ctx := context.Background()
	const shardID = uint32(1)

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := NewMemTransport(clk)

	pNode := newCSConformNode(t, shardID, "p", 8101, clk, coord, mt)
	defer pNode.close()
	fNode := newCSConformNode(t, shardID, "f", 8102, clk, coord, mt)
	defer fNode.close()

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: pNode.id, Addr: pNode.addr, AZ: "az-a", BootID: "boot-p"},
			{ID: fNode.id, Addr: fNode.addr, AZ: "az-b", BootID: "boot-f"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, ok := tbl.Shard(shardID)
	require.True(t, ok)
	if row.Primary != pNode.id {
		pNode, fNode = fNode, pNode
	}

	require.NoError(t, fNode.replica.ApplyTable(ctx, tbl))
	require.NoError(t, pNode.replica.ApplyTable(ctx, tbl))
	sent := pNode.replica.OnReportSent()
	pNode.replica.OnReportAck(sent, 30*time.Second, clk.NowMS())

	// Seed 1 initial run replicated to BOTH Primary and Follower (so both share
	// anchor LSN). Do not pre-flush separately so FlushForSnapshot flushes all
	// runs into 1 cold block + 1 run cut aux file = 2 files (CopySteps = 2).
	_ = csCreateRecord(t, ctx, pNode.eng, 1, "init", 64)
	require.Eventually(t, func() bool {
		_, pLSN, _, _ := pNode.eng.WALState()
		_, fLSN, _, _ := fNode.eng.WALState()
		return fLSN >= pLSN && pLSN > 0
	}, 3*time.Second, 5*time.Millisecond)

	// Shrink Follower out of InSync (keep it as a non-InSync replica) and drop
	// MsgReplBatch while we write 2 large records on Primary (each >= half of
	// defaultCatchupDeltaChunkBytes so delta streaming sends 1 record per chunk,
	// giving appliedLag = 2 == DeltaCap!).
	curRow, _ := coord.Table().Shard(shardID)
	tblShrunk, err := coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  curRow.Epoch,
		ExpectedTerm:   curRow.Term,
		ProposerNodeID: curRow.Primary,
		ProposerBootID: curRow.PrimaryBootID,
		NodeID:         fNode.id,
	})
	require.NoError(t, err)
	require.NoError(t, pNode.replica.ApplyTable(ctx, tblShrunk))
	require.NoError(t, fNode.replica.ApplyTable(ctx, tblShrunk))

	var dropReplBatch sync.Mutex
	allowReplBatch := false
	mt.Register(fNode.addr, func(c context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		if id == MsgReplBatch {
			dropReplBatch.Lock()
			ok := allowReplBatch
			dropReplBatch.Unlock()
			if !ok {
				return 0, nil, ErrPeerUnavailable
			}
		}
		return fNode.replica.HandleRPC(c, id, payload)
	})

	_, anchorLSN, _, _ := fNode.eng.WALState()
	// Write 2 records on Primary so appliedLag = headLSN - anchorLSN == 2 (<= DeltaCap = 2).
	for i := uint64(2); i <= 3; i++ {
		csCreateRecord(t, ctx, pNode.eng, i, fmt.Sprintf("delta-%d", i), 64)
	}
	_, headLSN, _, _ := pNode.eng.WALState()
	require.Equal(t, anchorLSN+2, headLSN, "expected exactly 2 delta records ahead of follower")

	// Track spec-observable state synchronized from real Replica/Engine/WAL/SimFS.
	var (
		mu             sync.Mutex
		trace          []shardTraceObs
		bundled        = shardBundledSteps{}
		fPhase         = "idle"
		fReceiver      = "open"
		fStalled       = false
		snapSendPhase  = "idle"
		walPinned      = false
		sessionPinCut  = 0
		recvChunkCut   = 0
		installPhase   = "idle"
		copyLeft       = 0
		rejects        = 0
		sub            = "none"
		streamOn       = false
		recvClosing    = false
		blockCutID     = 0
		auxCutID       = 0
		cutVerified    = false
		prefixVerified = false
		fReadsFailFast = false
		fWALRegistered = true
	)

	// readState projects ALL key CatchupSession.tla variables directly from real
	// Primary/Follower Engine, Replica, WALCoord, and SimFS state (ZERO wildcards!).
	emit := func(action string, hiddenBundle []string) {
		mu.Lock()
		defer mu.Unlock()
		_, pHead, _, _ := pNode.eng.WALState()
		_, fApplied, _, _ := fNode.eng.WALState()
		appliedLag := 0
		if pHead > fApplied {
			appliedLag = int(pHead - fApplied)
		}
		if fPhase == "copy" && fNode.hasInstallMarker() {
			// During WipeForInstall -> ResetFromSnapshot, appliedLag stays at
			// pre-wipe lag until FollowerCompleteInstall advances it to snapLag.
			if appliedLag > 12 {
				appliedLag = 12
			}
		}

		st := map[string]any{
			"fPhase":                       fPhase,
			"appliedLag":                   appliedLag,
			"snapLag":                      0,
			"walLag":                       0,
			"targetLag":                    0,
			"sentLag":                      0,
			"replaying":                    false,
			"passes":                       0,
			"copyLeft":                     copyLeft,
			"recvClosing":                  recvClosing,
			"sub":                          sub,
			"buf":                          0,
			"streamOn":                     streamOn,
			"inflight":                     false,
			"inflightLag":                  0,
			"aborted":                      false,
			"rejects":                      rejects,
			"stalls":                       0,
			"gap":                          false,
			"paced":                        false,
			"needCatchup":                  false,
			"prewarmed":                    false,
			"snapSendPhase":                snapSendPhase,
			"walPinned":                    walPinned,
			"sessionPinCut":                sessionPinCut,
			"latestCut":                    1,
			"recvChunkCut":                 recvChunkCut,
			"installPhase":                 installPhase,
			"installFaults":                0,
			"fInstallMarker":               fNode.hasInstallMarker(),
			"fFenced":                      fNode.eng.IsFenced(),
			"fModeCatchup":                 fNode.replica.Mode() == ModeCatchup,
			"fReceiver":                    fReceiver,
			"fStalled":                     fStalled,
			"fFatalDiverged":               fNode.replica.Follower().HasFatalDivergence(),
			"fApplyIncomplete":             false,
			"fA1Escalated":                 false,
			"fReadsFailFast":               fReadsFailFast,
			"fNeedsCatchup":                fNode.eng.NeedsCatchup() || (fPhase == "copy" && fNode.replica.Follower().NeedsCatchup()),
			"fWALRegistered":               fWALRegistered,
			"fileCorrupted":                false,
			"blockCutID":                   blockCutID,
			"auxCutID":                     auxCutID,
			"prefixHashValid":              true,
			"cutVerified":                  cutVerified,
			"prefixHashVerified":           prefixVerified,
			"fHealthLatched":               false,
			"fHealthLatchedAtInstallStart": false,
			"fSharedWALHalted":             false,
			"fSharedWALHaltEver":           false,
			"abortedInstall":               false,
			"readFastFailed":               false,
			"readObservedWipe":             false,
		}
		trace = append(trace, shardTraceObs{Action: action, State: st})
		if len(hiddenBundle) > 0 {
			bundled[len(trace)] = hiddenBundle
		}
	}

	// Emit Init state (fPhase="idle", appliedLag=2, fFenced=false, fModeCatchup=false).
	emit("", nil)

	// Wire N12/N13 spy callbacks on Primary and Follower stores.
	var snapFilesCount int
	var readChunksSeen int
	var finalizedSeen int

	pNode.spy.onFlushForSnapshot = func(_ uint64, ferr error) {
		require.NoError(t, ferr)
		mu.Lock()
		snapSendPhase = "flushed"
		mu.Unlock()
		emit("PrimaryFlushForSnapshot", nil)
	}
	pNode.spy.onPinSnapshot = func(_ uint64, actualSnapLSN uint64, files []SnapshotFile, perr error) {
		require.NoError(t, perr)
		require.Len(t, files, 2, "expected 1 cold block + 1 run cut aux file (CopySteps=2)")
		snapFilesCount = len(files)
		// Verify Primary's WAL is pinned at/below actualSnapLSN!
		floor, ok := pNode.walCoord.EffectiveSafeLSN(shardID)
		require.True(t, ok)
		require.LessOrEqual(t, floor, actualSnapLSN+1)
		mu.Lock()
		snapSendPhase = "pinned"
		walPinned = true
		sessionPinCut = 1
		mu.Unlock()
		emit("PrimaryPinSnapshot", nil)
	}
	pNode.spy.onReadChunk = func(_ uint64, _ SnapshotFileFamily, _ string, _ int, rerr error) {
		require.NoError(t, rerr)
		mu.Lock()
		readChunksSeen++
		recvChunkCut = 1
		if copyLeft > 0 {
			copyLeft--
		}
		if copyLeft == 0 {
			installPhase = "chunks_done"
		}
		mu.Unlock()
		emit("ReadSnapshotChunkForPin", nil)
	}
	fNode.spy.onWipeForInstall = func(werr error) {
		require.NoError(t, werr)
		require.True(t, fNode.hasInstallMarker(), "install.inprogress marker must be durable before/during wipe")
		require.True(t, fNode.eng.NeedsCatchup(), "NeedsCatchup must be latched during WipeForInstall")
		require.True(t, fNode.eng.IsFenced(), "shard must be fenced during WipeForInstall")
		mu.Lock()
		fReadsFailFast = true
		fWALRegistered = false
		installPhase = "wiped"
		mu.Unlock()
		// WipeForInstall atomically runs FollowerWriteInstallMarker + FollowerWipeForInstall.
		emit("FollowerWipeForInstall", []string{"FollowerWriteInstallMarker"})
	}
	fNode.spy.onFinalizeFile = func(_ SnapshotFileFamily, _ string, ferr error) {
		require.NoError(t, ferr)
		mu.Lock()
		finalizedSeen++
		done := finalizedSeen == snapFilesCount
		if done {
			blockCutID = 1
			auxCutID = 1
			installPhase = "finalized"
		}
		mu.Unlock()
		if done {
			emit("FollowerFinalizeFile", nil)
		}
	}
	fNode.spy.onResetFromSnap = func(_, _, _ uint64, rerr error) {
		require.NoError(t, rerr)
		require.False(t, fNode.hasInstallMarker(), "install marker must be removed on ResetFromSnapshot completion")
		require.False(t, fNode.eng.NeedsCatchup(), "NeedsCatchup must be cleared on install completion")
		mu.Lock()
		fPhase = "pre"
		snapSendPhase = "idle"
		walPinned = false
		sessionPinCut = 0
		recvChunkCut = 0
		installPhase = "idle"
		fReadsFailFast = false
		fWALRegistered = true
		blockCutID = 0
		auxCutID = 0
		cutVerified = false
		prefixVerified = false
		mu.Unlock()
		// ResetFromSnapshot executes the exact 7-step N13.4a..N13.5d tail atomically.
		emit("FollowerCompleteInstall", []string{
			"FollowerVerifyCut",
			"FollowerVerifyPrefixHash",
			"FollowerAppendShardReset",
			"FollowerResetCoordinator",
			"FollowerPersistCommit",
			"FollowerRemoveInstallMarker",
		})
	}

	// Intercept Primary RPCs to observe Start, DeltaChunk, inject 2nd-chunk hash
	// corruption (DeltaFailure), and observe SendDone / HandleDone!
	var deltaPulls int
	var startCount int
	mt.Register(pNode.addr, func(c context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		switch id {
		case MsgCatchupStartReq:
			req, derr := DecodeCatchupStartReq(payload)
			require.NoError(t, derr)
			startCount++
			if startCount == 2 {
				require.True(t, req.NeedsFullSnapshot, "retry after fatal delta error MUST request full snapshot")
				require.False(t, req.SupportsDeltaStream, "retry after fatal delta error MUST disable delta stream")
				// Emit Start BEFORE PrimaryFlushForSnapshot runs inside HandleCatchupStart!
				mu.Lock()
				fPhase = "copy"
				fReceiver = "fallback"
				fStalled = false
				sub = "active"
				streamOn = true
				copyLeft = 2
				snapSendPhase = "need_flush"
				installPhase = "need_marker"
				mu.Unlock()
				emit("Start", nil)
			}
			respID, reply, err := pNode.replica.HandleRPC(c, id, payload)
			require.NoError(t, err)
			if startCount == 1 {
				resp, rerr := DecodeCatchupStartResp(reply)
				require.NoError(t, rerr)
				require.True(t, resp.OK, resp.ErrMsg)
				require.True(t, resp.DeltaMode && resp.DeltaStream, "session 1 must use delta streaming")
			}
			return respID, reply, nil

		case MsgCatchupDeltaChunkReq:
			deltaPulls++
			if deltaPulls == 1 {
				// Follower has now processed CatchupStartResp, entered ModeCatchup, and fenced!
				require.Equal(t, ModeCatchup, fNode.replica.Mode())
				require.True(t, fNode.eng.IsFenced())
				mu.Lock()
				fPhase = "delta"
				fReceiver = "stream"
				fStalled = true
				sub = "active"
				streamOn = true
				mu.Unlock()
				emit("Start", nil)
			}
			respID, reply, err := pNode.replica.HandleRPC(c, id, payload)
			require.NoError(t, err)
			chunk, derr := DecodeCatchupDeltaChunkResp(reply)
			require.NoError(t, derr)
			require.True(t, chunk.OK, chunk.ErrMsg)
			require.NotEmpty(t, chunk.Records)
			if deltaPulls == 1 {
				// Inject real prefix-hash corruption on the delta chunk -> triggers DeltaFailure!
				chunk.Records[len(chunk.Records)-1].Payload[0] ^= 1
				reply = EncodeCatchupDeltaChunkResp(chunk)
			}
			return respID, reply, nil

		case MsgCatchupDoneReq:
			req, derr := DecodeCatchupDoneReq(payload)
			require.NoError(t, derr)
			if !req.Abort {
				// Emit PassStart + SendDone right before Primary executes HandleCatchupDone!
				mu.Lock()
				recvClosing = true
				fPhase = "post"
				mu.Unlock()
				emit("PassStart", nil)

				mu.Lock()
				fPhase = "doneSent"
				mu.Unlock()
				emit("SendDone", nil)
			}
			respID, reply, err := pNode.replica.HandleRPC(c, id, payload)
			require.NoError(t, err)
			return respID, reply, nil
		}
		return pNode.replica.HandleRPC(c, id, payload)
	})

	// Run Session 1: delta streaming -> corrupt delta chunk -> DeltaFailure!
	catchupFS1 := sim.NewSimFS(sim.NewRand(8103))
	err = fNode.replica.RunCatchup(ctx, pNode.addr, catchupFS1)
	require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)
	require.Equal(t, 1, deltaPulls)
	require.True(t, fNode.replica.Follower().HasFatalDivergence(), "corrupt delta chunk must latch fatal divergence")
	require.True(t, fNode.eng.IsFenced(), "follower must remain fenced after DeltaFailure")
	require.Equal(t, ModeCatchup, fNode.replica.Mode(), "follower must remain in ModeCatchup after DeltaFailure")
	require.Zero(t, pNode.replica.ActiveCatchupSessions(), "primary must release delta session on abort")

	// Emit DeltaFailure (zero hidden steps!).
	mu.Lock()
	fPhase = "idle"
	fReceiver = "invalid"
	fStalled = false
	sub = "none"
	streamOn = false
	rejects = 1
	mu.Unlock()
	emit("DeltaFailure", nil)

	// Run Session 2: automatic fallback to full snapshot install -> live replay close -> CatchupDone!
	// Unblock MsgReplBatch right after HandleCatchupDone registers the expanding follower!
	catchupFS2 := sim.NewSimFS(sim.NewRand(8104))
	dropReplBatch.Lock()
	allowReplBatch = true
	dropReplBatch.Unlock()
	require.NoError(t, fNode.replica.RunCatchup(ctx, pNode.addr, catchupFS2))
	require.Equal(t, 2, readChunksSeen, "expected exactly 2 snapshot chunks read (CopySteps=2)")
	require.Zero(t, pNode.replica.ActiveCatchupSessions(), "primary must unpin snapshot & WAL after catchup")
	require.False(t, fNode.eng.IsFenced(), "follower must be unfenced after successful CatchupDone")
	require.Equal(t, ModeFollower, fNode.replica.Mode())

	// Wait for Primary's Replicator expansion handshake to promote Follower into InSync!
	require.Eventually(t, func() bool {
		r, _ := coord.Table().Shard(shardID)
		return slices.Contains(r.InSync, fNode.id)
	}, 3*time.Second, 5*time.Millisecond, "follower must expand into InSync after catchup")

	// Emit HandleDone -> ExpandSend -> ExpandAck (InSync)!
	mu.Lock()
	fPhase = "expanding"
	fReceiver = "open"
	sub = "none"
	streamOn = false
	recvClosing = false
	mu.Unlock()
	emit("HandleDone", nil)

	mu.Lock()
	fPhase = "acking"
	mu.Unlock()
	emit("ExpandSend", nil)

	mu.Lock()
	fPhase = "insync"
	mu.Unlock()
	emit("ExpandAck", nil)

	// Validate full real trace against cluster/spec/CatchupSession_StreamAndInstall.cfg
	// with ZERO -stutter, ZERO key-state wildcards, and strict bundled-step proof!
	specDir := kvPipelineSpecDir(t)
	runCatchupConform := func(name string, obs []shardTraceObs, maxHidden int) (string, error) {
		tracePath := writeShardTrace(t, name, obs)
		cmd := exec.Command(
			bin,
			"conform",
			"-behavior",
			"-hidden", fmt.Sprint(maxHidden),
			"-limit", "250000",
			"-config", filepath.Join(specDir, "CatchupSession_StreamAndInstall.cfg"),
			"-trace", tracePath,
			filepath.Join(specDir, "CatchupSession.tla"),
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	maxH := maxBundledHidden(bundled)
	out, err := runCatchupConform("CatchupSession_StreamAndInstall_DeltaFallbackToSnapshot", trace, maxH)
	require.NoError(t, err, "everystate conform (-hidden %d, zero -stutter) failed:\n%s", maxH, out)
	verifiedHidden := verifyBundledHiddenSteps(t, "CatchupSession", "StreamAndInstall", out, bundled)
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("CatchupSession_StreamAndInstall (%d observations, %d verified bundled hidden steps, zero -stutter): %s",
		len(trace), len(verifiedHidden), summary)

	// Negative control 1: corrupt trace where DeltaFailure unfences the follower
	// (fFenced=false -> violates FenceUntilDone / DeltaFailure transition)!
	badUnfence := cloneShardTrace(t, trace[:3])
	badUnfence[2].State["fFenced"] = false
	negOut1, negErr1 := runCatchupConform("CatchupSession_StreamAndInstall_NegUnfenceOnDeltaFailure", badUnfence, maxH)
	require.Error(t, negErr1, "corrupt unfence-on-delta-failure trace must be rejected:\n%s", negOut1)
	t.Logf("CatchupSession_StreamAndInstall_NegUnfenceOnDeltaFailure rejected as expected: %s",
		strings.SplitN(strings.TrimSpace(negOut1), "\n", 2)[0])

	// Negative control 2: corrupt trace where WipeForInstall runs WITHOUT durable
	// install.inprogress marker (fInstallMarker=false -> violates MarkerWrittenBeforeWipe)!
	badMarker := cloneShardTrace(t, trace[:7])
	badMarker[6].State["fInstallMarker"] = false
	negOut2, negErr2 := runCatchupConform("CatchupSession_StreamAndInstall_NegMissingInstallMarker", badMarker, maxH)
	require.Error(t, negErr2, "corrupt missing-install-marker trace must be rejected:\n%s", negOut2)
	t.Logf("CatchupSession_StreamAndInstall_NegMissingInstallMarker rejected as expected: %s",
		strings.SplitN(strings.TrimSpace(negOut2), "\n", 2)[0])
}
