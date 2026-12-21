package queuev2

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func makeTenantID(id uint64) [16]byte {
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], id)
	binary.LittleEndian.PutUint64(out[8:16], id^0x9e3779b97f4a7c15)
	return out
}

func makePayload(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = seed + byte(i*31)
	}
	return b
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

func TestArena64PartitionElasticBorrowing(t *testing.T) {
	const totalBytes int64 = 16 << 20 // 16 MiB
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            totalBytes,
		PerArenaFloorBytes:    1 << 20, // 1 MiB (clamped to generalPool / len(arenas))
		ChunkBytes:            256 << 10,
		ReservedHeadroomBytes: 2 << 20, // 2 MiB headroom -> 14 MiB general pool
		TenantSoftCapBytes:    4 << 20,
	})
	defer budget.Close()

	const initialArenas = 64
	arenas := make([]*Arena, initialArenas)
	for i := range arenas {
		arenas[i] = NewArena(ArenaConfig{Budget: budget})
	}
	defer func() {
		for _, a := range arenas {
			a.Close()
		}
	}()

	// Verify all 64 newly mounted arenas are lazy (0 granted bytes).
	for i, a := range arenas {
		st := a.Stats()
		if st.GrantedBytes != 0 || st.AllocatedBytes != 0 {
			t.Fatalf("idle arena %d should hold 0 bytes, got granted=%d alloc=%d", i, st.GrantedBytes, st.AllocatedBytes)
		}
	}

	// Single hot arena borrows the entire general pool (far beyond rigid 1/64 = 256 KiB).
	hot := arenas[0]
	whale := makeTenantID(1)
	payload := makePayload(32<<10, 0xA5) // 32 KiB exact slab class
	rigidShare := budget.GeneralPoolBytes() / initialArenas

	var handles []ArenaHandle
	for {
		h, err := hot.Alloc(whale, payload)
		if errors.Is(err, queue.ErrArenaFull) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected alloc error: %v", err)
		}
		handles = append(handles, h)
	}

	hotStats := hot.Stats()
	if hotStats.LiveBytes != budget.GeneralPoolBytes() {
		t.Fatalf("expected 1 hot arena to borrow full general pool %d, got liveBytes=%d (rigid 1/64 was %d)",
			budget.GeneralPoolBytes(), hotStats.LiveBytes, rigidShare)
	}
	if hotStats.LiveBytes <= rigidShare*10 {
		t.Fatalf("expected elastic borrowing far above rigid 1/64 share %d, got %d", rigidShare, hotStats.LiveBytes)
	}

	// All 63 idle arenas still hold 0 bytes.
	for i := 1; i < len(arenas); i++ {
		st := arenas[i].Stats()
		if st.GrantedBytes != 0 || st.HeadroomBytes != 0 || st.AllocatedBytes != 0 {
			t.Fatalf("idle arena %d unexpectedly holds bytes: %+v", i, st)
		}
	}

	// Mounting 32 additional idle arenas causes 0 evictions and 0 rejections on the hot arena.
	extra := make([]*Arena, 32)
	for i := range extra {
		extra[i] = NewArena(ArenaConfig{Budget: budget})
	}
	defer func() {
		for _, a := range extra {
			a.Close()
		}
	}()

	if st := budget.Stats(); st.RegisteredArenas != initialArenas+len(extra) {
		t.Fatalf("expected %d registered arenas, got %d", initialArenas+len(extra), st.RegisteredArenas)
	}
	if st := budget.Stats(); st.Reclaims != 0 {
		t.Fatalf("mounting idle arenas must trigger 0 reclaims, got %d", st.Reclaims)
	}
	if st := hot.Stats(); st.LiveItems != int64(len(handles)) {
		t.Fatalf("hot arena items changed after mounting idle arenas: got %d want %d", st.LiveItems, len(handles))
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}

	// Freeing all hot items returns 100% of general credits.
	for _, h := range handles {
		if !hot.Free(h) {
			t.Fatalf("failed to free handle %x", h)
		}
	}
	hot.ReclaimIdleSlabs()
	if st := hot.Stats(); st.LiveItems != 0 || st.LiveBytes != 0 || st.AllocatedBytes != 0 || st.GrantedBytes != 0 {
		t.Fatalf("expected fully drained hot arena, got %+v", st)
	}
	if st := budget.Stats(); st.FreeGeneralBytes != budget.GeneralPoolBytes() {
		t.Fatalf("expected full general pool restored %d, got %d", budget.GeneralPoolBytes(), st.FreeGeneralBytes)
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

func TestArenaReservedQuietTenantHeadroom(t *testing.T) {
	const totalBytes int64 = 1 << 20 // 1 MiB
	// Defaults: 15% reserved headroom (~153.6 KiB), 85% general pool (~870.4 KiB),
	// 25% tenant soft cap (256 KiB).
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes: totalBytes,
		ChunkBytes: 64 << 10,
	})
	defer budget.Close()

	if budget.ReservedHeadroomBytes() != (totalBytes*15)/100 {
		t.Fatalf("unexpected default headroom: got %d want %d", budget.ReservedHeadroomBytes(), (totalBytes*15)/100)
	}
	if budget.TenantSoftCapBytes() != (totalBytes*25)/100 {
		t.Fatalf("unexpected default soft cap: got %d want %d", budget.TenantSoftCapBytes(), (totalBytes*25)/100)
	}

	arenaSame := NewArena(ArenaConfig{Budget: budget})
	arenaOther := NewArena(ArenaConfig{Budget: budget})
	defer arenaSame.Close()
	defer arenaOther.Close()

	whale := makeTenantID(100)
	quietA := makeTenantID(200)
	quietB := makeTenantID(201)
	payload4K := makePayload(4<<10, 0x42)

	// Whale fills the entire general pool until ErrArenaFull.
	var whaleHandles []ArenaHandle
	for {
		h, err := arenaSame.Alloc(whale, payload4K)
		if errors.Is(err, queue.ErrArenaFull) {
			break
		}
		if err != nil {
			t.Fatalf("unexpected whale alloc error: %v", err)
		}
		whaleHandles = append(whaleHandles, h)
	}
	if len(whaleHandles) == 0 {
		t.Fatal("expected whale to allocate items before hitting ErrArenaFull")
	}
	if budget.L1Bytes(whale) > budget.GeneralPoolBytes() {
		t.Fatalf("whale exceeded general pool: l1=%d general=%d", budget.L1Bytes(whale), budget.GeneralPoolBytes())
	}
	if st := budget.Stats(); st.UsedHeadroomBytes != 0 {
		t.Fatalf("whale must never consume headroom, got usedHeadroom=%d", st.UsedHeadroomBytes)
	}
	if !budget.SpillNeeded() || !budget.ShouldSpill(whale) {
		t.Fatalf("expected SpillNeeded and ShouldSpill(whale) to be true at general exhaustion")
	}
	if budget.ShouldSpill(quietA) {
		t.Fatalf("expected ShouldSpill(quietA) to be false for quiet tenant")
	}

	// Unrelated quiet tenants continue allocating with 0 rejections on both the
	// same arena as the whale and a separate arena.
	var quietSameHandles []ArenaHandle
	var quietOtherHandles []ArenaHandle
	for i := range 16 {
		h1, err := arenaSame.Alloc(quietA, payload4K)
		if err != nil {
			t.Fatalf("quiet tenant A on same arena rejected at iter %d: %v", i, err)
		}
		quietSameHandles = append(quietSameHandles, h1)

		h2, err := arenaOther.Alloc(quietB, payload4K)
		if err != nil {
			t.Fatalf("quiet tenant B on other arena rejected at iter %d: %v", i, err)
		}
		quietOtherHandles = append(quietOtherHandles, h2)
	}

	// Whale is still rejected while headroom still has bytes remaining.
	if _, err := arenaSame.Alloc(whale, payload4K); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("expected whale to still get ErrArenaFull, got %v", err)
	}
	if st := budget.Stats(); st.UsedHeadroomBytes != int64(len(quietSameHandles)+len(quietOtherHandles))*(4<<10) {
		t.Fatalf("unexpected headroom used: got %d want %d",
			st.UsedHeadroomBytes, int64(len(quietSameHandles)+len(quietOtherHandles))*(4<<10))
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}

	// Whale frees half its items: general pool replenishes cleanly.
	half := len(whaleHandles) / 2
	for _, h := range whaleHandles[:half] {
		if !arenaSame.Free(h) {
			t.Fatal("failed freeing whale handle")
		}
	}
	whaleHandles = whaleHandles[half:]

	// New whale allocation succeeds again out of replenished general pool.
	hNew, err := arenaSame.Alloc(whale, payload4K)
	if err != nil {
		t.Fatalf("expected whale alloc to succeed after freeing general pool: %v", err)
	}
	whaleHandles = append(whaleHandles, hNew)

	// Drain everything and verify exact replenishment.
	for _, h := range whaleHandles {
		arenaSame.Free(h)
	}
	for _, h := range quietSameHandles {
		arenaSame.Free(h)
	}
	for _, h := range quietOtherHandles {
		arenaOther.Free(h)
	}
	arenaSame.ReclaimIdleSlabs()
	arenaOther.ReclaimIdleSlabs()

	st := budget.Stats()
	if st.FreeGeneralBytes != budget.GeneralPoolBytes() || st.FreeHeadroomBytes != budget.ReservedHeadroomBytes() {
		t.Fatalf("pools did not replenish cleanly: %+v", st)
	}
	if budget.L1Bytes(whale) != 0 || budget.L1Bytes(quietA) != 0 || budget.L1Bytes(quietB) != 0 {
		t.Fatalf("expected 0 L1 bytes after drain: whale=%d quietA=%d quietB=%d",
			budget.L1Bytes(whale), budget.L1Bytes(quietA), budget.L1Bytes(quietB))
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

func TestArenaNodeWideL1HardCapAcross16Arenas(t *testing.T) {
	const hardCap int64 = 512 << 10 // 512 KiB per-L1 node-wide cap
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            8 << 20,
		ChunkBytes:            128 << 10,
		ReservedHeadroomBytes: 1 << 20,
		TenantSoftCapBytes:    2 << 20,
		TenantHardCapBytes:    hardCap,
	})
	defer budget.Close()

	const numArenas = 16
	arenas := make([]*Arena, numArenas)
	for i := range arenas {
		arenas[i] = NewArena(ArenaConfig{Budget: budget})
	}
	defer func() {
		for _, a := range arenas {
			a.Close()
		}
	}()

	noisy := makeTenantID(1)
	quiet := makeTenantID(2)
	payload := makePayload(16<<10, 0x33) // 16 KiB -> 32 items max across all 16 arenas

	type itemRef struct {
		arenaIdx int
		h        ArenaHandle
	}
	var noisyItems []itemRef
	var rejects int
	for round := range 64 {
		idx := round % numArenas
		h, err := arenas[idx].Alloc(noisy, payload)
		if errors.Is(err, queue.ErrArenaFull) {
			rejects++
			continue
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		noisyItems = append(noisyItems, itemRef{arenaIdx: idx, h: h})
	}

	if int64(len(noisyItems))*(16<<10) != hardCap {
		t.Fatalf("expected noisy tenant capped at %d bytes, got %d bytes (%d items)",
			hardCap, int64(len(noisyItems))*(16<<10), len(noisyItems))
	}
	if rejects == 0 {
		t.Fatal("expected noisy tenant allocations beyond hard cap to be rejected")
	}
	if budget.L1Bytes(noisy) != hardCap {
		t.Fatalf("expected L1Bytes(noisy)==%d, got %d", hardCap, budget.L1Bytes(noisy))
	}

	var totalTenantCapRejects uint64
	for _, a := range arenas {
		totalTenantCapRejects += a.Stats().RejectsTenantCap
	}
	if totalTenantCapRejects != uint64(rejects) {
		t.Fatalf("expected RejectsTenantCap=%d, got %d", rejects, totalTenantCapRejects)
	}

	// Quiet tenant is unaffected across all 16 arenas.
	var quietItems []itemRef
	for i := range numArenas {
		h, err := arenas[i].Alloc(quiet, payload)
		if err != nil {
			t.Fatalf("quiet tenant rejected on arena %d: %v", i, err)
		}
		quietItems = append(quietItems, itemRef{arenaIdx: i, h: h})
	}
	if budget.L1Bytes(quiet) != int64(numArenas)*(16<<10) {
		t.Fatalf("unexpected L1Bytes(quiet): %d", budget.L1Bytes(quiet))
	}

	// Clean up and verify conservation.
	for _, ref := range noisyItems {
		arenas[ref.arenaIdx].Free(ref.h)
	}
	for _, ref := range quietItems {
		arenas[ref.arenaIdx].Free(ref.h)
	}
	if budget.L1Bytes(noisy) != 0 || budget.L1Bytes(quiet) != 0 {
		t.Fatalf("expected 0 L1 bytes after cleanup: noisy=%d quiet=%d", budget.L1Bytes(noisy), budget.L1Bytes(quiet))
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

func TestArenaReclamationHookAndEvictor(t *testing.T) {
	const totalBytes int64 = 1 << 20 // 1 MiB
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            totalBytes,
		PerArenaFloorBytes:    256 << 10,
		ChunkBytes:            64 << 10,
		ReservedHeadroomBytes: -1, // disable headroom so general exhaustion is sharp
	})
	defer budget.Close()

	// Donor arena tracks its live handles so its ArenaEvictor can spill items off-lock.
	var (
		donorMu      sync.Mutex
		donorHandles []ArenaHandle
		evictorCalls atomic.Int64
		donor        *Arena
	)
	donor = NewArena(ArenaConfig{
		Budget: budget,
		Evictor: ArenaEvictorFunc(func(targetBytes int64) int64 {
			evictorCalls.Add(1)
			// Verify calling budget.Stats() and donor.Stats() inside Evictor is
			// deadlock-free and lockrank-clean (invoked strictly off both locks).
			_ = budget.Stats()
			_ = donor.Stats()

			var freed int64
			for freed < targetBytes {
				donorMu.Lock()
				if len(donorHandles) == 0 {
					donorMu.Unlock()
					break
				}
				h := donorHandles[len(donorHandles)-1]
				donorHandles = donorHandles[:len(donorHandles)-1]
				donorMu.Unlock()

				n := int64(donor.Len(h))
				if donor.Free(h) {
					freed += n
				}
			}
			return freed
		}),
	})
	defer donor.Close()

	waking := NewArena(ArenaConfig{Budget: budget})
	defer waking.Close()

	whale := makeTenantID(10)
	payload := makePayload(16<<10, 0x77)

	// Donor consumes the entire 1 MiB general pool.
	for {
		h, err := donor.Alloc(whale, payload)
		if errors.Is(err, queue.ErrArenaFull) {
			break
		}
		if err != nil {
			t.Fatalf("donor alloc failed: %v", err)
		}
		donorMu.Lock()
		donorHandles = append(donorHandles, h)
		donorMu.Unlock()
	}

	if waking.Stats().GrantedBytes != 0 {
		t.Fatalf("expected waking arena to start with 0 granted bytes")
	}

	// Waking arena attempts an allocation (hits miss -> triggers background
	// floor reclamation via donor's ArenaEvictor).
	_, firstErr := waking.Alloc(makeTenantID(11), payload)
	if !errors.Is(firstErr, queue.ErrArenaFull) {
		t.Fatalf("expected initial waking alloc while pool full to return ErrArenaFull, got %v", firstErr)
	}

	floor := budget.EffectiveFloorBytes()
	waitForCondition(t, 2*time.Second, func() bool {
		return waking.Stats().GrantedBytes >= floor
	}, "waking arena floor grant via donor evictor")

	if evictorCalls.Load() == 0 {
		t.Fatal("expected donor ArenaEvictor to be invoked")
	}

	// Waking arena can now allocate up to its floor without error.
	var wakingHandles []ArenaHandle
	for range int(floor / (16 << 10)) {
		h, err := waking.Alloc(makeTenantID(11), payload)
		if err != nil {
			t.Fatalf("waking arena alloc failed after floor grant: %v", err)
		}
		wakingHandles = append(wakingHandles, h)
	}

	// Also verify synchronous ReclaimFor invokes evictor and returns credits.
	beforeFree := budget.Stats().FreeGeneralBytes
	reclaimed := budget.ReclaimFor(64 << 10)
	if reclaimed < 64<<10 {
		t.Fatalf("expected ReclaimFor to reclaim >= 64 KiB, got %d", reclaimed)
	}
	if afterFree := budget.Stats().FreeGeneralBytes; afterFree < beforeFree+64<<10 {
		t.Fatalf("expected freeGeneralBytes to increase by >= 64 KiB: before=%d after=%d", beforeFree, afterFree)
	}

	// Verify a no-op evictor that returns > 0 without actually freeing general
	// credits terminates cleanly without spinning and preserves conservation.
	donor.SetEvictor(ArenaEvictorFunc(func(targetBytes int64) int64 {
		return targetBytes
	}))
	if got := budget.ReclaimFor(64 << 10); got != 0 {
		t.Fatalf("expected 0 reclaimed bytes from no-op evictor, got %d", got)
	}

	// Clean up and check conservation.
	donorMu.Lock()
	rem := append([]ArenaHandle(nil), donorHandles...)
	donorHandles = nil
	donorMu.Unlock()
	for _, h := range rem {
		donor.Free(h)
	}
	for _, h := range wakingHandles {
		waking.Free(h)
	}
	donor.ReclaimIdleSlabs()
	waking.ReclaimIdleSlabs()

	waitForCondition(t, time.Second, func() bool {
		return budget.CheckConservation() == nil
	}, "quiescent conservation after reclamation")
}

func TestArenaSpillSignalAndWatermarks(t *testing.T) {
	var signals atomic.Int64
	var budget *ElasticArenaBudget
	var arena *Arena

	budget = NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:          1 << 20, // 85% general = ~870 KiB, 15% headroom
		ChunkBytes:          64 << 10,
		SpillHighWaterRatio: 0.80,
		SpillSignalCallback: func() {
			signals.Add(1)
			// Invoked strictly off locks: Stats calls must pass -tags=lockrank.
			_ = budget.Stats()
			if arena != nil {
				_ = arena.Stats()
			}
		},
	})
	defer budget.Close()

	arena = NewArena(ArenaConfig{Budget: budget})
	defer arena.Close()

	tenant := makeTenantID(55)
	payload := makePayload(32<<10, 0x11)

	var handles []ArenaHandle
	// Allocate until SpillNeeded crosses 0.80 high-water mark.
	for !budget.SpillNeeded() {
		h, err := arena.Alloc(tenant, payload)
		if err != nil {
			t.Fatalf("unexpected alloc error before spill high water: %v", err)
		}
		handles = append(handles, h)
	}

	if signals.Load() != 1 {
		t.Fatalf("expected rising-edge SpillSignalCallback to fire once, got %d", signals.Load())
	}
	if p := budget.GeneralPoolPressure(); p < 0.80 {
		t.Fatalf("expected GeneralPoolPressure >= 0.80, got %f", p)
	}

	// Additional allocation while above high water does not storm callback.
	hExtra, err := arena.Alloc(tenant, payload)
	if err != nil {
		t.Fatalf("unexpected extra alloc error: %v", err)
	}
	handles = append(handles, hExtra)
	if signals.Load() != 1 {
		t.Fatalf("expected callback to stay edge-triggered at 1, got %d", signals.Load())
	}

	// Free everything to drop below low-water hysteresis, then cross high-water again.
	for _, h := range handles {
		arena.Free(h)
	}
	handles = handles[:0]
	if budget.SpillNeeded() {
		t.Fatal("expected SpillNeeded == false after full drain")
	}

	for !budget.SpillNeeded() {
		h, err := arena.Alloc(tenant, payload)
		if err != nil {
			t.Fatalf("unexpected alloc error on second rise: %v", err)
		}
		handles = append(handles, h)
	}
	if signals.Load() != 2 {
		t.Fatalf("expected SpillSignalCallback to re-arm and fire second time, got %d", signals.Load())
	}

	for _, h := range handles {
		arena.Free(h)
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

func TestArenaSizeClassesJumboReadCopyAndStaleHandle(t *testing.T) {
	arena := NewArena(ArenaConfig{IdleSlabHysteresis: 1})
	defer arena.Close()

	l1 := makeTenantID(7)
	sizes := []int{
		0, 1, 17, 64, 65, 128, 129, 256, 512, 1024, 2048,
		4096, 8192, 16384, 32768, 32769, 65536, 256 << 10, queue.MaxItemPayloadBytes,
	}

	if _, err := arena.Alloc(l1, make([]byte, queue.MaxItemPayloadBytes+1)); !errors.Is(err, queue.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for payload > MaxItemPayloadBytes, got %v", err)
	}

	type stored struct {
		h    ArenaHandle
		data []byte
	}
	items := make([]stored, 0, len(sizes))
	var reuseBuf []byte

	for i, sz := range sizes {
		data := makePayload(sz, byte(i+1))
		h, err := arena.Alloc(l1, data)
		if err != nil {
			t.Fatalf("alloc size %d failed: %v", sz, err)
		}
		if h == 0 {
			t.Fatalf("alloc size %d returned zero handle", sz)
		}
		if gotLen := arena.Len(h); gotLen != sz {
			t.Fatalf("Len(%d) = %d, want %d", sz, gotLen, sz)
		}
		out, ok := arena.ReadInto(h, reuseBuf[:0])
		if !ok || !bytes.Equal(out, data) {
			t.Fatalf("ReadInto mismatch for size %d (ok=%v)", sz, ok)
		}
		reuseBuf = out

		cp, ok := arena.BytesCopy(h)
		if !ok || !bytes.Equal(cp, data) {
			t.Fatalf("BytesCopy mismatch for size %d (ok=%v)", sz, ok)
		}
		if len(cp) > 0 {
			// Mutating caller copy must not corrupt arena storage.
			cp[0] ^= 0xFF
			verify, ok := arena.BytesCopy(h)
			if !ok || !bytes.Equal(verify, data) {
				t.Fatalf("mutating BytesCopy corrupted arena data for size %d", sz)
			}
		}
		items = append(items, stored{h: h, data: data})
	}

	// Free all items, verify stale ReadInto/BytesCopy/Len and double-free behavior.
	for _, it := range items {
		if !arena.Free(it.h) {
			t.Fatalf("Free failed for live handle %x", it.h)
		}
		if _, ok := arena.ReadInto(it.h, nil); ok {
			t.Fatalf("ReadInto succeeded on freed handle %x", it.h)
		}
		if _, ok := arena.BytesCopy(it.h); ok {
			t.Fatalf("BytesCopy succeeded on freed handle %x", it.h)
		}
		if arena.Len(it.h) != 0 {
			t.Fatalf("Len on freed handle %x returned non-zero", it.h)
		}

		// Double-free check: returns false in standard builds, panics under -tags=invariants.
		panicked := false
		var secondFree bool
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			secondFree = arena.Free(it.h)
		}()
		if invariantsEnabled {
			if !panicked {
				t.Fatalf("expected double-free panic under -tags=invariants for handle %x", it.h)
			}
		} else {
			if panicked || secondFree {
				t.Fatalf("expected double-free to return false without panic, panicked=%v ok=%v", panicked, secondFree)
			}
		}
	}

	// Verify slab hysteresis kept idle slabs and ReclaimIdleSlabs drops 100%.
	stBefore := arena.Stats()
	if stBefore.LiveItems != 0 || stBefore.LiveBytes != 0 {
		t.Fatalf("expected 0 live items/bytes after freeing all, got %+v", stBefore)
	}
	if stBefore.AllocatedBytes == 0 || stBefore.AllocatedChunks == 0 {
		t.Fatalf("expected idle slab hysteresis to retain warm slabs, got %+v", stBefore)
	}

	freedSlabBytes := arena.ReclaimIdleSlabs()
	if freedSlabBytes != stBefore.AllocatedBytes {
		t.Fatalf("ReclaimIdleSlabs freed %d bytes, want %d", freedSlabBytes, stBefore.AllocatedBytes)
	}
	stAfter := arena.Stats()
	if stAfter.AllocatedBytes != 0 || stAfter.AllocatedChunks != 0 {
		t.Fatalf("expected 0 allocated bytes/chunks after ReclaimIdleSlabs, got %+v", stAfter)
	}

	// Verify stale handle remains invalid even after slabs are dropped and reused.
	stale := items[0].h
	fresh, err := arena.Alloc(l1, makePayload(16, 0x99))
	if err != nil {
		t.Fatalf("alloc after reclaim failed: %v", err)
	}
	if fresh == stale {
		t.Fatalf("reused slab produced identical handle %x", fresh)
	}
	if _, ok := arena.BytesCopy(stale); ok {
		t.Fatalf("stale handle matched fresh item after slab reuse")
	}
	arena.Free(fresh)
}

func TestArenaPoisonOnFreeUnderInvariants(t *testing.T) {
	if !invariantsEnabled {
		t.Skip("poison check requires -tags=invariants")
	}
	arena := NewArena(ArenaConfig{IdleSlabHysteresis: 2})
	defer arena.Close()

	l1 := makeTenantID(99)
	payload := bytes.Repeat([]byte{0x5A}, 64)
	h, err := arena.Alloc(l1, payload)
	if err != nil {
		t.Fatal(err)
	}
	if !arena.Free(h) {
		t.Fatal("expected Free to succeed")
	}

	// Inspect the retained idle slab's slot 0 under lock to confirm poisoning.
	arena.mu.Lock()
	slotBytes := arena.classes[0].slabs[0].data[0:64]
	poisoned := sys.IsPoisoned(slotBytes)
	arena.mu.Unlock()
	if !poisoned {
		t.Fatal("expected freed slab slot to be filled with sys.PoisonPattern under -tags=invariants")
	}
}

func TestArenaConcurrentStressConservation(t *testing.T) {
	const totalBytes int64 = 4 << 20 // 4 MiB
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            totalBytes,
		PerArenaFloorBytes:    256 << 10,
		ChunkBytes:            64 << 10,
		ReservedHeadroomBytes: 512 << 10,
		TenantSoftCapBytes:    1 << 20,
		TenantHardCapBytes:    2 << 20,
	})
	defer budget.Close()

	const numArenas = 8
	arenas := make([]*Arena, numArenas)
	for i := range arenas {
		arenas[i] = NewArena(ArenaConfig{Budget: budget})
	}

	tenants := make([][16]byte, 12)
	for i := range tenants {
		tenants[i] = makeTenantID(uint64(i + 1))
	}

	var wg sync.WaitGroup
	for g := range numArenas * 2 {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(workerID+1), 0xDEADBEEF))
			arena := arenas[workerID%numArenas]
			type liveItem struct {
				h    ArenaHandle
				want []byte
			}
			live := make([]liveItem, 0, 64)
			var scratch []byte

			for step := range 400 {
				action := rng.IntN(100)
				switch {
				case action < 55 && len(live) < 48:
					var sz int
					switch rng.IntN(5) {
					case 0:
						sz = rng.IntN(64)
					case 1:
						sz = 65 + rng.IntN(1024)
					case 2:
						sz = 1025 + rng.IntN(8192)
					case 3:
						sz = 8193 + rng.IntN(24576)
					default:
						sz = 33000 + rng.IntN(32768) // jumbo
					}
					data := makePayload(sz, byte(workerID+step))
					l1 := tenants[rng.IntN(len(tenants))]
					h, err := arena.Alloc(l1, data)
					if err != nil {
						if !errors.Is(err, queue.ErrArenaFull) && !errors.Is(err, queue.ErrClosed) {
							t.Errorf("unexpected alloc error: %v", err)
							return
						}
						continue
					}
					live = append(live, liveItem{h: h, want: data})
				case action < 80 && len(live) > 0:
					idx := rng.IntN(len(live))
					got, ok := arena.ReadInto(live[idx].h, scratch[:0])
					if !ok || !bytes.Equal(got, live[idx].want) {
						t.Errorf("ReadInto mismatch on live handle %x: ok=%v", live[idx].h, ok)
						return
					}
					scratch = got
				case action < 95 && len(live) > 0:
					idx := rng.IntN(len(live))
					if !arena.Free(live[idx].h) {
						t.Errorf("Free failed on live handle %x", live[idx].h)
						return
					}
					live[idx] = live[len(live)-1]
					live = live[:len(live)-1]
				default:
					arena.ReclaimIdleSlabs()
					_ = budget.Stats()
				}
			}

			for _, it := range live {
				if !arena.Free(it.h) {
					t.Errorf("final Free failed on live handle %x", it.h)
				}
			}
		}(g)
	}
	wg.Wait()

	// Drain idle slabs on first 6 arenas, Close the last 2 arenas concurrently.
	var closeWG sync.WaitGroup
	for i := 6; i < numArenas; i++ {
		closeWG.Add(1)
		go func(a *Arena) {
			defer closeWG.Done()
			a.Close()
			a.Close() // idempotent
		}(arenas[i])
	}
	for i := 0; i < 6; i++ {
		arenas[i].ReclaimIdleSlabs()
	}
	closeWG.Wait()

	for i := 0; i < 6; i++ {
		st := arenas[i].Stats()
		if st.LiveItems != 0 || st.LiveBytes != 0 || st.AllocatedBytes != 0 || st.AllocatedChunks != 0 {
			t.Fatalf("arena %d not fully drained: %+v", i, st)
		}
	}
	for _, l1 := range tenants {
		if n := budget.L1Bytes(l1); n != 0 {
			t.Fatalf("expected L1Bytes == 0 after drain, got %d", n)
		}
	}

	waitForCondition(t, time.Second, func() bool {
		return budget.CheckConservation() == nil
	}, "exact byte conservation after concurrent stress")

	st := budget.Stats()
	if st.FreeGeneralBytes != budget.GeneralPoolBytes() || st.FreeHeadroomBytes != budget.ReservedHeadroomBytes() {
		t.Fatalf("expected 100%% free credits after full drain: %+v", st)
	}

	for i := 0; i < 6; i++ {
		arenas[i].Close()
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

func TestArenaZeroAllocHotCycle(t *testing.T) {
	if lockrank.Enabled {
		t.Skip("lockrank instrumentation allocates per lock acquisition")
	}
	if testing.Short() {
		t.Skip("skipping allocs-per-run check in short mode")
	}
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes: 16 << 20,
		ChunkBytes: 1 << 20,
	})
	defer budget.Close()

	arena := NewArena(ArenaConfig{Budget: budget})
	defer arena.Close()

	l1 := makeTenantID(1)
	payload := makePayload(1024, 0xAB)
	dst := make([]byte, 1024)

	// Warm 1 slab and 1 L1 counter entry.
	hWarm, err := arena.Alloc(l1, payload)
	if err != nil {
		t.Fatal(err)
	}
	arena.Free(hWarm)

	allocs := testing.AllocsPerRun(200, func() {
		h, err := arena.Alloc(l1, payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := arena.ReadInto(h, dst[:0]); !ok {
			t.Fatal("ReadInto failed")
		}
		if !arena.Free(h) {
			t.Fatal("Free failed")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 heap allocs per warmed hot Alloc/ReadInto/Free cycle, got %.2f", allocs)
	}
}

func TestArenaConcurrentCloseAndEnsureFloorConservation(t *testing.T) {
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            2 << 20,
		PerArenaFloorBytes:    256 << 10,
		ChunkBytes:            64 << 10,
		ReservedHeadroomBytes: 256 << 10,
		TenantSoftCapBytes:    512 << 10,
		TenantHardCapBytes:    1 << 20,
	})
	defer budget.Close()

	const numArenas = 6
	arenas := make([]*Arena, numArenas)
	for i := range arenas {
		arenas[i] = NewArena(ArenaConfig{Budget: budget})
	}

	var wg sync.WaitGroup
	// Workers hammering Alloc/Free/ReadInto while another goroutine runs
	// EnsureFloor, ReclaimFor, and closes half the arenas mid-flight.
	for i := range numArenas {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			a := arenas[idx]
			l1 := makeTenantID(uint64(idx + 1))
			payload := makePayload(8<<10, byte(idx))
			var handles []ArenaHandle
			for range 200 {
				h, err := a.Alloc(l1, payload)
				if err == nil {
					handles = append(handles, h)
					if len(handles) > 16 {
						a.Free(handles[0])
						handles = handles[1:]
					}
				} else if !errors.Is(err, queue.ErrArenaFull) && !errors.Is(err, queue.ErrClosed) {
					t.Errorf("unexpected error: %v", err)
					return
				}
			}
			for _, h := range handles {
				a.Free(h)
			}
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 20 {
			budget.EnsureFloor(arenas[i%numArenas])
			budget.ReclaimFor(64 << 10)
			if i == 10 {
				arenas[0].Close()
				arenas[1].Close()
				arenas[2].Close()
			}
		}
	}()

	wg.Wait()
	for _, a := range arenas {
		a.Close()
	}

	waitForCondition(t, time.Second, func() bool {
		return budget.CheckConservation() == nil
	}, "exact conservation after concurrent Close and EnsureFloor")

	st := budget.Stats()
	if st.FreeGeneralBytes != budget.GeneralPoolBytes() || st.FreeHeadroomBytes != budget.ReservedHeadroomBytes() {
		t.Fatalf("expected 100%% free credits after closing all arenas: %+v", st)
	}
	for i := range numArenas {
		if n := budget.L1Bytes(makeTenantID(uint64(i + 1))); n != 0 {
			t.Fatalf("expected 0 L1 bytes for tenant %d, got %d", i+1, n)
		}
	}
}

func TestArenaStandaloneMaxBytesAndUnboundedBudgetHardCap(t *testing.T) {
	// Standalone arena with MaxBytes cap.
	standalone := NewArena(ArenaConfig{MaxBytes: 4 << 10})
	defer standalone.Close()

	l1 := makeTenantID(1)
	h1, err := standalone.Alloc(l1, makePayload(2<<10, 1))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := standalone.Alloc(l1, makePayload(2<<10, 2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := standalone.Alloc(l1, makePayload(64, 3)); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("expected ErrArenaFull on standalone MaxBytes cap, got %v", err)
	}
	standalone.Free(h1)
	standalone.Free(h2)

	// Unbounded total budget (TotalBytes: 0) with TenantHardCapBytes enforced.
	unbounded := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:         0,
		TenantHardCapBytes: 8 << 10,
	})
	defer unbounded.Close()

	a := NewArena(ArenaConfig{Budget: unbounded})
	defer a.Close()

	h3, err := a.Alloc(l1, makePayload(4<<10, 4))
	if err != nil {
		t.Fatal(err)
	}
	h4, err := a.Alloc(l1, makePayload(4<<10, 5))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Alloc(l1, makePayload(64, 6)); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("expected ErrArenaFull on unbounded budget TenantHardCapBytes, got %v", err)
	}
	if a.Stats().RejectsTenantCap != 1 {
		t.Fatalf("expected RejectsTenantCap == 1, got %d", a.Stats().RejectsTenantCap)
	}
	a.Free(h3)
	a.Free(h4)
	if unbounded.L1Bytes(l1) != 0 {
		t.Fatalf("expected L1Bytes == 0 after free, got %d", unbounded.L1Bytes(l1))
	}
}

func TestArenaUnregisterFreeReregisterConservation(t *testing.T) {
	// P0 regression: Unregister with live general + headroom items -> Free all
	// while detached -> re-Register -> Alloc/ReclaimIdleSlabs + CheckConservation.
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            512 << 10,
		ChunkBytes:            64 << 10,
		ReservedHeadroomBytes: 128 << 10,
		TenantSoftCapBytes:    128 << 10,
	})
	defer budget.Close()

	whaleArena := NewArena(ArenaConfig{Budget: budget})
	defer whaleArena.Close()
	a := NewArena(ArenaConfig{Budget: budget})
	defer a.Close()

	// Allocate 64 KiB (exact chunk) general item on a so a has zero local general
	// slack, then exhaust the remaining general pool on whaleArena so a's next
	// quiet allocation must draw from ReservedHeadroomBytes.
	hGen, err := a.Alloc(makeTenantID(1), makePayload(64<<10, 1))
	if err != nil {
		t.Fatal(err)
	}
	var whaleHandles []ArenaHandle
	for {
		h, err := whaleArena.Alloc(makeTenantID(99), makePayload(16<<10, 2))
		if errors.Is(err, queue.ErrArenaFull) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		whaleHandles = append(whaleHandles, h)
	}
	// Allocate a headroom item on a (quiet tenant < softCap while general pool full).
	hHead, err := a.Alloc(makeTenantID(2), makePayload(16<<10, 3))
	if err != nil {
		t.Fatalf("expected headroom alloc on arena a: %v", err)
	}
	// Ensure a actually holds both general and headroom live bytes before detach.
	if st := a.Stats(); st.GrantedBytes == 0 || st.HeadroomBytes == 0 {
		t.Fatalf("expected both general and headroom bytes on a before Unregister, got %+v", st)
	}

	// Unregister a with live general + headroom items still present.
	budget.Unregister(a)
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}

	// Re-registering while live items remain must be rejected.
	budget.Register(a)
	if a.budgetPtr.Load() != nil {
		t.Fatal("Register must reject an arena with live items")
	}

	// Free all items while detached: usedGeneralBytes must return cleanly to 0.
	if !a.Free(hGen) || !a.Free(hHead) {
		t.Fatal("failed freeing detached handles")
	}

	// Free whale handles so general pool is available again.
	for _, h := range whaleHandles {
		whaleArena.Free(h)
	}

	// Re-register empty arena a, allocate, reclaim idle slabs, and verify conservation.
	budget.Register(a)
	if a.budgetPtr.Load() != budget {
		t.Fatal("expected empty arena to re-register cleanly")
	}
	hNew, err := a.Alloc(makeTenantID(3), makePayload(4<<10, 4))
	if err != nil {
		t.Fatalf("alloc after re-register failed: %v", err)
	}
	a.ReclaimIdleSlabs()
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
	a.Free(hNew)
	a.ReclaimIdleSlabs()
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
	st := budget.Stats()
	if st.FreeGeneralBytes != budget.GeneralPoolBytes() || st.FreeHeadroomBytes != budget.ReservedHeadroomBytes() {
		t.Fatalf("expected 100%% free pools after re-register drain, got %+v", st)
	}
}

func TestArenaManyActiveL1TenantsLinearAndBoundedCache(t *testing.T) {
	// P1 regression: 8,192+ distinct active L1 tenants must stay linear-time
	// under Arena.mu and evict inactive l1Counters in O(1) on Free.
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            16 << 20,
		ChunkBytes:            1 << 20,
		ReservedHeadroomBytes: -1,
	})
	defer budget.Close()

	arena := NewArena(ArenaConfig{Budget: budget})
	defer arena.Close()

	const numTenants = 8192
	payload := makePayload(64, 0x2A)
	handles := make([]ArenaHandle, numTenants)

	start := time.Now()
	for i := range numTenants {
		h, err := arena.Alloc(makeTenantID(uint64(i+1)), payload)
		if err != nil {
			t.Fatalf("alloc tenant %d failed: %v", i, err)
		}
		handles[i] = h
	}
	for _, h := range handles {
		if !arena.Free(h) {
			t.Fatal("free failed")
		}
	}
	elapsed := time.Since(start)
	// Linear-time 8192 alloc+free completes in a few milliseconds (even under -race).
	if elapsed > 5*time.Second {
		t.Fatalf("expected linear-time alloc/free for %d tenants, took %v", numTenants, elapsed)
	}

	arena.mu.Lock()
	cachedLen := len(arena.l1Counters)
	activeLen := len(arena.l1Bytes)
	arena.mu.Unlock()
	if activeLen != 0 {
		t.Fatalf("expected 0 active l1Bytes entries after freeing all, got %d", activeLen)
	}
	if cachedLen > maxCachedL1Counters {
		t.Fatalf("expected inactive l1Counters bounded by %d, got %d", maxCachedL1Counters, cachedLen)
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

func TestArenaConcurrentRegisterUnregisterClose(t *testing.T) {
	// P2 #3 & P3-6 regression: concurrent Register/Unregister/Close cannot leave
	// orphaned arenas in b.arenas, and Register after budget.Close is rejected.
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes: 4 << 20,
		ChunkBytes: 64 << 10,
	})

	const numArenas = 32
	arenas := make([]*Arena, numArenas)
	for i := range arenas {
		arenas[i] = NewArena(ArenaConfig{})
	}

	var wg sync.WaitGroup
	for i := range numArenas {
		a := arenas[i]
		wg.Add(3)
		go func() {
			defer wg.Done()
			for range 50 {
				budget.Register(a)
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				budget.Unregister(a)
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i%5) * 100 * time.Microsecond)
			a.Close()
		}()
	}
	wg.Wait()

	if st := budget.Stats(); st.RegisteredArenas != 0 {
		t.Fatalf("expected 0 registered arenas after all arenas closed, got %d", st.RegisteredArenas)
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}

	// Register after budget.Close must be rejected.
	budget.Close()
	late := NewArena(ArenaConfig{Budget: budget})
	defer late.Close()
	if st := budget.Stats(); st.RegisteredArenas != 0 || late.budgetPtr.Load() != nil {
		t.Fatalf("expected Register after budget.Close to be rejected, registered=%d", st.RegisteredArenas)
	}
}

func TestArenaBelowFloorFreeAndEmptyClearsNeedsFloor(t *testing.T) {
	// P2 #4 regression:
	// (a) A live arena at or below effectiveFloorBytes must not surrender its
	//     below-floor credits when freeing an item while another arena has pending demand.
	// (b) Emptying an arena that has needsFloor armed must clear floorNeedCount.
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            512 << 10,
		PerArenaFloorBytes:    128 << 10,
		ChunkBytes:            64 << 10,
		ReservedHeadroomBytes: -1,
	})
	defer budget.Close()

	donor := NewArena(ArenaConfig{Budget: budget})
	belowFloor := NewArena(ArenaConfig{Budget: budget})
	needy := NewArena(ArenaConfig{Budget: budget})
	defer donor.Close()
	defer belowFloor.Close()
	defer needy.Close()

	// belowFloor allocates 2 items of 16 KiB (borrows 1 chunk = 64 KiB <= 128 KiB floor).
	h1, err := belowFloor.Alloc(makeTenantID(1), makePayload(16<<10, 1))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := belowFloor.Alloc(makeTenantID(1), makePayload(16<<10, 2))
	if err != nil {
		t.Fatal(err)
	}
	if g := belowFloor.Stats().GrantedBytes; g != 64<<10 {
		t.Fatalf("expected belowFloor granted=64 KiB, got %d", g)
	}

	// Donor fills the rest of the general pool so needy hits ErrArenaFull and
	// sets floorNeedCount > 0.
	var donorHandles []ArenaHandle
	for {
		h, err := donor.Alloc(makeTenantID(2), makePayload(16<<10, 3))
		if errors.Is(err, queue.ErrArenaFull) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		donorHandles = append(donorHandles, h)
	}
	if _, err := needy.Alloc(makeTenantID(3), makePayload(16<<10, 4)); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("expected needy to hit ErrArenaFull, got %v", err)
	}
	if budget.floorNeedCount.Load() == 0 {
		t.Fatal("expected floorNeedCount > 0 after needy hit ErrArenaFull")
	}

	// Part (a): belowFloor frees 1 of its 2 items (still live, granted 64 KiB <= 128 KiB floor).
	// It must keep its 64 KiB chunk rather than surrendering below-floor credits.
	belowFloor.Free(h1)
	if g := belowFloor.Stats().GrantedBytes; g != 64<<10 {
		t.Fatalf("live below-floor arena surrendered credits under pending demand: got %d want %d", g, 64<<10)
	}

	// Part (b): belowFloor tries a large alloc to arm needsFloor while live,
	// then frees its last item -> emptying must clear its needsFloor flag.
	if _, err := belowFloor.Alloc(makeTenantID(1), makePayload(64<<10, 5)); !errors.Is(err, queue.ErrArenaFull) {
		t.Fatalf("expected ErrArenaFull on large alloc, got %v", err)
	}
	if !belowFloor.needsFloor.Load() {
		t.Fatal("expected belowFloor.needsFloor to be armed")
	}
	belowFloor.Free(h2)
	if belowFloor.needsFloor.Load() {
		t.Fatal("expected emptying belowFloor to clear needsFloor")
	}
	if belowFloor.Stats().GrantedBytes != 0 {
		t.Fatalf("expected empty arena to return all granted credits, got %d", belowFloor.Stats().GrantedBytes)
	}

	for _, h := range donorHandles {
		donor.Free(h)
	}
	needy.ReclaimIdleSlabs()
	waitForCondition(t, time.Second, func() bool {
		return budget.CheckConservation() == nil
	}, "conservation after below-floor regression test")
}

func TestArenaMaxBytesWithHeadroomEnsureFloorNoWastedEviction(t *testing.T) {
	// P2 #5 regression: MaxBytes cap must account for headroom usage so
	// EnsureFloor and serviceDemand do not trigger wasted donor evictions or
	// leave floorNeedCount stuck > 0 when an arena is at MaxBytes.
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            512 << 10,
		PerArenaFloorBytes:    128 << 10,
		ChunkBytes:            64 << 10,
		ReservedHeadroomBytes: 128 << 10, // 384 KiB general, 128 KiB headroom
		TenantSoftCapBytes:    128 << 10,
	})
	defer budget.Close()

	var evictorCalls atomic.Int64
	donor := NewArena(ArenaConfig{
		Budget: budget,
		Evictor: ArenaEvictorFunc(func(targetBytes int64) int64 {
			evictorCalls.Add(1)
			return 0
		}),
	})
	defer donor.Close()

	capped := NewArena(ArenaConfig{
		Budget:   budget,
		MaxBytes: 64 << 10,
	})
	defer capped.Close()

	// Donor fills the entire 384 KiB general pool.
	var donorHandles []ArenaHandle
	for {
		h, err := donor.Alloc(makeTenantID(1), makePayload(16<<10, 1))
		if errors.Is(err, queue.ErrArenaFull) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		donorHandles = append(donorHandles, h)
	}

	// Capped arena fills its entire 64 KiB MaxBytes out of headroom (quiet tenant).
	var cappedHandles []ArenaHandle
	for range 4 {
		h, err := capped.Alloc(makeTenantID(2), makePayload(16<<10, 2))
		if err != nil {
			t.Fatalf("expected capped headroom alloc to succeed: %v", err)
		}
		cappedHandles = append(cappedHandles, h)
	}
	if st := capped.Stats(); st.HeadroomBytes != 64<<10 || st.GrantedBytes != 0 {
		t.Fatalf("unexpected capped arena stats: %+v", st)
	}

	// EnsureFloor must see generalCap == maxBytes - headroomUsed == 0, invoke
	// 0 donor evictions, and leave floorNeedCount == 0.
	if got := budget.EnsureFloor(capped); got != 0 {
		t.Fatalf("expected EnsureFloor to grant 0 when capped arena is full via headroom, got %d", got)
	}
	if evictorCalls.Load() != 0 {
		t.Fatalf("expected 0 wasted donor evictions, got %d", evictorCalls.Load())
	}
	if budget.floorNeedCount.Load() != 0 {
		t.Fatalf("expected floorNeedCount == 0, got %d", budget.floorNeedCount.Load())
	}

	for _, h := range cappedHandles {
		capped.Free(h)
	}
	for _, h := range donorHandles {
		donor.Free(h)
	}
	if err := budget.CheckConservation(); err != nil {
		t.Fatal(err)
	}
}

func TestArenaUnboundedBudgetCloseNoUnderflowAndConfigDefaults(t *testing.T) {
	// P2 #6 regression: TotalBytes == 0 with TenantHardCapBytes > 0 must not
	// underflow UsedGeneralBytes when closing an arena with live items.
	unbounded := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:         0,
		TenantHardCapBytes: 64 << 10,
	})
	defer unbounded.Close()

	a := NewArena(ArenaConfig{Budget: unbounded})
	l1 := makeTenantID(42)
	if _, err := a.Alloc(l1, makePayload(16<<10, 9)); err != nil {
		t.Fatal(err)
	}
	a.Close()

	if st := unbounded.Stats(); st.UsedGeneralBytes != 0 || st.UsedHeadroomBytes != 0 {
		t.Fatalf("expected 0 UsedGeneralBytes/UsedHeadroomBytes after Close on unbounded budget, got %+v", st)
	}
	if unbounded.L1Bytes(l1) != 0 {
		t.Fatalf("expected 0 L1Bytes after Close, got %d", unbounded.L1Bytes(l1))
	}

	// P3 checks: negative PerArenaFloorBytes disables floor; NaN SpillHighWaterRatio defaults to 0.80.
	cfgBudget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:          1 << 20,
		PerArenaFloorBytes:  -1,
		SpillHighWaterRatio: math.NaN(),
	})
	defer cfgBudget.Close()
	if cfgBudget.EffectiveFloorBytes() != 0 {
		t.Fatalf("expected negative PerArenaFloorBytes to disable floor, got %d", cfgBudget.EffectiveFloorBytes())
	}
	if cfgBudget.spillHighWaterRatio != DefaultArenaSpillHighWaterRatio {
		t.Fatalf("expected NaN SpillHighWaterRatio to default to %v, got %v",
			DefaultArenaSpillHighWaterRatio, cfgBudget.spillHighWaterRatio)
	}
}

func BenchmarkArenaAllocFree(b *testing.B) {
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes: 64 << 20,
		ChunkBytes: 1 << 20,
	})
	defer budget.Close()

	arena := NewArena(ArenaConfig{Budget: budget})
	defer arena.Close()

	l1 := makeTenantID(1)
	payload := makePayload(1024, 0x5C)
	dst := make([]byte, 1024)

	// Warm slab and cached L1 counter.
	hWarm, err := arena.Alloc(l1, payload)
	if err != nil {
		b.Fatal(err)
	}
	arena.Free(hWarm)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		h, err := arena.Alloc(l1, payload)
		if err != nil {
			b.Fatal(err)
		}
		_, _ = arena.ReadInto(h, dst[:0])
		arena.Free(h)
	}
}
