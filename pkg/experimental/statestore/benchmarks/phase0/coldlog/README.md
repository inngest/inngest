# RF3 immutable payload experiment

Use disposable nodes and a fresh directory on each host. The Go overlay replaces selected files during the benchmark build. Normal statestore builds do not import this experiment.

Run from `pkg/experimental/statestore` with the same CLI entry point as the other RF3 trials.

```sh
tmp=$(mktemp -d)
python3 -B benchmarks/phase0/coldlog/overlay.py "$tmp"
PHASE0_COLD_DIR="$tmp/data" go test -race -count=1 -overlay "$tmp/overlay.json" -run '^TestPhase0ColdClaim$' ./cluster
go test -race -count=1 ./benchmarks/phase0/coldlog
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -overlay "$tmp/overlay.json" -o "$tmp/statestore-cold" "$CLI_MAIN"
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o "$tmp/claim-cold" ./benchmarks/phase0/linux
```

Set `PHASE0_COLD_DIR` on each storage service. Use RF3, K=4 and a 1 ms WAL delay. Wait for balanced placement before the pilot. Each node reports cumulative counters on `127.0.0.1:19090`. Capture all four before and after every phase. Use a new directory for each cluster.

```sh
./claim-cold --seeds="$SEEDS" --probe=12s --probe-extend
./claim-cold --seeds="$SEEDS" --immutable --jobs=8192 --queues=32 --producers=128
./claim-cold --seeds="$SEEDS" --immutable --jobs=5000000 --queues=512 --producers=512 --due=150s --hold=15s
./claim-cold --seeds="$SEEDS" --immutable --jobs=5000000 --queues=64 --producers=512 --hold=18s
```

During each 5M run start a separate unmarked probe stream. For the 64-pointer run, limit read IOPS on each storage cgroup to 16,000. Sync the filesystem and request eviction of the immutable files during the hold. Record both the configured limit and the actual block I/O deltas. Use the [failover verifier](../linux/failover/README.md) after lifting the limit.

## What the counters cover

* The RPC client sends a deterministic 1,229-byte payload with a four-byte marker. Each replica receives the full enqueue record and appends its own copy to one local file per pointer. The table receives a 16-byte local reference. Its checksum covers the item hash and the payload.
* The node resolves references for ClaimBatch and GetItem replies. The verifier checks every returned identity and byte before acknowledgement. A follower can still read a reference from the existing queue store. The new payload files have no read path in follower apply. `claim_read_bytes` counts bytes returned by file reads, including cache hits in the OS. Divide by delivered logical payload bytes for cluster read amplification.
* The file cache holds at most 1,024 streams with one 52-item read buffer each. A semaphore limits concurrent response assembly to 64 calls per node. This leaves queue metadata in the current arena and does not reserve tenant headroom or bound serialized network responses.
* `cold_written` counts file bytes before any relocation. Divide by three times the logical bytes for per-replica write amplification. `schedule_table_bytes` covers flush, ingest and compaction of the currently open queue Pebble indexes. Report bytes per job separately. RPC counters cover encoded application messages seen by storage handlers and exclude transport framing. Use per-stripe WAL counters for encoded bytes.
* The experiment covers preplaced replicas, local payload references and checkpoints. It omits portable snapshot install, mixed streams, payload collection and durable manifest recovery. The separate placement, relocation and point-index experiments exercise those components. Never reuse these directories with the production binary.

## Equal deadlines

The queue sorts ties by item hash. File appends follow local apply order. A single cached block can miss on every item even in a dedicated pointer file. The default reads up to 52 items on each miss. Set `PHASE0_COLD_EXACT=1` on the storage services to request only the referenced 1,229 bytes. Compare `claim_read_bytes` with cgroup `rbytes`, read operations and client p99. A shorter read can still fetch a whole device block or trigger kernel readahead.
