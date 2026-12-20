import unittest
from collections import Counter

from outer_locks import IDEM, KV, publication_delays, summarize, tally

RAW = """Samples:
contentions/count delay/nanoseconds
  10 100000: 1
  20 150000: 2 3
  30 200000: 2
  40 80000: 4
  50 60000: 5
  60 120000: 2 6
  70 60000: 7 3
Locations
  1: 0x11 M=1 sync.(*Mutex).Unlock sync/mutex.go:65:0 s=64
     pkg/experimental/statestore/kvstore/engine.(*Table).stageLocked pkg/experimental/statestore/kvstore/engine/overlay.go:333:0 s=312
  2: 0x12 M=1 sync.(*RWMutex).Unlock sync/rwmutex.go:216:0 s=201
     pkg/experimental/statestore/wal.(*WAL).appendStaged pkg/experimental/statestore/wal/wal.go:1745:0 s=1744
  3: 0x13 M=1 pkg/experimental/statestore/kvstore/engine.(*Table).stageLocked pkg/experimental/statestore/kvstore/engine/overlay.go:324:0 s=312
  4: 0x14 M=1 sync.(*Mutex).Unlock sync/mutex.go:65:0 s=64
     pkg/experimental/statestore/kvstore/engine.(*Table).Apply pkg/experimental/statestore/kvstore/engine/overlay.go:731:0 s=696
  5: 0x15 M=1 internal/sync.(*Mutex).Unlock internal/sync/mutex.go:198:0 s=187
     sync.(*Mutex).Unlock sync/mutex.go:65:0 s=64
     pkg/experimental/statestore/cluster.(*IdemStore).Claim pkg/experimental/statestore/cluster/idem_shard.go:1122:0 s=939
  6: 0x16 M=1 pkg/experimental/statestore/cluster.(*IdemStore).Claim pkg/experimental/statestore/cluster/idem_shard.go:1110:0 s=939
  7: 0x17 M=1 runtime.unlock runtime/lock_spinbit.go:270:0 s=269
Mappings
"""


class Attribution(unittest.TestCase):
    def test_unlocks(self):
        row = tally(RAW, KV)
        self.assertEqual(row["outer"], 100000)
        self.assertEqual(row["outer_events"], 10)
        self.assertEqual(row["nested_append"], 150000)
        self.assertEqual(row["nested_other"], 60000)
        self.assertEqual(row["other_qmu"], 80000)
        self.assertEqual(row["inclusive"], 310000)
        self.assertEqual(row["all_append"], 470000)
        row = tally(RAW, IDEM)
        self.assertEqual(row["outer"], 60000)
        self.assertEqual(row["nested_append"], 120000)
        self.assertEqual(row["inclusive"], 180000)
        self.assertEqual(row["other_qmu"], 0)

    def test_bad_delta(self):
        with self.assertRaises(ValueError):
            tally(RAW.replace("150000:", "-150000:"), KV)
        with self.assertRaises(ValueError):
            tally(RAW.replace("nanoseconds", "seconds"), KV)

    def test_weighted_omission(self):
        rows = {0: Counter(outer=10000, total=100000, records=10),
                1: Counter(outer=10000, total=100000, records=5)}
        r = summarize(4, "kv", rows, [15, 16])
        self.assertEqual(r["outer_us_per_record"], 1.3333)
        self.assertEqual(r["omit_low"], 1)
        self.assertEqual(r["omit_high"], 2)

    def test_ordered_unlocks_and_nested_append(self):
        ordered = (RAW.replace("overlay.go:333", "overlay.go:418")
                   .replace("overlay.go:324", "overlay.go:414")
                   .replace("overlay.go:731", "overlay.go:746")
                   .replace("idem_shard.go:1122", "idem_shard.go:814")
                   .replace("idem_shard.go:1110", "idem_shard.go:816")
                   .replace("sync.(*Mutex).Unlock sync/mutex.go:65:0 s=64\n"
                            "     pkg/experimental/statestore/cluster.",
                            "sync.(*RWMutex).RUnlock sync/rwmutex.go:122:0 s=114\n"
                            "     pkg/experimental/statestore/cluster."))
        row = tally(ordered, KV, ordered=True)
        self.assertEqual(row["publish_qmu"], 100000)
        self.assertNotIn("serial_qmu", row)
        self.assertEqual(row["nested_append"], 150000)
        self.assertEqual(row["other_qmu"], 80000)
        self.assertEqual(row["all_append"], 470000)
        self.assertEqual(row["inclusive"], 310000)
        serial = ordered.replace("overlay.go:418", "overlay.go:422").replace("overlay.go:414", "overlay.go:423")
        row = tally(serial, KV, ordered=True)
        self.assertEqual(row["serial_qmu"], 100000)
        self.assertNotIn("publish_qmu", row)
        self.assertEqual(row["nested_append"], 150000)
        row = tally(ordered, IDEM, ordered=True)
        self.assertEqual(row["idem_read"], 60000)
        self.assertNotIn("idem_write", row)
        self.assertEqual(row["nested_append"], 120000)

    def test_barriers_and_no_block_profile(self):
        raw = """Samples:
contentions/count delay/nanoseconds
   1 10000: 1
   2 20000: 2
   3 30000: 3
Locations
  1: 0x11 M=1 sync.(*Mutex).Unlock sync/mutex.go:65:0 s=64
     sync.(*RWMutex).Unlock sync/rwmutex.go:219:0 s=201
     cluster.(*idemStagingWrapper).Add.deferwrap1 cluster/idem_shard_adapter.go:62:0 s=62
  2: 0x12 M=1 sync.(*RWMutex).RUnlock sync/rwmutex.go:122:0 s=114
     shard.(*Runtime).stageWithHook shard/runtime_stage.go:269:0 s=125
  3: 0x13 M=1 sync.(*RWMutex).Unlock sync/rwmutex.go:216:0 s=201
     shard.(*Runtime).Fence shard/runtime_fence.go:89:0 s=68
Mappings
"""
        counts = tally(raw, IDEM, ordered=True)
        counts["records"] = 10
        row = summarize(4, "run_idem", {0: counts}, [60], ordered=True)
        self.assertEqual(row["idem_write_us_per_record"], 1)
        self.assertEqual(row["stage_read_us_per_record"], 2)
        self.assertEqual(row["fence_write_us_per_record"], 3)
        self.assertIsNone(row["publication_wait_us_per_record"])
        self.assertIsNone(row["serial_qmu_us_per_record"])
        self.assertEqual(row["block_profiles"], 0)

    def test_publication_block_sites(self):
        raw = """Samples:
contentions/count delay/nanoseconds
   1 10000: 1 2
   2 20000: 1 3
   3 30000: 1 4
Locations
  1: 0x11 M=1 sync.(*WaitGroup).Wait sync/waitgroup.go:203:0 s=188
  2: 0x12 M=1 shard.(*Runtime).StageOrdered.func2 shard/runtime_order.go:75:0 s=72
  3: 0x13 M=1 shard.(*publicationOrder).waitThrough shard/runtime_order.go:48:0 s=45
  4: 0x14 M=1 shard.(*Runtime).StageOrdered.func2 shard/runtime_order.go:80:0 s=72
Mappings
"""
        counts = publication_delays(raw)
        self.assertEqual(counts["publication_wait"], 10000)
        self.assertEqual(counts["commit_wait"], 20000)
        self.assertEqual(counts["commit_wait_events"], 2)
