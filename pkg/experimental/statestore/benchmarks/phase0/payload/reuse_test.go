package payload_test

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const missing byte = 255

type replacement struct {
	offset int64
	owner  byte
}

// the WAL owns the replacement bytes.  replacing current must not
// replace newer references or publish a canceled copy.
type reuseStore struct {
	relocation
	delta logStore
	newer map[int]replacement
	ids   map[queue.ItemKey]int
	w     *wal.WAL
}

func openReuse(t *testing.T, dir string, n int) (*reuseStore, sys.FileStore) {
	t.Helper()
	fs, logs := relocationFiles(t, dir)
	current, err := fs.Open("current")
	check(t, err)
	t.Cleanup(func() { _ = current.Close() })
	delta, err := fs.Open("delta")
	check(t, err)
	t.Cleanup(func() { _ = delta.Close() })
	check(t, delta.Truncate(0))
	w, err := wal.Open(logs, wal.WithPerShardLSN(true))
	check(t, err)
	t.Cleanup(func() { check(t, w.Close()) })
	ids := make(map[queue.ItemKey]int, n)
	for i := range n {
		ids[reuseKey(i)] = i
	}
	if len(ids) != n {
		t.Fatal("duplicate item hash")
	}
	return &reuseStore{ids: ids,
		relocation: relocation{file: current, refs: make([]int64, n), deleted: make([]bool, n)},
		delta:      logStore{f: delta, streams: make([]stream, 1)},
		newer:      make(map[int]replacement), w: w,
	}, fs
}

func reuseKey(id int) queue.ItemKey { key := numericID(id); return queue.HashItemID(key[:]) }

func proposal(id int, owner byte) engine.Mutation {
	key := numericID(id)
	p := make([]byte, payloadSize)
	body(p, id)
	p[8] = owner
	return engine.Mutation{Op: engine.OpEnqueue, ItemIDHash: reuseKey(id), ItemID: key[:], Payload: p, GroupID: numericID(int(owner)), AtMS: startMS, NowMS: startMS}
}

func (s *reuseStore) applyBatch(ops []engine.Mutation) error {
	for _, op := range ops {
		id, ok := s.ids[op.ItemIDHash]
		key := numericID(id)
		if !ok {
			return fmt.Errorf("invalid ID %d", id)
		}
		switch op.Op {
		case engine.OpCancelItem:
			s.deleted[id] = true
			delete(s.newer, id)
		case engine.OpEnqueue:
			if !s.deleted[id] || !validBody(op.Payload, id) || !bytes.Equal(op.ItemID, key[:]) || op.GroupID != numericID(int(op.Payload[8])) {
				return fmt.Errorf("invalid enqueue or duplicate ID %d", id)
			}
			if op.DropCanceled {
				continue
			}
			off, err := s.delta.append(0, op.Payload)
			if err != nil {
				return err
			}
			s.newer[id] = replacement{off, op.Payload[8]}
			s.deleted[id] = false
		default:
			return fmt.Errorf("unexpected operation %d", op.Op)
		}
	}
	return s.delta.seal(&s.delta.streams[0])
}

// the caller holds the write lock through the WAL sync.  two enqueues
// of the same ID cannot both observe an absent job.
func (s *reuseStore) write(ops []engine.Mutation, exitAfterSync bool) error {
	for chunk := range slices.Chunk(ops, 256) {
		var payload []byte
		for i := range chunk {
			payload = engine.AppendMutation(payload, &chunk[i])
		}
		if _, err := s.w.AppendSync(wal.Record{ShardID: 1, Term: 1, Type: wal.RecQueueOp, Payload: payload}); err != nil {
			return err
		}
		if exitAfterSync {
			os.Exit(73)
		}
		if err := s.applyBatch(chunk); err != nil {
			return err
		}
	}
	return nil
}

func (s *reuseStore) cancel(ids []int, pending bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ops []engine.Mutation
	for _, id := range ids {
		ops = append(ops, engine.Mutation{Op: engine.OpCancelItem, ItemIDHash: reuseKey(id)})
		if pending {
			op := proposal(id, 9)
			op.DropCanceled = true
			ops = append(ops, op)
		}
	}
	return s.write(ops, false)
}

func (s *reuseStore) enqueue(ids []int, owner byte, collected bool, result []byte) error {
	for chunk := range slices.Chunk(ids, 256) {
		s.mu.Lock()
		var ops []engine.Mutation
		for _, id := range chunk {
			switch {
			case !s.deleted[id]:
				result[id] = s.newer[id].owner
			case !collected:
				result[id] = missing
			default:
				result[id] = owner
				ops = append(ops, proposal(id, owner))
			}
		}
		err := s.write(ops, false)
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *reuseStore) verify(id int, want byte, buf []byte) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, changed := s.newer[id]
	if want == missing {
		if changed || !s.deleted[id] {
			return fmt.Errorf("resurrected ID %d", id)
		}
		return nil
	}
	if s.deleted[id] || changed != (want != 0) || ref.owner != want {
		return fmt.Errorf("wrong owner for ID %d, want %d got %+v", id, want, ref)
	}
	f, off := s.file, s.refs[id]
	if changed {
		f, off = s.delta.f, ref.offset
	}
	if off < 0 {
		return fmt.Errorf("missing live ID %d", id)
	}
	n, err := f.Pread(buf, off)
	if err != nil {
		return err
	}
	if n != payloadSize || !validBody(buf, id) || buf[8] != want {
		return fmt.Errorf("wrong payload for ID %d, want %d got %d", id, want, buf[8])
	}
	return nil
}

func contend(t *testing.T, a, b func() error) {
	t.Helper()
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, fn := range []func() error{a, b} {
		go func() { <-start; done <- fn() }()
	}
	close(start)
	e1, e2 := <-done, <-done
	check(t, e1)
	check(t, e2)
}

func (s *reuseStore) race(t *testing.T, ids []int, first byte, want []byte) {
	t.Helper()
	a, b := make([]byte, len(want)), make([]byte, len(want))
	contend(t, func() error { return s.enqueue(ids, first, true, a) }, func() error { return s.enqueue(ids, first+1, true, b) })
	buf := make([]byte, payloadSize)
	for _, id := range ids {
		if a[id] != b[id] || (a[id] != first && a[id] != first+1) {
			t.Fatalf("ID %d returned owners %d and %d", id, a[id], b[id])
		}
		want[id] = a[id]
		check(t, s.verify(id, want[id], buf))
	}
}

func exerciseReuse(t *testing.T, dir string, n int, cut string) {
	s, fs := openReuse(t, dir, n)
	src := logStore{f: s.file, streams: make([]stream, 1), cache: make(map[int64]*list.Element)}
	buf := make([]byte, payloadSize)
	var omitted, copied, held, targets []int
	for id := range n {
		body(buf, id)
		var err error
		s.refs[id], err = src.append(0, buf)
		check(t, err)
		if id%256 == 0 && id+2 < n {
			targets = append(targets, id)
			held = append(held, id+1)
			if id%512 == 0 {
				omitted = append(omitted, id)
			} else {
				copied = append(copied, id)
			}
		}
	}
	check(t, src.seal(&src.streams[0]))
	check(t, s.file.Fdatasync())
	check(t, fs.SyncDir())
	check(t, s.cancel(omitted, false))
	snapshot := slices.Clone(s.deleted)
	out, err := fs.Open("copy")
	check(t, err)
	defer out.Close()
	dst := logStore{f: out, streams: make([]stream, 1)}
	refs := make([]int64, n)
	want := make([]byte, n)
	copyRange := func(lo, hi int) error {
		for id := lo; id < hi; id++ {
			refs[id] = -1
			if snapshot[id] {
				continue
			}
			p, err := src.read(s.refs[id])
			if err != nil {
				return err
			}
			if !validBody(p, id) {
				return fmt.Errorf("bad source ID %d", id)
			}
			refs[id], err = dst.append(0, p)
			if err != nil {
				return err
			}
		}
		return nil
	}
	check(t, copyRange(0, n/4))
	middle := make(chan error, 1)
	go func() { middle <- copyRange(n/4, n*3/4) }()
	result := make([]byte, n)
	contend(t, func() error { return s.cancel(copied, true) }, func() error { return s.enqueue(copied, 7, false, result) })
	for _, i := range copied {
		if result[i] != 0 && result[i] != missing {
			t.Fatalf("unexpected enqueue winner %d", i)
		}
	}
	check(t, s.cancel(held, false))
	check(t, s.enqueue(targets, 7, false, result))
	for _, i := range targets {
		if result[i] != missing {
			t.Fatalf("retained tombstone accepted %d", i)
		}
	}
	for _, i := range held {
		want[i] = missing
	}
	s.race(t, targets, 1, want)
	check(t, s.cancel(copied, false))
	s.race(t, copied, 3, want)

	check(t, <-middle)
	if cut == "logged" {
		want[held[0]] = 5
	}
	check(t, os.WriteFile(filepath.Join(dir, "winners"), want, 0600))
	if cut == "logged" {
		check(t, s.write([]engine.Mutation{proposal(held[0], 5)}, true))
	}
	if cut == "copying" {
		os.Exit(73)
	}
	check(t, copyRange(n*3/4, n))
	check(t, dst.seal(&dst.streams[0]))
	check(t, out.Fdatasync())
	if cut == "synced" {
		os.Exit(73)
	}
	publish := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := fs.Rename("copy", "current"); err != nil {
			return err
		}
		if cut == "renamed" {
			os.Exit(73)
		}
		if err := fs.SyncDir(); err != nil {
			return err
		}
		if cut == "published" {
			os.Exit(73)
		}
		s.file, s.refs = out, refs
		return nil
	}
	contend(t, publish, func() error {
		return s.enqueue(targets, 6, true, result)
	})
	for _, id := range targets {
		if result[id] != want[id] {
			t.Fatalf("publish lost the owner of ID %d", id)
		}
		check(t, s.verify(id, want[id], buf))
		check(t, s.verify(id+1, missing, buf))
		check(t, s.verify(id+2, 0, buf))
	}
	os.Exit(73)
}

func recoverReuse(t *testing.T, dir string, n int, cut string) {
	t.Helper()
	s, _ := openReuse(t, dir, n)
	want, err := os.ReadFile(filepath.Join(dir, "winners"))
	check(t, err)
	if len(want) != n {
		t.Fatalf("missing winner list")
	}
	for i := range s.refs {
		s.refs[i] = -1
	}
	size, err := s.file.Size()
	check(t, err)
	if size%window != 0 {
		t.Fatal("truncated payload file")
	}
	data := make([]byte, window)
	physical := 0
	for off := int64(0); off < size; off += window {
		k, err := s.file.Pread(data, off)
		check(t, err)
		if k != window {
			t.Fatal(io.ErrUnexpectedEOF)
		}
		for j := range slots {
			p := data[j*payloadSize:][:payloadSize]
			id := int(binary.BigEndian.Uint64(p)) - 1
			if id == -1 {
				continue
			}
			if id < 0 || id >= n || !validBody(p, id) || p[8] != 0 || s.refs[id] >= 0 {
				t.Fatalf("bad original ID %d", id)
			}
			s.refs[id] = off + int64(j*payloadSize)
			physical++
		}
	}
	total := 0
	dropped := 0
	check(t, s.w.ReplayShard(1, 1, func(r wal.Record) error {
		ops, err := engine.DecodeMutations(nil, r.Payload)
		if err != nil {
			return err
		}
		for _, m := range ops {
			if m.Op == engine.OpEnqueue {
				if m.DropCanceled {
					dropped++
				} else {
					total++
				}
			}
		}
		return s.applyBatch(ops)
	}))
	var targets, duplicates, live, omitted, replaced int
	buf := make([]byte, payloadSize)
	var probes []int
	for id, owner := range want {
		selected := id/256*256+2 < n
		switch {
		case selected && id%256 == 0:
			targets++
			if id%512 == 0 {
				omitted++
			}
			low := byte(1)
			if id%512 != 0 {
				low = 3
			}
			if owner != low && owner != low+1 {
				t.Fatalf("unexpected owner %d for ID %d", owner, id)
			}
			probes = append(probes, id, id+1, id+2)
		case selected && id%256 == 1:
			if id == 1 && cut == "logged" {
				if owner != 5 {
					t.Fatal("missing synchronized enqueue")
				}
			} else if owner != missing {
				t.Fatalf("missing tombstone %d", id)
			}
		default:
			if owner != 0 || s.refs[id] < 0 || s.deleted[id] {
				t.Fatalf("changed original %d", id)
			}
		}
		if owner != missing {
			live++
		}
		if owner != 0 && owner != missing {
			replaced++
		}
	}
	expectedPhysical := n
	if cut == "renamed" || cut == "published" || cut == "verified" {
		expectedPhysical -= omitted
	}
	if physical != expectedPhysical || dropped != targets-omitted || total != replaced+targets-omitted || len(s.newer) != replaced {
		t.Fatalf("unexpected physical=%d dropped=%d accepted=%d current=%d", physical, dropped, total, len(s.newer))
	}
	before := s.w.ShardDurableLSN(1)
	result := make([]byte, n)
	check(t, s.enqueue(probes, 8, false, result))
	for _, id := range probes {
		if result[id] != want[id] {
			t.Fatalf("wrong retry outcome for ID %d", id)
		}
		if result[id] != missing {
			duplicates++
		}
		check(t, s.verify(id, want[id], buf))
	}
	if s.w.ShardDurableLSN(1) != before {
		t.Fatal("a rejected retry wrote a WAL record")
	}
	t.Logf("reuse_exit=%s jobs=%d physical=%d prior_drops=%d accepted=%d live=%d deleted=%d current_replacements=%d retry_duplicates=%d retry_canceled=%d wal_lsn=%d", cut, n, physical, dropped, total, live, n-live, replaced, duplicates, len(probes)-duplicates, before)
}

func TestRelocationReuse(t *testing.T) {
	n := setting(t, "REUSE_JOBS", 8195)
	if n < 4096 {
		t.Fatal("REUSE_JOBS must be at least 4096")
	}
	if cut := os.Getenv("PHASE0_REUSE_CUT"); cut != "" {
		dir := os.Getenv("PHASE0_REUSE_DIR")
		if dir == "" {
			t.Fatal("missing child directory")
		}
		exerciseReuse(t, dir, n, cut)
		t.Fatal("missed process exit")
	}
	for _, cut := range []string{"logged", "copying", "synced", "renamed", "published", "verified"} {
		t.Run(cut, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestRelocationReuse$")
			cmd.Env = append(os.Environ(), "GORACE=halt_on_error=1", "PHASE0_REUSE_DIR="+dir, "PHASE0_REUSE_CUT="+cut)
			output, err := cmd.CombinedOutput()
			if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 73 {
				t.Fatalf("child exit %v %s", err, output)
			}
			recoverReuse(t, dir, n, cut)
		})
	}
}
