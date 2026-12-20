"""Generate a Go overlay for disposable queue benchmark nodes only."""

import json
from pathlib import Path
import subprocess
import sys

root = Path(__file__).resolve().parents[3]
dest = Path(sys.argv[1]).resolve()
dest.mkdir(parents=True, exist_ok=True)
files = {}


def patch(name, *changes):
    src = root / name
    dst = dest / src.name
    text = src.read_text().replace('import (', '''import (
    "github.com/inngest/inngest/pkg/experimental/statestore/benchmarks/phase0/coldlog"''', 1)
    for before, after in changes:
        if text.count(before) != 1:
            raise RuntimeError(f"ambiguous patch in {name} at {before}")
        text = text.replace(before, after)
    dst.write_text(text)
    subprocess.run(["gofmt", "-w", dst], check=True)
    files[str(src)] = str(dst)


patch("queue/engine/apply.go", (
    'ptrHash := m.Pointer.PointerHash()\n\t// Pre-allocate the packed arena chunk',
    '''ptrHash := m.Pointer.PointerHash()
    if coldlog.Marked(m.Payload) {
        ref,err:=coldlog.Put(ptrHash,m.ItemIDHash,m.Payload)
        if err!=nil{return err}
        local:=*m
        local.Payload=ref
        m=&local
    }
    // Pre-allocate the packed arena chunk'''))

patch("queue/engine/table_ops.go", (
    'reservedArena, err := t.reserveArenaCapacity(packedItemSize(req.ItemID, req.ConstraintKeys, req.Payload))',
    '''arenaPayload:=req.Payload
    if coldlog.Marked(arenaPayload){arenaPayload=arenaPayload[:coldlog.RefSize]}
    reservedArena, err := t.reserveArenaCapacity(packedItemSize(req.ItemID, req.ConstraintKeys, arenaPayload))'''))

patch("queue/engine/table_checkpoint.go", (
    'writeErr := cut.write(ctx)',
    '''writeErr:=coldlog.Sync()
    if writeErr==nil {writeErr=cut.write(ctx)}'''))

patch("queue/engine/cold_index_pebble.go", (
    'p.snap.RotateInstanceID()\n\treturn p, nil',
    '''p.snap.RotateInstanceID()
    coldlog.RegisterIndex(p,func()uint64{
        p.mu.RLock()
        defer p.mu.RUnlock()
        if p.closed||p.db==nil{return 0}
        m:=p.db.Metrics()
        var total uint64
        for _,l:=range m.Levels {total+=l.TableBytesFlushed+l.TableBytesIngested+l.TableBytesCompacted}
        return total
    })
    return p, nil'''), (
    'func (p *PebbleColdIndex) Close() error {',
    '''func (p *PebbleColdIndex) Close() error {
    coldlog.UnregisterIndex(p)'''))

patch("cluster/node_queue.go", (
    'res, opErr = qTbl.ClaimBatch(ctx, req.Req)\n\t\t\treturn opErr\n\t\t})',
    '''res, opErr = qTbl.ClaimBatch(ctx, req.Req)
            return opErr
        })
        if err==nil {
            held:=false
            for i:=range res.Items{
                item:=&res.Items[i]
                if !coldlog.IsRef(item.Payload){continue}
                if !held{coldlog.Acquire(); defer coldlog.Release();held=true}
                item.Payload,err=coldlog.Read(item.Pointer.PointerHash(),item.ItemIDHash,item.Payload)
                if err!=nil {res=stqueue.ClaimBatchResp{};break}
            }
        }'''), (
    'item, opErr = qTbl.GetItemByReq(ctx, req.Req)\n\t\t\treturn opErr\n\t\t})',
    '''item, opErr = qTbl.GetItemByReq(ctx, req.Req)
            return opErr
        })
        if err==nil && coldlog.IsRef(item.Payload){
            coldlog.Acquire();defer coldlog.Release()
            item.Payload,err=coldlog.Read(item.Pointer.PointerHash(),item.ItemIDHash,item.Payload)
        }'''))

patch("cluster/node.go", *[
    (call, call+f'\n coldlog.RecordRPC({str(rep).lower()},len(payload),len(respBytes))')
    for kind,rep in [('Repl',True),('Client',False)]
    for call in [f'respID, respBytes, respBP, err := n.handle{kind}RPC(ctx, msgID, payload, poolResp)']
])
files[str(root/"cluster/phase0_cold_test.go")] = str(Path(__file__).resolve().with_name("cluster_test.go.in"))
(dest / "overlay.json").write_text(json.dumps({"Replace": files}, indent=2))
