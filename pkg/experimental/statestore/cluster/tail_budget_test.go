package cluster

import (
	"encoding/binary"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func makeTailTestRecord(lsn uint64, payloadLen int) wal.Record {
	payload := make([]byte, payloadLen)
	if payloadLen >= 8 {
		binary.LittleEndian.PutUint64(payload[:8], lsn)
	}
	return wal.Record{
		LSN:        lsn,
		Term:       3,
		PrefixHash: lsn*0x9e3779b97f4a7c15 + 1,
		Payload:    payload,
	}
}

func TestTailSetMaxBytesShrinkEvictsImmediately(t *testing.T) {
	const (
		initialCap = 16 << 20 // 16 MiB
		shrunkCap  = 64 << 10 // 64 KiB
		payloadLen = 16 << 10 // 16 KiB per record
		totalRecs  = 900      // ~14.4 MiB < 16 MiB
	)

	tail := NewTail(initialCap, 65536)
	for lsn := uint64(1); lsn <= totalRecs; lsn++ {
		tail.Append(makeTailTestRecord(lsn, payloadLen))
	}

	before := tail.Stats()
	require.Equal(t, totalRecs, before.Records)
	require.Equal(t, uint64(1), before.MinLSN)
	require.Equal(t, uint64(totalRecs), before.MaxLSN)
	require.Zero(t, before.EvictedRecords)
	require.Greater(t, before.Bytes, 10<<20)

	// Shrink from 16 MiB down to 64 KiB -> immediate eviction.
	tail.SetMaxBytes(shrunkCap)

	require.Equal(t, shrunkCap, tail.MaxBytes())
	after := tail.Stats()
	require.LessOrEqual(t, after.Bytes, shrunkCap)
	require.GreaterOrEqual(t, after.Records, 1)
	require.Less(t, after.Records, 10)
	require.Equal(t, uint64(totalRecs), after.MaxLSN)
	require.Equal(t, after.MaxLSN-uint64(after.Records)+1, after.MinLSN)
	require.Equal(t, uint64(totalRecs-after.Records), after.EvictedRecords)
	require.Greater(t, after.EvictedBytes, uint64(10<<20))

	// Evicted LSNs are no longer available in Range.
	_, ok := tail.Range(1, 0)
	require.False(t, ok)

	// Remaining LSNs are strictly contiguous and payload-intact.
	recs, ok := tail.Range(after.MinLSN, 0)
	require.True(t, ok)
	require.Len(t, recs, after.Records)
	for i, rec := range recs {
		wantLSN := after.MinLSN + uint64(i)
		require.Equal(t, wantLSN, rec.LSN)
		require.Equal(t, uint64(3), rec.Term)
		require.Equal(t, wantLSN, binary.LittleEndian.Uint64(rec.Payload[:8]))
	}

	// Base watermark preserves the evicted predecessor state for anchor checks.
	prevLSN, prevHash, ok := tail.PrevStateFor(after.MinLSN)
	require.True(t, ok)
	wantPrev := makeTailTestRecord(after.MinLSN-1, 8)
	require.Equal(t, wantPrev.LSN, prevLSN)
	require.Equal(t, wantPrev.PrefixHash, prevHash)
	require.True(t, tail.MatchesAnchor(wantPrev.LSN, wantPrev.Term, wantPrev.PrefixHash))

	pendingBytes, firstLen, ok := tail.PendingInfo(after.MinLSN)
	require.True(t, ok)
	require.Greater(t, pendingBytes, 0)
	require.Equal(t, payloadLen, firstLen)

	// Subsequent appends stay within the shrunk budget.
	tail.Append(makeTailTestRecord(totalRecs+1, payloadLen))
	postAppend := tail.Stats()
	require.LessOrEqual(t, postAppend.Bytes, shrunkCap)
	require.Equal(t, uint64(totalRecs+1), postAppend.MaxLSN)
	require.Equal(t, postAppend.MaxLSN-uint64(postAppend.Records)+1, postAppend.MinLSN)
}

func TestTailSetMaxBytesClampAndGrow(t *testing.T) {
	tail := NewTail(1<<20, 1024)
	for lsn := uint64(1); lsn <= 20; lsn++ {
		tail.Append(makeTailTestRecord(lsn, 1024))
	}

	// Non-positive caps clamp to 1 byte; evictLocked retains the latest record.
	tail.SetMaxBytes(0)
	require.Equal(t, 1, tail.MaxBytes())
	st := tail.Stats()
	require.Equal(t, 1, st.Records)
	require.Equal(t, uint64(20), st.MinLSN)
	require.Equal(t, uint64(20), st.MaxLSN)

	tail.SetMaxBytes(-500)
	require.Equal(t, 1, tail.MaxBytes())

	// Growing capacity back allows new entries to accumulate again.
	tail.SetMaxBytes(1 << 20)
	require.Equal(t, 1<<20, tail.MaxBytes())
	for lsn := uint64(21); lsn <= 30; lsn++ {
		tail.Append(makeTailTestRecord(lsn, 1024))
	}
	grown := tail.Stats()
	require.Equal(t, 11, grown.Records)
	require.Equal(t, uint64(20), grown.MinLSN)
	require.Equal(t, uint64(30), grown.MaxLSN)
}

func TestTailSetMaxBytesConcurrent(t *testing.T) {
	tail := NewTail(2<<20, 4096)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for lsn := uint64(1); lsn <= 300; lsn++ {
			tail.Append(makeTailTestRecord(lsn, 4096))
		}
	}()
	go func() {
		defer wg.Done()
		caps := []int64{32 << 10, 512 << 10, 16 << 10, 1 << 20, 64 << 10}
		for i := range 200 {
			tail.SetMaxBytes(caps[i%len(caps)])
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			st := tail.Stats()
			if st.Records > 0 {
				recs, ok := tail.Range(st.MinLSN, 0)
				if ok {
					for i := 1; i < len(recs); i++ {
						require.Equal(t, recs[i-1].LSN+1, recs[i].LSN)
					}
				}
			}
		}
	}()
	wg.Wait()
}

func TestTailSetMaxBytesDoesNotShrinkSubscriberBudget(t *testing.T) {
	// Default Tail initializes both ring maxBytes and subscriberMaxBytes to 128 MiB.
	tail := NewTail(0, 65536)
	require.Equal(t, defaultTailMaxBytes, tail.MaxBytes())

	// Subscribe BEFORE shrinking the tail ring to 1 MiB.
	subBeforeID, subBeforeCh, _, unsubBefore := tail.Subscribe(0, 16)
	defer unsubBefore()

	tail.SetMaxBytes(1 << 20)
	require.Equal(t, 1<<20, tail.MaxBytes())

	// Subscribe AFTER shrinking the tail ring to 1 MiB.
	subAfterID, subAfterCh, _, unsubAfter := tail.Subscribe(0, 16)
	defer unsubAfter()

	// Both existing and future subscribers must retain the 128 MiB byte budget,
	// NOT the 1 MiB ring cap.
	_, _, _, beforeMaxBytes, ok := tail.SubscriberPressure(subBeforeID)
	require.True(t, ok)
	require.Equal(t, int64(defaultTailMaxBytes), beforeMaxBytes)

	_, _, _, afterMaxBytes, ok := tail.SubscriberPressure(subAfterID)
	require.True(t, ok)
	require.Equal(t, int64(defaultTailMaxBytes), afterMaxBytes)

	// Commit a 2 MiB record (> 1 MiB ring cap) — both subscribers must receive it
	// cleanly without overflowing.
	rec := makeTailTestRecord(1, 2<<20)
	tail.Append(rec)

	require.False(t, tail.IsOverflowed(subBeforeID), "existing subscriber must not overflow on 2 MiB record after ring shrink to 1 MiB")
	require.False(t, tail.IsOverflowed(subAfterID), "new subscriber must not overflow on 2 MiB record after ring shrink to 1 MiB")
	require.Zero(t, tail.OverflowedSubscribers())

	gotBefore, openBefore := <-subBeforeCh
	require.True(t, openBefore)
	require.Equal(t, uint64(1), gotBefore.LSN)
	require.Len(t, gotBefore.Payload, 2<<20)

	gotAfter, openAfter := <-subAfterCh
	require.True(t, openAfter)
	require.Equal(t, uint64(1), gotAfter.LSN)
	require.Len(t, gotAfter.Payload, 2<<20)
}
