# Queue failover verifier

Run only against an isolated RF3 cluster. The client writes jobs and acknowledges them. Transfer mode also requests a primary change. External mode never stops a node.

Build from `pkg/experimental/statestore`.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o /tmp/failover ./benchmarks/phase0/linux/failover
go test -race -count=1 ./benchmarks/phase0/linux/failover
```

The smoke tests use three local nodes, four WAL stripes, the production client, an in-memory transport and a memory coordinator. They exercise a planned transfer and an election after isolating and closing the old primary. The test proposes the new primary directly. It does not measure failure detection or Raft election time.

## Linux run

Set `SEEDS` to comma-separated storage RPC addresses, including the port. Every advertised node address must be reachable from the load generator, with `/debug/shards` available on the same host at port 8080. Override that port with `--http-port`.

```sh
/tmp/failover --seeds="$SEEDS" --mode=transfer --jobs=16384 --queues=32 --producers=128
/tmp/failover --seeds="$SEEDS" --mode=external --jobs=16384 --queues=32 --prefer=n3-d0
```

Each command selects one queue shard with three in-sync members and a confirmed term. It prefers the current primary named by `--prefer`, defaulting to `n3-d0`. If that node has no suitable primary, check the selected node in the log. Transfer mode optionally accepts `--to` to require a particular in-sync destination. Run each case on a converged cluster.

1. In external mode, watch stdout for the line starting with `P0_FAILOVER_READY node=`. The marker identifies the selected primary, shard, term, committed WAL LSN, replica count and held lease deadline. Before emitting it the client waits for all three replicas to report durable, committed and applied LSNs through both confirmed claims.
2. Stop the identified storage process externally after the marker. Leave it down until verification finishes. No continue message is required. A new client uses the remaining nodes as seeds and polls for a higher confirmed term, a different open primary, at least two in-sync members and the previous WAL floor. The default lease is three minutes. The client fails if it cannot check the leases before expiration. The printed promotion interval includes operator delay.
3. Check the command exit status and the final line for the exact acknowledgement count, zero lost or duplicate jobs and zero violations. Restart the old process and let replicas converge before another run.

The jobs have 1,229-byte deterministic payloads ending in ASCII `P0CD`. Every pointer routes to the chosen shard. Two single-job pointers hold confirmed leases. The remaining jobs are interleaved across the other pointers. The client validates payload bytes, ID, hash, group, pointer, original enqueue LSN, token shard, expiry and client identity on delivery through `QueueClaimBatch`.

Before and after promotion, a competing worker must receive no job on either held pointer. The original token must still acknowledge one job and unclaim the other. A new worker claims the returned job with a different token. Ack and requeue with the old token must both return `ErrInvalidLease`. The verifier checks the new owner again before acknowledgement. It then drains every pointer, rejects repeated deliveries and checks that the final claim on each pointer is empty.

This is a correctness test for one shard per invocation. It does not prove that a particular job reached physical cold storage. Compare server counters for the same time interval to establish placement. The original process can remain offline during verification. Rejoin and recovery of that process require separate checks.
