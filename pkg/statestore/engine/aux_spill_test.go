package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
)

func makeRandomDigest(rng *sim.Rand) [16]byte {
	var k [16]byte
	for i := 0; i < 16; i++ {
		k[i] = byte(rng.Uint64())
	}
	return k
}

func TestAuxSpillIdem10kSingleAndMultiSegment(t *testing.T) {
	rng := sim.NewRand(1001)
	clock := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
		if open := simFS.Stats().OpenHandles; open != 0 {
			t.Errorf("leaked open handles after Close: %d", open)
		}
	}()

	const totalEntries = 10_000
	nowMS := clock.NowMS()
	entries := make([]spilledIdemEntry, totalEntries)
	for i := 0; i < totalEntries; i++ {
		entries[i] = spilledIdemEntry{
			Key:         makeRandomDigest(rng),
			RunID:       rng.NewULID(uint64(nowMS + int64(i))),
			ExpiresAtMS: nowMS + 24*3600*1000 + int64(i),
			IsTombstone: i%7 == 0,
		}
	}

	// --- Part 1: Single segment with 10,000 entries (118 x 4 KiB data pages) ---
	if err := store.SpillIdem(entries); err != nil {
		t.Fatalf("SpillIdem(10k): %v", err)
	}

	st := store.Stats()
	const wantDataPages = (totalEntries + auxSpillEntriesPerPage - 1) / auxSpillEntriesPerPage // 118
	wantDiskBytes := int64(1+wantDataPages+auxSpillTrailerPages(totalEntries, wantDataPages)) * auxSpillPageSize
	if st.IdemSegments != 1 || st.IdemEntries != totalEntries {
		t.Fatalf("Stats after single 10k spill = %+v, want 1 seg / %d entries", st, totalEntries)
	}
	if st.DiskBytes != wantDiskBytes {
		t.Fatalf("DiskBytes = %d, want %d", st.DiskBytes, wantDiskBytes)
	}

	bytesReadBefore := simFS.Stats().BytesRead
	for i, want := range entries {
		got, ok, err := store.LookupIdem(want.Key, nowMS)
		if err != nil {
			t.Fatalf("LookupIdem[%d]: %v", i, err)
		}
		if !ok {
			t.Fatalf("LookupIdem[%d] missed existing key", i)
		}
		if got != want {
			t.Fatalf("LookupIdem[%d] = %+v, want %+v", i, got, want)
		}
	}

	stAfterHits := store.Stats()
	if stAfterHits.DiskReads != totalEntries {
		t.Fatalf("DiskReads for %d single-segment hits = %d, want exactly %d (1 Pread per hit)",
			totalEntries, stAfterHits.DiskReads, totalEntries)
	}
	bytesReadDelta := simFS.Stats().BytesRead - bytesReadBefore
	if bytesReadDelta != totalEntries*auxSpillPageSize {
		t.Fatalf("SimFS BytesRead delta = %d, want exactly %d (1 x 4 KiB Pread per hit)",
			bytesReadDelta, totalEntries*auxSpillPageSize)
	}

	// Query 10,000 unknown keys: Bloom filter must reject >98% with ZERO Preads.
	readsBeforeMisses := stAfterHits.DiskReads
	const unknownCount = 10_000
	for i := 0; i < unknownCount; i++ {
		unk := makeRandomDigest(rng)
		_, ok, err := store.LookupIdem(unk, nowMS)
		if err != nil {
			t.Fatalf("LookupIdem(unknown %d): %v", i, err)
		}
		if ok {
			t.Fatalf("LookupIdem(unknown %d) unexpectedly matched", i)
		}
	}
	stAfterMisses := store.Stats()
	missDiskReads := stAfterMisses.DiskReads - readsBeforeMisses
	rejectedPct := 100.0 * float64(unknownCount-missDiskReads) / float64(unknownCount)
	if rejectedPct <= 98.0 {
		t.Fatalf("Bloom filter rejected %.2f%% of unknown keys (disk reads=%d/%d), want >98%%",
			rejectedPct, missDiskReads, unknownCount)
	}

	// --- Part 2: Multi-segment (4 segments x 2,500 = 10,000 entries) ---
	simFS2 := sim.NewSimFS(sim.NewRand(1002))
	simFS2.SetRequireAlignedIO(4096)
	store2, err := openAuxSpillStore(simFS2, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore(multi): %v", err)
	}
	defer func() {
		if closeErr := store2.Close(); closeErr != nil {
			t.Errorf("store2.Close: %v", closeErr)
		}
		if open := simFS2.Stats().OpenHandles; open != 0 {
			t.Errorf("store2 leaked open handles: %d", open)
		}
	}()

	const segCount = 4
	const perSeg = totalEntries / segCount
	for s := 0; s < segCount; s++ {
		if err := store2.SpillIdem(entries[s*perSeg : (s+1)*perSeg]); err != nil {
			t.Fatalf("SpillIdem(seg %d): %v", s, err)
		}
	}
	st2 := store2.Stats()
	if st2.IdemSegments != segCount || st2.IdemEntries != totalEntries {
		t.Fatalf("multi-seg Stats = %+v, want %d segs / %d entries", st2, segCount, totalEntries)
	}

	// Every key in the newest segment must take strictly 1 Pread.
	newestStart := (segCount - 1) * perSeg
	for i := newestStart; i < totalEntries; i++ {
		got, ok, err := store2.LookupIdem(entries[i].Key, nowMS)
		if err != nil {
			t.Fatalf("multi-seg newest LookupIdem[%d]: %v", i, err)
		}
		if !ok || got != entries[i] {
			t.Fatalf("multi-seg newest LookupIdem[%d] = (%+v, %v), want (%+v, true)", i, got, ok, entries[i])
		}
	}
	if reads := store2.Stats().DiskReads; reads != perSeg {
		t.Fatalf("newest segment DiskReads = %d, want exactly %d", reads, perSeg)
	}

	// Verify all remaining older segments' entries match exactly.
	for i := 0; i < newestStart; i++ {
		got, ok, err := store2.LookupIdem(entries[i].Key, nowMS)
		if err != nil {
			t.Fatalf("multi-seg older LookupIdem[%d]: %v", i, err)
		}
		if !ok || got != entries[i] {
			t.Fatalf("multi-seg older LookupIdem[%d] = (%+v, %v), want (%+v, true)", i, got, ok, entries[i])
		}
	}

	// Verify per-segment Bloom rejection rate >98% across 10,000 unknown keys.
	beforeChecks := store2.Stats().BloomChecks
	beforeHits := store2.Stats().BloomHits
	for i := 0; i < unknownCount; i++ {
		unk := makeRandomDigest(rng)
		_, ok, err := store2.LookupIdem(unk, nowMS)
		if err != nil {
			t.Fatalf("multi-seg LookupIdem(unknown %d): %v", i, err)
		}
		if ok {
			t.Fatalf("multi-seg LookupIdem(unknown %d) unexpectedly matched", i)
		}
	}
	afterStats := store2.Stats()
	checksDelta := afterStats.BloomChecks - beforeChecks
	hitsDelta := afterStats.BloomHits - beforeHits
	if checksDelta != unknownCount*segCount {
		t.Fatalf("multi-seg BloomChecks delta = %d, want %d", checksDelta, unknownCount*segCount)
	}
	perSegRejectPct := 100.0 * float64(checksDelta-hitsDelta) / float64(checksDelta)
	if perSegRejectPct <= 98.0 {
		t.Fatalf("multi-seg per-segment Bloom rejection = %.2f%% (hits=%d/%d), want >98%%",
			perSegRejectPct, hitsDelta, checksDelta)
	}
}

func TestAuxSpillIdemTombstoneAndClaimReleaseOverrides(t *testing.T) {
	rng := sim.NewRand(2002)
	clock := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	nowMS := clock.NowMS()
	exp1 := nowMS + 3600*1000
	exp2 := nowMS + 7200*1000

	// --- Idem: newer segment tombstone overrides older live entry ---
	idemK := makeRandomDigest(rng)
	runID := rng.NewULID(uint64(nowMS))
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: idemK, RunID: runID, ExpiresAtMS: exp2, IsTombstone: false},
	}); err != nil {
		t.Fatalf("SpillIdem(live): %v", err)
	}

	gotIdem, ok, err := store.LookupIdem(idemK, nowMS)
	if err != nil || !ok || gotIdem.IsTombstone || gotIdem.RunID != runID {
		t.Fatalf("LookupIdem(live) = (%+v, %v, %v), want live entry", gotIdem, ok, err)
	}

	// Spill tombstone in newer segment.
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: idemK, RunID: runID, ExpiresAtMS: exp2, IsTombstone: true},
	}); err != nil {
		t.Fatalf("SpillIdem(tombstone): %v", err)
	}

	gotIdem, ok, err = store.LookupIdem(idemK, nowMS)
	if err != nil || !ok || !gotIdem.IsTombstone || gotIdem.RunID != runID {
		t.Fatalf("LookupIdem(tombstone override) = (%+v, %v, %v), want tombstone", gotIdem, ok, err)
	}

	// Expired lookup returns not found.
	if _, ok, err := store.LookupIdem(idemK, exp2); err != nil || ok {
		t.Fatalf("LookupIdem(at expiry) = (%v, %v), want (false, nil)", ok, err)
	}

	// In-batch dedup for idem: tombstone wins over live even if live appears later.
	dedupIdemK := makeRandomDigest(rng)
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: dedupIdemK, RunID: runID, ExpiresAtMS: exp1, IsTombstone: true},
		{Key: dedupIdemK, RunID: runID, ExpiresAtMS: exp2, IsTombstone: false},
	}); err != nil {
		t.Fatalf("SpillIdem(batch dedup): %v", err)
	}
	gotDedup, ok, err := store.LookupIdem(dedupIdemK, nowMS)
	if err != nil || !ok || !gotDedup.IsTombstone {
		t.Fatalf("LookupIdem(batch dedup tombstone-wins) = (%+v, %v, %v), want tombstone", gotDedup, ok, err)
	}

	// --- Claim: newer segment IsReleased overrides older active claim ---
	claimK := makeRandomDigest(rng)
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: claimK, Token: 42, ExpiresAtMS: exp2, IsReleased: false},
	}); err != nil {
		t.Fatalf("SpillClaims(active): %v", err)
	}

	gotClaim, ok, err := store.LookupClaim(claimK, nowMS)
	if err != nil || !ok || gotClaim.Token != 42 || gotClaim.IsReleased {
		t.Fatalf("LookupClaim(active) = (%+v, %v, %v), want active token 42", gotClaim, ok, err)
	}

	// Spill release in newer segment -> overrides active claim in older segment.
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: claimK, Token: 42, ExpiresAtMS: exp2, IsReleased: true},
	}); err != nil {
		t.Fatalf("SpillClaims(released): %v", err)
	}

	gotClaim, ok, err = store.LookupClaim(claimK, nowMS)
	if err != nil || ok {
		t.Fatalf("LookupClaim(released override) = (%+v, %v, %v), want (zero, false, nil)", gotClaim, ok, err)
	}

	// Re-claiming in a subsequent segment becomes active again with new token.
	claimReK := makeRandomDigest(rng)
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: claimReK, Token: 10, ExpiresAtMS: exp2, IsReleased: false},
	}); err != nil {
		t.Fatalf("SpillClaims(reclaim 1): %v", err)
	}
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: claimReK, Token: 10, ExpiresAtMS: exp2, IsReleased: true},
	}); err != nil {
		t.Fatalf("SpillClaims(reclaim 2): %v", err)
	}
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: claimReK, Token: 99, ExpiresAtMS: exp2, IsReleased: false},
	}); err != nil {
		t.Fatalf("SpillClaims(reclaim 3): %v", err)
	}
	gotReClaim, ok, err := store.LookupClaim(claimReK, nowMS)
	if err != nil || !ok || gotReClaim.Token != 99 || gotReClaim.IsReleased {
		t.Fatalf("LookupClaim(re-claimed) = (%+v, %v, %v), want active token 99", gotReClaim, ok, err)
	}

	// In-batch dedup for claims: latest entry in slice wins.
	batchClaimK := makeRandomDigest(rng)
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: batchClaimK, Token: 7, ExpiresAtMS: exp2, IsReleased: false},
		{Key: batchClaimK, Token: 7, ExpiresAtMS: exp2, IsReleased: true},
	}); err != nil {
		t.Fatalf("SpillClaims(batch dedup): %v", err)
	}
	if got, ok, err := store.LookupClaim(batchClaimK, nowMS); err != nil || ok {
		t.Fatalf("LookupClaim(batch dedup released) = (%+v, %v, %v), want inactive", got, ok, err)
	}

	// Close and reopen to verify segment ordering and overrides survive restart.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if got, ok, err := reopened.LookupIdem(idemK, nowMS); err != nil || !ok || !got.IsTombstone {
		t.Fatalf("after reopen LookupIdem(tombstone) = (%+v, %v, %v), want tombstone", got, ok, err)
	}
	if got, ok, err := reopened.LookupClaim(claimK, nowMS); err != nil || ok {
		t.Fatalf("after reopen LookupClaim(released) = (%+v, %v, %v), want inactive", got, ok, err)
	}
	if got, ok, err := reopened.LookupClaim(claimReK, nowMS); err != nil || !ok || got.Token != 99 {
		t.Fatalf("after reopen LookupClaim(re-claimed) = (%+v, %v, %v), want active token 99", got, ok, err)
	}
}

func TestAuxSpillPruneExpiredO1(t *testing.T) {
	rng := sim.NewRand(3003)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	// Add a foreign file in the same FileStore to ensure auxSpillStore ignores it.
	foreignFile, err := simFS.Open("wal-00000001.log")
	if err != nil {
		t.Fatalf("Open foreign file: %v", err)
	}
	var pad [4096]byte
	if _, err := foreignFile.Pwrite(pad[:], 0); err != nil {
		t.Fatalf("Pwrite foreign file: %v", err)
	}
	if err := foreignFile.Fdatasync(); err != nil {
		t.Fatalf("Fdatasync foreign file: %v", err)
	}
	_ = foreignFile.Close()
	if err := simFS.SyncDir(); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	kIdem1 := makeRandomDigest(rng)
	kIdem2 := makeRandomDigest(rng)
	kIdem3 := makeRandomDigest(rng)
	kClaim1 := makeRandomDigest(rng)
	kClaim2 := makeRandomDigest(rng)

	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: kIdem1, RunID: rng.NewULID(uint64(baseMS)), ExpiresAtMS: baseMS + 1000},
	}); err != nil {
		t.Fatalf("SpillIdem 1: %v", err)
	}
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: kIdem2, RunID: rng.NewULID(uint64(baseMS + 1)), ExpiresAtMS: baseMS + 2000},
	}); err != nil {
		t.Fatalf("SpillIdem 2: %v", err)
	}
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: kIdem3, RunID: rng.NewULID(uint64(baseMS + 2)), ExpiresAtMS: baseMS + 5000},
	}); err != nil {
		t.Fatalf("SpillIdem 3: %v", err)
	}
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: kClaim1, Token: 1, ExpiresAtMS: baseMS + 1500},
	}); err != nil {
		t.Fatalf("SpillClaims 1: %v", err)
	}
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: kClaim2, Token: 2, ExpiresAtMS: baseMS + 5000},
	}); err != nil {
		t.Fatalf("SpillClaims 2: %v", err)
	}

	// Nothing expired yet at baseMS + 500.
	removed, err := store.PruneExpired(baseMS + 500)
	if err != nil || removed != 0 {
		t.Fatalf("PruneExpired(+500) = (%d, %v), want (0, nil)", removed, err)
	}

	// At baseMS + 2000: kIdem1 (+1000), kIdem2 (+2000), kClaim1 (+1500) expire.
	removed, err = store.PruneExpired(baseMS + 2000)
	if err != nil || removed != 3 {
		t.Fatalf("PruneExpired(+2000) = (%d, %v), want (3, nil)", removed, err)
	}

	st := store.Stats()
	if st.IdemSegments != 1 || st.ClaimSegments != 1 || st.ExpiredFilesRemoved != 3 {
		t.Fatalf("Stats after prune = %+v, want 1 idem / 1 claim / 3 expired", st)
	}

	// Surviving segments remain readable; expired ones are gone from disk.
	if _, ok, err := store.LookupIdem(kIdem3, baseMS+2000); err != nil || !ok {
		t.Fatalf("LookupIdem(kIdem3) = (%v, %v), want (true, nil)", ok, err)
	}
	if _, ok, err := store.LookupClaim(kClaim2, baseMS+2000); err != nil || !ok {
		t.Fatalf("LookupClaim(kClaim2) = (%v, %v), want (true, nil)", ok, err)
	}

	names, err := simFS.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	nonLockNames := make([]string, 0, len(names))
	for _, n := range names {
		if n != auxSpillLockName {
			nonLockNames = append(nonLockNames, n)
		}
	}
	if len(nonLockNames) != 3 {
		t.Fatalf("files on disk = %v, want 3 non-lock files (2 surviving segs + foreign wal file)", names)
	}

	// Close, advance clock past +5000, and reopen: startup recovery must
	// immediately delete the remaining 2 expired segments.
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	clock.Advance(6 * time.Second)
	reopened, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("reopen after expiry: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	rst := reopened.Stats()
	if rst.IdemSegments != 0 || rst.ClaimSegments != 0 || rst.ExpiredFilesRemoved != 2 {
		t.Fatalf("reopened Stats = %+v, want 0/0 segs and 2 expired removed on open", rst)
	}
	names, _ = simFS.List()
	nonLockNames = nonLockNames[:0]
	for _, n := range names {
		if n != auxSpillLockName {
			nonLockNames = append(nonLockNames, n)
		}
	}
	if len(nonLockNames) != 1 || nonLockNames[0] != "wal-00000001.log" {
		t.Fatalf("files after expired reopen = %v, want only [wal-00000001.log] (plus optional %s)", names, auxSpillLockName)
	}
}

func TestAuxSpillCrashSafetyAndBitRot(t *testing.T) {
	rng := sim.NewRand(4004)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	// Spill a committed segment spanning multiple pages.
	const committedN = 200
	committed := make([]spilledIdemEntry, committedN)
	for i := 0; i < committedN; i++ {
		committed[i] = spilledIdemEntry{
			Key:         makeRandomDigest(rng),
			RunID:       rng.NewULID(uint64(baseMS + int64(i))),
			ExpiresAtMS: baseMS + 24*3600*1000,
			IsTombstone: i%3 == 0,
		}
	}
	if err := store.SpillIdem(committed); err != nil {
		t.Fatalf("SpillIdem(committed): %v", err)
	}

	// Create leftover .tmp orphans (both synced and unsynced) simulating an
	// abrupt crash mid-spill before Rename.
	for _, orphanName := range []string{"aux-idem-00000002.tmp", "aux-claim-00000003.tmp"} {
		f, err := simFS.Open(orphanName)
		if err != nil {
			t.Fatalf("Open(%s): %v", orphanName, err)
		}
		var junk [4096]byte
		junk[0] = 0xAB
		if _, err := f.Pwrite(junk[:], 0); err != nil {
			t.Fatalf("Pwrite(%s): %v", orphanName, err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync(%s): %v", orphanName, err)
		}
		_ = f.Close()
	}
	if err := simFS.SyncDir(); err != nil {
		t.Fatalf("SyncDir(orphans): %v", err)
	}

	// Also inject a Fdatasync error on a spill so the write fails mid-flight,
	// exercising both error cleanup and PowerLossReorderSubset recovery.
	simFS.InjectSyncError(sim.ErrInjectedIO, 1)
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: makeRandomDigest(rng), RunID: rng.NewULID(uint64(baseMS + 999)), ExpiresAtMS: baseMS + 24*3600*1000},
	}); err == nil {
		t.Fatalf("expected SpillIdem to fail under injected Fdatasync error")
	}

	// Simulate abrupt power loss with write/rename reordering.
	simFS.Crash(sim.PowerLossReorderSubset)

	reopened, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore after Crash: %v", err)
	}

	// Verify zero .tmp orphans remain.
	names, err := simFS.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, n := range names {
		if strings.HasSuffix(n, ".tmp") {
			t.Fatalf("orphan .tmp file survived reopen: %s", n)
		}
	}

	// Verify all committed entries survived intact.
	for i, want := range committed {
		got, ok, err := reopened.LookupIdem(want.Key, baseMS)
		if err != nil || !ok || got != want {
			t.Fatalf("post-crash LookupIdem[%d] = (%+v, %v, %v), want %+v", i, got, ok, err, want)
		}
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("reopened.Close: %v", err)
	}

	// --- Bit-rot detection: header corruption fails closed with ErrCorruptAuxSpill ---
	segName := auxSpillSegFileName(auxSpillKindIdem, 1, false)
	simFS.InjectBitRot(segName, 16, 0x01) // flip bit in header EntryCount
	if _, err := openAuxSpillStore(simFS, clock); !errors.Is(err, ErrCorruptAuxSpill) {
		t.Fatalf("header bit-rot open err = %v, want ErrCorruptAuxSpill", err)
	}
	simFS.ClearBitRot(segName)

	// --- bit-rot in the trailer fails open with ErrCorruptAuxSpill ---
	trailerOff := int64(1+(committedN+auxSpillEntriesPerPage-1)/auxSpillEntriesPerPage) * auxSpillPageSize
	simFS.InjectBitRot(segName, trailerOff+40, 0x01) // flip bit in a fence key
	if _, err := openAuxSpillStore(simFS, clock); !errors.Is(err, ErrCorruptAuxSpill) {
		t.Fatalf("trailer bit-rot open err = %v, want ErrCorruptAuxSpill", err)
	}
	simFS.ClearBitRot(segName)

	// --- bit-rot in an entry page fails the lookup with ErrCorruptAuxSpill ---
	// open does not read entry pages, so the page CRC32C catches the flip on
	// the first lookup that reads the page.
	simFS.InjectBitRot(segName, auxSpillPageSize+200, 0x80) // flip bit inside Page 1 data
	rotted, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("open with entry page bit-rot: %v", err)
	}
	rottedSorted := dedupeAndSortIdem(committed)
	if _, _, err := rotted.LookupIdem(rottedSorted[4].Key, baseMS); !errors.Is(err, ErrCorruptAuxSpill) {
		t.Fatalf("entry page bit-rot lookup err = %v, want ErrCorruptAuxSpill", err)
	}
	if err := rotted.Close(); err != nil {
		t.Fatalf("rotted.Close: %v", err)
	}
	simFS.ClearBitRot(segName)

	// After clearing bit-rot, reopen succeeds cleanly.
	clean, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("reopen after ClearBitRot: %v", err)
	}
	if err := clean.Close(); err != nil {
		t.Fatalf("clean.Close: %v", err)
	}
	if open := simFS.Stats().OpenHandles; open != 0 {
		t.Fatalf("OpenHandles after clean.Close = %d, want 0", open)
	}
}

func TestAuxSpillConcurrentRace(t *testing.T) {
	rng := sim.NewRand(5005)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	// Pre-generate shared keys for concurrent spill/lookup/prune contention.
	const numKeys = 512
	idemKeys := make([][16]byte, numKeys)
	claimKeys := make([][16]byte, numKeys)
	for i := 0; i < numKeys; i++ {
		idemKeys[i] = makeRandomDigest(rng)
		claimKeys[i] = makeRandomDigest(rng)
	}

	// Seed initial segments so readers hit disk immediately.
	seedIdem := make([]spilledIdemEntry, 100)
	seedClaim := make([]spilledClaimEntry, 100)
	for i := 0; i < 100; i++ {
		seedIdem[i] = spilledIdemEntry{
			Key:         idemKeys[i],
			RunID:       rng.NewULID(uint64(baseMS + int64(i))),
			ExpiresAtMS: baseMS + 10_000,
		}
		seedClaim[i] = spilledClaimEntry{
			Key:         claimKeys[i],
			Token:       uint64(i + 1),
			ExpiresAtMS: baseMS + 10_000,
		}
	}
	if err := store.SpillIdem(seedIdem); err != nil {
		t.Fatalf("seed SpillIdem: %v", err)
	}
	if err := store.SpillClaims(seedClaim); err != nil {
		t.Fatalf("seed SpillClaims: %v", err)
	}

	var nowAtomic atomic.Int64
	nowAtomic.Store(baseMS)

	errCh := make(chan error, 32)
	reportErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	var wg sync.WaitGroup

	// 2 Idem spillers (mix of short-TTL and long-TTL segments).
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			localRng := sim.NewRand(uint64(6000 + workerID))
			for iter := 0; iter < 15; iter++ {
				cur := nowAtomic.Load()
				ttl := int64(500)
				if iter%2 == 0 {
					ttl = 100_000
				}
				batch := make([]spilledIdemEntry, 60)
				for i := range batch {
					idx := localRng.IntN(numKeys)
					batch[i] = spilledIdemEntry{
						Key:         idemKeys[idx],
						RunID:       localRng.NewULID(uint64(cur + int64(i))),
						ExpiresAtMS: cur + ttl,
						IsTombstone: iter%3 == 0,
					}
				}
				if err := store.SpillIdem(batch); err != nil {
					reportErr(fmt.Errorf("SpillIdem worker %d iter %d: %w", workerID, iter, err))
					return
				}
			}
		}(w)
	}

	// 1 Claim spiller.
	wg.Add(1)
	go func() {
		defer wg.Done()
		localRng := sim.NewRand(7000)
		for iter := 0; iter < 15; iter++ {
			cur := nowAtomic.Load()
			ttl := int64(500)
			if iter%2 == 0 {
				ttl = 100_000
			}
			batch := make([]spilledClaimEntry, 60)
			for i := range batch {
				idx := localRng.IntN(numKeys)
				batch[i] = spilledClaimEntry{
					Key:         claimKeys[idx],
					Token:       uint64(iter*100 + i + 1),
					ExpiresAtMS: cur + ttl,
					IsReleased:  iter%4 == 0,
				}
			}
			if err := store.SpillClaims(batch); err != nil {
				reportErr(fmt.Errorf("SpillClaims iter %d: %w", iter, err))
				return
			}
		}
	}()

	// 4 concurrent readers exercising LookupIdem, LookupClaim, and Stats.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			localRng := sim.NewRand(uint64(8000 + readerID))
			for iter := 0; iter < 400; iter++ {
				cur := nowAtomic.Load()
				k := idemKeys[localRng.IntN(numKeys)]
				if _, _, err := store.LookupIdem(k, cur); err != nil {
					reportErr(fmt.Errorf("LookupIdem reader %d: %w", readerID, err))
					return
				}
				ck := claimKeys[localRng.IntN(numKeys)]
				if _, _, err := store.LookupClaim(ck, cur); err != nil {
					reportErr(fmt.Errorf("LookupClaim reader %d: %w", readerID, err))
					return
				}
				if iter%25 == 0 {
					_ = store.Stats()
				}
			}
		}(r)
	}

	// 1 concurrent pruner advancing virtual time and deleting expired segments.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for iter := 0; iter < 30; iter++ {
			cur := nowAtomic.Add(200)
			if _, err := store.PruneExpired(cur); err != nil {
				reportErr(fmt.Errorf("PruneExpired iter %d: %w", iter, err))
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent second Close.
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if open := simFS.Stats().OpenHandles; open != 0 {
		t.Fatalf("OpenHandles after concurrent test Close = %d, want 0", open)
	}
}

func TestAuxSpillOSFileStore(t *testing.T) {
	dir := t.TempDir()
	osFS, err := sys.NewOSFileStore(dir)
	if err != nil {
		t.Fatalf("NewOSFileStore: %v", err)
	}
	clock := sys.NewRealClock()
	store, err := openAuxSpillStore(osFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore(OSFileStore): %v", err)
	}

	rng := sim.NewRand(9009)
	nowMS := clock.NowMS()
	k := makeRandomDigest(rng)
	ck := makeRandomDigest(rng)
	runID := rng.NewULID(uint64(nowMS))

	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: k, RunID: runID, ExpiresAtMS: nowMS + 60_000, IsTombstone: true},
	}); err != nil {
		t.Fatalf("SpillIdem: %v", err)
	}
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: ck, Token: 777, ExpiresAtMS: nowMS + 60_000, IsReleased: false},
	}); err != nil {
		t.Fatalf("SpillClaims: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := openAuxSpillStore(osFS, clock)
	if err != nil {
		t.Fatalf("reopen(OSFileStore): %v", err)
	}
	defer func() { _ = reopened.Close() }()

	gotI, ok, err := reopened.LookupIdem(k, nowMS)
	if err != nil || !ok || !gotI.IsTombstone || gotI.RunID != runID {
		t.Fatalf("LookupIdem = (%+v, %v, %v), want tombstone", gotI, ok, err)
	}
	gotC, ok, err := reopened.LookupClaim(ck, nowMS)
	if err != nil || !ok || gotC.Token != 777 {
		t.Fatalf("LookupClaim = (%+v, %v, %v), want token 777", gotC, ok, err)
	}

	removed, err := reopened.PruneExpired(nowMS + 120_000)
	if err != nil || removed != 2 {
		t.Fatalf("PruneExpired = (%d, %v), want (2, nil)", removed, err)
	}
}

// hookPreadFS calls onPread with the file name, offset and length before
// every Pread on a file it opened.
type hookPreadFS struct {
	sys.FileStore
	onPread func(name string, off int64, size int)
}

func (b *hookPreadFS) Open(name string) (sys.File, error) {
	f, err := b.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &hookPreadFile{
		File:    f,
		name:    name,
		onPread: b.onPread,
	}, nil
}

type hookPreadFile struct {
	sys.File
	name    string
	onPread func(name string, off int64, size int)
}

func (f *hookPreadFile) Pread(p []byte, off int64) (int, error) {
	if f.onPread != nil {
		f.onPread(f.name, off, len(p))
	}
	return f.File.Pread(p, off)
}

func TestAuxSpillPruneWaitsForActiveReaderAndClosedErrors(t *testing.T) {
	rng := sim.NewRand(9100)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	inPread := make(chan struct{})
	releasePread := make(chan struct{})
	var armed atomic.Bool
	wrappedFS := &hookPreadFS{
		FileStore: simFS,
		onPread: func(string, int64, int) {
			if armed.CompareAndSwap(true, false) {
				close(inPread)
				<-releasePread
			}
		},
	}

	store, err := openAuxSpillStore(wrappedFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	k := makeRandomDigest(rng)
	runID := rng.NewULID(uint64(baseMS))
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: k, RunID: runID, ExpiresAtMS: baseMS + 1000},
	}); err != nil {
		t.Fatalf("SpillIdem: %v", err)
	}

	// Pause a LookupIdem mid-Pread and start PruneExpired concurrently.
	armed.Store(true)
	lookupDone := make(chan error, 1)
	go func() {
		got, ok, err := store.LookupIdem(k, baseMS)
		if err != nil {
			lookupDone <- err
			return
		}
		if !ok || got.RunID != runID {
			lookupDone <- fmt.Errorf("unexpected lookup result (%+v, %v)", got, ok)
			return
		}
		lookupDone <- nil
	}()

	<-inPread

	pruneDone := make(chan int, 1)
	pruneErr := make(chan error, 1)
	go func() {
		n, err := store.PruneExpired(baseMS + 2000)
		pruneDone <- n
		pruneErr <- err
	}()

	// PruneExpired must block until the active reader unpins.
	select {
	case <-pruneDone:
		t.Fatalf("PruneExpired completed before active Pread reader released")
	case <-time.After(20 * time.Millisecond):
	}

	close(releasePread)

	if err := <-lookupDone; err != nil {
		t.Fatalf("blocked LookupIdem failed: %v", err)
	}
	if n, err := <-pruneDone, <-pruneErr; err != nil || n != 1 {
		t.Fatalf("PruneExpired = (%d, %v), want (1, nil)", n, err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := store.SpillIdem([]spilledIdemEntry{{Key: k, RunID: runID, ExpiresAtMS: baseMS + 5000}}); !errors.Is(err, ErrAuxSpillClosed) {
		t.Fatalf("SpillIdem after Close = %v, want ErrAuxSpillClosed", err)
	}
	if _, _, err := store.LookupIdem(k, baseMS); !errors.Is(err, ErrAuxSpillClosed) {
		t.Fatalf("LookupIdem after Close = %v, want ErrAuxSpillClosed", err)
	}
	if _, _, err := store.LookupClaim(k, baseMS); !errors.Is(err, ErrAuxSpillClosed) {
		t.Fatalf("LookupClaim after Close = %v, want ErrAuxSpillClosed", err)
	}
	if _, err := store.PruneExpired(baseMS); !errors.Is(err, ErrAuxSpillClosed) {
		t.Fatalf("PruneExpired after Close = %v, want ErrAuxSpillClosed", err)
	}
	if open := simFS.Stats().OpenHandles; open != 0 {
		t.Fatalf("OpenHandles = %d, want 0", open)
	}
}

func TestAuxSpillCompactsAndBoundsSegmentCount(t *testing.T) {
	rng := sim.NewRand(6006)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	// Simulate 96 spills across 24 hours (4 spills per hour), including live->tombstone
	// upgrades for idem keys and active->released upgrades for claims.
	type wantIdem struct {
		key  [16]byte
		ent  spilledIdemEntry
		tomb bool
	}
	var idemChecks []wantIdem
	var releasedClaimKey [16]byte
	var activeClaimKey [16]byte
	var activeClaimToken uint64

	for wave := 0; wave < 96; wave++ {
		expMS := baseMS + int64(wave/4+1)*auxSpillHourBucketMS + int64(wave%4)*60_000
		batchIdem := make([]spilledIdemEntry, 20)
		batchClaim := make([]spilledClaimEntry, 10)
		for i := 0; i < 20; i++ {
			k := makeRandomDigest(rng)
			rid := rng.NewULID(uint64(baseMS + int64(wave*100+i)))
			ent := spilledIdemEntry{Key: k, RunID: rid, ExpiresAtMS: expMS, IsTombstone: i%2 == 0}
			batchIdem[i] = ent
			if i == 0 {
				idemChecks = append(idemChecks, wantIdem{key: k, ent: ent, tomb: ent.IsTombstone})
			}
		}
		// Upgrade an earlier live key from wave-1 into a tombstone in wave.
		if wave > 0 && wave%4 == 3 {
			prev := &idemChecks[len(idemChecks)-2]
			prev.ent.IsTombstone = true
			prev.tomb = true
			batchIdem = append(batchIdem, prev.ent)
		}
		for i := 0; i < 10; i++ {
			k := makeRandomDigest(rng)
			tok := uint64(wave*100 + i + 1)
			batchClaim[i] = spilledClaimEntry{Key: k, Token: tok, ExpiresAtMS: expMS}
			if wave == 10 && i == 0 {
				releasedClaimKey = k
			}
			if wave == 40 && i == 0 {
				activeClaimKey = k
				activeClaimToken = tok
			}
		}
		if wave == 12 {
			batchClaim = append(batchClaim, spilledClaimEntry{
				Key:         releasedClaimKey,
				Token:       1001,
				ExpiresAtMS: expMS,
				IsReleased:  true,
			})
		}

		if err := store.SpillIdem(batchIdem); err != nil {
			t.Fatalf("SpillIdem wave %d: %v", wave, err)
		}
		if err := store.SpillClaims(batchClaim); err != nil {
			t.Fatalf("SpillClaims wave %d: %v", wave, err)
		}
		st := store.Stats()
		if st.IdemSegments > auxSpillMaxSegments {
			t.Fatalf("wave %d: IdemSegments = %d > cap %d", wave, st.IdemSegments, auxSpillMaxSegments)
		}
		if st.ClaimSegments > auxSpillMaxSegments {
			t.Fatalf("wave %d: ClaimSegments = %d > cap %d", wave, st.ClaimSegments, auxSpillMaxSegments)
		}
	}

	// Verify combined false-positive rate across all bounded segments is tiny (< 3%)
	// with 16-bit/entry Bloom filters.
	beforeReads := store.Stats().DiskReads
	const unknownProbes = 2000
	for i := 0; i < unknownProbes; i++ {
		k := makeRandomDigest(rng)
		if _, found, err := store.LookupIdem(k, baseMS); err != nil || found {
			t.Fatalf("unknown probe %d: found=%v err=%v", i, found, err)
		}
	}
	fpReads := store.Stats().DiskReads - beforeReads
	if fpReads > unknownProbes*3/100 {
		t.Fatalf("combined Bloom FPR across %d segments too high: %d/%d disk reads (>3%%)",
			store.Stats().IdemSegments, fpReads, unknownProbes)
	}

	// Verify all tracked keys resolve accurately including tombstone & release overrides,
	// both before and after simulated power loss + reopen.
	verifyLookups := func(st *auxSpillStore) {
		t.Helper()
		for i, wc := range idemChecks {
			got, ok, err := st.LookupIdem(wc.key, baseMS)
			if err != nil || !ok {
				t.Fatalf("LookupIdem[%d]: ok=%v err=%v", i, ok, err)
			}
			if got.RunID != wc.ent.RunID || got.IsTombstone != wc.tomb {
				t.Fatalf("LookupIdem[%d]: got %+v, want RunID=%s IsTombstone=%v", i, got, wc.ent.RunID, wc.tomb)
			}
		}
		if _, ok, err := st.LookupClaim(releasedClaimKey, baseMS); err != nil || ok {
			t.Fatalf("released claim should not be active: ok=%v err=%v", ok, err)
		}
		gotCl, ok, err := st.LookupClaim(activeClaimKey, baseMS)
		if err != nil || !ok || gotCl.Token != activeClaimToken {
			t.Fatalf("active claim lookup: got=(%+v, %v, %v), want token=%d", gotCl, ok, err, activeClaimToken)
		}
	}

	verifyLookups(store)
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	simFS.Crash(sim.PowerLossReorderSubset)
	store2, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("reopen openAuxSpillStore: %v", err)
	}
	defer func() { _ = store2.Close() }()

	if st := store2.Stats(); st.IdemSegments > auxSpillMaxSegments || st.ClaimSegments > auxSpillMaxSegments {
		t.Fatalf("reopened segment counts exceed cap: %+v", st)
	}
	verifyLookups(store2)
}

// TestAuxSpillOpenReadsOnlyHeaderAndTrailer checks that open reads the header
// page and the trailer of each segment and never reads an entry page.
// lookups after reopen must return the same results as before.
func TestAuxSpillOpenReadsOnlyHeaderAndTrailer(t *testing.T) {
	rng := sim.NewRand(9400)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	// 30 idem spills in one expiry hour cause one compaction.  the reopened
	// store then has a compacted segment and a plain spill segment.
	expMS := baseMS + 2*auxSpillHourBucketMS
	var idemKeys, claimKeys [][16]byte
	for s := 0; s < auxSpillMaxSegments+2; s++ {
		batch := make([]spilledIdemEntry, 300)
		for i := range batch {
			batch[i] = spilledIdemEntry{
				Key:         makeRandomDigest(rng),
				RunID:       rng.NewULID(uint64(baseMS + int64(s*1000+i))),
				ExpiresAtMS: expMS + int64(i),
				IsTombstone: i%5 == 0,
			}
			idemKeys = append(idemKeys, batch[i].Key)
		}
		if err := store.SpillIdem(batch); err != nil {
			t.Fatalf("SpillIdem %d: %v", s, err)
		}
	}
	var maxToken uint64
	for s := 0; s < 4; s++ {
		batch := make([]spilledClaimEntry, 3000)
		for i := range batch {
			batch[i] = spilledClaimEntry{
				Key:         makeRandomDigest(rng),
				Token:       uint64(s*10_000 + i + 1),
				ExpiresAtMS: expMS,
				IsReleased:  i%7 == 0,
			}
			claimKeys = append(claimKeys, batch[i].Key)
			maxToken = max(maxToken, batch[i].Token)
		}
		if err := store.SpillClaims(batch); err != nil {
			t.Fatalf("SpillClaims %d: %v", s, err)
		}
	}
	if n := store.Stats().IdemSegments; n != 2 {
		t.Fatalf("IdemSegments = %d, want 2 after compaction", n)
	}
	for i := 0; i < 1000; i++ {
		idemKeys = append(idemKeys, makeRandomDigest(rng))
		claimKeys = append(claimKeys, makeRandomDigest(rng))
	}

	type idemResult struct {
		ent spilledIdemEntry
		ok  bool
	}
	type claimResult struct {
		ent spilledClaimEntry
		ok  bool
	}
	lookupAll := func(st *auxSpillStore) ([]idemResult, []claimResult) {
		t.Helper()
		idem := make([]idemResult, len(idemKeys))
		for i, k := range idemKeys {
			ent, ok, err := st.LookupIdem(k, baseMS)
			if err != nil {
				t.Fatalf("LookupIdem[%d]: %v", i, err)
			}
			idem[i] = idemResult{
				ent: ent,
				ok:  ok,
			}
		}
		claims := make([]claimResult, len(claimKeys))
		for i, k := range claimKeys {
			ent, ok, err := st.LookupClaim(k, baseMS)
			if err != nil {
				t.Fatalf("LookupClaim[%d]: %v", i, err)
			}
			claims[i] = claimResult{
				ent: ent,
				ok:  ok,
			}
		}
		return idem, claims
	}
	wantIdem, wantClaims := lookupAll(store)

	// record the entry page span of each segment file, and the bytes outside
	// it, which are the header page and the trailer.
	type span struct {
		lo int64
		hi int64
	}
	dataSpans := make(map[string]span)
	var wantOpenBytes, dataBytes int64
	store.mu.RLock()
	for _, seg := range append(append([]*auxSpillSegment(nil), store.idemSegs...), store.claimSegs...) {
		sp := span{
			lo: auxSpillPageSize,
			hi: int64(1+seg.dataPageCount) * auxSpillPageSize,
		}
		dataSpans[seg.name] = sp
		dataBytes += sp.hi - sp.lo
		wantOpenBytes += seg.diskBytes - (sp.hi - sp.lo)
	}
	store.mu.RUnlock()
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var opening atomic.Bool
	var openBytes, dataPageReads atomic.Int64
	countingFS := &hookPreadFS{
		FileStore: simFS,
		onPread: func(name string, off int64, size int) {
			if !opening.Load() {
				return
			}
			openBytes.Add(int64(size))
			if sp, ok := dataSpans[name]; ok && off < sp.hi && off+int64(size) > sp.lo {
				dataPageReads.Add(1)
			}
		},
	}
	opening.Store(true)
	reopened, err := openAuxSpillStore(countingFS, clock)
	opening.Store(false)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if n := dataPageReads.Load(); n != 0 {
		t.Fatalf("open issued %d reads of entry pages, want 0", n)
	}
	if got := openBytes.Load(); got != wantOpenBytes {
		t.Fatalf("open read %d bytes, want %d (header page plus trailer of each segment)", got, wantOpenBytes)
	}
	if got := openBytes.Load(); got*10 > dataBytes {
		t.Fatalf("open read %d bytes, want far below %d bytes of entry pages", got, dataBytes)
	}

	gotIdem, gotClaims := lookupAll(reopened)
	for i := range wantIdem {
		if gotIdem[i] != wantIdem[i] {
			t.Fatalf("LookupIdem[%d] after reopen = %+v, want %+v", i, gotIdem[i], wantIdem[i])
		}
	}
	for i := range wantClaims {
		if gotClaims[i] != wantClaims[i] {
			t.Fatalf("LookupClaim[%d] after reopen = %+v, want %+v", i, gotClaims[i], wantClaims[i])
		}
	}
	if got := reopened.MaxClaimToken(); got != maxToken {
		t.Fatalf("MaxClaimToken after reopen = %d, want %d", got, maxToken)
	}
}

// TestAuxSpillPageCRCDetectsBitFlip flips one bit in an entry page and checks
// that lookups and compaction return ErrCorruptAuxSpill instead of a wrong
// answer.
func TestAuxSpillPageCRCDetectsBitFlip(t *testing.T) {
	rng := sim.NewRand(9500)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	expMS := baseMS + 2*auxSpillHourBucketMS
	idem := make([]spilledIdemEntry, 200)
	claims := make([]spilledClaimEntry, 200)
	for i := range idem {
		idem[i] = spilledIdemEntry{
			Key:         makeRandomDigest(rng),
			RunID:       rng.NewULID(uint64(baseMS + int64(i))),
			ExpiresAtMS: expMS,
		}
		claims[i] = spilledClaimEntry{
			Key:         makeRandomDigest(rng),
			Token:       uint64(i + 1),
			ExpiresAtMS: expMS,
		}
	}
	if err := store.SpillIdem(idem); err != nil {
		t.Fatalf("SpillIdem: %v", err)
	}
	if err := store.SpillClaims(claims); err != nil {
		t.Fatalf("SpillClaims: %v", err)
	}
	sortedIdem := dedupeAndSortIdem(idem)
	sortedClaims := dedupeAndSortClaims(claims)
	idemName := auxSpillSegFileName(auxSpillKindIdem, 1, false)
	claimName := auxSpillSegFileName(auxSpillKindClaim, 2, false)

	// entryOff returns the file offset of the sorted entry at index i.
	entryOff := func(i int) int64 {
		return int64(1+i/auxSpillEntriesPerPage)*auxSpillPageSize + int64(i%auxSpillEntriesPerPage)*auxSpillEntrySize
	}
	lookupIdem := func(i int) func() (bool, error) {
		return func() (bool, error) {
			got, ok, err := store.LookupIdem(sortedIdem[i].Key, baseMS)
			return ok && got == sortedIdem[i], err
		}
	}
	lookupClaim := func(i int) func() (bool, error) {
		return func() (bool, error) {
			got, ok, err := store.LookupClaim(sortedClaims[i].Key, baseMS)
			return ok && got == sortedClaims[i], err
		}
	}

	cases := []struct {
		name   string
		file   string
		off    int64
		lookup func() (bool, error)
	}{
		{
			name:   "idem run id",
			file:   idemName,
			off:    entryOff(100) + 16,
			lookup: lookupIdem(100),
		},
		{
			name:   "idem key",
			file:   idemName,
			off:    entryOff(120) + 3,
			lookup: lookupIdem(120),
		},
		{
			name:   "claim token",
			file:   claimName,
			off:    entryOff(30) + 16,
			lookup: lookupClaim(30),
		},
	}
	for _, tc := range cases {
		simFS.InjectBitRot(tc.file, tc.off, 0x01)
		if match, err := tc.lookup(); !errors.Is(err, ErrCorruptAuxSpill) {
			t.Fatalf("%s: lookup on flipped page = (match %v, err %v), want ErrCorruptAuxSpill", tc.name, match, err)
		}
		simFS.ClearBitRot(tc.file)
		if match, err := tc.lookup(); err != nil || !match {
			t.Fatalf("%s: lookup after clear = (match %v, err %v), want exact match", tc.name, match, err)
		}
	}

	// a flipped page does not affect lookups on the other pages.
	simFS.InjectBitRot(idemName, entryOff(100)+16, 0x01)
	if match, err := lookupIdem(10)(); err != nil || !match {
		t.Fatalf("lookup on clean page 0 = (match %v, err %v), want exact match", match, err)
	}

	// compaction reads every page of segment 1 and must stop on the flipped
	// page.  the 28th extra segment takes the count over auxSpillMaxSegments.
	var spillErr error
	for s := 0; s < auxSpillMaxSegments && spillErr == nil; s++ {
		spillErr = store.SpillIdem([]spilledIdemEntry{
			{
				Key:         makeRandomDigest(rng),
				RunID:       rng.NewULID(uint64(baseMS + 1000 + int64(s))),
				ExpiresAtMS: expMS,
			},
		})
	}
	if !errors.Is(spillErr, ErrCorruptAuxSpill) {
		t.Fatalf("compaction over a flipped page = %v, want ErrCorruptAuxSpill", spillErr)
	}
}

// TestAuxSpillIdemCompactionNewerRunWinsOverOlderTombstone verifies that
// prefix compaction preserves a newer live entry for R2 over an older
// tombstone for R1 on the same idempotency key (matching newest-to-oldest
// LookupIdem precedence), while still keeping same-RunID tombstone precedence.
func TestAuxSpillIdemCompactionNewerRunWinsOverOlderTombstone(t *testing.T) {
	rng := sim.NewRand(9601)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	store, err := openAuxSpillStore(sim.NewSimFS(rng), clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	k := makeRandomDigest(rng)
	r1 := rng.NewULID(uint64(baseMS))
	r2 := rng.NewULID(uint64(baseMS + 10_000))
	expMS := baseMS + 2*auxSpillHourBucketMS

	// Segment 1 (older): tombstone for R1.
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: k, RunID: r1, ExpiresAtMS: expMS, IsTombstone: true},
	}); err != nil {
		t.Fatalf("SpillIdem(older R1 tombstone): %v", err)
	}
	// Segment 2 (newer): live entry for R2 on the same key.
	if err := store.SpillIdem([]spilledIdemEntry{
		{Key: k, RunID: r2, ExpiresAtMS: expMS, IsTombstone: false},
	}); err != nil {
		t.Fatalf("SpillIdem(newer R2 live): %v", err)
	}

	got, ok, err := store.LookupIdem(k, baseMS)
	if err != nil || !ok || got.IsTombstone || got.RunID != r2 {
		t.Fatalf("before compaction LookupIdem = (%+v, %v, %v), want live R2 (%s)", got, ok, err, r2)
	}

	// Spill enough additional segments in the same hour bucket to trigger compaction
	// across segments 1 and 2.
	for s := 0; s < auxSpillMaxSegments; s++ {
		if err := store.SpillIdem([]spilledIdemEntry{
			{
				Key:         makeRandomDigest(rng),
				RunID:       rng.NewULID(uint64(baseMS + 20_000 + int64(s))),
				ExpiresAtMS: expMS,
			},
		}); err != nil {
			t.Fatalf("SpillIdem filler %d: %v", s, err)
		}
	}

	got, ok, err = store.LookupIdem(k, baseMS)
	if err != nil || !ok || got.IsTombstone || got.RunID != r2 {
		t.Fatalf("after compaction LookupIdem = (%+v, %v, %v), want live R2 (%s)", got, ok, err, r2)
	}
}

// TestAuxSpillIdemWatermarkPreservedAcrossCompactionAndReopen verifies that
// SpillWatermarkExpMS never regresses on lower or zero watermarks, survives
// automatic prefix compaction, survives pruning of the older segment that
// originally recorded the max watermark, survives reopen, and rejects negative
// watermark values in decodeAuxSpillHeader.
func TestAuxSpillIdemWatermarkPreservedAcrossCompactionAndReopen(t *testing.T) {
	rng := sim.NewRand(9602)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}

	if got := store.IdemWatermarkExpMS(); got != 0 {
		t.Fatalf("initial IdemWatermarkExpMS = %d, want 0", got)
	}

	wm1 := baseMS + 100_000
	wmLow := baseMS + 50_000
	wmMax := baseMS + 500_000

	// Segment 1: sets watermark to wm1 in an early-expiring bucket.
	earlyExp := baseMS + 10_000
	if err := store.SpillIdemWithWatermark([]spilledIdemEntry{
		{Key: makeRandomDigest(rng), RunID: rng.NewULID(uint64(baseMS)), ExpiresAtMS: earlyExp},
	}, wm1); err != nil {
		t.Fatalf("SpillIdemWithWatermark(wm1): %v", err)
	}
	if got := store.IdemWatermarkExpMS(); got != wm1 {
		t.Fatalf("IdemWatermarkExpMS after wm1 = %d, want %d", got, wm1)
	}

	// Segment 2: lower watermark must not regress the durable watermark.
	if err := store.SpillIdemWithWatermark([]spilledIdemEntry{
		{Key: makeRandomDigest(rng), RunID: rng.NewULID(uint64(baseMS + 1)), ExpiresAtMS: earlyExp},
	}, wmLow); err != nil {
		t.Fatalf("SpillIdemWithWatermark(wmLow): %v", err)
	}
	if got := store.IdemWatermarkExpMS(); got != wm1 {
		t.Fatalf("IdemWatermarkExpMS regressed after wmLow: got %d, want %d", got, wm1)
	}

	// Segment 3: advances watermark to wmMax in the early-expiring bucket.
	if err := store.SpillIdemWithWatermark([]spilledIdemEntry{
		{Key: makeRandomDigest(rng), RunID: rng.NewULID(uint64(baseMS + 2)), ExpiresAtMS: earlyExp},
	}, wmMax); err != nil {
		t.Fatalf("SpillIdemWithWatermark(wmMax): %v", err)
	}
	if got := store.IdemWatermarkExpMS(); got != wmMax {
		t.Fatalf("IdemWatermarkExpMS after wmMax = %d, want %d", got, wmMax)
	}

	// Spill enough segments with plain SpillIdem (watermark 0) in a later expiry
	// bucket to trigger automatic prefix compaction.
	laterExp := baseMS + 2*auxSpillHourBucketMS
	for s := 0; s < auxSpillMaxSegments+2; s++ {
		if err := store.SpillIdem([]spilledIdemEntry{
			{
				Key:         makeRandomDigest(rng),
				RunID:       rng.NewULID(uint64(baseMS + 100 + int64(s))),
				ExpiresAtMS: laterExp,
			},
		}); err != nil {
			t.Fatalf("SpillIdem filler %d: %v", s, err)
		}
	}
	if st := store.Stats(); st.IdemSegments > auxSpillMaxSegments {
		t.Fatalf("IdemSegments = %d > cap %d after compaction", st.IdemSegments, auxSpillMaxSegments)
	}
	if got := store.IdemWatermarkExpMS(); got != wmMax {
		t.Fatalf("IdemWatermarkExpMS after compaction = %d, want %d", got, wmMax)
	}

	// Prune the early-expiring segments (including segment 3 that originally
	// recorded wmMax); newer compacted segments must preserve wmMax on disk.
	pruned, err := store.PruneExpired(earlyExp + 1)
	if err != nil || pruned == 0 {
		t.Fatalf("PruneExpired(earlyExp+1) = (%d, %v), want > 0 pruned", pruned, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	clock.Advance(20 * time.Second)
	reopened, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("reopen openAuxSpillStore: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if got := reopened.IdemWatermarkExpMS(); got != wmMax {
		t.Fatalf("reopened IdemWatermarkExpMS = %d, want %d", got, wmMax)
	}

	// Negative SpillWatermarkExpMS in a header page must be rejected as corrupt.
	var badPage [auxSpillPageSize]byte
	encodeAuxSpillHeader(&badPage, auxSpillHeader{
		Kind:                auxSpillKindIdem,
		SegID:               1,
		EntryCount:          1,
		DataPageCount:       1,
		MinExpiresAtMS:      baseMS,
		MaxExpiresAtMS:      laterExp,
		SpillWatermarkExpMS: -1,
	})
	if _, err := decodeAuxSpillHeader(badPage[:], auxSpillKindIdem, 1, auxSpillFileSize(1, 1), "bad.seg"); !errors.Is(err, ErrCorruptAuxSpill) {
		t.Fatalf("decodeAuxSpillHeader(negative watermark) = %v, want ErrCorruptAuxSpill", err)
	}
}

func TestAuxSpillLookupClaimIgnoresStaleReleaseToken(t *testing.T) {
	rng := sim.NewRand(9601)
	baseMS := int64(1_700_000_000_000)
	expMS := baseMS + 3_600_000
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	store, err := openAuxSpillStore(sim.NewSimFS(rng), clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	k1 := makeRandomDigest(rng)
	k2 := makeRandomDigest(rng)

	// Seg 1: older live claims with token 10.
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: k1, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
		{Key: k2, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
	}); err != nil {
		t.Fatalf("SpillClaims seg 1: %v", err)
	}
	// Seg 2: newer live claim on k1 with higher token 20.
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: k1, Token: 20, ExpiresAtMS: expMS + 1000, IsReleased: false},
	}); err != nil {
		t.Fatalf("SpillClaims seg 2: %v", err)
	}
	// Seg 3: stale release override for older token 10 on both k1 and k2.
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: k1, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
		{Key: k2, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
	}); err != nil {
		t.Fatalf("SpillClaims seg 3: %v", err)
	}

	// k1's newer token 20 MUST remain active despite the newer stale release for token 10.
	got1, found1, err := store.LookupClaim(k1, baseMS)
	if err != nil || !found1 || got1.Token != 20 {
		t.Fatalf("LookupClaim(k1) = (%+v, %v, %v), want active Token=20", got1, found1, err)
	}
	// k2 only had token 10, so the release for token 10 MUST cancel it.
	if got2, found2, err := store.LookupClaim(k2, baseMS); err != nil || found2 {
		t.Fatalf("LookupClaim(k2) = (%+v, %v, %v), want not found", got2, found2, err)
	}
}

func TestAuxSpillPartialCompactionPreservesOlderTokenRelease(t *testing.T) {
	t.Run("direct_partial_compaction", func(t *testing.T) {
		rng := sim.NewRand(9701)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		k := makeRandomDigest(rng)

		// Segment 1 (uncompacted older segment): active T1=10.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 1: %v", err)
		}
		// Segment 2: active T2=20.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 20, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 2: %v", err)
		}
		// Segment 3: release tombstone for older token T1=10.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims seg 3: %v", err)
		}

		// Compact only Segments 2 & 3, leaving Segment 1 uncompacted.
		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
		store.writeMu.Unlock()
		if err != nil {
			t.Fatalf("compactPrefixWriteLocked(2): %v", err)
		}
		if st := store.Stats(); st.ClaimSegments != 2 {
			t.Fatalf("ClaimSegments after partial compaction = %d, want 2", st.ClaimSegments)
		}

		// Before releasing T2, T2 must remain active.
		got, found, err := store.LookupClaim(k, baseMS)
		if err != nil || !found || got.Token != 20 {
			t.Fatalf("LookupClaim before releasing T2 = (%+v, %v, %v), want Token=20", got, found, err)
		}

		// Release T2 in Segment 4: T1 in Segment 1 must NOT be resurrected.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 20, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims release T2: %v", err)
		}
		if got, found, err := store.LookupClaim(k, baseMS); err != nil || found {
			t.Fatalf("LookupClaim after releasing T2 = (%+v, %v, %v), want not found (must not resurrect T1)", got, found, err)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if got, found, err := reopened.LookupClaim(k, baseMS); err != nil || found {
			t.Fatalf("LookupClaim after reopen = (%+v, %v, %v), want not found", got, found, err)
		}
	})

	t.Run("automatic_prefix_compaction", func(t *testing.T) {
		rng := sim.NewRand(9702)
		baseMS := int64(1_700_000_000_000)
		expHour1 := baseMS + auxSpillHourBucketMS + 60_000
		expHour2 := baseMS + 2*auxSpillHourBucketMS + 60_000
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		k := makeRandomDigest(rng)

		// Segment 1 in hour bucket 1: active T1=10.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: expHour1, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 1: %v", err)
		}
		// Segment 2 in hour bucket 2: active T2=20.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 20, ExpiresAtMS: expHour2, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 2: %v", err)
		}
		// Segment 3 in hour bucket 2: release tombstone for T1=10.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: expHour2, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims seg 3: %v", err)
		}

		// Spill enough filler segments in hour bucket 2 to exceed auxSpillMaxSegments
		// and trigger automatic newest-prefix compaction of hour bucket 2 while
		// Segment 1 (hour bucket 1) stays uncompacted.
		for i := 0; i < auxSpillMaxSegments-2; i++ {
			if err := store.SpillClaims([]spilledClaimEntry{
				{
					Key:         makeRandomDigest(rng),
					Token:       uint64(100 + i),
					ExpiresAtMS: expHour2,
				},
			}); err != nil {
				t.Fatalf("SpillClaims filler %d: %v", i, err)
			}
		}
		if st := store.Stats(); st.ClaimSegments != 2 {
			t.Fatalf("ClaimSegments after automatic partial compaction = %d, want 2", st.ClaimSegments)
		}

		got, found, err := store.LookupClaim(k, baseMS)
		if err != nil || !found || got.Token != 20 {
			t.Fatalf("LookupClaim before releasing T2 = (%+v, %v, %v), want Token=20", got, found, err)
		}

		// Release T2: T1 in Segment 1 must NOT be resurrected.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 20, ExpiresAtMS: expHour2, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims release T2: %v", err)
		}
		if got, found, err := store.LookupClaim(k, baseMS); err != nil || found {
			t.Fatalf("LookupClaim after releasing T2 = (%+v, %v, %v), want not found", got, found, err)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		simFS.Crash(sim.PowerLossReorderSubset)
		reopened, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("reopen after crash: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if got, found, err := reopened.LookupClaim(k, baseMS); err != nil || found {
			t.Fatalf("LookupClaim after crash+reopen = (%+v, %v, %v), want not found", got, found, err)
		}
	})

	t.Run("t2_expires_does_not_resurrect_released_t1", func(t *testing.T) {
		rng := sim.NewRand(9703)
		baseMS := int64(1_700_000_000_000)
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}
		defer func() { _ = store.Close() }()

		k := makeRandomDigest(rng)
		// Seg 1: T1 active until +10s.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: baseMS + 10_000, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 1: %v", err)
		}
		// Seg 2: T2 active until +2s.
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 20, ExpiresAtMS: baseMS + 2_000, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 2: %v", err)
		}
		// Seg 3: T1 released (tombstone valid until +10s).
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: baseMS + 10_000, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims seg 3: %v", err)
		}

		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
		store.writeMu.Unlock()
		if err != nil {
			t.Fatalf("compactPrefixWriteLocked(2): %v", err)
		}

		// At +1s, T2 is still active.
		got, found, err := store.LookupClaim(k, baseMS+1_000)
		if err != nil || !found || got.Token != 20 {
			t.Fatalf("LookupClaim(+1s) = (%+v, %v, %v), want Token=20", got, found, err)
		}
		// At +3s, T2 has expired and T1 was released; LookupClaim must return not found.
		if got, found, err := store.LookupClaim(k, baseMS+3_000); err != nil || found {
			t.Fatalf("LookupClaim(+3s) = (%+v, %v, %v), want not found", got, found, err)
		}
	})
}

func TestAuxSpillFullCompactionDropsReleasedTokensAndPreservesActiveAcrossReopen(t *testing.T) {
	t.Run("direct_full_compaction_drops_released_and_preserves_max_token", func(t *testing.T) {
		rng := sim.NewRand(9704)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		kReleased := makeRandomDigest(rng)
		kActive := makeRandomDigest(rng)
		kHighReleased := makeRandomDigest(rng)

		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
			{Key: kActive, Token: 15, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 1: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 20, ExpiresAtMS: expMS, IsReleased: false},
			{Key: kHighReleased, Token: 100, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 2: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
			{Key: kReleased, Token: 20, ExpiresAtMS: expMS, IsReleased: true},
			{Key: kHighReleased, Token: 100, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims seg 3: %v", err)
		}

		// Full compaction of all 3 segments drops all released tokens cleanly.
		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 3, baseMS)
		store.writeMu.Unlock()
		if err != nil {
			t.Fatalf("compactPrefixWriteLocked(3): %v", err)
		}

		st := store.Stats()
		if st.ClaimSegments != 1 || st.ClaimEntries != 1 {
			t.Fatalf("Stats after full compaction = %+v, want 1 segment and 1 active entry", st)
		}

		verify := func(s *auxSpillStore, label string) {
			t.Helper()
			if got, found, err := s.LookupClaim(kReleased, baseMS); err != nil || found {
				t.Fatalf("%s LookupClaim(kReleased) = (%+v, %v, %v), want not found", label, got, found, err)
			}
			if got, found, err := s.LookupClaim(kHighReleased, baseMS); err != nil || found {
				t.Fatalf("%s LookupClaim(kHighReleased) = (%+v, %v, %v), want not found", label, got, found, err)
			}
			got, found, err := s.LookupClaim(kActive, baseMS)
			if err != nil || !found || got.Token != 15 || got.IsReleased {
				t.Fatalf("%s LookupClaim(kActive) = (%+v, %v, %v), want active Token=15", label, got, found, err)
			}
		}
		verify(store, "before reopen")

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		simFS.Crash(sim.PowerLossReorderSubset)
		reopened, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		verify(reopened, "after reopen")
		if got := reopened.MaxClaimToken(); got != 100 {
			t.Fatalf("MaxClaimToken after reopen = %d, want 100", got)
		}
	})

	t.Run("all_released_full_compaction_removes_all_segments", func(t *testing.T) {
		rng := sim.NewRand(9705)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		k := makeRandomDigest(rng)
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims active: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims release: %v", err)
		}

		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
		store.writeMu.Unlock()
		if err != nil {
			t.Fatalf("compactPrefixWriteLocked(2): %v", err)
		}

		if st := store.Stats(); st.ClaimSegments != 0 || st.ClaimEntries != 0 {
			t.Fatalf("Stats after all-released full compaction = %+v, want 0 segments / 0 entries", st)
		}
		if got, found, err := store.LookupClaim(k, baseMS); err != nil || found {
			t.Fatalf("LookupClaim after all-released full compaction = (%+v, %v, %v), want not found", got, found, err)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if st := reopened.Stats(); st.ClaimSegments != 0 || st.ClaimEntries != 0 {
			t.Fatalf("reopened Stats = %+v, want 0 segments / 0 entries", st)
		}
		if got, found, err := reopened.LookupClaim(k, baseMS); err != nil || found {
			t.Fatalf("reopened LookupClaim = (%+v, %v, %v), want not found", got, found, err)
		}
	})

	t.Run("automatic_full_compaction_same_hour_bucket", func(t *testing.T) {
		rng := sim.NewRand(9706)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS + 60_000
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		kReleased := makeRandomDigest(rng)
		kActive := makeRandomDigest(rng)

		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
			{Key: kActive, Token: 11, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 1: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 20, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 2: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
			{Key: kReleased, Token: 20, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims seg 3: %v", err)
		}

		const fillers = auxSpillMaxSegments - 2
		for i := 0; i < fillers; i++ {
			if err := store.SpillClaims([]spilledClaimEntry{
				{
					Key:         makeRandomDigest(rng),
					Token:       uint64(100 + i),
					ExpiresAtMS: expMS,
				},
			}); err != nil {
				t.Fatalf("SpillClaims filler %d: %v", i, err)
			}
		}

		// All 29 segments share one hour bucket, so automatic compaction merges
		// all of them into 1 segment and drops the 2 released entries on kReleased.
		wantEntries := int64(1 + fillers)
		if st := store.Stats(); st.ClaimSegments != 1 || st.ClaimEntries != wantEntries {
			t.Fatalf("Stats after automatic full compaction = %+v, want 1 segment / %d entries", st, wantEntries)
		}
		if got, found, err := store.LookupClaim(kReleased, baseMS); err != nil || found {
			t.Fatalf("LookupClaim(kReleased) = (%+v, %v, %v), want not found", got, found, err)
		}
		if got, found, err := store.LookupClaim(kActive, baseMS); err != nil || !found || got.Token != 11 {
			t.Fatalf("LookupClaim(kActive) = (%+v, %v, %v), want Token=11", got, found, err)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if got, found, err := reopened.LookupClaim(kReleased, baseMS); err != nil || found {
			t.Fatalf("reopened LookupClaim(kReleased) = (%+v, %v, %v), want not found", got, found, err)
		}
		if got, found, err := reopened.LookupClaim(kActive, baseMS); err != nil || !found || got.Token != 11 {
			t.Fatalf("reopened LookupClaim(kActive) = (%+v, %v, %v), want Token=11", got, found, err)
		}
	})
}

func TestAuxSpillClaimMultiTokenPageBoundaryAndDeterminism(t *testing.T) {
	rng := sim.NewRand(9707)
	baseMS := int64(1_700_000_000_000)
	expMS := baseMS + 2*auxSpillHourBucketMS
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	simFS := sim.NewSimFS(rng)
	simFS.SetRequireAlignedIO(4096)

	store, err := openAuxSpillStore(simFS, clock)
	if err != nil {
		t.Fatalf("openAuxSpillStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Build 84 keys strictly smaller than targetKey so targetKey's entries span
	// the boundary between page 0 (slot 84) and page 1 (slots 0 and 1).
	var targetKey [16]byte
	targetKey[0] = 0x80

	// Segment 1 (older): active T1=10 and T2=20 on targetKey.
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: targetKey, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
		{Key: targetKey, Token: 20, ExpiresAtMS: expMS, IsReleased: false},
	}); err != nil {
		t.Fatalf("SpillClaims seg 1: %v", err)
	}

	// Segment 2: 84 smaller keys + (targetKey, T3=30, active) at page 0 slot 84
	// + (targetKey, T2=20, released) at page 1 slot 0
	// + (targetKey, T1=10, released) at page 1 slot 1.
	batch := make([]spilledClaimEntry, 0, auxSpillEntriesPerPage+2)
	for i := 0; i < auxSpillEntriesPerPage-1; i++ {
		var k [16]byte
		k[0] = 0x10
		k[15] = byte(i)
		batch = append(batch, spilledClaimEntry{
			Key:         k,
			Token:       uint64(1000 + i),
			ExpiresAtMS: expMS,
		})
	}
	batch = append(batch,
		spilledClaimEntry{Key: targetKey, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
		spilledClaimEntry{Key: targetKey, Token: 20, ExpiresAtMS: expMS, IsReleased: true},
		spilledClaimEntry{Key: targetKey, Token: 30, ExpiresAtMS: expMS, IsReleased: false},
	)
	if err := store.SpillClaims(batch); err != nil {
		t.Fatalf("SpillClaims seg 2: %v", err)
	}

	// Confirm the entries actually straddle the page 0 -> page 1 boundary.
	store.mu.RLock()
	seg2 := store.claimSegs[0]
	if seg2.dataPageCount != 2 || seg2.fenceKeys[1] != targetKey {
		store.mu.RUnlock()
		t.Fatalf("expected seg2 to span 2 pages with fenceKeys[1]==targetKey, got dataPageCount=%d fenceKeys=%x",
			seg2.dataPageCount, seg2.fenceKeys)
	}
	store.mu.RUnlock()

	// Before releasing T3: T3=30 on page 0 slot 84 must be found.
	got, found, err := store.LookupClaim(targetKey, baseMS)
	if err != nil || !found || got.Token != 30 {
		t.Fatalf("LookupClaim(targetKey) before releasing T3 = (%+v, %v, %v), want Token=30", got, found, err)
	}

	// Release T3 in Segment 3: LookupClaim must scan both page 0 and page 1 of
	// Segment 2, pick up the T2 & T1 release tombstones on page 1, and NOT
	// resurrect T1 or T2 from Segment 1.
	if err := store.SpillClaims([]spilledClaimEntry{
		{Key: targetKey, Token: 30, ExpiresAtMS: expMS, IsReleased: true},
	}); err != nil {
		t.Fatalf("SpillClaims release T3: %v", err)
	}
	if got, found, err := store.LookupClaim(targetKey, baseMS); err != nil || found {
		t.Fatalf("LookupClaim(targetKey) after releasing T3 = (%+v, %v, %v), want not found", got, found, err)
	}

	// Determinism check: dedupeAndSortClaims must return identical order for
	// distinct (Key, Token) entries regardless of input order.
	kA := [16]byte{0x01}
	kB := [16]byte{0x02}
	in1 := []spilledClaimEntry{
		{Key: kB, Token: 5, ExpiresAtMS: expMS, IsReleased: true},
		{Key: kA, Token: 1, ExpiresAtMS: expMS, IsReleased: false},
		{Key: kA, Token: 9, ExpiresAtMS: expMS, IsReleased: true},
		{Key: kB, Token: 8, ExpiresAtMS: expMS, IsReleased: false},
	}
	in2 := []spilledClaimEntry{in1[3], in1[2], in1[0], in1[1]}
	out1 := dedupeAndSortClaims(in1)
	out2 := dedupeAndSortClaims(in2)
	if len(out1) != len(out2) || len(out1) != 4 {
		t.Fatalf("dedupeAndSortClaims len mismatch: %d vs %d", len(out1), len(out2))
	}
	for i := range out1 {
		if out1[i] != out2[i] {
			t.Fatalf("dedupeAndSortClaims nondeterministic at [%d]: %+v vs %+v", i, out1[i], out2[i])
		}
	}
	if out1[0].Key != kA || out1[0].Token != 9 || out1[1].Key != kA || out1[1].Token != 1 ||
		out1[2].Key != kB || out1[2].Token != 8 || out1[3].Key != kB || out1[3].Token != 5 {
		t.Fatalf("unexpected dedupeAndSortClaims order: %+v", out1)
	}
}

type hookSyncRemoveFS struct {
	sys.FileStore
	onRemove  func(name string) error
	onSyncDir func() error
}

func (f *hookSyncRemoveFS) Remove(name string) error {
	if f.onRemove != nil {
		if err := f.onRemove(name); err != nil {
			return err
		}
	}
	return f.FileStore.Remove(name)
}

func (f *hookSyncRemoveFS) SyncDir() error {
	if f.onSyncDir != nil {
		if err := f.onSyncDir(); err != nil {
			return err
		}
	}
	return f.FileStore.SyncDir()
}

func TestAuxSpillPinSegmentsDoesNotBlockSpillPruneOrClose(t *testing.T) {
	t.Run("spills_past_max_segments_and_prune_nonblocking", func(t *testing.T) {
		rng := sim.NewRand(9801)
		baseMS := int64(1_700_000_000_000)
		expShort := baseMS + 1000
		expLong := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		// Fill up to auxSpillMaxSegments claim segments plus 1 idem segment.
		for i := 0; i < auxSpillMaxSegments; i++ {
			if err := store.SpillClaims([]spilledClaimEntry{
				{Key: makeRandomDigest(rng), Token: uint64(i + 1), ExpiresAtMS: expShort},
			}); err != nil {
				t.Fatalf("SpillClaims %d: %v", i, err)
			}
		}
		if err := store.SpillIdem([]spilledIdemEntry{
			{Key: makeRandomDigest(rng), RunID: rng.NewULID(uint64(baseMS)), ExpiresAtMS: expShort},
		}); err != nil {
			t.Fatalf("SpillIdem: %v", err)
		}

		pinned, unpin, err := store.PinSegments()
		if err != nil {
			t.Fatalf("PinSegments: %v", err)
		}
		if len(pinned) != auxSpillMaxSegments+1 {
			t.Fatalf("len(pinned) = %d, want %d", len(pinned), auxSpillMaxSegments+1)
		}

		// PruneExpired must not block on pinned expired segments.
		pruneDone := make(chan error, 1)
		go func() {
			removed, pErr := store.PruneExpired(expShort + 1000)
			if pErr != nil {
				pruneDone <- pErr
				return
			}
			if removed != 0 {
				pruneDone <- fmt.Errorf("PruneExpired removed %d while pinned, want 0", removed)
				return
			}
			pruneDone <- nil
		}()
		select {
		case pErr := <-pruneDone:
			if pErr != nil {
				t.Fatalf("PruneExpired while pinned: %v", pErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("PruneExpired blocked while PinSegments held")
		}

		// SpillClaims past auxSpillMaxSegments must not block while pinned.
		var newKeys [3][16]byte
		spillDone := make(chan error, 1)
		go func() {
			for i := range newKeys {
				newKeys[i] = makeRandomDigest(rng)
				if sErr := store.SpillClaims([]spilledClaimEntry{
					{Key: newKeys[i], Token: uint64(1000 + i), ExpiresAtMS: expLong},
				}); sErr != nil {
					spillDone <- sErr
					return
				}
			}
			spillDone <- nil
		}()
		select {
		case sErr := <-spillDone:
			if sErr != nil {
				t.Fatalf("SpillClaims while pinned: %v", sErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("SpillClaims blocked while PinSegments held")
		}

		// An unpinned expired segment added later is still pruned without blocking.
		if err := store.SpillIdem([]spilledIdemEntry{
			{Key: makeRandomDigest(rng), RunID: rng.NewULID(uint64(baseMS + 1)), ExpiresAtMS: expShort},
		}); err != nil {
			t.Fatalf("SpillIdem unpinned expired: %v", err)
		}
		removed, err := store.PruneExpired(expShort + 1000)
		if err != nil || removed != 1 {
			t.Fatalf("PruneExpired(mixed) = (%d, %v), want (1, nil)", removed, err)
		}

		// Every pinned segment must still be readable via ReadSegmentChunk.
		var pageBuf [auxSpillPageSize]byte
		for _, info := range pinned {
			n, rErr := store.ReadSegmentChunk(info.Filename, 0, pageBuf[:])
			if rErr != nil || n != auxSpillPageSize {
				t.Fatalf("ReadSegmentChunk(%s) = (%d, %v), want (%d, nil)", info.Filename, n, rErr, auxSpillPageSize)
			}
		}

		// Newly spilled claims are visible via LookupClaim.
		for i, k := range newKeys {
			got, found, lErr := store.LookupClaim(k, expShort+1000)
			if lErr != nil || !found || got.Token != uint64(1000+i) {
				t.Fatalf("LookupClaim(newKeys[%d]) = (%+v, %v, %v), want Token=%d", i, got, found, lErr, 1000+i)
			}
		}

		// Release snapshot pin (calling twice to check idempotency).
		unpin()
		unpin()

		// Now PruneExpired removes all previously pinned expired segments.
		removed, err = store.PruneExpired(expShort + 1000)
		if err != nil || removed != auxSpillMaxSegments+1 {
			t.Fatalf("PruneExpired after unpin = (%d, %v), want (%d, nil)", removed, err, auxSpillMaxSegments+1)
		}
		st := store.Stats()
		if st.IdemSegments != 0 || st.ClaimSegments != 1 {
			t.Fatalf("Stats after unpin+prune = %+v, want IdemSegments=0 ClaimSegments=1", st)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if open := simFS.Stats().OpenHandles; open != 0 {
			t.Fatalf("OpenHandles = %d, want 0", open)
		}
	})

	t.Run("concurrent_pin_during_compaction_aborts_cleanly", func(t *testing.T) {
		rng := sim.NewRand(9802)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		inCompactRead := make(chan struct{})
		resumeCompactRead := make(chan struct{})
		var armed atomic.Bool
		wrappedFS := &hookPreadFS{
			FileStore: simFS,
			onPread: func(string, int64, int) {
				if armed.CompareAndSwap(true, false) {
					close(inCompactRead)
					<-resumeCompactRead
				}
			},
		}

		store, err := openAuxSpillStore(wrappedFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		k1 := makeRandomDigest(rng)
		k2 := makeRandomDigest(rng)
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k1, Token: 10, ExpiresAtMS: expMS},
		}); err != nil {
			t.Fatalf("SpillClaims 1: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k2, Token: 20, ExpiresAtMS: expMS},
		}); err != nil {
			t.Fatalf("SpillClaims 2: %v", err)
		}

		armed.Store(true)
		compactDone := make(chan error, 1)
		go func() {
			store.writeMu.Lock()
			cErr := store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
			store.writeMu.Unlock()
			compactDone <- cErr
		}()

		<-inCompactRead

		// Pin segments after compaction started reading targets.
		pinned, unpin, err := store.PinSegments()
		if err != nil {
			t.Fatalf("PinSegments: %v", err)
		}
		if len(pinned) != 2 {
			t.Fatalf("len(pinned) = %d, want 2", len(pinned))
		}

		close(resumeCompactRead)

		select {
		case cErr := <-compactDone:
			if cErr != nil {
				t.Fatalf("compactPrefixWriteLocked: %v", cErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("compactPrefixWriteLocked blocked on concurrent PinSegments")
		}

		// Both pinned segments must still exist and be readable, with no orphan compacted file.
		if st := store.Stats(); st.ClaimSegments != 2 {
			t.Fatalf("ClaimSegments = %d, want 2", st.ClaimSegments)
		}
		names, err := simFS.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		segCount := 0
		for _, name := range names {
			if _, _, ok := parseAuxSpillSegName(name); ok {
				segCount++
			}
		}
		if segCount != 2 {
			t.Fatalf("on-disk seg files = %d (%v), want 2", segCount, names)
		}
		var pageBuf [auxSpillPageSize]byte
		for _, info := range pinned {
			if n, rErr := store.ReadSegmentChunk(info.Filename, 0, pageBuf[:]); rErr != nil || n != auxSpillPageSize {
				t.Fatalf("ReadSegmentChunk(%s) = (%d, %v), want (%d, nil)", info.Filename, n, rErr, auxSpillPageSize)
			}
		}

		unpin()

		// Once unpinned, compaction completes cleanly.
		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
		store.writeMu.Unlock()
		if err != nil {
			t.Fatalf("compactPrefixWriteLocked after unpin: %v", err)
		}
		if st := store.Stats(); st.ClaimSegments != 1 {
			t.Fatalf("ClaimSegments after unpin compaction = %d, want 1", st.ClaimSegments)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if open := simFS.Stats().OpenHandles; open != 0 {
			t.Fatalf("OpenHandles = %d, want 0", open)
		}
	})

	t.Run("close_while_pinned_does_not_deadlock", func(t *testing.T) {
		rng := sim.NewRand(9803)
		baseMS := int64(1_700_000_000_000)
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: makeRandomDigest(rng), Token: 1, ExpiresAtMS: baseMS + 1000},
		}); err != nil {
			t.Fatalf("SpillClaims: %v", err)
		}

		_, unpin, err := store.PinSegments()
		if err != nil {
			t.Fatalf("PinSegments: %v", err)
		}

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- store.Close()
		}()
		select {
		case cErr := <-closeDone:
			if cErr != nil {
				t.Fatalf("Close: %v", cErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Close deadlocked while PinSegments was held")
		}

		unpin()
		if open := simFS.Stats().OpenHandles; open != 0 {
			t.Fatalf("OpenHandles = %d, want 0", open)
		}
	})
}

func TestAuxSpillFullCompactionSyncDirErrorStopsBeforeUnlinkingNewerTombstones(t *testing.T) {
	t.Run("intermediate_syncdir_error_preserves_newer_tombstone_with_new_seg", func(t *testing.T) {
		rng := sim.NewRand(9811)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		var (
			failOnSyncCall atomic.Int32
			syncCalls      atomic.Int32
			removedMu      sync.Mutex
			removedNames   []string
		)
		wrappedFS := &hookSyncRemoveFS{
			FileStore: simFS,
			onRemove: func(name string) error {
				removedMu.Lock()
				removedNames = append(removedNames, name)
				removedMu.Unlock()
				return nil
			},
			onSyncDir: func() error {
				n := syncCalls.Add(1)
				if target := failOnSyncCall.Load(); target > 0 && n == target {
					return sim.ErrInjectedIO
				}
				return nil
			},
		}

		store, err := openAuxSpillStore(wrappedFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		kReleased := makeRandomDigest(rng)
		kActive := makeRandomDigest(rng)
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
			{Key: kActive, Token: 15, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 1: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims seg 2: %v", err)
		}

		seg1Name := auxSpillSegFileName(auxSpillKindClaim, 1, false)
		seg2Name := auxSpillSegFileName(auxSpillKindClaim, 2, false)

		// Reset tracking right before full compaction:
		// SyncDir #1 is writeSegment's commit of the merged segment;
		// SyncDir #2 is the barrier immediately after unlinking seg 1 (before seg 2).
		removedMu.Lock()
		removedNames = nil
		removedMu.Unlock()
		syncCalls.Store(0)
		failOnSyncCall.Store(2)

		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
		store.writeMu.Unlock()
		if !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("compactPrefixWriteLocked err = %v, want ErrInjectedIO", err)
		}

		// Must have attempted to remove seg 1, stopped on SyncDir error, and NOT removed seg 2.
		removedMu.Lock()
		gotRemoved := append([]string(nil), removedNames...)
		removedMu.Unlock()
		if len(gotRemoved) != 1 || gotRemoved[0] != seg1Name {
			t.Fatalf("removed files = %v, want only [%s]", gotRemoved, seg1Name)
		}

		names, err := simFS.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		foundSeg2 := false
		for _, name := range names {
			if name == seg2Name {
				foundSeg2 = true
			}
		}
		if !foundSeg2 {
			t.Fatalf("newer tombstone segment %s was unexpectedly unlinked; dir=%v", seg2Name, names)
		}

		failOnSyncCall.Store(0)
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Even after a power-loss reorder crash, seg 2 remains on disk so
		// kReleased cannot be resurrected while kActive stays intact.
		simFS.Crash(sim.PowerLossReorderSubset)
		reopened, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		if got, found, err := reopened.LookupClaim(kReleased, baseMS); err != nil || found {
			t.Fatalf("reopened LookupClaim(kReleased) = (%+v, %v, %v), want not found", got, found, err)
		}
		got, found, err := reopened.LookupClaim(kActive, baseMS)
		if err != nil || !found || got.Token != 15 {
			t.Fatalf("reopened LookupClaim(kActive) = (%+v, %v, %v), want Token=15", got, found, err)
		}
	})

	t.Run("intermediate_syncdir_error_all_released_preserves_newer_tombstone", func(t *testing.T) {
		rng := sim.NewRand(9812)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		var (
			failOnSyncCall atomic.Int32
			syncCalls      atomic.Int32
			removedMu      sync.Mutex
			removedNames   []string
		)
		wrappedFS := &hookSyncRemoveFS{
			FileStore: simFS,
			onRemove: func(name string) error {
				removedMu.Lock()
				removedNames = append(removedNames, name)
				removedMu.Unlock()
				return nil
			},
			onSyncDir: func() error {
				n := syncCalls.Add(1)
				if target := failOnSyncCall.Load(); target > 0 && n == target {
					return sim.ErrInjectedIO
				}
				return nil
			},
		}

		store, err := openAuxSpillStore(wrappedFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}

		kReleased := makeRandomDigest(rng)
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: false},
		}); err != nil {
			t.Fatalf("SpillClaims seg 1: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: kReleased, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims seg 2: %v", err)
		}

		seg1Name := auxSpillSegFileName(auxSpillKindClaim, 1, false)
		seg2Name := auxSpillSegFileName(auxSpillKindClaim, 2, false)

		// All entries are released so no new segment is written; SyncDir #1 is
		// the barrier immediately after unlinking seg 1.
		removedMu.Lock()
		removedNames = nil
		removedMu.Unlock()
		syncCalls.Store(0)
		failOnSyncCall.Store(1)

		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
		store.writeMu.Unlock()
		if !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("compactPrefixWriteLocked err = %v, want ErrInjectedIO", err)
		}

		removedMu.Lock()
		gotRemoved := append([]string(nil), removedNames...)
		removedMu.Unlock()
		if len(gotRemoved) != 1 || gotRemoved[0] != seg1Name {
			t.Fatalf("removed files = %v, want only [%s]", gotRemoved, seg1Name)
		}

		names, err := simFS.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		foundSeg2 := false
		for _, name := range names {
			if name == seg2Name {
				foundSeg2 = true
			}
		}
		if !foundSeg2 {
			t.Fatalf("newer tombstone segment %s was unexpectedly unlinked; dir=%v", seg2Name, names)
		}

		failOnSyncCall.Store(0)
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("final_syncdir_error_returned", func(t *testing.T) {
		rng := sim.NewRand(9813)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)
		simFS.SetRequireAlignedIO(4096)

		var (
			failOnSyncCall atomic.Int32
			syncCalls      atomic.Int32
		)
		wrappedFS := &hookSyncRemoveFS{
			FileStore: simFS,
			onSyncDir: func() error {
				n := syncCalls.Add(1)
				if target := failOnSyncCall.Load(); target > 0 && n == target {
					return sim.ErrInjectedIO
				}
				return nil
			},
		}

		store, err := openAuxSpillStore(wrappedFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}
		defer func() { _ = store.Close() }()

		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: makeRandomDigest(rng), Token: 1, ExpiresAtMS: expMS},
		}); err != nil {
			t.Fatalf("SpillClaims 1: %v", err)
		}
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: makeRandomDigest(rng), Token: 2, ExpiresAtMS: expMS},
		}); err != nil {
			t.Fatalf("SpillClaims 2: %v", err)
		}

		// SyncDir #1 is writeSegment's commit; SyncDir #2 is the final SyncDir after unlinks.
		syncCalls.Store(0)
		failOnSyncCall.Store(2)

		store.writeMu.Lock()
		err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
		store.writeMu.Unlock()
		if !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("compactPrefixWriteLocked final SyncDir err = %v, want ErrInjectedIO", err)
		}
		failOnSyncCall.Store(0)
	})
}

// BenchmarkAuxSpillMayContainParallel probes 28 live idem segments from
// GOMAXPROCS goroutines with keys that are not in the store.  this is the
// check Create runs under an idempotency stripe lock.
func TestAuxSpillInsertAdvancesMaxClaimToken(t *testing.T) {
	t.Run("insert_advances_monotonically_without_compaction_or_reopen", func(t *testing.T) {
		rng := sim.NewRand(9821)
		baseMS := int64(1_700_000_000_000)
		expMS := baseMS + 2*auxSpillHourBucketMS
		clock := sim.NewSimClock(time.UnixMilli(baseMS))
		simFS := sim.NewSimFS(rng)

		store, err := openAuxSpillStore(simFS, clock)
		if err != nil {
			t.Fatalf("openAuxSpillStore: %v", err)
		}
		defer func() { _ = store.Close() }()

		if got := store.MaxClaimToken(); got != 0 {
			t.Fatalf("initial MaxClaimToken = %d, want 0", got)
		}

		k1 := makeRandomDigest(rng)
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k1, Token: 42, ExpiresAtMS: expMS},
		}); err != nil {
			t.Fatalf("SpillClaims(42): %v", err)
		}
		if got := store.MaxClaimToken(); got != 42 {
			t.Fatalf("MaxClaimToken after first SpillClaims = %d, want 42", got)
		}

		// Lower token must not regress MaxClaimToken.
		k2 := makeRandomDigest(rng)
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k2, Token: 17, ExpiresAtMS: expMS},
		}); err != nil {
			t.Fatalf("SpillClaims(17): %v", err)
		}
		if got := store.MaxClaimToken(); got != 42 {
			t.Fatalf("MaxClaimToken regressed to %d after lower token, want 42", got)
		}

		// Higher token advances MaxClaimToken immediately.
		k3 := makeRandomDigest(rng)
		if err := store.SpillClaims([]spilledClaimEntry{
			{Key: k3, Token: 99, ExpiresAtMS: expMS, IsReleased: true},
		}); err != nil {
			t.Fatalf("SpillClaims(99): %v", err)
		}
		if got := store.MaxClaimToken(); got != 99 {
			t.Fatalf("MaxClaimToken after higher token = %d, want 99", got)
		}
	})

	t.Run("compact_prefix_returns_remove_error", func(t *testing.T) {
		for _, droppedReleased := range []bool{false, true} {
			name := "active_only"
			if droppedReleased {
				name = "dropped_released"
			}
			t.Run(name, func(t *testing.T) {
				rng := sim.NewRand(9822)
				baseMS := int64(1_700_000_000_000)
				expMS := baseMS + 2*auxSpillHourBucketMS
				clock := sim.NewSimClock(time.UnixMilli(baseMS))
				simFS := sim.NewSimFS(rng)

				var failRemove atomic.Bool
				wrappedFS := &auxSpillRemoveFailFS{
					FileStore:  simFS,
					failRemove: &failRemove,
				}
				store, err := openAuxSpillStore(wrappedFS, clock)
				if err != nil {
					t.Fatalf("openAuxSpillStore: %v", err)
				}
				defer func() { _ = store.Close() }()

				k1 := makeRandomDigest(rng)
				k2 := makeRandomDigest(rng)
				if err := store.SpillClaims([]spilledClaimEntry{
					{Key: k1, Token: 10, ExpiresAtMS: expMS},
				}); err != nil {
					t.Fatalf("SpillClaims 1: %v", err)
				}
				if droppedReleased {
					if err := store.SpillClaims([]spilledClaimEntry{
						{Key: k1, Token: 10, ExpiresAtMS: expMS, IsReleased: true},
						{Key: k2, Token: 20, ExpiresAtMS: expMS},
					}); err != nil {
						t.Fatalf("SpillClaims 2 (release): %v", err)
					}
				} else {
					if err := store.SpillClaims([]spilledClaimEntry{
						{Key: k2, Token: 20, ExpiresAtMS: expMS},
					}); err != nil {
						t.Fatalf("SpillClaims 2: %v", err)
					}
				}

				failRemove.Store(true)
				store.writeMu.Lock()
				err = store.compactPrefixWriteLocked(auxSpillKindClaim, 2, baseMS)
				store.writeMu.Unlock()
				if !errors.Is(err, sim.ErrInjectedIO) {
					t.Fatalf("compactPrefixWriteLocked err = %v, want ErrInjectedIO", err)
				}
			})
		}
	})
}

type auxSpillRemoveFailFS struct {
	sys.FileStore
	failRemove *atomic.Bool
}

func (f *auxSpillRemoveFailFS) Remove(name string) error {
	if f.failRemove.Load() {
		return sim.ErrInjectedIO
	}
	return f.FileStore.Remove(name)
}

func BenchmarkAuxSpillMayContainParallel(b *testing.B) {
	rng := sim.NewRand(9600)
	baseMS := int64(1_700_000_000_000)
	clock := sim.NewSimClock(time.UnixMilli(baseMS))
	store, err := openAuxSpillStore(sim.NewSimFS(rng), clock)
	if err != nil {
		b.Fatalf("openAuxSpillStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	expMS := baseMS + 2*auxSpillHourBucketMS
	for s := 0; s < auxSpillMaxSegments; s++ {
		batch := make([]spilledIdemEntry, 20_000)
		for i := range batch {
			batch[i] = spilledIdemEntry{
				Key:         makeRandomDigest(rng),
				ExpiresAtMS: expMS,
			}
		}
		if err := store.SpillIdem(batch); err != nil {
			b.Fatalf("SpillIdem %d: %v", s, err)
		}
	}
	if n := store.Stats().IdemSegments; n != auxSpillMaxSegments {
		b.Fatalf("IdemSegments = %d, want %d", n, auxSpillMaxSegments)
	}

	const probeMask = 1<<12 - 1
	probes := make([][16]byte, probeMask+1)
	for i := range probes {
		probes[i] = makeRandomDigest(rng)
	}
	var next atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := next.Add(1) * 1031
		for pb.Next() {
			store.MayContainIdem(probes[i&probeMask], baseMS)
			i++
		}
	})
}
