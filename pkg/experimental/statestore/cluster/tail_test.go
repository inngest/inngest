package cluster_test

import (
	"bytes"
	"reflect"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func makeTestWALRec(shardID uint32, term, lsn uint64, prevHash uint64, payload []byte) wal.Record {
	ph := wal.NextPrefixHash(prevHash, term, lsn, wal.RecSaveStep, payload)
	return wal.Record{
		Type:       wal.RecSaveStep,
		ShardID:    shardID,
		Term:       term,
		LSN:        lsn,
		PrefixHash: ph,
		Payload:    payload,
	}
}

func TestTailEvictionAndRange(t *testing.T) {
	// Cap at 5 records and generous bytes.
	tail := cluster.NewTail(1<<20, 5)

	var prevHash uint64
	for lsn := uint64(1); lsn <= 10; lsn++ {
		rec := makeTestWALRec(1, 1, lsn, prevHash, []byte("hello"))
		prevHash = rec.PrefixHash
		tail.Append(rec)
	}

	if got := tail.MinLSN(); got != 6 {
		t.Fatalf("MinLSN = %d, want 6", got)
	}
	if got := tail.MaxLSN(); got != 10 {
		t.Fatalf("MaxLSN = %d, want 10", got)
	}
	stats := tail.Stats()
	if stats.Records != 5 || stats.EvictedRecords != 5 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Evicted LSNs return ok=false.
	if _, ok := tail.Range(5, 1<<20); ok {
		t.Fatal("Range(5) expected ok=false after eviction")
	}

	// Available suffix returns contiguous records.
	recs, ok := tail.Range(6, 1<<20)
	if !ok || len(recs) != 5 {
		t.Fatalf("Range(6) = (%d recs, ok=%v), want (5, true)", len(recs), ok)
	}
	for i, rec := range recs {
		wantLSN := uint64(6 + i)
		if rec.LSN != wantLSN {
			t.Fatalf("rec[%d].LSN = %d, want %d", i, rec.LSN, wantLSN)
		}
	}

	// Head+1 returns (nil, true).
	recs, ok = tail.Range(11, 1<<20)
	if !ok || len(recs) != 0 {
		t.Fatalf("Range(11) = (%d recs, ok=%v), want (0, true)", len(recs), ok)
	}

	// Beyond head+1 returns ok=false.
	if _, ok := tail.Range(12, 1<<20); ok {
		t.Fatal("Range(12) expected ok=false")
	}

	// Byte-capped eviction keeps contiguous suffix and always serves at least one oversized record.
	byteTail := cluster.NewTail(256, 100)
	var ph uint64
	for lsn := uint64(1); lsn <= 5; lsn++ {
		rec := makeTestWALRec(1, 1, lsn, ph, bytes.Repeat([]byte{byte(lsn)}, 100))
		ph = rec.PrefixHash
		byteTail.Append(rec)
	}
	if byteTail.Stats().EvictedRecords == 0 {
		t.Fatal("expected byte-cap evictions")
	}
	// Oversized single record exceeds maxBytes in Range, yet Range must still return 1 record.
	huge := makeTestWALRec(1, 1, 6, ph, bytes.Repeat([]byte{'X'}, 2048))
	byteTail.Append(huge)
	gotRecs, ok := byteTail.Range(6, 128)
	if !ok || len(gotRecs) != 1 || gotRecs[0].LSN != 6 || len(gotRecs[0].Payload) != 2048 {
		t.Fatalf("Range for oversized record failed: len=%d ok=%v", len(gotRecs), ok)
	}
}

func TestTailSubscribeAndOverflowAbort(t *testing.T) {
	tail := cluster.NewTail(1<<20, 1024)

	var prevHash uint64
	for lsn := uint64(1); lsn <= 3; lsn++ {
		rec := makeTestWALRec(1, 1, lsn, prevHash, []byte("seed"))
		prevHash = rec.PrefixHash
		tail.Append(rec)
	}

	// Healthy subscriber with plenty of buffer and slow subscriber with buffer size 2.
	healthyID, healthyCh, snap1, unsubHealthy := tail.Subscribe(0, 64)
	defer unsubHealthy()
	slowID, slowCh, snap2, unsubSlow := tail.Subscribe(0, 2)
	defer unsubSlow()

	if snap1 != 3 || snap2 != 3 {
		t.Fatalf("snapLSN = (%d, %d), want (3, 3)", snap1, snap2)
	}

	// Append 10 records without draining slowCh; Append must NEVER block.
	for lsn := uint64(4); lsn <= 13; lsn++ {
		rec := makeTestWALRec(1, 1, lsn, prevHash, []byte("live"))
		prevHash = rec.PrefixHash
		tail.Append(rec)
	}

	if !tail.IsOverflowed(slowID) {
		t.Fatal("expected slow subscriber to be marked overflowed")
	}
	if tail.IsOverflowed(healthyID) {
		t.Fatal("healthy subscriber should not be marked overflowed")
	}
	if tail.Stats().OverflowedSubscribers != 1 {
		t.Fatalf("OverflowedSubscribers = %d, want 1", tail.Stats().OverflowedSubscribers)
	}

	// Slow channel must eventually reach closed state after draining its 2 buffered records.
	drainedSlow := 0
	for range slowCh {
		drainedSlow++
	}
	if drainedSlow != 2 {
		t.Fatalf("slowCh drained %d records before close, want 2", drainedSlow)
	}

	// Healthy subscriber must receive all 10 records LSN 4..13 in strict order.
	for want := uint64(4); want <= 13; want++ {
		rec := <-healthyCh
		if rec.LSN != want {
			t.Fatalf("healthyCh got LSN %d, want %d", rec.LSN, want)
		}
	}
}

func TestTailConcurrentAccessRace(t *testing.T) {
	tail := cluster.NewTail(64<<10, 128)
	var wg sync.WaitGroup

	// Concurrent writer.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var ph uint64
		for lsn := uint64(1); lsn <= 500; lsn++ {
			rec := makeTestWALRec(1, 1, lsn, ph, []byte("concurrent-payload"))
			ph = rec.PrefixHash
			tail.Append(rec)
		}
	}()

	// Concurrent readers and subscribers.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ch, _, unsub := tail.Subscribe(0, 32)
			defer unsub()
			for i := 0; i < 100; i++ {
				minLSN := tail.MinLSN()
				if minLSN > 0 {
					_, _ = tail.Range(minLSN, 4096)
				}
				select {
				case _, ok := <-ch:
					if !ok {
						return
					}
				default:
				}
			}
		}()
	}
	wg.Wait()
}

func TestCodecRoundTrips(t *testing.T) {
	rec := makeTestWALRec(7, 2, 42, 12345, []byte("payload-bytes"))

	batchIn := cluster.ReplBatchMsg{
		ShardID:            7,
		Epoch:              3,
		Term:               2,
		PrevLSN:            41,
		PrevPrefixHash:     12345,
		LeaderCommittedLSN: 40,
		TruncateToLSN:      38,
		TruncateToTerm:     1,
		TruncateToHash:     98765,
		Records:            []wal.Record{rec},
	}
	batchOut, err := cluster.DecodeReplBatch(cluster.EncodeReplBatch(batchIn))
	if err != nil {
		t.Fatalf("DecodeReplBatch: %v", err)
	}
	if !reflect.DeepEqual(batchOut, batchIn) {
		t.Fatalf("ReplBatch mismatch: got %+v, want %+v", batchOut, batchIn)
	}

	ackIn := cluster.ReplAckMsg{
		ShardID: 7, Epoch: 3, Term: 2, OK: false, NeedCatchup: false, NeedTruncate: true,
		LastTerm: 2, DurableLSN: 42, AppliedLSN: 40, PrefixHash: rec.PrefixHash, ApplyLatencyUS: 150,
		BootID: "boot-7",
		Anchors: []cluster.LogAnchor{
			{LSN: 42, Term: 2, PrefixHash: rec.PrefixHash},
			{LSN: 41, Term: 1, PrefixHash: 12345},
		},
	}
	ackOut, err := cluster.DecodeReplAck(cluster.EncodeReplAck(ackIn))
	if err != nil || !reflect.DeepEqual(ackOut, ackIn) {
		t.Fatalf("ReplAck mismatch: out=%+v err=%v", ackOut, err)
	}

	repReplyIn := cluster.ReportReply{
		TableVersion:    12,
		RaftLeaderNowMS: 1_700_000_000_000,
		LeaseTTL:        cluster.DefaultLeaseTTL,
		LeaderID:        "coord-1",
		GrantedShards:   map[uint32]uint64{1: 3, 7: 2},
	}
	repBytes, err := cluster.EncodeReportResp(repReplyIn, nil)
	if err != nil {
		t.Fatalf("EncodeReportResp: %v", err)
	}
	repReplyOut, err := cluster.DecodeReportResp(repBytes)
	if err != nil || repReplyOut.TableVersion != 12 || repReplyOut.LeaseTTL != cluster.DefaultLeaseTTL || repReplyOut.GrantedShards[1] != 3 || repReplyOut.GrantedShards[7] != 2 {
		t.Fatalf("ReportResp mismatch: out=%+v err=%v", repReplyOut, err)
	}

	startIn := cluster.CatchupStartRespMsg{
		ShardID: 7, OK: true, SessionID: 99, Term: 2, SnapLSN: 40, PrefixHash: 777,
		ColdBlocks:  []cluster.CatchupBlockInfo{{BlockID: 1, Filename: "blk_000001.dat", Size: 4096, Checksum: 0xdeadbeef, IsJumbo: false, BlockEpoch: 3}},
		AuxSegments: []cluster.CatchupAuxInfo{{Filename: "MANIFEST-000001", Size: 128, Checksum: 0x12345678, Kind: "pebble", SegID: 1}},
	}
	startOut, err := cluster.DecodeCatchupStartResp(cluster.EncodeCatchupStartResp(startIn))
	if err != nil || startOut.SessionID != 99 || len(startOut.ColdBlocks) != 1 || startOut.ColdBlocks[0].Checksum != 0xdeadbeef ||
		len(startOut.AuxSegments) != 1 || startOut.AuxSegments[0].Checksum != 0x12345678 {
		t.Fatalf("CatchupStartResp mismatch: out=%+v err=%v", startOut, err)
	}

	npIn := cluster.NotPrimaryError{ShardID: 7, PrimaryNode: "n2", PrimaryAddr: "10.0.0.2:9000", Epoch: 4, Term: 3, TableVersion: 12, Reason: "expired"}
	npOut, err := cluster.DecodeNotPrimaryError(cluster.EncodeNotPrimaryError(npIn))
	if err != nil || npOut != npIn {
		t.Fatalf("NotPrimaryError mismatch: out=%+v err=%v", npOut, err)
	}

	wsIn := cluster.WrongShardError{ShardID: 7, ExpectedShardID: 9, TableVersion: 12, Reason: "epoch moved"}
	wsOut, err := cluster.DecodeWrongShardError(cluster.EncodeWrongShardError(wsIn))
	if err != nil || wsOut != wsIn {
		t.Fatalf("WrongShardError mismatch: out=%+v err=%v", wsOut, err)
	}
}

func TestTailConcurrentOutOfOrderAppendOrdering(t *testing.T) {
	const totalRecords = 2000
	tail := cluster.NewTail(16<<20, totalRecords+16)

	// Pre-build a contiguous LSN chain 1..totalRecords.
	recs := make([]wal.Record, totalRecords)
	var ph uint64
	for i := range totalRecords {
		lsn := uint64(i + 1)
		recs[i] = makeTestWALRec(1, 1, lsn, ph, []byte("ooo-payload"))
		ph = recs[i].PrefixHash
	}

	// Subscribe at base (snapLSN == 0) to verify strict ascending delivery.
	subID, ch, snapLSN, unsub := tail.Subscribe(0, totalRecords+16)
	defer unsub()
	if snapLSN != 0 {
		t.Fatalf("snapLSN = %d, want 0", snapLSN)
	}

	// Fan out concurrent writers appending stripes out of order (including
	// reversed blocks within each worker).
	const workers = 8
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			// Process in chunks of 32 records reversed within each chunk so LSNs
			// reliably arrive out of order across concurrent goroutines.
			for base := worker * 32; base < totalRecords; base += workers * 32 {
				end := min(base+32, totalRecords)
				for idx := end - 1; idx >= base; idx-- {
					tail.Append(recs[idx])
				}
			}
		}(w)
	}
	wg.Wait()

	if tail.IsOverflowed(subID) {
		t.Fatal("subscriber unexpectedly overflowed")
	}
	if got := tail.MinLSN(); got != 1 {
		t.Fatalf("MinLSN = %d, want 1", got)
	}
	if got := tail.MaxLSN(); got != totalRecords {
		t.Fatalf("MaxLSN = %d, want %d", got, totalRecords)
	}

	gotRange, ok := tail.Range(1, 32<<20)
	if !ok || len(gotRange) != totalRecords {
		t.Fatalf("Range(1) = (%d recs, ok=%v), want (%d, true)", len(gotRange), ok, totalRecords)
	}
	for i, r := range gotRange {
		if r.LSN != uint64(i+1) || r.PrefixHash != recs[i].PrefixHash {
			t.Fatalf("Range[%d] = (lsn=%d hash=%x), want (lsn=%d hash=%x)", i, r.LSN, r.PrefixHash, i+1, recs[i].PrefixHash)
		}
	}

	for want := uint64(1); want <= totalRecords; want++ {
		r := <-ch
		if r.LSN != want {
			t.Fatalf("subscriber received out-of-order LSN %d, want %d", r.LSN, want)
		}
	}
}

func TestTailSubscriberByteCapOverflowAndAck(t *testing.T) {
	// Default tail cap (128 MiB) retains at least 10 x 8 MiB records without
	// evicting the first record.
	defaultTail := cluster.NewTail(0, 0)
	bigPayload := make([]byte, 8<<20)
	var ph uint64
	for lsn := uint64(1); lsn <= 10; lsn++ {
		rec := makeTestWALRec(1, 1, lsn, ph, bigPayload)
		ph = rec.PrefixHash
		defaultTail.Append(rec)
	}
	if got := defaultTail.MinLSN(); got != 1 {
		t.Fatalf("default tail MinLSN = %d after 80 MiB, want 1", got)
	}

	// Unread subscriber with huge record capacity (1024) must still overflow
	// once queued bytes exceed the tail's 16 MiB byte budget.
	tail := cluster.NewTail(16<<20, 1024)
	slowID, slowCh, _, unsubSlow := tail.Subscribe(0, 1024)
	defer unsubSlow()
	activeID, activeCh, _, unsubActive := tail.Subscribe(0, 1024)
	defer unsubActive()

	chunk := make([]byte, 7<<20) // 7 MiB + 64B overhead; 2 fit in 16 MiB, 3rd exceeds 16 MiB.
	ph = 0
	for lsn := uint64(1); lsn <= 6; lsn++ {
		rec := makeTestWALRec(1, 1, lsn, ph, chunk)
		ph = rec.PrefixHash
		tail.Append(rec)

		// Active subscriber immediately drains and acknowledges bytes so it
		// stays well below the 16 MiB cap across 42 MiB of streamed records.
		got := <-activeCh
		if got.LSN != lsn {
			t.Fatalf("active subscriber LSN = %d, want %d", got.LSN, lsn)
		}
		tail.AckSubscriberRecord(activeID, got)
	}

	if !tail.IsOverflowed(slowID) {
		t.Fatal("expected unread subscriber to overflow on byte cap")
	}
	if tail.IsOverflowed(activeID) {
		t.Fatal("active subscriber unexpectedly overflowed after acking consumed records")
	}
	if got := tail.Stats().OverflowedSubscribers; got != 1 {
		t.Fatalf("OverflowedSubscribers = %d, want 1", got)
	}

	drained := 0
	for range slowCh {
		drained++
	}
	if drained != 2 {
		t.Fatalf("unread subscriber buffered %d records before byte-cap close, want 2", drained)
	}
}
