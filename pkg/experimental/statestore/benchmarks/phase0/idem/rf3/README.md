# Idem RF3 comparison

Run from the statestore package.  Local tests start three loopback stores with independent temporary data directories.  TestRF3 reopens those directories.  TestFailover stops one primary without draining and checks the promoted shard term and all owners through new clients.  TestExpiry covers reuse with both live and deleted prior Runs.

```sh
CGO_ENABLED=0 go test -count=1 -v -timeout=3m ./benchmarks/phase0/idem/rf3
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o idemrf3 ./benchmarks/phase0/idem/rf3
```

Use an otherwise idle fresh RF3 cluster with Run, KV and Idem shards, four WAL stripes, 1ms delay, and 2h key TTL.  Set SEEDS to comma-separated node RPC addresses.  Use a unique run name for each invocation except verify.

```sh
./idemrf3 -seeds="$SEEDS" -run=trial01 -workers=1024 -creates=120000
./idemrf3 -seeds="$SEEDS" -run=trial02 -mode=colocated -guard
./idemrf3 -seeds="$SEEDS" -run=race01 -phase=check
./idemrf3 -seeds="$SEEDS" -run=owners01 -phase=seed
```

Restart the stores on the same disks or stop one primary and wait for promotion.  Set LIVE_SEEDS to the surviving RPC addresses.  Verify before the keys expire.

```sh
./idemrf3 -seeds="$LIVE_SEEDS" -run=owners01 -phase=verify
```

On a separate cluster with an 8s key TTL run `./idemrf3 -seeds="$SEEDS" -run=expire01 -phase=expiry -ttl=8s`.

Each fresh create sends a 1 KiB event.  Throughput includes one conflicting retry per four creates by default.  Latencies separate fresh and retry requests.  WAL totals include all nodes and background activity.  Logical counts divide by RF.  Checks include 16 competing IDs and a dropped successful CreateRun reply.  Seed and verify check four live and four deleted owners per mode.

Dedicated uses the production global key.  KV uses a conditional insert and a versioned delete marker with the original expiry.  Colocation maps a key to a deterministic storage ULID and keeps the caller ID and expiry in Run metadata.  External IDs cannot directly load these Runs.  Deletion first saves a metadata record on the same Run shard.  Lifecycle checks read that marker before create.  Timed colocation without `-guard` assumes fresh keys and no deletions, since a Run tombstone can expire before its key.

Both alternative delete paths require two separate writes.  The test covers completed deletes only.  The prototype uses one tenant, a fixed routing epoch, client time for colocated expiry, at most eight generations and no marker collection.  It does not implement a production ownership index.

The local smoke test defaults to 64 creates per variant.  Set `IDEM_RF3_CREATES=256` for the larger loopback check on an idle disk.  A slow local sync can cause a replica to leave the in-sync set and invalidate timing.  The Linux CLI accepts `-creates` independently.  Use before and after Prometheus captures to check peer errors, reductions in the in-sync set and subsequent expansions.  The client's endpoint checks cannot detect a change that reverses during the run.
