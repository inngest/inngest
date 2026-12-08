---
TITLE: State Store KV Shards on Pebble
AUTHOR: Tony HB
STATUS: Draft
---

# State store KV shards on Pebble

Status as of 2026-12-04: draft. Decisions 3, 4 (including overlay accounting and budget), 5,
and 6 in [Decisions needed](#decisions-needed) are resolved, and Stage 3 Pebble default mounting
is complete. Decisions 1 and 2 remain open.
The order of work is in [Stages](#stages).
Check every file and line reference below against the code before you start, because the code
will have moved.

## Goal

Give `pkg/statestore` a generic key-value store that backs loops (`pkg/execution/loops` on the
`loop-stack/7-tenants` branch) and, later, idempotency keys. The first version stores data in
Pebble. It is also the benchmark: if a custom storage engine is built later, it must beat the
numbers this version records in [Benchmark baseline](#benchmark-baseline).

Targets:
- 200M or more active loops, which is 200M to 600M keys or more, with growth toward 1B loops.
- Loop state up to 512 KiB today (`consts.MaxLoopStateSize`), and up to 8 MB in the future.
- Storage nodes can be added for one workload at a time, for example loops only or runs only.
- No domain imports in `pkg/statestore`. `import_guard_test.go` stays empty.
- No change to the PacificA protocol or the Raft table rules. The initial v1 launch build is the
  oldest supported rollback floor (`FormatVersion = 1`, WAL `segmentVersion = 1`, `wal.ckpt` v1–v3,
  batch commit watermarks).

## Decisions taken

- **Pebble is the first storage engine.** A custom engine is a later option, not part of this
  plan.
- **Commit never waits on Pebble.** A record is committed when it is durable in the shared WAL
  on every in-sync replica. Pebble holds committed records only and can lag.
- **The loops code and the `kv` contract can change.** Storage optimizations are exposed as
  opt-in interfaces and the loops code is updated to use them.
- **Pebble can be upgraded** if a newer release is needed.
- **KV shards are their own shard kind.** A workload can only have its own nodes if it has its
  own shards. Loops and idempotency keys never share a shard.
- **The end state is one store type for hash-routed shards.** Idempotency keys move onto the
  table code, in their own shard kind, as a separate track after the table passes its oracles.
  `IdemStore` is then deleted.
- **The shard lifecycle is ported, not extracted.** It is written once in the KV package, from
  the generic code in `cluster/idem_shard.go`. `IdemStore` is not edited until idempotency keys
  move. An extraction would make one interface serve two models: `IdemStore` applies uncommitted
  records to memory and keeps older versions, and the table keeps them in an overlay.
- **A list is one record for each item** (2026-12-04). The layout is in [Lists](#lists).
- **The value cap is 8 MiB and the memtable is 20 MiB** (2026-12-04). Agent history is
  expected to be a list, so few values come near the cap. Pebble copies a batch into the
  memtable only below about half the memtable, which is 10 MiB, so a value of the cap never
  forces a flush (`TestMaxValueStaysInMemtable`). `kvpebble.DefaultMemTableBytes` is the one
  number, and `cluster.DefaultKVMemTableBytes` takes its value. A WAL or a memory engine
  snapshot with a value above 8 MiB no longer decodes.
- **No loop data is in a deployed Redis** (2026-12-04). The `kv` contract, `kvredis` and the
  loops code are changed to match this store after the store is done. They get no code that
  reads records in the old form.

## Design

### Layers

| Layer | What it owns | New or existing |
|---|---|---|
| Shard lifecycle | WAL staging, commit wait, the pending queue on followers, fence, truncate, WAL reclaim, snapshot install, quarantine | Ported from `cluster/idem_shard.go`, where about 1,430 of 2,001 lines are this code |
| KV table | The overlay, the operations (get, set, delete, extend, list operations), version and expiry rules, the list codec | New |
| Engine interface | Apply committed records, point reads, flushed LSN, snapshot files | New, small |
| Pebble engine | Key layout, batches, flush, checkpoint | New adapter |
| Memory engine | The same interface on a Go map, with flush lag | New, for simulation and oracles |

The engine interface is the line a later custom engine implements. Nothing above it knows which
engine is in use.

### Shard kinds and node pools

- **A third shard kind for KV**, with its own shard ID list and slot table in the Raft table.
- **Six places compile today but act wrongly for a third kind.** Each gets an explicit case, and
  an unknown kind becomes an error:
  - `mountShard` (`node.go` ~1079) opens a run engine;
  - `openShardFS` (`node.go` ~1222) makes cold and aux directories;
  - catchup (`catchup.go` ~310-459, ~1401-1424) serves and installs an empty snapshot and
    reports OK;
  - `applyAddShards` (`table.go` ~1066) appends to `IdemShardIDs`;
  - `withDefaults` (`replica.go` ~177) infers a run shard;
  - metrics label the shard `unknown` (`clusterfx/metrics.go` ~181).
- **Each node has a set of shard kinds it accepts.** It is set by a flag at node start and
  stored on the node's row in the Raft table. `NodeRow` (`table.go` ~52) has no such field today.
  An empty set means every kind.
- **Every placement path reads that set**: init, `CmdAddShards`, replica replacement after a node
  is lost, and shard moves. Without it, a lost loops node has its replicas rebuilt on a runs
  node. `CmdAddShards` already takes a kind and a list of candidate nodes (`table.go` ~201).

### Routing

- **Keys route through a fixed slot table, not `hash % N`.** There are 4,096 slots.
  `slot = xxhash64(route key) & 4095`, and the Raft table maps each slot to a shard. With
  `hash % N` (`Table.RouteIdem`, `table.go` ~426), adding a shard moves almost every key.
- **Every physical key starts with its 2-byte slot.** One slot is then one contiguous key range
  in Pebble, so a later slot move reads one range.
- **A list routes by its list key.** All records of one list are on one shard.

### Growth

- **Run shards grow by a new placement epoch** (`CmdAddEpoch`). New runs go to the new shards
  and no data moves. This exists today.
- **KV shards grow by moving whole shards onto new nodes.** The key-to-shard mapping does not
  change. `PlanMoveShard` (`controller.go` ~1247) exists, and a move is a normal catchup.
- **The KV shard count is set high at init** so there are shards to move. The cost of one Pebble
  instance per shard limits how high. Track A measures that cost.
- **The protocol that moves a slot between shards is not part of this plan.** It is needed only
  to split past the initial shard count. The slot table and the key prefix are in the first
  version because they are cheap now and a change of routing rule later needs a full data move.

### Write path

One `Set`, in order:

1. The primary checks the expected version against the overlay, then the engine. Only this step
   reads. Followers never read.
2. The primary stages the record in the shared WAL and puts the entry in the overlay, marked
   uncommitted.
3. Followers write the record to their WAL, sync, and ack. They keep it in the pending queue.
4. The primary sees every in-sync ack and its own sync. The record is committed and the client
   gets its answer.
5. The primary applies committed records to the engine in batches and drops them from the
   overlay. Followers apply up to the commit point that the next batch from the primary carries.
6. Pebble flushes its memtable later. WAL below the flushed LSN can then be reclaimed.

Rules:
- **Records carry the resolved result.** A record holds the key, the new value, the new version
  and the absolute expiry that the primary computed. Apply is a blind put. A list operation logs
  the records of the items it changes and the list meta, not the list.
- **The overlay has a byte budget.** When it is full, writes fail with a retryable error. This
  bounds memory when Pebble stalls. At 8 MB per value the budget must be set in bytes, not
  entries.
- **Truncate only clears the overlay or the pending queue.** Pebble never holds an uncommitted
  record, so `prevs` chains and the full rebuild in `IdemStore.rebuildFromWAL` are not needed.

### Pebble layout

- **One Pebble instance per shard**, with one block cache shared by all instances on the node.
  A checkpoint, a wipe and a catchup then cover exactly one shard.
- **Pebble's own WAL is off.** The shared WAL is the only log.
- **Each key is two records**, both under the slot prefix.
  - A meta record: version, absolute expiry, value length, and for a list the item count, the
    byte total and the last arrival number.
  - A value record: the bytes.

  `Extend`, a version check and a list `Stat` read and write the meta record only. This is
  required at 8 MB.
- **One marker key holds the applied LSN.** Every batch writes it, so after a crash Pebble holds
  a consistent prefix of the log up to a known LSN.
- **Large values go to blob files.** `ValueSeparationPolicy` exists in the vendored v2.1.4 but is
  under `Options.Experimental` (`options.go:747`) and needs `FormatValueSeparation`. Track A
  checks its status in the newest Pebble release.
- **Batch and memtable sizes.** A batch at or above half the memtable size is handled as its own
  flushable (`open.go:222`). The memtable must be large enough that one 8 MB value is not such a
  batch, and apply batches are bounded in bytes.
- **Key encoding is private to the adapter.** No Pebble sequence number or batch format appears
  in a WAL record or in the API.

### Lists

- **Decided 2026-12-04: one record per item, landed before client wire messages are frozen.**
  Track A (`kvbench/list_layout_test.go`) showed whole-value lists cost 27.5× WAL WA on a 4 MiB
  inbox and 588× WAL WA (`2.75 GiB` WAL, 30–46 ms p99) on a 1,000-entry scope index, while
  per-item records drop WAL WA to 1.0× and unlock append-only trace lists (writing only new
  steps per commit instead of rewriting 256 KiB–4 MiB state).
- **Three record families per list**, all sharing the parent list key's `[slot:2B]` prefix and
  stripe lock (`stripeOf` hashes the parent list key):
  - **List header meta:** count, byte total, last arrival number (`LastSeq`), expiry. `Stat` and
    cap checks read only this record.
  - **Item by arrival number:** list key + big-endian `uint64` arrival number → item ID + value,
    so key order is arrival order and `Peek(limit)` / `PeekUpTo(maxSeq)` is an O(`limit`) forward
    prefix scan merged with the list's overlay.
  - **ID-to-arrival index:** list key + item ID → arrival number, for `kv.ListStore` `Push`
    dedupe/overwrite and `Remove(ids)` in O(1). Append-only trace lists can skip this family.
- **Arrival numbers never repeat:** seeded from `max(cur.LastSeq + 1, lastLSN + 1)` (the same
  `lastLSN + 1` rule as key versions, serialized per list by the stripe lock). Closes the
  `Stat.LastSeq` reuse issue across empty/clear/expiry/restart.
- **One new mutation op — range delete over a list's items and ID index (`OpDeleteListItems`).**
  `Clear`, `Sweep`, and a `Push` to an expired list put it first in the same atomic WAL record
  as their other writes so a push to an expired list never resurrects stale items.
- **A list with no items is deleted**, with its meta record. Redis keeps the counter fields of
  an empty list until the TTL (`kvredis/list.go`), which at this scale leaves hundreds of
  millions of empty keys for up to a year.
- The contract and the WAL stay engine-neutral; both `MemEngine` and `kvpebble.Engine` implement
  the ordered list-item prefix scan and `OpDeleteListItems`.

### Expiry

- The primary stamps an absolute expiry in milliseconds. Followers apply it as written.
- A read treats an expired key as missing.
- A sweeper on the primary scans meta records at a bounded rate and writes replicated delete
  records for expired keys. Followers do not expire keys on their own clocks.
- Pebble has no compaction filter, so there is no expiry at compaction. Loops delete their keys
  explicitly and the TTL is a safety net, so a slow sweep is enough.

### Restart

1. Open Pebble and read the marker LSN.
2. If the marker is above the WAL's durable LSN, follow the decision of 2026-12-02: mark the
   shard as needing catchup, move the Pebble directory to quarantine, reset, and run a full
   catchup.
3. Replay WAL records from the marker up to the persisted commit point into Pebble.
4. Put records above the commit point in the overlay or the pending queue.

### WAL reclaim

The reclaim pass reads the applied LSN, flushes Pebble, then moves the shard's WAL checkpoint to
that LSN. The fence and reset-generation guards in `IdemStore.ReclaimWAL` are ported to the
lifecycle layer. WAL kept on disk is bounded by the memtable size plus the flush lag.

### Catchup

- The primary flushes, takes a Pebble checkpoint (hard links), and sends a manifest with the
  file list, the marker LSN and an engine tag.
- Files move over the existing chunked transfer through one snapshot interface that every store
  type implements: flush for snapshot, pin files, read chunk, wipe for install, write chunk,
  finalize file, reset from snapshot, abort install, engine tag.
- That interface replaces the concrete `r.eng` and `r.idem` branches in `replica.go` and
  `catchup.go`. Today the chunk handlers serve only engine blocks and aux segments
  (`catchup.go` ~863-910), and a store that is neither type gets an empty snapshot that reports
  OK (`catchup.go` ~310-459, ~1401-1424). The run engine moves onto the same interface.
- The follower wipes its directory, receives the files, opens Pebble, checks the marker, and
  appends the shard reset record.
- A Pebble checkpoint holds only committed records, so the snapshot never passes the commit
  point.

### Limits

- **Value hard cap: 8 MiB** (`kvstore.MaxValueBytes`, lowered from 16 MiB on 2026-12-04),
  enforced by the store whatever options a caller passes. It must
  stay under the 40 MiB bulk frame (`tcp/protocol.go:27`). One list item has the same cap. A
  list has no total cap in the store. The caller sets one with `MaxItems` and `MaxBytes`, and a
  `Peek` response must fit the bulk frame.
- **Reads of large values use the bulk lane.** A `Get` request is small but its response can be
  8 MB, and the small lane rejects frames over 256 KiB (`messages.go:86`).
- **Replication already sends records over 256 KiB on the bulk lane** (`replicator.go` ~1644).

## Contract changes for loops

These are in `pkg/execution/state/kv` and `pkg/execution/loops`, outside `pkg/statestore`. The
store supports them from the first version. With 8 MB state, items 1 and 2 are required. They
are made after the store is done (2026-12-04), so the store's contract is the reference and
`kvredis` follows it.

1. **`Get` returns the expiry, and `Touch` uses `Extend`.** Today `Touch` rewrites the full
   record on every SDK request (`loops/store.go:266`, called from `executor/loop.go:257`). The
   loop record no longer stores the expiry. `Extend` does not change the version, so `Delete`
   gets an expected-expiry check. Without it `Expire` can delete a loop that a request extended
   between the read and the delete in `Expire`.
2. **`Commit` writes with the version from the request's `Load`** and reads again only on a
   conflict. Today it reads the full record again to compare `Counter` and `LoopID`. This needs
   a version that never repeats for a key. With a version that restarts at 1 after a delete, a
   run of an ended instance can match the version of the instance that replaced it, and its
   commit overwrites that record.
3. **A list `Stat`** that returns the count, the bytes and the last arrival number, and a
   **`Peek` bounded by arrival number**. The per-run inbox snapshot can then be one number per
   inbox.
4. **The subscription list is read once per `LoopReturn`.** It is read three to four times
   today.

The version never repeats for a key. The table gives a new key a first version of the shard's
last LSN plus one, and adds one on every later write of the value. A record's version is then
never above its own LSN, so a key that is deleted and created again starts above every version
it had. `kvredis` starts a new key at the server time in microseconds. `kvtest` checks "higher
than before", not "starts at 1". Storing the version costs 8 bytes in the meta record.

Optional, each with a tradeoff. All were checked against `executor/loop.go` on
`loop-stack/7-tenants`:

5. **Skip `moveLoopExpire` on commit.** The expiry item already reads the stored deadline and
   queues itself again (`checkLoopExpire`). This removes one queue requeue per commit. The
   costs: cleanup of an instance whose deadline moved earlier runs late, and every stale firing
   reads the record. With item 1 that read can be meta only.
6. **No expiry item for a loop with no scope and no subscriptions.** Its only cleanup is the
   record itself, and the key's TTL removes that. This removes one queue item per such loop.
   The cost: an expired record stays on disk for up to `ExpiredTTL` (7 days).
7. **The scope index on the scan interface**, keyed by tenant, scope, function and key. This
   removes the 1,000-loop cap, the 4 MiB `Peek(0)` and the single hot key. The cost: that
   namespace needs an engine with ordered scans (rule 3 below).

## Rules that keep a custom engine possible

1. Nothing from Pebble in the WAL or the API.
2. The catchup manifest carries an engine tag. The first version streams Pebble files. At a
   transition the binary carries both engines and a logical export (iterate and send entries),
   so a replica on the new engine catches up from a Pebble primary.
3. Range scans, if added, go in a separate opt-in interface. The main contract stays point
   operations, plus the ordered read of the items of one list.
4. The replica determinism oracle compares logical state (key, value, version, expiry), not
   files.

Replicas in one shard apply the same logical records, so they can run different engines. The
transition is a rolling replace: add a replica on the new engine, let it catch up, remove an old
one. Engines can also differ by namespace, for example a custom value log for large loop state
and Pebble for small sorted data.

## Stages

Stage 0 is serial. Stage 1 has six tracks that run in parallel. Stage 2 is serial with one
owner. Stage 3 has four tracks in parallel. The critical path is stage 0, track B, stage 2, then
the gates.

### Stage 0: blockers

- [ ] Answer the open items in [Decisions needed](#decisions-needed) that block a track.
- [x] Freeze four contracts: the engine interface, the WAL record layout for put, delete and
      meta-only writes, the public KV types, and the boundary between lifecycle and table. They
      are the files `doc.go`, `types.go`, `key.go`, `mutation.go`, `engine.go` and `log.go` in
      `pkg/statestore/kvstore`. List records are not part of the freeze. Whole-value lists need
      only put.

### Stage 1: parallel tracks

| Track | Files | Needs | Depends on the Pebble decision |
|---|---|---|---|
| A. Spike and workload generator | New bench directory | Nothing | It makes the decision |
| B. Table | `pkg/statestore/kvstore` | Stage 0 | No |
| C. Pebble engine | `pkg/statestore/kvstore/kvpebble` | Stage 0, tuning from A | Yes |
| D1. Snapshot interface | `replica.go`, `catchup.go`, run engine | Nothing | No |
| D2. Slot routing and node kinds | `table.go`, client routing, controller placement | Nothing | No |
| E. Loops contract | Loops branch, outside `pkg/statestore` | Nothing | No |

Tracks A, B and C are new directories. Tracks D1 and D2 change files that are edited by other
work, so each lands early as one small change.

#### Track A: spike and workload generator

- [x] Workload generator for the loop lifecycle (`pkg/statestore/kvstore/kvbench/workload.go`).
      Every later benchmark uses it.
- [x] Check the newest Pebble release for value separation status. An upgrade must keep
      `github.com/inngest/expr` building, because it also requires `pebble/v2`.
- [x] Measure write amplification and write latency for overwrites of 2 KiB, 512 KiB and 8 MB
      values, with value separation on and off.
- [x] Measure disk reads per cold `Get` at about 50M keys with a 2 GB and a 4 GB block cache.
- [x] Measure the WAL and Pebble write cost of whole-value lists for an inbox near 4 MiB and a
      scope index near 1,000 entries (`kvbench/list_layout_test.go`). Numbers below.
- [x] Measure Go heap and GC cost of the block cache without cgo. Release builds set
      `CGO_ENABLED=0` (`.goreleaser.yml:11`), and Pebble then allocates the cache on the Go
      heap (`internal/manual/manual_nocgo.go`).
- [x] Measure memory, open files and idle CPU for 16, 64 and 256 Pebble instances on one node
      with a shared block cache (`kvbench/multi_instance_test.go`). Numbers below.
- [x] Go on Pebble `v2.1.4`/`v2.1.7` from spike, multi-instance, list-layout, and table-on-Pebble
      numbers below.

**Track A spike results (2026-12-03, Apple M4 Max, Go 1.27.3, vendored Pebble `v2.1.4`, `DisableWAL: true`, `MemTableSize: 64 MiB`, `FormatValueSeparation`):**

- **Version & `expr` compatibility:** Vendored `v2.1.4`; latest tagged `v2` is `v2.1.7` (`v2.1.5` fixes checkpointing `ingestedFlushable` SSTs). `v2.1.4 → v2.1.7` is 100% compatible with `github.com/inngest/expr`; untagged upstream `master` breaks `expr` (`FilterPolicy`/`TableFilter` replaced).
- **Metrics gotcha in `v2.1.4`/`v2.1.7`:** `compaction.go:3451-3454` sets both `BlobBytesFlushed` and `BlobBytesCompacted` on L0 flush, double-counting flushed blob bytes in `Metrics.WriteAmp()`. Benchmarks must subtract `Levels[0].BlobBytesFlushed` or count physical VFS bytes directly.
- **Overwrite write amplification & latency** (semi-compressible JSON ~1.3–1.4× Snappy; atomic `[m:k]` + `[v:k]` + `sys:lsn` batch; ground-truth VFS physical bytes; ValSep ON uses `MinimumSize: 16 KiB`, `MaxBlobReferenceDepth: 10`, `TargetGarbageRatio: 0.20`, `RewriteMinimumAge: 5m`):

  | Case | Logical | Physical (SST / Blob) | Overwrite WA | Space Amp | Lat `p50 / p99 / p99.9` | Stalls |
  |---|---:|---:|---:|---:|---|---:|
  | 2 KiB — ValSep OFF | 522.4 MiB | 682.9 MiB (682.9 / 0) | 1.31× | 1.04× | `1.25µs / 3.54µs / 24.8µs` | 2 (1.04s) |
  | 512 KiB Deep LSM (1 GiB, 4L) — OFF | 768.2 MiB | 2,111.0 MiB (2,110.9 / 0) | 2.75× | 0.84× | `20.3µs / 243µs / 813ms` | 6 (4.32s) |
  | 512 KiB Deep LSM (1 GiB, 4L) — ON | 768.2 MiB | 739.6 MiB (0.9 / 738.6) | 0.96× | 1.20× | `20.5µs / 315µs / 520ms` | 5 (3.21s) |
  | 8 MB Deep LSM (1.6 GiB, 4L) — OFF | 1,024.0 MiB | 1,638.5 MiB (1,638.4 / 0) | 1.60× | 0.83× | `392µs / 562ms / 574ms` | 7 (2.48s) |
  | 8 MB Deep LSM (1.6 GiB, 4L) — ON | 1,024.0 MiB | 730.4 MiB (0.4 / 730.0) | 0.71× | 0.83× | `477µs / 533ms / 586ms` | 8 (2.38s) |
  | `Extend` (`[m:k]`-only on 8 MB DB, 2k ops) | 177.7 KiB | 8.79 KiB (0 blob) | — | — | `1.17µs / 1.96µs / 8.75µs` | 0 |

  Value separation cuts physical writes 52–65% on 512 KiB / 8 MB values with `0.0 MiB` blob compaction rewrites on 8 MB; `[m:k]`-only `Extend` is ~530× faster at p50 and >160,000× faster at p99. The 200–580ms write stalls under saturated 8 MB overwrites validate both the byte-budgeted overlay and separate KV shards.
- **Cold `Get` disk reads & index/filter footprint** (2M Pebble keys = 1M loops × `[m:k]` + `[v:k]`, 52B random keys, 4-level LSM, 10-bit Bloom filter):
  - Default 4 KiB blocks / 4 KiB index: `9.20 B/key` (`7.94 B` index + `1.26 B` filter) → ~439 MiB at 50M keys; `1.18`–`2.13` `ReadAt`/Get.
  - Tuned **32 KiB data blocks / 256 KiB index blocks**: **`1.56 B/key`** (`0.31 B` index + `1.25 B` filter) → **~75 MiB at 50M keys** (~150 MiB at 100M keys, ~1.5 GiB at 1B keys); **`1.01` `ReadAt`/cold `Get`** across a 4-level LSM.
- **Block cache without cgo (`CGO_ENABLED=0` vs `CGO_ENABLED=1`, isolated processes, 590 MiB DB):**
  - `CGO=0`, 512 MiB cache: `HeapAlloc=586.9 MiB`, `NextGC=1,048 MiB`, `RSS=1,152 MiB`, 2 GCs, `maxPause=0.109ms`, read `p50/p99/p99.9 = 2.0µs / 28.9µs / 43.8µs`.
  - `CGO=1`, 512 MiB cache: `HeapAlloc=3.7 MiB`, `NextGC=4.4 MiB`, `RSS=744 MiB`, 3 GCs, `maxPause=0.123ms`, read `2.4µs / 24.8µs / 41.5µs`.
  - `CGO=0`, 64 MiB cache: `HeapAlloc=72.0 MiB`, `RSS=404 MiB`, 39 GCs, `maxPause=0.126ms`, read `18.1µs / 32.2µs / 104.3µs`.
  - `CGO=1`, 64 MiB cache: `HeapAlloc=3.0 MiB`, `RSS=285 MiB`, 3 GCs, `maxPause=0.215ms`, read `16.8µs / 25.1µs / 36.8µs`.
  - Because `[]byte` slabs are `noscan`, GC pauses stay ~0.11ms under `CGO=0`; the real cost is ~2× RSS headroom from `GOGC` on large caches.
- **Crash boundary proof (`vfs.NewCrashableMem` + `CrashClone`):**
  - Confirmed `Checkpoint(WithFlushedWAL())` without explicit `db.Flush()` loses 100% of unflushed memtable writes when `DisableWAL: true` (`checkpoint.go:165`).
  - Confirmed `meta:lsn` + `db.Flush()` + `db.Checkpoint()` passes 50/50 flush clones, 10/10 checkpoint clones, and 5/5 mid-unflushed clones with 0 corruptions for both ValSep OFF and ValSep ON (13 live `.blob` files across 2 KiB / 512 KiB / 4 MB values).
- **Multi-instance Pebble overhead (`kvbench/multi_instance_test.go`, `CGO_ENABLED=0`, isolated subprocesses):**
  - Pebble v2.1.4 starts each instance with a `256 KiB` memtable and doubles up to `MemTableBytes`, **and** holds 1 recycled memtable in `d.memTableRecycle` → **`2 × MemTableBytes` per warmed shard** in both RAM and `pebble.Cache.Reserve()`. When `shardsPerNode × 2 × MemTableBytes >= CacheSize`, the shared block cache collapses to `1 B` (`0.0%` hit rate).
  - Fixed per-shard overhead: `~22` goroutines, `~8` base FDs (+ SST/blob FDs), `~0.4–0.5 ms/s` idle CPU.

  | Shards/node | `MemTable` | Cache | Phase | RSS | HeapAlloc | Cache Hit | FDs | Goroutines | Idle CPU |
  |---:|---:|---:|---|---:|---:|---:|---:|---:|---:|
  | 16 | 64 MiB | 1024 MiB | warmed_full_mt | 3,617 MiB | 2,566 MiB | **0.0%** | 192 | 354 | 9.9 ms/s |
  | 16 | 32 MiB | 1024 MiB | warmed_full_mt | 1,750 MiB | 1,318 MiB | **0.0%** | 192 | 354 | 8.3 ms/s |
  | **16** | **20 MiB** | **1024 MiB** | **warmed_full_mt** | **992 MiB** | **793 MiB** | **100.0%** | **207** | **354** | **9.4 ms/s** |
  | 64 | 20 MiB | 1024 MiB | warmed_full_mt | 4,120 MiB | 3,117 MiB | **0.0%** | 820 | 1,410 | 28.0 ms/s |
  | 256 | 20 MiB | 1024 MiB | flushed (unwarmed) | 329 MiB | 329 MiB | 100.0% | 2,309 | 5,634 | 91.9 ms/s |

- **Whole-value vs. per-item list layout (`kvbench/list_layout_test.go`, `ValSep ON @ 16 KiB`):**

  | Workload | Layout | Logical | WAL Written (WA) | Pebble VFS (WA) | Wall | Push p50/p99 | OW p50/p99 | Peek |
  |---|---|---:|---:|---:|---:|---|---|---|
  | `loop_inbox` (50 × 80 KiB) | whole-value | 3.91 MiB | **107.46 MiB (27.5×)** | 2.02 MiB (0.52×) | 42ms | 256µs / 561µs | — | 31µs |
  | `loop_inbox` (50 × 80 KiB) | per-item | 3.91 MiB | **3.91 MiB (1.0×)** | 0.00 MiB (0.00×) | 15ms | 14µs / 69µs | — | 36µs |
  | `loop_scope_idx` (1k × 1 KiB + 200 OW) | whole-value | 1.17 MiB | **702.91 MiB (599.8×)** | 2.74 MiB (2.33×) | 250ms | 37µs / 178µs | 93µs / 9.11ms | 50µs |
  | `loop_scope_idx` (1k × 1 KiB + 200 OW) | per-item | 1.17 MiB | **1.32 MiB (1.1×)** | 0.51 MiB (0.44×) | 18ms | 2µs / 6µs | 4µs / 13µs | 275µs |
  | `loop_scope_idx` (1k × 4 KiB + 200 OW) | whole-value | 4.69 MiB | **2,755 MiB (587.8×)** | **88.12 MiB (18.8×)** | **1.70s** | 154µs / 30.7ms | 329µs / 46.3ms | 165µs |
  | `loop_scope_idx` (1k × 4 KiB + 200 OW) | per-item | 4.69 MiB | **4.83 MiB (1.0×)** | **2.55 MiB (0.54×)** | **28ms** | 3µs / 7µs | 3µs / 5µs | 458µs |

  Whole-value lists are only viable if `loop_scope_idx` moves onto ordered scans (contract #7) and `loop_inbox` stays small (<10 items / <64 KiB). If 4 MiB inboxes or 1,000-entry lists are supported in v1, per-item sub-keys (`[list_meta]` + `[list_seq]` + `[list_id]`) cut WAL/replication bytes 27×–588× and Pebble writes 35×.
- **No-cluster `kvstore.Table` on `kvpebble.Engine` (`kvbench/table_bench_test.go`, `CGO_ENABLED=0`, `ValSep ON @ 16 KiB`):**
  - Mixed (2 KiB / 512 KiB / 8 MiB): `356.8k ops/s` (`LocalLog`, `0.52×` Pebble WA) / `26.1k ops/s` (`RealWAL T=2ms, 8w`, `0.42×` Pebble WA); `Get p50=2.7–4.2µs`, `Extend p50=1.2–2.5µs`, `Set p50=1.6–3.5µs`.
  - Fixed-512B: `508.8k ops/s` (`LocalLog`, **4 allocs per 9-op loop run**) / `231.4k ops/s` (`RealWAL T=2ms, 8w`).
  - Fixed-64KiB: `299.8k ops/s` (`LocalLog`, `0.43×` Pebble WA) / `7.6k ops/s` (`RealWAL T=2ms, 8w`, `0.41×` Pebble WA).
  - Fixed-8MiB: `358 ops/s` (`LocalLog`, `318 MiB/s`, `0.61×` Pebble WA) / `224 ops/s` (`RealWAL T=2ms, 4w`, `199 MiB/s`, `0.61×` Pebble WA).

#### Track B: table

In this order:

- [x] Reference model of the `kv` and `kv.ListStore` contract, and a conformance suite in
      `pkg/statestore` that runs against it. The suite includes: a write without a TTL removes
      the expiry; a `Remove` that removes nothing does not change the expiry; an overwrite keeps
      the arrival position; an expired key reads as missing.
- [x] Memory engine that loses unflushed records on a simulated crash.
- [x] Table operations: get, set with expected version, delete, extend.
- [x] Overlay with a byte budget, commit wait on reads, truncate.
- [x] Lifecycle port (`pkg/statestore/cluster/kv_shard.go`, `kv_shard_snapshot.go`, `wal.RecKVOp = 17`),
      with lifecycle tests ported beside it (`kv_shard_test.go`, running on both `MemEngine` and
      `kvpebble.Engine`): snapshot, quarantine, replay, suffix truncation, restart safety, deferred
      apply (`ApplyPersisted`) and `Replica.RunFullCatchup` / engine-tag mismatch.
- [x] List codec as pure functions on the primary, the four list operations and `Stat`.
- [x] Reference oracle and replica determinism oracle on logical state.
- [x] `puritycheck` covers the apply path.
- [x] Alloc budgets as tests (`testing.AllocsPerRun`) for `Extend`, `Set` and `Get`.

#### Track C: Pebble engine

- [x] Adapter: key layout, batched apply, marker key, flush, checkpoint.
- [x] Wipe, restart and quarantine paths (`PebbleKVSnapshotter` in `cluster/kv_shard_snapshot.go`,
      plus `Open` recovery and `install.inprogress` marker). Still open: first-`Open` crash retry
      on an empty shard (`marker = 0`) under injected I/O errors.
- [x] Differential oracle: the same record stream into the memory engine and into Pebble.
- [x] Crash tests on Pebble's `vfs.NewCrashableMem` with `CrashClone`, before, during and after
      the marker batch, the flush and the checkpoint. The pass rule is no lost committed record,
      no uncommitted record in Pebble, and no difference from the memory engine.
- [ ] Injected I/O errors (`vfs/errorfs`, not vendored yet) in the manifest update, the
      checkpoint and the checkpoint install. Only an error during a flush is tested today.
- [x] Sweep as a table operation (`Table.Sweep`). The timer that runs it on the primary is
      stage 2.
- [x] Benchmark of the table on Pebble with no cluster (`kvbench/table_bench_test.go`), with the
      generator from track A.

#### Track F: formal model

- [x] `KVPipeline.tla` in `pkg/statestore/cluster/spec`, with `KVPipeline.cfg` and 15
      `KVPipeline_Bug*.cfg`. It models stage, commit, a two-phase apply, overlay drop, flush, reclaim,
      checkpoint, truncate, crash recovery, quarantine and install for one KV shard, with 12
      invariants. `make statestore-tla` checks the design (219,702 states at `MaxLSN = 3`).
      `make statestore-tla-bugs` checks that each bug configuration fails.
- [x] The header of `KVPipeline.tla` maps each variable and action to `KVShard`, `Table` and
      `Engine` names. It lists one difference between the code and the spec: no node loop
      calls `WAL.PersistCommittedAll` and `KVShard.NotifyPersistedCommit`. Remove the line when
      the loop lands in stage 2.
- [x] `everystate conform` against `KVPipeline.tla`
      (`cluster/kv_pipeline_conformance_test.go`, `spec/KVPipeline_Conformance.cfg` with
      `MaxLSN = 8` and every bug constant `FALSE`). `TestKVPipelineEverystateConform` drives
      one primary `KVShard` from one goroutine, on the memory engine and on Pebble, through
      five scenarios: stage, commit, persist, apply, flush and reclaim; snapshot export and
      restart; fence and truncate; quarantine with a second crash, then catchup; install with
      an apply and a reclaim that started before it. Three changed traces must be refused.
- [x] `make statestore-tla-conform` runs `TestKVPipelineEverystateConform`.
- [x] A follower trace (`Follower_ApplyReplicated_Commit_Truncate_Reset`).
- [x] The same check on traces from the cluster simulation, with hooks in `kv_shard.go`
      (`KVShardConfig.TraceSink` emitting `KV.*` lifecycle transitions, `Node.PersistKVCommitsNow`
      emitting `KV.PersistCommit`, and `TestKVPipelineClusterEverystateConform` +
      `TestKVPipelineClusterConformChaos` in `cluster/kv_pipeline_cluster_conformance_test.go`,
      wired into `make statestore-tla-conform`, `make statestore-tla-conform-chaos`, and
      `make statestore-lockrank`).

#### Track B, second pass: contract fixes found in stage 1

The first five items are in the working tree and not committed (2026-12-03).

- [x] `OpSetMeta` carries the value length. The value length is now the last field of the meta
      block for `OpPut` and `OpSetMeta`, and `Table.Extend` keeps `ValueLen`
      (`TestExtendPreservesValueLenAcrossReplayAndRestart`, and the same check on Pebble).
- [x] The first version of a key is the last LSN plus one (`Table.nextFirstVersion`, used by
      `Set` and `Push`). `KVShard` raises the table's last LSN with `Table.SetLastLSN` at
      recovery, at a reset, at a snapshot install and for every WAL record that is not a KV
      record, so the version is never above the record's own LSN.
- [x] `SetReq.ExpiresAtMS` is an absolute expiry and `DeleteReq.ExpectedExpiresAtMS` is an
      expected expiry. Both are in the conformance suite, the model and the oracle.
- [x] `log.go` states who owns the payload given to `Stage`, and the call order of
      `AddReplicated`, `AdvanceCommit`, `Apply`, `Commit` and `Truncate`.
- [x] A commit with no KV record up to its LSN still moves the engine marker. `Table.Apply`
      writes a batch that contains only the marker
      (`TestKVShardTrailingNonKVRecordsAdvanceMarkerForReclaim`).
- [x] `Table.Extend` takes an absolute expiry in milliseconds. An expiry never moves earlier,
      and a key with no expiry keeps none.
- [x] Arrival numbers do not repeat. The per-item layout takes them from the last LSN
      (`TestListLastSeqNeverRepeatsAcrossLifecycle`).

#### Track B, third pass: lists with one record for each item

Decision 6, taken 2026-12-04. The layout is in [Lists](#lists). The code is in the working
tree and not committed. Reviewed 2026-12-04: `go test -race` passes on `kvstore` and
`kvstore/kvpebble`.

- [x] The mutation layout has three list ops: `OpPutListItem`, `OpDeleteListItem` and
      `OpDeleteListItems`. `Key` did not change. A mutation carries the arrival number and
      the item ID beside the list key (`mutation.go`, `codec.go`).
- [x] The list half of the reference model and of the conformance suite
      (`TestListPushToExpiredDoesNotResurrect`, `TestListLastSeqNeverRepeatsAcrossLifecycle`,
      and 14 list cases in `conformance_test.go`).
- [x] `Engine` has `GetListItemSeq`, `GetListItem` and `ScanListItems`, and both engines
      apply the three ops. Pebble uses a range delete for `OpDeleteListItems`. The
      differential oracle and the Pebble crash tests generate list records.
- [x] `Table.Push`, `Remove`, `Peek`, `Clear`, `Stat` and `Sweep` on the three families. The
      staged records of one list are one chain under the list key, newest first. A read
      walks the chain to the first `OpDeleteListItems` or `OpDelete`, then reads the engine.
- [x] `Peek` reads again when an apply ran between its overlay read and its engine read
      (`engineAhead`, `TestListOverlayMergePeekAndRemove`).
- [x] The list half of the reference oracle and of the replica determinism oracle.
- [x] The whole-value list codec is deleted (`listcodec.go`).
- [x] The alloc budgets cover `Push` and `Stat`. Not recorded: the WAL bytes for each logical
      byte of `Push` and `Remove` through the table. `kvbench/list_layout_test.go` gave 1.0 to
      1.1 for a model of this layout, and the table must match it.
- [x] `KVPipeline.tla` still states that a list is one value. Its header and its `StageDel`
      mapping are updated for the three list ops, and the model check and the conformance
      test run again.

Found in the review of 2026-12-04. The first two change the engine key layout or the engine
interface, so they land before stage 2 mounts Pebble:

- [x] `Remove` and a `Push` with `Overwrite` read the whole item value from the engine to get
      its length (`findListItemLocked` calls `Engine.GetListItem`). A remove of one 80 KiB
      inbox event reads 80 KiB. Put the value length in the ID record beside the arrival
      number.
- [x] `Engine.ScanListItems` has an upper bound and no lower bound, and `Peek` has no start.
      A read of the tail or of one page of a trace list reads the list from its first item.
      The item key order allows a start. Loops inboxes do not need it.
- [x] `Peek` keeps the stripe lock for the whole engine read when the list has a staged
      record. A list that is written often has one for the 100 to 250 ms between commit and
      apply. A cold read then stops every write to the 1 in 256 keys of that stripe. Copy the
      staged items under the lock and read the engine without it, as `Get` does for a key
      with no staged record.
- [x] `kvpebble.Engine.Apply` copies each item value into `itemValBuf` to put the ID before
      it. This is one more copy than the working rules allow, and the buffer stays at the
      size of the largest item for the life of the engine.
- [x] Delete `Table.PeekUpTo`. It calls `Peek` with the arguments in another order, and only
      a test calls it.

Before the working tree is committed:

- [x] `TableOptions.InitialLastLSN` is deleted.
- [ ] Revert the change to `Flush` in `kvpebble/engine.go`. It names the dropped error and
      changes nothing.
- [ ] The new comments in `log.go`, `overlay.go`, `table.go`, `types.go`, `list.go`,
      `kv_shard.go` and `wal.go` do not follow the comment rules: capital letters at sentence
      starts, colons, and text that repeats the code. The same is true of about 25 of 30 new
      comments in `cluster` (`kv_shard.go`, `kv_prereq_test.go`, `node.go`) and about half of
      80 in the loops change (`kvtest`, `kvredis.go`, `loops/store.go`). Several in
      `kv_shard.go` and in the `KVPipeline.tla` header describe a node loop that does not
      exist.
- [x] Commit `97f43ed16` does not build alone. It imports
      `pkg/statestore/internal/lockrank`, and that directory is not tracked. Add it, with
      `kv_shard_lifecycle_test.go`, in the next commit.
- [x] The test binaries `kvbench.test` and `kvpebble.test` are deleted and were not
      committed.
      They are not tracked and not ignored.

#### Track D1: snapshot interface

- [x] One snapshot interface for file-based stores in `replica.go` and `catchup.go`, with the
      engine tag. The run engine uses it. `IdemStore` keeps its blob snapshot and is not edited.
      A store with neither is an error, not an empty snapshot.
- [x] The existing catchup tests pass unchanged.

#### Track D2: slot routing and node kinds

- [x] Slot table type and slot routing. The idem kind uses it first, so the existing routing
      tests cover it.
- [x] Accepted shard kinds on the node row and a node flag. Init, `CmdAddShards`, replica
      replacement and shard moves read it.
- [x] Tests: a lost node's replicas are rebuilt only on nodes that accept the kind; a shard move
      to a node that does not accept the kind is refused.

#### Track E: loops contract (outside `pkg/statestore`)

The plan of 2026-12-04 put this track after stage 2. The code is in the working tree now and
not committed. Reviewed 2026-12-04: build, `go vet` and `go test -race` pass on
`pkg/execution/state/kv/...` and `pkg/execution/loops`, and the loop tests in
`pkg/execution/executor` pass. Every result is on miniredis. No test ran on a real Redis.

- [x] Required items 1 to 4 in [Contract changes for loops](#contract-changes-for-loops):
  - `kv.Entry.ExpiresAt` is a hash field, `Extend` takes an absolute time, and `Touch` is one
    `Extend` call. The loop record has no expiry field.
  - `Commit` and `End` write with the version from `Load` and read only on a conflict.
    `Expire` deletes with the version and the expected expiry. The option is named
    `WithExpectedExpiresAt`.
  - `ListStore` has `Stat` and `PeekUpTo`.
  - One subscription read for each `LoopReturn`.
- [x] No code reads loop records in the old form.
- [ ] Optional items 5 to 7 are not done.

The `kv` contract must match `kvstore` before the adapter in stage 3. Differences found:

- [x] `PeekUpTo` with `maxSeq` 0 returns no items in `kv` and every item in
      `kvstore.Table.Peek`. **Decided 2026-12-04:** strictly `seq <= maxSeq` everywhere (`0`
      returns no items so empty `Stat.LastSeq == 0` never leaks newly arrived items;
      `math.MaxUint64` / `NoMaxSeq` is unbounded, passed by `Peek` while `PeekUpTo` passes
      `maxSeq` verbatim; single `MaxSeq uint64` field on the wire).
- [x] `kv` accepts `WithExpiresAt` on `Push` and `Remove`. `kvstore.PushReq` and `RemoveReq`
      have a TTL only.
- [x] `kvstore` deletes a list with no items, and `Stat` then returns zero. `kvredis` keeps
      the counters and the expiry, and `Stat` returns them. `kvtest` checks neither.
- [ ] `kv` has no error for `kvstore.ErrTooLarge` and `ErrOverlayFull`.
- [ ] The version is `int64` in `kv` and `uint64` in `kvstore`.

Found in `kvredis`:

- [x] The first version of a key is the higher of the Redis `TIME` and a clock value from the
      Go process (`nextVersionFloor`). The plan had only the Redis `TIME`. A process with a
      clock that is ahead by D makes a key at T+D. Another process that deletes the key and
      makes it again inside D gets a lower version, and it can equal an old one. A failover
      to a Redis replica with a slower clock does the same.
- [x] A write with a TTL stores `TIME` plus the TTL in the expiry field and calls `PEXPIRE`
      with the TTL, so the field and the real expiry can differ by milliseconds. `PEXPIREAT`
      with the stored value makes them equal. Loop records use the absolute path and are
      exact.
- [ ] `executor/loop.go` reads the subscription list once and uses it about 75 lines later.
      A subscription that expires between the two is not seen, and a new subscribe of that
      name is skipped.
- [ ] The scripts call `TIME` before a write. miniredis does not move `TIME` with
      `FastForward`, so no test compares the expiry field with the real expiry.

Not part of this plan, and in the same working tree: `pkg/coreapi`, `pkg/debugapi` and
`pkg/devserver` move from `state.Manager` to `statev2.RunService`. `apiutil.CancelRun` now
deletes the run state and no longer returns 409 for a run that is finished. It goes in its
own commit.

### Order from here (2026-12-04)

State on 2026-12-04: all of the work is committed, up to `184f54356`. `97f43ed16` has the
contract pass with per-item lists and the stage 2 items that need no mount. `7f97c2a71`,
`d6e57af0b` and `73469b7d8` have the lock checker, the stale-write guard, the mount, the node
loops and the client messages. `81b944579`, `f7db63eec` and `184f54356` have the key byte
check, the loops adapter and the stage 3 gates. `97f43ed16` does not build alone, because the
lock checker it imports is in `7f97c2a71`.

`Node.mountKVShard` in `node_kv.go` opens a `KVShard` for each KV shard, on Pebble when the
node has a data directory. The review of `73469b7d8` is at the end of stage 2. Its open items
come before more stage 3 work.

1. **Rebase on `main`.** Done. The branch is on `a2ca52a8a` and loops is in the tree.
2. **Fix the four bugs at the top of stage 2.** Done.
3. **Contract pass, in `kvstore`.** Done: the value length in `OpSetMeta`, the first version,
   the absolute expiry on `Set` and `Extend`, the expected expiry, lists with one record
   for each item, the value length in the ID record, and a lower bound on
   `Engine.ScanListItems`. Open: `Table.Peek` and the `KVListPeek` message have no start.
4. **Stage 2, in `cluster`.** Done: the node loop, the mount with `CommitTracking: true` and
   `DeferEngineApply: true`, catchup under writes, the client messages. Open: the retry of
   the first `Open`, and the open items of the review of `73469b7d8`. The first five of those
   come first: the read on a closed engine, the persist loop on every node, the loop under
   a stalled apply, the full install at each restart, and the bound and start of `Peek`.
5. **Loops contract.** The required items are done on `kvredis`. Open before the adapter in
   stage 3: the differences between `kv` and `kvstore` in track E. Choose the meaning of
   `PeekUpTo` with `maxSeq` 0 before the client messages for lists.
6. **Trace conformance for `KVPipeline.tla`.** Done for a primary and a follower. Open:
   the spec still states that a list is one value. Then the stage 3 gates.

### Stage 2: cluster wiring

One owner, in this order. It needs tracks B, D1 and D2. It does not need track C, because the
simulation runs on the memory engine.

Reviewed 2026-12-04 at `73469b7d8`. Build, `go vet` and every cluster test with KV in its
name pass, also with `-race`, and three times in a row. The full cluster suite did not run.
The findings are in [Review of `73469b7d8`](#review-of-73469b7d8-2026-12-04).

Bugs found in the review. Fix these first:

- [x] **Deadlock between `KVShard.AppendTermBarrier` and a table write.** Fixed in the
      working tree: `AppendTermBarrier` calls `Table.SetLastLSN` after it releases `stageMu`.
      Before the fix it had `stageMu` locked for writing and called `SetLastLSN`, which takes
      `Table.qmu`, and a write had `qmu` in `Table.stageLocked` and waited for `stageMu` in
      `kvShardLog.Stage`. No check found it: `KVPipeline.tla` has no locks and no term
      barrier, the conformance test uses one goroutine, the simulation mounts no `KVShard`,
      and every `kv_shard_test.go` call of `AppendTermBarrier` runs with no write in
      progress.
- [x] Two checks that find this class of bug (2026-12-04):
  - Ranked locks. `pkg/statestore/internal/lockrank` gives each of the 14 mutexes of
    `KVShard` and `kvstore.Table` a rank. With the build tag `lockrank`, a goroutine that
    takes a rank at or below one it has panics, so one goroutine on one path fails a test.
    The rank table in `ranks.go` replaces the lock comment on `KVShard`. Without the tag the
    types are plain `sync` mutexes. `make statestore-lockrank` runs the KV tests with the
    tag and passes. The checker found no violation in the current code.
  - `TestKVShardLifecycleUnderLoad` in `kv_shard_lifecycle_test.go`. Six writers and three
    readers run on a real `KVShard` and WAL while one goroutine calls eleven lifecycle
    steps in a seeded order. It fails when no write or no lifecycle step completes for 4
    seconds, and it compares the final state with the last acknowledged write of each key.
    It passes with `-race`, with and without the tag, and in a run of 30 seconds for each
    mode.
  - The deadlock put back: the lifecycle test fails 3 of 3 in about 4 seconds, and with
    the tag 14 of the 26 KV tests panic, one of them on one goroutine. To put it back,
    `Table.SetLastLSN` must also take `qmu` again. It is a CAS loop with no lock now, so
    the call under `stageMu` alone breaks no order.
- [ ] Open from the two checks:
  - `Table.smu` is the first rank, before `applyMu`, because `Sweep` keeps it locked through
    `Log.Finish`. The lifecycle test has no sweep step. `TestKVClusterSweepAndDedicatedNodePool`
    runs the node sweep on a mounted shard and passes with the tag, but
    `make statestore-lockrank` selects only `TestKVShard`, `TestKVPrereq` and
    `TestKVPipelineEverystateConform`. Add `TestKVCluster` to the make target and a sweep
    step to the lifecycle test.
  - `TestKVShardReplicaFullCatchupUnderLiveWrites/*/concurrent_live_writes` is skipped with
    the tag. It failed 2 of 12 runs with the tag and 0 of 12 without. The failing runs
    stayed at "acked 7324 head 7327" for 5 seconds. Find whether the slower locks only
    delay the ack or whether the replicator can lose a wakeup. The skip text in the test
    states the first answer as a fact, and nothing has decided it. A second case with the
    tag, on a mounted shard after a full install under 4 writers: the follower took about
    1,000 records each second in batches of 64 and the primary committed about 1,400, so
    the follower never came back in sync in 30 seconds (4 of 4 runs with the tag, 0 of 15
    without). That one is a rate deficit and not a lost wakeup. Nothing slows a primary
    while a replica catches up.
  - The lifecycle test leaves out `ApplyReplicated*`, `ApplyWALRecords` and
    `AppendShardReset`, which need a second node, the replication hook path of `Finish`,
    and `Close` under load.
  - One lock and unlock with the tag takes 5 to 24 µs, from the read of the goroutine ID
    in `runtime.Stack`. The `kvstore` tests take 23 s with the tag and 7 s without.
- [x] Two faults that the lifecycle test's author found by reading, now fixed in the working
      tree with tests. A write between `Log.Stage` and `Log.Finish` at a fence could return
      success after a truncate and a commit on the same LSN
      (`TestKVShardFinishFailsAfterFenceTruncateAndLSNReuse`). A caller with the old `Table`
      after `ResetFromSnapshot` could write to the WAL and not to the new table
      (`TestKVShardOldTableCannotStageAfterResetFromSnapshot`).
- [x] **`--kv-shards` above zero makes shards that no node can mount.** Resolved: `mountShard`
      now mounts `KVShard` on `ShardKindKV` (`73469b7d8`), and `clusterfx`/`cmd/statestore`
      enforce `ValidateKVCacheBudget` when `--kv-shards > 0`.
- [x] **A full catchup of a KV shard fails under writes.** Resolved (`97f43ed16`):
      `FileSnapshotStore.PinSnapshot(minSnapLSN)` returns `actualSnapLSN >= minSnapLSN` and
      `HandleCatchupStart` resolves `(actualTerm, actualHash)` from `Tail.StateAt`/WAL
      (`TestKVShardReplicaFullCatchupUnderLiveWrites`, `TestKVClusterFullCatchupAndShardMoveUnderLoad`).
- [x] **`Table.committed` does not go down at a reset.** Resolved (`97f43ed16`): `Table.Truncate`
      clamps `t.committed` down to `min(t.committed, targetLSN)` (`TestTruncateLowersCommitPoint`).

The checklist:

- [x] The KV shard kind: `ShardKindKV`, shard ID list, slot table, init and add-shards, the
      `--kv-shards` flag and the metrics label. The six places in
      [Shard kinds and node pools](#shard-kinds-and-node-pools) have explicit cases, and an
      unknown kind is an error (`TestKVPrereqShardKindKVTableAndRouting`,
      `TestKVPrereqFailClosedSwitches`).
- [x] Mount `KVShard` on KV shards with both `MemKVSnapshotter` (`KVUseMemEngine: true`) and
      `PebbleKVSnapshotter` (`node_kv.go`, `CommitTracking: true`, `StartFenced: true`,
      `DeferEngineApply: true`).
- [x] The node loop from decision 4 (`Node.kvCommitPersistLoop`, 150ms tick + rate-limited 10ms
      `OnOverlayPressure` wake calling `WAL.PersistCommittedAll` and notifying every mounted KV
      shard with `HasPendingApply()`), plus primary `Node.kvSweepLoop`.
- [x] An `Open` error on a shard with no install marker and no applied record wipes the
      directory and opens again. Today `openAndRecover` returns the error and the shard does not
      mount. A crash in the first `Open` causes it at about 1 in 2,500 crash points. Pebble is
      mounted now, so a real node can reach this: the reconcile loop tries the same mount
      again at every pass and the replica stays in the table.
- [x] Client messages (`MsgKVGet = 54`, `MsgKVSet..MsgKVListStat = 56..63`, avoiding
      `55 = MsgIncrementMetadataSize`), binary codecs (`kv_codec.go`), node handlers
      (`node_kv.go`), and `*cluster.Client` KV methods (`kv_client.go`, routing via `RouteKVKey`
      with `CallBulk` for `KVGet`/`KVListPeek` and >256 KiB writes).
- [x] Catchup for KV shards through the snapshot interface under live writes
      (`TestKVClusterFullCatchupAndShardMoveUnderLoad` on both `mem` and `pebble`).
- [x] `shardStore` has commit tracking and the read commit waiter, so a store given through
      `ReplicaConfig.Store` gets both.
- [x] `unmountShard` in `node.go` wipes through the snapshot interface.
      `TestKVPrereqNodeLifecycleHooksForKVShard` builds the `Node` by hand.
- [x] The KV kind is in `knownShardKinds` and `ParseShardKind` in `table.go`.
- [x] Routing and the storage key prefix hash the same bytes. `cluster.SlotOf` and
      `kvstore.Key.Slot` are two functions that a test holds equal
      (`TestKVPrereqSlotUnification`).
- [x] A snapshot file of zero bytes counts as served
      (`TestKVPrereqZeroByteSnapshotFilesCatchup`, on a test store and not on `KVShard`).
- [x] `KVShard` asserts `FileSnapshotStore` at compile time.

In this part of the working tree and not in the checklist:

- `ValidateKVCacheBudget` and `DefaultMinKVBlockCacheBytes` in `kv_shard.go`. They are for
  decision 5. `clusterfx.Config.Validate` is the one caller.
- `KVShard.beforeApplyHook`, a hook for tests in the production struct.
- `applyAddShards` now fills `IdemSlots` on the first add of idem shards. This changes the
  idem kind.
- The snapshot format of the memory engine is version 2, with lists.

#### Review of `73469b7d8` (2026-12-04)

Six reviewers read the three commits `7f97c2a71`, `d6e57af0b` and `73469b7d8`. Four did not
read this plan. Each finding says how it is known: "test" is a test that failed in a private
copy of the tree, "read" is a trace through the code. The stage 3 commits of 07:36
(`kv_gates_test.go`, `kvstatestore`, `kvbench/cluster_baseline_test.go`) are not reviewed.

What held, on a cluster of 3 nodes with Pebble, through a follower restart, a primary
failover, a restart of both replicas, and a truncate of a suffix that only the old primary
had:

- The engine never had a record above the persisted commit point: 0 of about 25,000 samples
  in each of more than 10 runs.
- No acknowledged write was lost and no write without an acknowledgement was read, with up
  to 114,697 acknowledged writes in a run.
- The WAL reclaim pass of the node covers KV shards, on followers also, and the checkpoint
  stayed at or below the flushed LSN plus one.
- A write does not wait for `wal.ckpt`. Write latency was the same with a tick of 25 ms and
  of 400 ms.
- The stale-write guard gave no wrong success and no wrong definite failure with a fence
  before each truncate: 24 seeds with `-race`, 6 of them with the `lockrank` tag.
- All 18 codecs give the same message back for 20,000 random messages each. 200,000 corrupt
  inputs caused no panic. `errors.Is` works on the client for every `kvstore` error, and the
  client never sends again a write that can be in the WAL.

Open, in code. The most severe is first:

- [x] **A read on a closed Pebble engine stops the process** (test, two reviewers). Pebble
      panics on `Get` and `NewIter` after `Close`. `WipeForInstall` and `Close` wait for
      writers and for the apply worker, and not for readers or `Sweep`. No `recover` is in
      `cluster` or `cluster/tcp`. A `Get`, `Peek`, `Stat` or `Sweep` that is in the engine
      when the shard unmounts or starts an install ends the node. The memory engine returns
      an error, so the half of the tests that runs on it cannot fail this way, and the
      lifecycle test runs its install step on the memory engine only for this reason. The
      run engine takes `lifecycleMu` for reads. At `4f3bd469c`: fixed. Each handler and the
      sweep go through `KVShard.WithTable`, and `Close`, `WipeForInstall`,
      `ResetFromSnapshot` and `AbortSnapshotInstall` drain it (`0e7530b18`, `4f3bd469c`,
      `TestKVShardWithTableConcurrentInstallAndClosePebble`). `KVShard.Table()` is still
      exported and still panics after close. No production code calls it.
- [x] **The commit persist loop runs on every node and for every kind** (test). The run
      engine and `IdemStore` also call `RecordCommittedLSN`, so a node with no KV shard
      writes `wal.ckpt` at each tick while it has writes: 8 rewrites in 1.5 s, against 0
      with the loop off. Before, `wal.ckpt` was written at reclaim, each 30 s. A failed
      rewrite halts the WAL of the node, and the loop drops the error. Start the loop only
      when a KV shard is mounted, or persist only when a KV shard is behind. At `4f3bd469c`:
      fixed. With no KV shard mounted the loop does no I/O: 0 rewrites in 1.5 s
      (`4f3bd469c`, `TestNodeWithoutKVShardsSkipsKVCommitPersist`).
- [x] **A stalled apply makes the loop write `wal.ckpt` with no pause** (test). Overlay
      pressure wakes the loop at each write, and the loop can only persist again. With the
      apply blocked: 31 rewrites in 2 s, against 3. A wake is of use only when the
      persisted commit point is below the commit point. At `4f3bd469c`: still open, and
      worse. The same probe gives 59 rewrites in 2 s (test). The pressure wake in
      `Node.kvCommitPersistLoop` still persists at the 10 ms minimum interval.
- [x] **Each restart of a KV replica under writes is a full install** (test, more than 20
      of 20 restarts). The delta catchup needs the durable LSN at or below the commit point
      and the applied LSN (`catchup.go:1438`). After a restart the commit point is the one
      in `wal.ckpt`, which is up to one tick behind. The replica wipes its Pebble directory
      and copies the shard, and the shard has one replica in sync until the copy ends. A
      rolling restart does this for every shard. At `4f3bd469c`: fixed in `668309c81`. The
      delta needs the applied LSN and the commit point at or below the durable LSN
      (`catchup.go:1513`, `TestKVClusterRollingRestartUsesDeltaCatchup`). The test covers a
      clean stop of a follower only. The rule also changed for run and idem shards.
- [x] **`Peek` has no bound in bytes, and no start** (test). Three items of 14 MiB make a
      response above the 40 MiB bulk frame. The primary builds the response two times and
      the transport then refuses it with `tcp.ErrFrameTooLarge`, which the client does not
      try again. A limit of zero reads the whole list into memory. The items after the first
      frame cannot be read until earlier items are removed. `Engine.ScanListItems` has the
      lower bound, and `Table.Peek` and the message do not. At `4f3bd469c`: partly fixed in
      `b823b7cc7`. `Table.PeekBounded` and `EncodeKVListPeekResp` cut at 32 MiB. The message
      still has no start and no flag for a cut, and the two bounds disagree, so a large list
      fails (test, see the review of `4f3bd469c`).
- [x] **All 32 client message IDs, 32 to 63, are in use.** KV took 9. The next client
      message needs a new range in `HandleRPC` and in the two lane tests of
      `tcp/protocol.go`. The defer, inbox and finalization messages use one ID and an
      operation byte. At `4f3bd469c`: fixed in `b823b7cc7` (read). IDs 128 to 191 are for
      clients and `HandleRPC` uses `IsClientMessageID`. No message uses the range yet.
- [x] **`KVGet` and `KVListPeek` always use the bulk lane, which has 64 handler slots for
      the node** (test). 70 reads that wait for a commit on one shard made a `KVGet` on a
      second shard of the same node fail. A handler does not get the deadline of the
      client. `callNode` already sends an idempotent call again on the bulk lane after
      `ErrFrameTooLarge`, so a `Get` can start on the small lane. At `4f3bd469c`: partly
      fixed. The node has 256 bulk slots, each shard 32 bulk reads, and a client cancel
      cancels the handler. `KVGet` still forces the bulk lane, and 300 stalled reads on one
      shard still stop the lane for the node (test, see the review of `4f3bd469c`).
- [x] **A follower's overlay has no budget, and no code reads `KVShard.LastApplyError`**
      (test). With the apply blocked on the follower: 1.8 MiB against a budget of 256 KiB
      after 400 writes, and the follower stays in sync. An engine that fails each apply is
      tried again at each tick, with no fence, no catchup flag and no field in the report.
      On a primary the same state is `ErrOverlayFull` for each write while it keeps the
      lease. At `4f3bd469c`: fixed in `0e7530b18`. The follower overlay stays in its budget
      (`TestKVShardFollowerOverlayBudgetBackpressure`), and the replica reads
      `KVShard.UnhealthyError`. Both fixes bring new faults: the admission check is too low,
      and one slow flush marks the shard unhealthy (see the review of `4f3bd469c`).
- [x] **The cache budget is checked against an estimate at start and not at mount** (test).
      A node with a budget for 7 replicas mounted 11. The estimate divides by all nodes and
      not by the nodes that take KV shards. After the loss of one node of three, the two
      that stay have 24 replicas each and need 1,216 MiB against the default 1,024. A node
      that joins with seeds only gets an estimate of every shard and refuses a good
      config. `NodeConfig.KVMinBlockCacheBytes` has a default and a check and no reader. At
      `4f3bd469c`: still open. The old probe again mounts 11 replicas (test), and
      `clusterfx` and `cmd/statestore` did not change.
- [x] **`--kv-memtable-bytes` has no range check** (test). 1024 panics in `pebble.Open` at
      the first mount. 4 GiB or more fails each mount. At `4f3bd469c`: still open (test).
      Only a value below 0 is refused.
- [x] **Two values of 16 MiB one after the other failed with the default overlay** (test). A
      value of 16 MiB cost 32 MiB of the 64 MiB budget. Resolved: a value above 1 MiB costs
      its exact size (`7b6fe80d3`, `TestLargeOverlayBuffersExactSizing`) and the cap is 8 MiB,
      so seven values of the cap fit the budget. At `4f3bd469c`: the client tries again after
      `ErrOverlayFull` (`TestKVClientRetriesOnErrOverlayFull`), and the overlay default of a
      node is 128 MiB, not 64 (`node_kv.go:31`).
- [ ] **The sweep reads 51 meta records each second for each shard**: 256 each 5 s, with no
      flag. One pass over 8 to 25 million keys in a shard takes 45 hours to 5.6 days. The
      cursor is in memory and starts again at the first key after a restart or a loss of
      the lease, so the last slots can stay not swept. One goroutine sweeps the shards in
      turn and waits for each commit, so one shard that waits for a follower delays all of
      them. This is enough when loops delete their keys. It is not enough for optional
      loops item 6. At `4f3bd469c`: partly fixed in `7b6fe80d3` (read). The cursor starts at
      a seeded slot and wraps, and one shard has up to 32 commit waits at once. The rate, the
      missing flag, and one goroutine with no timeout for each shard did not change.
- [x] **A node that restarts after a shard moved away does not reclaim WAL again** (test, in
      `wal` and not through a `Node`). `NodeWALCoordinator.ForgetShard` is in memory only.
      After the restart the shard is not registered and not forgotten, and it pins the
      first segment. This is older than the KV work. A KV cluster grows by shard moves. At
      `4f3bd469c`: partly fixed in `a31f3fadb`. `ForgetShard` is in `wal.ckpt` version 3
      (`TestKVClusterForgetShardReclaimsWALAfterRestart`). A shard removed while the node was
      down, or an unmount that stopped at an error return in `node.go:1305-1325`, still pins
      its segments (test). No pass at start forgets a shard the table no longer gives the node.
- [x] **`TruncateWAL` and `TruncateUnappliedSuffix` do not keep `Stage` out** (test). They
      take `stageMu` for reading, as `Stage` does, and do not check the fence. On a primary
      that is not fenced an acknowledged write is lost in less than 0.5 s. `replica.go`
      fences before each truncate, so no production path reaches it. `AppendShardReset`
      increments `stageGen` before the WAL change, and four error paths return after the WAL
      changed with no increment. Each of those leaves the shard fenced or marked for
      catchup. At `4f3bd469c`: still open (test, two reviewers: 4 acknowledged sets lost in
      under 1 s, and 3 of 1,203 on a second probe). No production path reaches it, as before.
- [x] The persist loop and the sweep loop drop their errors, with no log and no metric. At
      `4f3bd469c`: partly fixed (read). The persist loop logs. `Node.kvSweepLoop` still drops
      each error (`node_kv.go:535-541`). Neither has a metric.
- [x] A value above about 40 MiB returns `tcp.ErrFrameTooLarge` and not
      `kvstore.ErrTooLarge`, and a value of 16 to 40 MiB is sent in full before the node
      refuses it. Check the length in `KVSet` and `KVListPush` before the encode. At
      `4f3bd469c`: fixed in `b823b7cc7` (`TestKVClientLocalValueSizeCheck`).
- [x] `KVListRemove` has no limit on the number of IDs. `Table.Remove` reads the engine one
      time for each ID with the stripe locked, before it can refuse the size. At
      `4f3bd469c`: still open (test). 2,000,000 IDs took 1.5 s and 222 MiB, and the refusal
      is `ErrTooLarge`, "value too large".
- [x] `ResetFromSnapshot` refuses an engine marker above the snapshot LSN and accepts one
      below it. An empty batch then raises the marker, so a short snapshot is not found. At
      `4f3bd469c`: fixed. A marker that is not equal to the snapshot LSN is an error
      (`TestKVShardResetFromSnapshotRequiresExactAppliedLSN`).
- [ ] A shard FS factory that returns nil for the KV kind gets a memory engine with no file
      store over a WAL on disk. A restart loses each record below the WAL checkpoint and
      does not set the catchup flag (test). `clusterfx` cannot make this config.
      `makeKVSimShardFSFactory` in `kv_cluster_test.go` is this config. At `4f3bd469c`:
      partly fixed. The restart now sets the catchup flag (test). The config is still
      possible (`node_kv.go:153-158`), and that node still loses the records.
- [ ] A write that the caller gave up, by its deadline or a broken stream, can still commit.
      The handler gets the context of the stream. A `KVSet` with `Expected` then returns
      `ErrConflict` to a second try for its own write, and `KVSet` returns no `Meta` on
      these paths. At `4f3bd469c`: still open (read). A cancel now frees the handler slot.
      The write is still in the WAL and can commit, and a second try cannot know its own
      write.
- [x] `KVSet` and `KVListPush` copy the value one more time than the working rule permits,
      in the decoder. `KVGet` copies it two times, and does not encode from the pinned
      slice. At `4f3bd469c`: still open (read).
- [ ] `node.go` imports Pebble and `NodeConfig` has `*pebble.Cache` and `vfs.FS` fields, so
      the line in [Layers](#layers) that nothing above the engine interface knows the
      engine is not true for `Node`. At `4f3bd469c`: still open (read).
- [ ] The comments in `node_kv.go`, `kv_client.go`, `kv_messages.go` and
      `kv_cluster_test.go` do not follow the comment rules. `gofmt -l` lists
      `messages.go`, `node.go`, `kv_cluster_test.go` and `kv_prereq_test.go`. At
      `4f3bd469c`: still open. `gofmt -l` also lists `kv_catchup_bounds_test.go` and
      `kvbench/cluster_baseline_test.go`, and the new comments of the fix commits start with
      capitals.
- [x] A key with a byte that `ValidPart` refuses passed `validKey` and the message decoder,
      and the follower refused the record, so the shard stopped. Fixed in `81b944579`. At
      `4f3bd469c`: still fixed (test).

Open, in tests. 80 single mutations of the code in the three commits: the tests found 29,
and 51 passed all of them. The client and wire error tests found 11 of 11.

- [x] `TestKVShardLifecycleUnderLoad` passes with every stale-write guard off. It calls
      `drainClients` before each truncate, install and promote, so no `Finish` runs across
      one. Without the call at `kv_shard_lifecycle_test.go:729` the test passes on the code
      and fails 3 of 4 seeds with the guards off. The install steps need a change to the
      model of the test first. Its `clientErr` tests `ErrFenced` before
      `ErrMutationOutcomeUnknown`, so each run logs `outcome unknown 0`. At `4f3bd469c`:
      still open (test). With every guard off it passes with `-race`. It now has a sweeper
      and runs its install step on Pebble.
- [x] `TestKVShardOldTableCannotStageAfterResetFromSnapshot` passes with the table check in
      `Stage` off. It checks the durable LSN, and the record is staged and not synced. Add
      a check that the staged LSN is 0. At `4f3bd469c`: still open (test).
- [ ] Of 18 single mutations of the guard, 16 pass. No test finds the loss of the term
      compare, of one table check, or of one `stageGen` increment. No test has a writer in
      the commit wait across a truncate, or the `Finish` path with a replication hook. At
      `4f3bd469c`: not run again. No new test covers the term compare or one `stageGen`
      increment (read).
- [x] No test sends a request to a `Node` that a correct `Client` does not send. These pass
      all tests: no route check, no primary check for writes, no primary check at all for
      `KVListPeek` and `KVListStat`, no second check after a read, and a shard of another
      kind taken as a KV shard. At `4f3bd469c`: still open. No test calls
      `handleKVClientRPC` or `validateKVShardAccess`, and with the route check removed all
      cluster tests and the gates pass (test).
- [ ] Mount options with no test: `StartFenced`, `DeferEngineApply`, the overlay pressure
      callback, the shared cache and its release at close, the memtable size. The sweep
      passes with no cursor and with a batch of 1. `mountedStore` passes with no KV case,
      which leaves Pebble open at unmount. At `4f3bd469c`: not run again. The cluster sweep
      test still uses the memory engine (read).
- [x] The codec tests are round trips only. A swap of two fields in the encoder and the
      decoder passes. The test of the key length bound does not reach the bound. At
      `4f3bd469c`: still open (read). The two new codec tests cover the ID range and the
      peek size, and no test checks fixed bytes.
- [x] `TestKVShardAppendTermBarrierNoDeadlockWithConcurrentWrites` now ignores `ErrFenced`
      on each write and passes when every write fails. At `4f3bd469c`: still open (read).
- [ ] Not tested on a mounted node: a restart with KV shards, a truncate and a return to
      the shard, a second mount of the same shard ID, `ReclaimSharedWAL` on a KV shard, a
      stalled apply seen by a client, the sweep on Pebble, a halted WAL. The reviewers'
      probes for the first five passed and are not in the tree. At `4f3bd469c`: partly
      fixed. A restart with KV shards and `ReclaimSharedWAL` after a forgotten shard have
      tests (`TestKVClusterRollingRestartUsesDeltaCatchup`,
      `TestKVClusterForgetShardReclaimsWALAfterRestart`). The other five do not.

Work in the three commits that this plan put later or left for a decision (resolved 2026-12-04):

- Pebble is the default engine of a mounted KV shard when the node has a data directory
  (Stage 3 Pebble default mounting is complete; `KVUseMemEngine: true` remains available for
  tests/simulation).
- Decision 3 is resolved: shared Pebble cache defaults to `1 GiB` (`--kv-cache-bytes`,
  `DefaultKVCacheBytes = 1 << 30`).
- Decision 5 is resolved: per-shard memtable defaults to `20 MiB` (`--kv-memtable-bytes`,
  `DefaultKVMemTableBytes = 20 << 20`), validated at startup via `ValidateKVCacheBudget`
  (`cacheBytes >= replicas * 2 * memTableBytes + minBlockCache`). Values up to `8 MiB` stay
  inside the memtable; values above ~`10 MiB` become large-batch flushables.
- Decision 4 overlay accounting and budget are resolved: large unpooled overlay buffers are
  accounted by exact payload byte length (eliminating the 2× power-of-two overcharge on
  8–16 MiB values), per-shard default overlay budget is configured via `DefaultKVOverlayBytes`
  with early pressure wake at half budget, and the client safely retries transient
  `kvstore.ErrOverlayFull`.
- The item record in Pebble has the item ID in the key and only the value in the value
  (avoiding an extra value copy in `kvpebble.Engine.Apply`).

#### Review of `4f3bd469c` (2026-12-04)

Eight reviewers read the nine commits `81b944579` to `4f3bd469c`. Six did not read this plan
and each took one part: the WAL, `KVShard`, the `kvstore` table, replication with catchup and
TCP, the node with its handlers and client, and the `kvstatestore` adapter. One checked each
item of the review of `73469b7d8`, and one ran mutations. All eight stopped early at a usage
limit. The most partial is the mutation run: 73 of 225 prepared mutants have a verdict, and 1
of the 54 survivors of the last round ran again. "test" is a test or probe that failed in a
private copy of the tree, and "read" is a trace through the code. Each finding in bold below
was also read in the code at `4f3bd469c` when the reports were merged.
`52904e1b5` is not reviewed. The reports are in `~/.claude/jobs/4e0a7421/tmp/reports/`.

What held:

- The WAL opened correctly after a crash at each of 368 file calls, in three power-loss
  modes, with resets, forgets, segment rolls and reclaim on one goroutine. A WAL written by
  `73469b7d8` opens with the new code.
- The overlay byte count is exact on each path, and the coalesced apply gives the same
  engine as an apply of one record at a time: 1,500 seeds of 1,500 steps. `PeekBounded` and
  the pipelined `Sweep` passed concurrent probes with `-race`.
- The replicator lost no wakeup in 3 runs of 20,000 records sent out of order, with
  cancelled callers and link errors. A cancel cannot reach another request.
- Each KV handler and the sweep go through `WithTable`. Each error path after a snapshot pin
  releases the pin.
- The `kv` conformance suite passes on the adapter on 3 nodes, with Pebble and with the
  memory engine. Keys, versions and expiry map correctly. Loops cannot reach any adapter
  finding at its present limits. No production code calls `kvstatestore.New` yet.
- Each of the four mutations of `TestGateKVEngineBoundaryMutations` fails its gate, and
  everystate refuses each mutated trace.

Open, in code. The most severe is first:

- [x] **A commit point from before a shard reset comes back at the next open** (test). In
      `WAL.AppendShardReset`, between `WaitDurable` of the reset record and the increment of
      `shardResetGen`, a flush of another shard in `leadFlushLocked` writes the old commit
      point of the shard after the reset record. Recovery clamps at the reset and then takes
      the later value. After a clean close and open, `CommittedLSN` was 18 on a shard whose
      log ends at 5, in 147 of 300 runs. `AppendShardTruncate` then refuses a truncate below
      18, and the engine takes records of the new history up to 18 as committed. All kinds.
- [x] **One slow flush takes a KV shard out of service** (test, three reviewers).
      `KVShard.ReclaimWALContext` and `FlushPendingReplicatedContext` record a deadline as
      `flushErr`. `UnhealthyError` then closes the primary, the follower refuses each batch,
      and `runCatchup` forces a full install. The node gives each shard 5 s, including the
      wait for `reclaimMu`. On 2 nodes with Pebble, writes failed for about 25 s on a healthy
      disk. Only an unfenced reclaim clears it, so a candidate whose promotion drain passed
      10 s stays fenced and unhealthy until a restart, also when it is the sole replica in sync.
- [x] **The follower overlay check is too low, so a batch goes to the WAL and then fails**
      (test, three reviewers). `Table.CanAdmitOverlay` counts one record and one buffer for
      the batch. `addReplicated` charges 512 bytes for each mutation and one buffer for each
      value: 2 to 10 times more for small records. The follower then marks itself diverged,
      and the next catchup wipes and copies the shard. Overlay pressure on a follower costs a
      full install, not backpressure. A batch with a reset or truncate skips the check.
- [x] **`KVListPeek` cannot read a list above 32 MiB** (test, four reviewers).
      `Table.PeekBounded` cuts at 32 MiB of values. `EncodeKVListPeekResp` counts 16 bytes
      and the ID of each item against the same 32 MiB and replaces the whole response with
      `ErrTooLarge`. 4 items of 8 MiB, or small items whose values pass 32 MiB, fail at each
      limit above the cut. A cut that works has no flag, and the message has no start.
      700,000 items of 1 byte allocate 201 MiB before the refusal.
- [x] **The bulk lane of a node still stops for every shard** (test, three reviewers).
      `acquireKVBulkReadSem` waits for one of 32 shard slots while it uses one of 256
      transport slots. At 256, `serverStream.readLoop` waits and does not read the cancel
      frames, so a cancel frees nothing. 300 reads on one stalled shard made `KVGet` on a
      second shard and a run call of 300 KiB time out, also after every caller cancelled.
- [x] **A Pebble background error is never cleared on an idle engine** (test).
      `kvpebble.Engine.FlushContext` returns before the clear when nothing was applied. A
      follower with the error refuses each batch, so nothing is applied. One passing
      compaction error costs a failover and a full install.
- [x] **A rollback to `73469b7d8` loses acknowledged records** (test). `batchFlagHasCommits`
      came with `batchVersion` still 1. The old code takes a new batch at the tail as torn and
      drops it, and refuses a sealed segment with commits and a `wal.ckpt` of version 3. The
      TCP cancel frame has no version either. The goal line "no change to the WAL format" is
      not true. *(Resolved: never deployed prior to v1 launch; removed pre-launch WAL shims,
      reset WAL `segmentVersion = 1`, fixed fail-closed segment-header and pre-recovery
      `wal.ckpt` validation, and added `<data-dir>/format.json` + `Table.MinFormatVersion`
      with `FormatVersion = 1` as the oldest supported rollback floor.)*
- [x] **The catchup replay batch has no byte bound** (test, on `KVShard`). `runCatchup`
      sends 256 records as one batch, and the follower refuses a batch above its 128 MiB
      overlay. 256 records of 600 KiB: none applied, and the catchup has no retry (read).
- [x] **`WAL.Reclaim` can rewrite `wal.ckpt` with no end** (test, 1 in about 3,600 runs with
      `-race`). The window of the first item leaves the persisted commit point above the
      commit point in memory. Reclaim then made 180,028 fsyncs in 2 s with `reclaimMu` locked.
- [x] **A failed first open with an empty WAL wipes the engine** (test).
      `KVShard.canRetryEmptyOpen` cannot tell a first open from a lost WAL. With one passing
      `Open` error, an engine with an acknowledged key is wiped and the shard is healthy and
      empty. Without the error it goes to quarantine and catchup. `refuseMissingPrefix`
      also wipes and does not quarantine (read).
- [ ] **A call with no deadline cancels its handler after 30 s** (test, on the transport). The
      client `ReadTimeout` now sends a cancel. `Client.MoveShard` stops at RF+1 after 30 s,
      and the primary's `FlushForSnapshot` of a catchup is cancelled (read).
- [ ] **One key with many overlay records costs quadratic time with its stripe locked**
      (test). `Table.unlinkRun` and `findListItemLocked` walk the chain of the key: 8,000
      pushes and one commit take 1.3 s, 4 times more for each doubling. The code is older.
      The bounded follower overlay lets about 143,000 such pushes wait.
- [ ] Lower (test unless marked): `ForgetShard` and `RegisterShard` at the same time leave a
      shard registered and forgotten in `wal.ckpt` (2 in 20,000 runs). The scan of
      `w.committed` costs 905 µs for each flush at 65,536 shards, against 23 µs before. A
      rejected follower batch drops its commit point (read). The apply batch has no record bound (read). `validKey`
      accepts padding bytes. The memory engine scans in an order that Pebble does not.
      `seedTailFromWAL` has no byte bound (read). A value above the overlay budget gets
      `ErrOverlayFull` for ever. A write across `AppendTermBarrier` returns "outcome unknown"
      and commits.
- [ ] The plan is out of date in these places, by the code: the Stage 2 item on an `Open`
      error is done (`TestKVShardFirstOpenCrashRetryOnEmptyShard`). The 150 ms tick no longer
      persists, and commit points now go in WAL batches. The gates check the last
      acknowledged state with one writer for each key, not linearizability, and accept exit
      12 or 20. Values above 1 MiB get a new buffer, not a pooled one. Not in the plan: 256
      bulk slots, 32 bulk reads for each shard, a peek cap of 32 MiB, a replication batch of
      1,024 records, a tail of 128 MiB, a reclaim flush timeout of 5 s.

Open, in tests. 73 mutants ran: 47 found, 3 found only by a test that also fails under load,
22 passed all tests. The one old survivor that ran again still passes.

- [ ] Three of the four checks for a missing WAL prefix in `KVShard.openAndRecover`
      (`kv_shard.go:455`, `458`, `497`) can be removed with no failure.
      `TestKVShardBoundedStartupWALReplay` persists the commit point before close, so the
      persist before the first drain is not tested.
- [ ] In `wal`, no test reaches the reset generation check after a flush, a watermark after
      the reset record, or `loadCheckpoint` with records after a forget. Removing each check
      passes. `TestCommitWatermarkPiggyback_ResetAndTruncateNotOverwrittenByInFlightBatch` has
      no truncate case.
- [ ] Removing each of these passes: `AckSubscriberRecords` in the live catchup stream, the
      Pebble pin checks in `ReadSnapshotChunkForPin` and `removePinLocked`, the checks of a
      cancel frame, and `Expected` on the adapter's `Delete`.
- [ ] Three of the four mutations in `TestGateKVEngineBoundaryMutations` are in a test
      wrapper and do not test a production guard. The clamp in `applyPersistedWithGen` never
      binds. With no everystate binary the gate passes with no skip and no log, and nothing in
      `.github/` installs it (read).
- [ ] Tests that check less than their name: `TestKVClusterStalledShardBulkIsolation` uses
      70 reads against 256 slots. `TestKVClusterSequential16MiBWritesSucceed` writes 8 MiB
      and cannot see `ErrOverlayFull`, which the client retries.
      `TestKVClusterListPeekBoundedBelow40MiB` asserts the silent cut. The replica tests of
      the unhealthy state use a mock store.
- [x] `TestGateKVChaosFailoverCatchupLinearizability/seed_101` failed one time each for two
      reviewers under load ("list LastSeq regressed: got 11 < maxObserved 13"), and 15 runs
      on the code passed. The cause is not known. The check compares a peek of 32 items with
      a value that `Stat.LastSeq` also feeds, so a removed newest item fails it.
- [ ] Not done in this round: 152 mutants, 53 old survivors, `make statestore-lockrank`, a
      `-count=3` run, global LSN mode in `wal`, `KVPipeline.tla`, fuzzing of the KV decoders,
      and a crash test of the new directory syncs.

### Cleanup: its own commit, not part of Stage 2

- [ ] Delete the five catchup wire fields that are always zero: `CatchupBlockInfo.BlockID`,
      `IsJumbo`, `BlockEpoch`, and `CatchupAuxInfo.Kind`, `SegID` (`messages.go`, `codec.go`,
      and the literal in `tail_test.go`).
- [ ] `CompleteCatchupRestore` in `EnginePipeline.tla` is never enabled. Its guard needs
      `needsCatchup` and its body is the unprimed `Init`, which needs `needsCatchup = FALSE`.
      No state after a catchup restore is checked for the run engine or `IdemStore`.
- [ ] Remove the optional trailers in `codec.go`. `DecodeCatchupStartResp` and six more decoders
      read fields only `if r.remaining() > 0`, and every encoder always writes them.

The snapshot interface keeps two file families, block and aux. Pebble uses one and the run
engine uses two. A flat file list is considered only if a store needs a third family.

### Stage 3: parallel tracks

#### Gates

- [x] Simulation gates on the memory engine (`cluster/kv_gates_test.go`,
      `TestGateKVEngineBoundaryMutations`). All four boundary mutations are caught by Go recovery/parity
      oracles and `everystate conform` (exit 20): reclaim past the flushed LSN, apply of an
      uncommitted record, a batch without the marker, and a snapshot above the commit point.
- [x] Failover, catchup and linearizability gates for KV operations (`kv_gates_test.go`,
      `TestGateKVChaosFailoverCatchupLinearizability` across 3 seeds + replica determinism oracle,
      and `TestGateKVClusterEverystateConform` verifying primary & follower simulated cluster traces).
- [x] A KV shard move between nodes under load (`kv_cluster_test.go`,
      `TestKVClusterFullCatchupAndShardMoveUnderLoad` on both `mem` and `pebble`, plus chaos RF+1
      moves in `TestGateKVChaosFailoverCatchupLinearizability`).

#### Pebble in the cluster and the benchmark baseline

- [x] Mount the Pebble engine on KV shards (`node_kv.go`, shared `pebble.Cache`, `20 MiB` default
      memtable, `ValidateKVCacheBudget`).
- [x] Run the workload in [Benchmark baseline](#benchmark-baseline) (`kvbench/cluster_baseline_test.go`,
      `KVBENCH_CLUSTER=1`) and record the results in this file (macOS/APFS 3-nodes-on-1-SSD run below;
      re-run on Linux NVMe for production write RPS/latency).

#### Loops adapter (outside `pkg/statestore`)

- [x] `kv.Store` and `kv.ListStore` on the client (`pkg/execution/state/kv/kvstatestore/`), after
      track E changes the `kv` contract.
- [x] The upstream `kvtest` suite (`RunStore` + `RunListStore`) and end-to-end `loops` tests
      (`Store`, `InboxStore`, `Index`, 4 MiB TCP bulk commit) pass on both `mem` and `pebble`
      3-node clusters (`kvstatestore_test.go`).

#### Idempotency keys on the table

This track needs only the table and its lifecycle. Its tests are a second acceptance check for
the table.

- [ ] Claim, tombstone and lookup as table operations, in the idem shard kind. This removes two
      limits of `IdemStore`:
  - its catchup snapshot is one blob under the 40 MiB bulk frame, which is a few hundred
    thousand keys per shard;
  - every reclaim pass that advances sorts and rewrites the whole `idem.snap`.
- [ ] The 3,598 lines of idem tests and both idem oracles pass on the table.
- [ ] Delete `idem_shard.go`, with its copy of the lifecycle.

## HEAD re-check (2026-12-07)

Re-tested against `f0a9c7e0d` in a clean checkout. The implementation is under
`pkg/experimental/statestore`. This re-check verifies 39 of the 75 open checklist entries.
The table cites line numbers from the plan at that commit.

The KV table, Pebble, WAL, TCP, adapter, Redis, loops, and CLI suites passed. The focused KV
and WAL regressions passed three times. The KV lockrank steps and the separate tagged
mounted-sweep test passed. The KVPipeline model reached 219,702 distinct states, and all 15
bug configurations produced their expected violations. The shard and simulated-cluster
conformance runs passed.

The full lockrank target reached the queue and coldqueue suites. The coldqueue defrag stress
test failed there and passed three isolated reruns. The queue suite was stopped after the KV
steps passed.

```sh
go test -count=1 ./pkg/experimental/statestore/kvstore/... \
  ./pkg/experimental/statestore/wal ./pkg/experimental/statestore/cluster/tcp \
  ./pkg/execution/state/kv/...
go test -count=1 ./pkg/experimental/statestore/adapters/kvstatestore ./pkg/execution/loops ./cmd/statestore
go test -count=1 ./pkg/experimental/statestore/cluster/... -run 'KV|CommitWatermark|Catchup|ReclaimSharedWAL'
go test -count=3 ./pkg/experimental/statestore/cluster \
  -run 'Test(KVNodeHardening|KVZeroCopyDecodeAndPeekPagination|KVShardTransientOpenErrorPreservesSurvivingPebbleData|KVShardFirstOpenCrashRetryOnEmptyShard|KVShardTruncateRequiresFencingAndPreservesAckedWrites|SlowFlushReclaimDoesNotBreakPrimaryOrFollower|KVPromotionSlowDrainRecoversWithoutRestart|KVShardFollowerOverlayExactCostBackpressureNoDivergence|KVCatchupDeltaReplayExceedsOverlay|KVShardApplyReplicatedWithTruncateRespectsOverlayBudgetBeforeWAL)'
go test -count=3 ./pkg/experimental/statestore/wal \
  -run '^Test(ShardReset_ConcurrentOtherShardFlushNeverUndoesReset|NodeWALCoordinator_ReclaimConcurrentResetNeverWritesStaleCheckpoint|ReclaimGuardedProtectsFirstEverShardReset|CheckpointAndCommitFlagCompatMatrix|AppendBatchTruncateGlobalLSN)$'
go test -count=3 ./pkg/experimental/statestore/cluster \
  -run 'TestGateKVChaosFailoverCatchupLinearizability/seed_101$'
go test -v -count=1 ./pkg/experimental/statestore/kvstore/kvbench \
  -run 'TestPerItemListSmoke|TestMeasureListLayout'
go test -count=1 ./pkg/experimental/statestore/cluster \
  -run 'TestKVPipelineEverystateConform|TestGateKVClusterEverystateConform|TestGateKVEngineBoundaryMutations'
go test -run '^$' -fuzz '^FuzzDecodeMutations$' -fuzztime=15s -parallel=4 ./pkg/experimental/statestore/kvstore
make statestore-lockrank
go test -count=1 -race -tags lockrank ./pkg/experimental/statestore/cluster \
  -run '^TestKVClusterSweepAndDedicatedNodePool$'
(cd pkg/experimental/statestore/cluster/spec && everystate -workers auto -config KVPipeline.cfg KVPipeline.tla)
```

Temporary Go overlays ran the guard-removal checks, the 100 ms TCP read-timeout probe,
and a wire-decoder fuzz test. The last one exercised all 18 exported decoders and the two
borrowed request decoders for 238,972 executions in 15 seconds.

| Line | Status | HEAD evidence |
|---:|---|---|
| 308 | Open | Roadmap placement and the launch shard count still need decisions. The CLI takes an explicit count and defaults to zero. |
| 436 | Partial | Pebble crash tests and the compound shard lifecycle test passed. The explicit I/O error matrix for manifest update, checkpoint creation, and checkpoint install is still missing. |
| 463 | Partial | TestGateKVClusterEverystateConform passed on simulated primary and follower traces. It records state from kv_gates_test.go. The requested hooks in kv_shard.go are absent. |
| 510 | Verified | TestAllocBudgets and TestPerItemListSmoke passed. Actual Table Push and Remove wrote 1.016× logical bytes for the inbox and 1.090× for the scope index. |
| 513 | Verified | KVPipeline.tla maps the three list operations in its header and StagePut/StageDel descriptions. The model and TestKVPipelineEverystateConform passed. |
| 520 | Verified | findListItemLocked reads sequence and length from the ID record through GetListItemSeq. TestListItemsDeleteRangeAndScanMetaSkip and the Pebble differential tests passed. |
| 524 | Verified | The scan takes both bounds. Table.PeekRangeBounded and the RPC page APIs expose the starting sequence. TestPeekRangeBounded and TestKVClientListPeekPagePagination passed. |
| 527 | Verified | Table releases the stripe before the snapshot iterator reads Pebble. TestPebblePeekZeroRetriesUnderConcurrentWrites passed. |
| 532 | Verified | Pebble stores the ID in the sequence key and writes the value slice directly. TestGoldenKVPebbleKeysAndMeta and the differential test passed. |
| 535 | Verified | The Table method is gone. The public adapter still supplies PeekUpTo and its conformance suite passed. |
| 541 | Superseded | Engine.Flush delegates to FlushContext and propagates its error. The earlier dropped-error edit no longer exists in that form. TestFlushReturnsDiskError passed. |
| 543 | Partial | The current KV files are gofmt-clean. Several comments in kv_messages.go and kv_cluster_test.go still break the comment rules. |
| 550 | Verified | The requested lockrank files and lifecycle test are present from 7f97c2a71 onward. Current HEAD builds and the lifecycle test passed. The historical standalone commit is unchanged. |
| 589 | Outside KV | Optional loop expiry scheduling and ordered scope scans belong to the loops contract. The adjacent loops suite passed. |
| 593 | Verified | Zero maxSeq returns zero items in the table, wire API, and public adapter. The Redis and adapter StatAndPeekUpTo contract cases passed. |
| 598 | Verified | Both requests carry ExpiresAtMS. The adapter forwards the option. The ListAbsoluteExpiry table cases and adapter and Redis list suites passed. |
| 600 | Verified | Redis Remove deletes the last-item hash. Stat then returns its zero value. Table and Redis list suites passed. |
| 602 | Open | The public kv package has no matching sentinels. The statestore adapter passes these errors through. |
| 603 | Open | kv.Entry.Version is int64 and table Meta.Version is uint64. The adapter still converts at the boundary. |
| 607 | Verified | Redis persists a monotonic counter across deletes and uses its last value as a floor. TestStoreMonotonicVersionFrozenAndBackwardClock passed. |
| 612 | Verified | The Redis scripts apply PEXPIREAT with the same value they store in the expiry field. The Redis store and list expiry tests passed. |
| 616 | Outside KV | The executor subscription read is outside the statestore KV package. |
| 619 | Partial | The Redis suite passed on miniredis. It still has no real Redis comparison of the stored and actual expiry. |
| 693 | Partial | The lifecycle test now runs Sweep. The lockrank target still omits TestKVCluster and the concurrent-live-writes case still skips with the tag. The replication-hook test is separate. The single-shard lifecycle test still omits several listed replicated and close-under-load steps. |
| 744 | Verified | Pebble now stages a first open in a separate directory. TestKVShardFirstOpenCrashRetryOnEmptyShard passed for the interrupted and precreated-directory cases, including OS VFS. |
| 823 | Verified | TestKVNodeHardeningStalledApplyNoCkptStorm passed three times. The loop uses durable WAL batch watermarks and limits checkpoint fallback. |
| 838 | Verified | The table and RPC support a byte bound and a starting sequence. TestKVZeroCopyDecodeAndPeekPagination retrieved all four 8 MiB items across two pages. |
| 852 | Verified | KVGet starts on the control lane and upgrades for large responses. Bulk reads that exceed the shard limit shed and retry. The lane and isolation tests passed. |
| 869 | Verified | Mount-time validation admitted seven Pebble replicas and rejected the rest, three times. A join with unknown cluster size estimates one replica before exact mount validation. |
| 877 | Verified | TestKVNodeHardeningCacheBudgetAndMemTableRange passed three times and rejects 1,024 bytes and 4 GiB before mount. |
| 886 | Partial | The node has configurable batches and intervals, a batch default of 2,048, and bounded adaptive passes. It still sweeps shards in series, keeps cursors in memory, and exposes no sweep CLI flags. |
| 895 | Verified | TestKVNodeHardeningOrphanShardWALCleanup and TestKVClusterForgetShardReclaimsWALAfterRestart passed. Startup reconciliation forgets history for a shard removed while the node was down. |
| 903 | Verified | Both truncate methods take the exclusive stage lock and refuse an unfenced request. TestKVShardTruncateRequiresFencingAndPreservesAckedWrites passed. |
| 911 | Verified | The node counts persist and sweep errors and emits rate-limited logs. TestKVNodeHardeningSweepLoggingAndMetrics and the KV metrics suite passed. |
| 918 | Verified | The client, wire decoder, and table reject too many IDs before lookups. TestRemoveMaxIDsBound and the KV codec tests passed. |
| 926 | Open | A memory-backed mount without a shard file store remains possible when the memory engine is selected. The catchup flag after loss of the retained prefix does not keep its data on disk. |
| 932 | Open | A staged record can still commit after caller cancellation. The client avoids resending ambiguous writes. TestKVClientWriteVsReadRetryPolicy passed. |
| 938 | Verified | The SET and list push handlers borrow input bytes. KVGet encodes from a pinned view. TestKVZeroCopyDecodeAndPeekPagination and TestGetViewZeroCopy passed. |
| 941 | Open | NodeConfig and Node retain Pebble cache and VFS types. |
| 944 | Partial | gofmt reported no files in the cited set. Comment style exceptions remain in node_kv.go and kv_messages.go. |
| 957 | Verified | Disabling table identity, generation, and term guards in a temporary Go overlay made TestKVShardLifecycleUnderLoad fail in both memory and Pebble. The baseline passed. |
| 965 | Verified | Removing the Stage table identity check in a temporary Go overlay made TestKVShardOldTableCannotStageAfterResetFromSnapshot fail. It now checks the staged LSN and the outcome. |
| 968 | Partial | TestKVShardFinishRejectsTermMismatch, TestKVShardStageGenDetectsResetTruncateAndInstall, and TestKVShardFinishWithReplicationHookAcrossTruncate passed. The full historical set of 18 mutations was unavailable. |
| 973 | Verified | TestKVNodeHardeningNegativeRPCAccessControl passed three times. It covers a wrong route, follower reads and writes, wrong shard kind, and lease loss during a read. |
| 979 | Partial | Mount-budget and memtable-range tests, deferred apply/overlay pressure tests, and sweep coverage passed. Direct shared-cache release and mount-option mutation coverage is incomplete. |
| 984 | Verified | TestKVCodecGoldenWireLayout and TestKVCodecRejectsInvalidKeyAndOversizedLengths passed. The suite asserts fixed bytes as well as invalid lengths. |
| 988 | Verified | The barrier test requires writes to succeed before and after the barrier loop. TestKVShardAppendTermBarrierNoDeadlockWithConcurrentWrites passed. |
| 990 | Partial | Rolling restart, shared WAL reclaim, and mounted stalled-apply RPC coverage passed. No single mounted-node test was found for each remaining case, including a same-ID remount and a halted WAL. |
| 1049 | Verified | TestShardReset_ConcurrentOtherShardFlushNeverUndoesReset passed three times. It includes the deterministic interleaving and 300 iterations of concurrent flushes per run. |
| 1056 | Verified | TestSlowFlushReclaimDoesNotBreakPrimaryOrFollower and both TestKVPromotionSlowDrainRecoversWithoutRestart cases passed three times. |
| 1063 | Verified | The pre-WAL admission check charges each mutation and its buffer. The exact-cost and truncate-plus-batch regression tests passed on both engines, three times. |
| 1069 | Verified | Page accounting includes ID and wire overhead and reports truncation. The 4 × 8 MiB mounted-node probe and 1-byte item table bound test passed. |
| 1075 | Verified | TestKVNodeHardeningBulkLaneIsolation300StalledReads and the shedding retry test passed three times. |
| 1080 | Verified | TestBackgroundErrorClearsAfterRecoveredCompactionAndIdleFlush passed on Pebble. |
| 1084 | Verified | Pre-launch `73469b7d8` / `1890a9753` binaries were never deployed. Removed dead pre-launch WAL shims, reset WAL `segmentVersion = 1`, fixed fail-closed future segment-header and pre-recovery `wal.ckpt` validation (`TestFutureSegmentHeaderFailsClosedWithoutOrphanDeletion`, `TestFutureCheckpointFailsClosedWithoutMutatingSegments`), and added `<data-dir>/format.json` + `Table.MinFormatVersion` (`FormatVersion = 1` launch floor). |
| 1089 | Verified | Full-snapshot and delta replay are byte-bounded and drain the overlay before retry. TestKVCatchupFullSnapshotLargeLiveStreamExceedsOverlay and TestKVCatchupDeltaReplayExceedsOverlay passed. |
| 1092 | Verified | The reset race that could leave the inconsistent watermark is covered by the concurrent WAL reset/flush regression. Reclaim tests for persisting piggybacked watermarks and concurrent reset passed. |
| 1095 | Verified | TestKVShardTransientOpenErrorPreservesSurvivingPebbleData passed three times. A temporary open failure preserves the engine. The next successful open after WAL loss quarantines it. |
| 1100 | Open | A temporary TCP test with a 100 ms read timeout confirmed that a caller without a deadline still sends cancel and the handler sees context cancellation. The default is 30 s. |
| 1103 | Partial | TestHotKeyUnlinkIsO1DoublyLinked passed. The list item lookup still walks the staged chain under the stripe, so distinct pushes against a long unapplied chain still do quadratic work. |
| 1107 | Partial | Forget/register generation guarding, dirty-commit selection, rejected-commit handling, apply byte bounds, scan ordering, and tail seeding changed. Key padding still passes validKey. An overlay smaller than a legal value can still permanently reject that value. An in-flight write can still commit with unknown outcome. The original grouped benchmark and race probes were unavailable. |
| 1115 | Open | The first-open note and the old checkpoint loop description still need an update. The 150 ms tick uses WAL batch watermarks with a checkpoint fallback. The bulk read default is 64 per shard, the peek cap is 32 MiB, and the replication batch cap is 1,024 records. |
| 1126 | Partial | The dropped-engine test failed when the checkpoint guard was removed. The selected restart tests passed after individual removals of the reset-anchor, per-shard contiguity, empty-replay, and pre-drain persistence checks. The bounded replay test still persists the watermark before close. |
| 1130 | Partial | Deterministic tests now cover reset generation, stale watermarks, forget/reopen and truncate interleavings. The older ResetAndTruncateNotOverwrittenByInFlightBatch test still contains reset cases only. |
| 1134 | Partial | The overlap, cancel dispatch, and adapter suites passed. Separate overlays removed AckSubscriberRecords, the Pebble file-membership check, pin-index deletion, and adapter Delete Expected. The selected tests still passed in each case. The malformed-cancel mutation was not repeated. |
| 1137 | Partial | The engine boundary gate runs with everystate. Without it, the gate skips outside CI and fails in CI or with REQUIRE_EVERYSTATE. Three cases still use wrappers, and GitHub workflow files do not install everystate. |
| 1141 | Partial | A separate test now saturates 300 reads and another verifies pagination. The old 16 MiB name still describes an 8 MiB test, and the mock-store health coverage still exists alongside real Pebble flush tests. |
| 1146 | Verified | The test now checks peek item order separately from Stat.LastSeq. The corrected memory seed_101 passed all three runs. |
| 1150 | Partial | The historical 152 mutants and 53 survivors were unavailable. The targeted three-repeat suite, global LSN tests, KVPipeline model, table mutation fuzzing, and the temporary KV wire-decoder fuzzing passed. Directory-sync crash coverage still needs a dedicated check. |
| 1156 | Open | All five catchup fields remain in the wire struct and codec. |
| 1159 | Open | CompleteCatchupRestore still requires needsCatchup and unprimed Init, which requires the opposite state. |
| 1162 | Open | Catchup and other decoders still retain conditional trailer reads. |
| 1204 | Outside KV | Idempotency now has a separate Pebble backend and file snapshots. Claim, tombstone, and lookup still use the idem store, outside the KV table. |
| 1209 | Outside KV | The idem suites run against the separate idem store. The proposed KV table migration is pending. |
| 1210 | Outside KV | idem_shard.go still owns the idem shard lifecycle. |

## Working rules

For correctness:
- The reference model and the conformance suite are written before the table.
- A boundary mutation is added when the code it guards is written.
- Tests run from a `git archive` copy while the tree is being edited.
- A new mutex in `KVShard` or `kvstore.Table` is a ranked mutex with an entry in the rank
  table. The lock order is not written in a comment.
- A new lifecycle method of `KVShard` is added to the step table of
  `kv_shard_lifecycle_test.go` in the same change.

For performance:
- Keys are fixed-size values on the stack. The tenant is 32 bytes and each key part is at most
  32. The overlay is keyed by that value, not by strings.
- A value is copied from the frame to the WAL arena and to one pooled overlay buffer, and no
  more. A `Get` encodes its response from Pebble's pinned slice before it closes it.
- No lock is held across the WAL wait. A write stages under the stripe lock and finishes outside
  it, as `IdemStore.Claim` does.
- One reused Pebble batch per advance of the commit point, bounded in bytes, with the marker.
- Three benchmark levels use one generator: engine only (track A), table on Pebble with no
  cluster (track C), then the cluster (stage 3).

## Benchmark baseline

Workload: the loop lifecycle. One run is one state `Get`, k `Extend` calls, one `Set` with an
expected version, and inbox `Push`, `Stat` and `Remove` calls. Value sizes follow a
distribution with a 2 KiB median, 512 KiB at p99 and an 8 MB maximum. Fixed-size runs at 512 B,
64 KiB and 8 MB isolate the size effect. Key counts are 10M and 50M per node. Three nodes, RF 2
(the default) and RF 3.

| Metric | How it is measured | Result (2026-12-04, `CGO_ENABLED=0`, 3-node Pebble TCP cluster on macOS/APFS 1-SSD — re-run on Linux NVMe for production write RPS/latency) |
|---|---|---|
| Commit latency for `Set`, `Extend`, `Push` (p50, p99, p99.9) | Client side | **RF=2 Mixed:** `Set 52.0/118/146ms`, `Extend 49.2/105/144ms`, `Push 44.0/92.9/125ms`; **RF=2 8MiB:** `Set 172/346/346ms`, `Extend 47.5/231/262ms`; **RF=3 Mixed:** `Set 48.3/108/156ms`, `Extend 48.1/104/141ms` *(macOS `F_FULLFSYNC` floor across 3 nodes on 1 SSD)* |
| `Get` latency, hot and cold (p50, p99) | Client side | **Hot (RF=2):** `Mixed 129µs / 1.22ms`, `512B 117µs / 800µs`, `64KiB 167µs / 1.01ms`, `8MiB 4.31ms / 11.4ms`; **Cold (empty cache):** `61.2µs / 438µs` (`p99.9 1.72ms`) |
| Cold meta read and cold `Get` p99 while compaction and blob rewrite run | Client side, under write load | **Cold `Get` under 512 KiB write/compaction load:** `p50 84.5µs / p99 913µs / p99.9 4.00ms`; `Stat` hot `p50 77–106µs / p99 175–741µs` |
| Idem claim p99 under loops load, on shared nodes | Idem and KV shards on the same nodes, WAL and disks, with 8 MB loop writes. This says whether idem shards need their own nodes. | **18.0× p99 degradation (`2.16s` vs `119.7ms` baseline; `p50 315ms` vs `38.7ms`; `20` vs `184` claims/s; 1,860/2,000 >100ms, plus `not shard primary` timeouts at default `AckTimeout=100ms`).** Empirically confirms dedicated KV node pools (`--shard-kinds kv`). |
| Disk reads per cold `Get` | Pebble metrics | `0.30–0.32` VFS reads/Get (`19.6–25.3 KiB`/Get, 512 keys); `1.01` `ReadAt`/cold `Get` across 4-level 2M-key LSM (Track A) |
| Write amplification | Bytes flushed and compacted over bytes applied, plus WAL | **Per-replica Pebble WA:** `0.29×` (512B/64KiB), `0.32–0.73×` (Mixed), `0.61–0.64×` (8MiB); **Table list WAL WA:** `1.016×` inbox / `1.090×` scope index |
| Space amplification | Disk used over live logical bytes | `2.21–2.22×` (8MiB), `3.07–3.30×` (Mixed/64KiB, Pebble + un-reclaimed WAL segments) |
| RSS and Go heap per key | Process stats at steady state | 3-node in-process RSS `465–568 MiB` (`HeapAlloc 67–398 MiB`) on Mixed/512B/64KiB; `1.56 B/key` index+Bloom at 32 KiB/256 KiB blocks (Track A) |
| Compaction CPU share | CPU profile | Idle CPU `~0.4–0.5 ms/s` per Pebble shard (`~9.4 ms/s` for 16 warmed shards, Track A) |
| Overlay peak bytes and time spent rejecting writes | Store metrics | `0` `ErrOverlayFull` rejections (`0.0µs` wait) across all RF=2/RF=3 Section A runs; peak `4.3–8.0 MiB`/shard (Mixed), `32.0 MiB`/shard (8MiB) |
| Restart time | Open plus WAL replay | Clean drained Pebble (4 shards, 26 MiB): **`151.4ms`**; unapplied WAL replay (527 recs, 48.5 MiB): **`402.9ms` (`120.4 MiB/s`)** |
| Catchup time per GB, and the primary's write stall during the flush | Full catchup of one multi-GB shard under live 8 MB writes | **`117.0 MiB/s` (`8.76 s/GiB`)**, 173.6 MiB snap in `1.48s`; primary 8 MiB `Set` `p50` `43.7ms → 69.2ms` during catchup. *Follow-ups found:* `catchup.go` live-stream batch needs a byte cap (`< 40 MiB` bulk frame), and `tail.go` (`64 MiB`) holds only 7–8 × 8 MiB writes during `catchupWAL` replay. |
| Sweep cost | Time and bytes read for one full pass | `2,500` keys (`2,000` expired): **`2.98 MiB` VFS reads** (`202` reads, pure meta scan), `22.30s` (`112 keys/s`, sequential per-key WAL fsyncs) |

A custom engine is worth building only if this table shows a cost that tuning or a Pebble
upgrade does not fix.

## Decisions needed

### 1. Place in the roadmap

This plan needs a place in the order benchmarks, client integration, refactor, availability
verification (plan 008). The lifecycle port does not edit `idem_shard.go`, so stages 0 to 2 do
not collide with the work in `~/prj/inngest/extract.md`. The idempotency track in stage 3 does,
and it starts after that work lands.

### 2. KV shard count at init

Facts from 2026-12-03 that bound this decision:

- Loop state is expected at 256 KiB to 4 MiB, because it contains agent traces. 200M loops is
  then 51 TB to 800 TB of logical bytes before replication and compression.
- The deployment is several independent clusters (cells), so one cluster does not carry that
  total.
- Rebalancing and shard transitions are planned for a later version. The shard count at init is
  then not a permanent ceiling, and it is chosen for the size of one cell at launch.


Growth for KV is by moving whole shards, so the count at init is the ceiling until a slot move
protocol exists. Track A (`kvbench/multi_instance_test.go`) measured per-shard overhead on
`CGO_ENABLED=0`: `~22` goroutines, `~8` base FDs, `~0.4–0.5 ms/s` idle CPU, and **`2 × MemTableBytes`**
in warmed memtable cache reservation (see Decision 5).
- **Recommended default:** `24` KV shards at init (`16` replicas/node on a 3-node RF=2 cluster,
  scaling out 8× to 24 nodes; `~992 MiB` RSS, `354` goroutines, `~207` FDs, `<1%` idle CPU, and
  `100%` block-cache hit rate in a `1 GiB` cache at `MemTableBytes = 20 MiB`), or `48` KV shards
  (`32` replicas/node) with `Cache >= 2 GiB`.
- **Avoid `256` shards/node** (`5,634` goroutines, `>2,300` base FDs, `~10%` core idle CPU,
  `10.2–32.8 GiB` warmed memtable reservation).

### 3. Block cache without cgo

**Decided 2026-12-04:** Use a shared `1 GiB` per-node Pebble cache (`DefaultKVCacheBytes = 1 << 30`)
with at least `256 MiB` reserved for block cache (`DefaultMinKVBlockCacheBytes = 256 << 20`)
alongside `GOMEMLIMIT` and the OS page cache under `CGO_ENABLED=0`; Stage 3 Pebble default
mounting (`node_kv.go`, `PebbleKVSnapshotter`) is complete.

Track A numbers are in (see above): at 32 KiB data blocks / 256 KiB index blocks, index + Bloom
filter metadata is only `1.56 B/key` (~75–150 MiB for 50M–100M keys), and `[]byte` cache slabs are
`noscan` (`maxPause=0.11ms`), so the real `CGO_ENABLED=0` cost is ~2× RSS headroom (`NextGC`) on
large caches. That makes **256–512 MiB block cache (pinning 100% of index+filter+hot meta) +
`GOMEMLIMIT` + OS page cache** viable for pure-Go `CGO_ENABLED=0` builds, while a **`CGO_ENABLED=1`
statestore binary** remains an optional build configuration if we want a 2–4 GB uncompressed block
cache without 2× RSS overhead and 3× tighter `p99.9` (`37µs` vs `104µs` at 64 MiB).

### 4. The engine gets a record only at or below the persisted commit point

Decided 2026-12-03: persist the commit point, then apply. This is the rule the run engine and
`IdemStore` follow, and `KVPipeline.tla` models it.

Pebble flushes a full memtable by itself, so any applied record can become durable at once. The
WAL refuses a truncate below the persisted commit point and below the commit point recorded in
memory (`AppendShardTruncate`). A crash loses the second one, so after a restart only the
persisted commit point protects a durable record.

How it is built, so that no write waits on `wal.ckpt`:

- [x] `WAL.PersistCommittedAll`. It returns with no I/O when no shard has a recorded commit
      point above its persisted one. Otherwise it calls `persistCheckpointsLocked` once, which
      already writes every shard and sets every shard's persisted value
      (`TestPersistCommittedAll_ZeroIONoOpAndMultiShardBatchCrashRecovery`).
- [x] One loop per node (`Node.kvCommitPersistLoop`) calls it on a tick of 150 ms, and earlier
      when an overlay is under pressure, with a 10 ms minimum interval. A loop per shard makes the
      rewrites run back to back on the WAL's device. After each call the loop calls
      `KVShard.NotifyPersistedCommit` on every shard whose applied LSN is below its persisted
      commit point, and not only on the shards that moved. The apply worker keeps an engine error
      in `lastApplyErr` and does not try again. `KVShard.HasPendingApply` reports such a shard,
      and only the next notify makes it apply again.
- [x] The commit point moves at once with no I/O. With `DeferEngineApply`,
      `KVShard.SetCommittedLSN` raises the shard's commit point, calls `Table.AdvanceCommit`
      and calls `WAL.RecordCommittedLSN`. `Table.Commit` is split into `AdvanceCommit`, which
      does no I/O, and `Apply`, which writes to the engine up to the lowest of its argument and
      the table's commit point. A read of a committed overlay record answers without a call
      to `Log.WaitCommitted`.
- [x] Each shard opened with `DeferEngineApply` has one apply worker
      (`KVShard.runApplyWorker`). `NotifyPersistedCommit` wakes it, and it applies up to the
      lowest of the commit point and `WAL.PersistedCommittedLSN`. `ApplyPersisted` does the
      same for a caller that gives the LSN.
- [x] An apply cannot cross an install, a reset or a close. `ApplyPersisted` and the worker no
      longer take `KVShard.applyMu`, so an apply does not block replication. Instead
      `pauseAndDrainApply` refuses a new apply and waits for the one in progress. It is called
      by `TruncateUnappliedSuffix`, `AppendShardReset`, `RebuildFromWAL`, `PinSnapshot`,
      `WipeForInstall`, `ResetFromSnapshot`, `AbortSnapshotInstall` and `Close`. An apply that
      read `KVShard.resetGen` before a reset does nothing after it. The spec's
      `BugApplyIgnoresReset` shows the failure this prevents
      (`TestKVShardInFlightApplyDrainedBeforeResetAndClose`).
- [x] `ApplyReplicatedWithCommit` calls `pauseAndDrainApply` when its records contain a reset
      or a truncate (`TestKVShardInFlightApplyDrainedBeforeReplicatedReset`). No production
      path gives it a `RecShardReset` today: the tail seed drops them, the catchup delta
      refuses them and WAL replay skips them.
- [x] **Decided 2026-12-04 (overlay accounting and budget):** Per-shard overlay budgets are used
      (with `DefaultKVOverlayBytes` configurable on `NodeConfig`, early `OnOverlayPressure` wake
      at half budget, and safe client-side retry with backoff on transient `kvstore.ErrOverlayFull`).
      Large unpooled buffers are accounted by exact payload byte length rather than power-of-two
      capacity rounding, eliminating the 2× overcharge on 8–16 MiB values so multiple max-size
      values fit concurrently within the per-shard overlay budget.

### 5. Memtables are taken out of the shared block cache

**Decided 2026-12-04:** Default to a `1 GiB` shared Pebble cache (`DefaultKVCacheBytes = 1 << 30`)
and `20 MiB` per-shard memtables (`DefaultKVMemTableBytes = 20 << 20`, reserving `40 MiB` per
warmed shard for the active + recycled memtable so 8 MiB loop state stays inside the memtable),
with startup validation via `ValidateKVCacheBudget` enforcing
`cacheBytes >= replicas * 2 * memTableBytes + minBlockCache` (`DefaultMinKVBlockCacheBytes = 256 MiB`).
Stage 3 Pebble default mounting on KV shards (`node_kv.go`, `PebbleKVSnapshotter`) is complete.

Pebble reserves each memtable from the cache (`db.go:2557`) **and** holds 1 recycled memtable in
`d.memTableRecycle` — empirically **`2 × MemTableBytes` per warmed shard** (`kvbench/multi_instance_test.go`).
At `64 MiB` memtables, even `16` warmed shards/node reserve `2 GiB` (starving a `1 GiB` cache to
`0.0%` hit rate), and `64` shards reserve `8 GiB`. Startup config enforces
`CacheSize >= replicas * 2 * memTable + minBlockCache` (at least `256 MiB`
for index+Bloom filters). Choosing `MemTableBytes` trades reservation against large-batch
flushables (`largeBatchThreshold ≈ MemTableBytes / 2`):
- **`20 MiB`** (decided 2026-12-04, `40 MiB`/warmed shard): keeps a value of the `8 MiB` cap
  inside the memtable.
- **`36 MiB`** (`72 MiB`/warmed shard) was the size for a `16 MiB` cap. The cap is `8 MiB` now,
  so no workload needs it.

### 6. List layout: one record for each item

Decided 2026-12-04: one record for each item. The layout is in [Lists](#lists) and the work is
"Track B, third pass".

Why:

- Track A measured the whole-value layout (`kvbench/list_layout_test.go`). Every push writes
  the whole list to the WAL and to every replica: 27 times the logical bytes for an inbox of 50
  items of 80 KiB, and about 600 times for a scope index of 1,000 entries. The layout with one
  record for each item writes 1.0 to 1.1 times.
- The alternative was whole-value lists with a cap of about 10 items or 64 KiB. It moves the
  scope index to the scan interface (optional loops item 7), and that interface needs the same
  ordered engine read merged with the overlay.
- Agent traces are a likely second user (2026-12-03): the trace part of loop state may move to
  an append list, so that a commit writes the new steps and not the whole state. Such a list
  has thousands of items and megabytes in total, far above the caps that loops use for
  inboxes. This is why the arrival number is in the item key.

`Table.Push`, `Remove`, `Peek`, `Clear` and `Stat` keep their signatures.

## Risks

- **Large-value write amplification.** An LSM rewrites values during compaction. Track A confirmed
  `ValueSeparationPolicy` in vendored `v2.1.4` cuts physical writes 52–65% on 512 KiB / 8 MB
  values (`0.71–0.96×` WA, `0` blob compaction rewrites on 8 MB), though it remains under
  `Options.Experimental` in `v2.1.x` (graduated on upstream `master`).
- **Write stalls.** A flush or L0 backlog slows apply (Track A saw 200–580ms stalls under
  saturated 8 MB overwrites). The byte-budgeted overlay keeps this off commit latency until its
  budget is full.
- **Simulation coverage of the engine boundary.** The cluster simulation runs on the memory
  engine, so Pebble's own behavior is covered only by the differential oracle and the crash
  tests.
- **Index blocks at 1B loops.** Track A measured only `1.56 B/key` (`0.31 B` index + `1.25 B`
  Bloom filter) at 32 KiB data / 256 KiB index blocks — ~75–150 MiB at 50M–100M keys and ~1.5 GiB
  at 1B keys (down from an earlier estimate of tens of bytes/key). Even with 2 KiB median values
  (~2.5–3.5 B/key), index+filter stays well under a 2–4 GB cache at 50M–500M keys; cold reads only
  climb toward ~2 disk reads once index blocks outgrow cache.
- **One Pebble instance per shard.** Each has its own memtable, manifest and compaction work.
  The shard count per node sets the overhead, and growth by shard moves wants a high count.
- **Two copies of the lifecycle until idempotency keys move.** The fence, truncate and reclaim
  paths exist in `idem_shard.go` and in the KV package. A fix in one must be checked in the
  other.
- **The shared WAL on mixed nodes.** An idem claim waits on the same sync as an 8 MB loop write
  on the same node. Separate node pools remove this. Small clusters keep it.
- **The list rewrite.** Stage 1 built and tested whole-value lists. The layout with one record
  for each item replaces the list half of the model, the suite, the oracle and the table, and
  it changes the frozen key and mutation layout. The client messages for lists wait for it.
- **`Peek` across the overlay and the engine.** It is the first read that merges an ordered
  engine read with staged records. The point reads have a known race with a running apply
  (`engineAhead`), and `Peek` needs the same care over a range.

## References

- Loops code: branch `loop-stack/7-tenants`, `pkg/execution/loops/`, `pkg/execution/state/kv/`,
  `pkg/execution/executor/loop.go`.
- Earlier plan for a custom engine, outside the repo:
  `~/.gemini/antigravity-cli/brain/8a69161c-b2aa-4b83-ac83-12b4934c9e28/loops_and_kv_statestore_plan.md`.
- Plan 008: `docs/plans/008-statestore-availability-verification.md`.
