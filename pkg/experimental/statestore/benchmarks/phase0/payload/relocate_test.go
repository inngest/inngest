package payload_test

import (
	"container/list"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// the WAL keeps cancellations separate from the immutable payload file.  a copy
// that starts before a cancellation must still hide that item after a restart.
type relocation struct {
	mu      sync.RWMutex
	file    sys.File
	refs    []int64
	deleted []bool
}

func (r *relocation) read(id int, dst []byte) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.deleted[id] {
		return false, nil
	}
	if r.refs[id] < 0 {
		return false, fmt.Errorf("missing live item %d", id)
	}
	n, err := r.file.Pread(dst, r.refs[id])
	if err != nil {
		return false, err
	}
	if n != payloadSize || !validBody(dst, id) {
		return false, fmt.Errorf("bad payload %d", id)
	}
	return true, nil
}

func numericID(i int) (v [16]byte) {
	binary.BigEndian.PutUint64(v[8:], uint64(i+1))
	return
}

// a group has eight items at a unique millisecond.  adjacent groups rotate
// across 16 scopes so a bulk range can also contain jobs outside the scope.
func groupID(g int) (v [16]byte) {
	binary.BigEndian.PutUint64(v[:], uint64(startMS+g)<<16)
	binary.BigEndian.PutUint64(v[8:], uint64(g+1))
	return
}
func (r *relocation) apply(ops []engine.Mutation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, op := range ops {
		switch op.Op {
		case engine.OpCancelItem:
			i := int(binary.BigEndian.Uint64(op.ItemIDHash[8:])) - 1
			if i < 0 || i >= len(r.deleted) {
				return fmt.Errorf("item %d", i)
			}
			r.deleted[i] = true
		case engine.OpCancelGroup:
			g := int(binary.BigEndian.Uint64(op.GroupID[8:])) - 1
			if g < 0 || 8*g >= len(r.deleted) {
				return fmt.Errorf("group %d", g)
			}
			for i := g * 8; i < min(len(r.deleted), g*8+8); i++ {
				r.deleted[i] = true
			}
		case engine.OpBulkCancel:
			for g := int(op.StartMS - startMS); g <= int(op.EndMS-startMS); g++ {
				if numericID(g%16) == op.GroupScope {
					for i := g * 8; i < min(len(r.deleted), g*8+8); i++ {
						r.deleted[i] = true
					}
				}
			}
		default:
			return fmt.Errorf("unknown tombstone %d", op.Op)
		}
	}
	return nil
}

func commitCancels(w *wal.WAL, r *relocation, ops []engine.Mutation) error {
	for chunk := range slices.Chunk(ops, 4096) {
		var payload []byte
		for i := range chunk {
			payload = engine.AppendMutation(payload, &chunk[i])
		}
		if _, err := w.Append(wal.Record{ShardID: 1, Term: 1, Type: wal.RecQueueOp, Payload: payload}); err != nil {
			return err
		}
		if err := r.apply(chunk); err != nil {
			return err
		}
	}
	return nil
}

func rebuild(t *testing.T, fs sys.FileStore, w *wal.WAL, n int, want []bool) int {
	t.Helper()
	f, err := fs.Open("current")
	check(t, err)
	defer f.Close()
	r := &relocation{file: f, refs: make([]int64, n), deleted: make([]bool, n)}
	for i := range r.refs {
		r.refs[i] = -1
	}
	check(t, w.ReplayShard(1, 1, func(record wal.Record) error {
		ops, err := engine.DecodeMutations(nil, record.Payload)
		if err != nil {
			return err
		}
		return r.apply(ops)
	}))
	if !slices.Equal(r.deleted, want) {
		t.Fatal("replayed tombstones differ")
	}
	size, err := f.Size()
	check(t, err)
	if size%window != 0 {
		t.Fatalf("truncated payload file %d", size)
	}
	buf := make([]byte, window)
	live := 0
	for off := int64(0); off < size; off += window {
		k, err := f.Pread(buf, off)
		check(t, err)
		if k != window {
			t.Fatal(io.ErrUnexpectedEOF)
		}
		for j := 0; j < slots; j++ {
			p := buf[j*payloadSize:][:payloadSize]
			id := int(binary.BigEndian.Uint64(p)) - 1
			if id == -1 {
				continue
			}
			if id < 0 || id >= n || !validBody(p, id) || r.refs[id] >= 0 {
				t.Fatalf("corrupt or duplicate id %d", id)
			}
			r.refs[id] = off + int64(j*payloadSize)
			if !r.deleted[id] {
				live++
			}
		}
	}
	for i := range n {
		if !want[i] && r.refs[i] < 0 {
			t.Fatalf("lost %d", i)
		}
	}
	return live
}

func TestRelocation(t *testing.T) {
	relocate(t, t.TempDir(), setting(t, "GC_JOBS", 16387), "")
}

func canceled(i, n int) bool {
	g := i / 8
	return drop(i) || i%71 == 3 || g%23 == 1 || (g%16 == 3 && g <= n/12)
}

func relocationFiles(t *testing.T, dir string) (sys.FileStore, sys.FileStore) {
	t.Helper()
	fs, err := sys.NewOSFileStore(filepath.Join(dir, "payload"))
	check(t, err)
	logs, err := sys.NewOSFileStore(filepath.Join(dir, "logs"))
	check(t, err)
	return fs, logs
}

// the child exits without closing the WAL or the payload files.  recovery
// must use current even when copy contains complete payloads.
func TestRelocationCrash(t *testing.T) {
	n := setting(t, "GC_CRASH_JOBS", 16387)
	if cut := os.Getenv("PHASE0_EXIT_AT"); cut != "" {
		dir := os.Getenv("PHASE0_EXIT_DIR")
		if dir == "" {
			t.Fatal("missing child directory")
		}
		relocate(t, dir, n, cut)
		t.Fatal("missed process exit")
	}
	want := make([]bool, n)
	expected := 0
	for i := range want {
		want[i] = canceled(i, n)
		if !want[i] {
			expected++
		}
	}
	for _, cut := range []string{"copying", "synced", "renamed", "published"} {
		t.Run(cut, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestRelocationCrash$")
			cmd.Env = append(os.Environ(), "PHASE0_EXIT_DIR="+dir, "PHASE0_EXIT_AT="+cut)
			output, err := cmd.CombinedOutput()
			if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 73 {
				t.Fatalf("child exit %v %s", err, output)
			}
			_, err = os.Stat(filepath.Join(dir, "payload", "copy"))
			staged := cut == "copying" || cut == "synced"
			if staged && err != nil || !staged && !os.IsNotExist(err) {
				t.Fatalf("unexpected copy file at %s, stat error %v", cut, err)
			}
			fs, logs := relocationFiles(t, dir)
			w, err := wal.Open(logs, wal.WithPerShardLSN(true))
			check(t, err)
			defer func() { check(t, w.Close()) }()
			live := rebuild(t, fs, w, n, want)
			if live != expected {
				t.Fatalf("live %d want %d", live, expected)
			}
			t.Logf("exit_at=%s jobs=%d live=%d tombstones=%d", cut, n, live, n-live)
		})
	}
}

func relocate(t *testing.T, dir string, n int, cut string) {
	if n < 4096 {
		t.Fatal("GC_JOBS must be at least 4096")
	}
	fs, logs := relocationFiles(t, dir)
	openWAL := func() *wal.WAL {
		w, err := wal.Open(logs, wal.WithPerShardLSN(true))
		check(t, err)
		return w
	}
	w := openWAL()
	defer func() { check(t, w.Close()) }()
	current, err := fs.Open("current")
	check(t, err)
	defer current.Close()
	r := &relocation{file: current, refs: make([]int64, n), deleted: make([]bool, n)}
	log := &logStore{f: current, streams: make([]stream, 1), cache: make(map[int64]*list.Element)}
	buf := make([]byte, payloadSize)
	var initial, items, groups, bulk []engine.Mutation
	want := make([]bool, n)
	endGroup := n / 12
	for i := range n {
		body(buf, i)
		r.refs[i], err = log.append(0, buf)
		check(t, err)
		if drop(i) {
			initial = append(initial, engine.Mutation{Op: engine.OpCancelItem, ItemIDHash: numericID(i)})
		}
		g := i / 8
		if i%71 == 3 {
			items = append(items, engine.Mutation{Op: engine.OpCancelItem, ItemIDHash: numericID(i)})
		}
		if i%8 == 0 && g%23 == 1 {
			groups = append(groups, engine.Mutation{Op: engine.OpCancelGroup, GroupID: groupID(g)})
		}
		want[i] = canceled(i, n)
	}
	bulk = append(bulk, engine.Mutation{Op: engine.OpBulkCancel, GroupScope: numericID(3), StartMS: startMS, EndMS: int64(startMS + endGroup)})
	check(t, log.seal(&log.streams[0]))
	check(t, current.Fdatasync())
	check(t, fs.SyncDir())
	check(t, commitCancels(w, r, initial))
	initial = nil
	snapshot := slices.Clone(r.deleted)
	out, err := fs.Open("copy")
	check(t, err)
	defer out.Close()
	dst := &logStore{f: out, streams: make([]stream, 1)}
	refs := make([]int64, n)
	var done atomic.Bool
	var count atomic.Int64
	errors := make(chan error, 5)
	var readers, writers sync.WaitGroup
	start := make(chan struct{})
	for i := range 2 {
		readers.Go(func() {
			random := rand.New(rand.NewSource(int64(i + 9)))
			data := make([]byte, payloadSize)
			<-start
			for !done.Load() {
				id := random.Intn(n)
				ok, err := r.read(id, data)
				if err != nil {
					errors <- err
					return
				}
				if !ok && !want[id] || ok && snapshot[id] {
					errors <- fmt.Errorf("unexpected visibility for %d", id)
					return
				}
				count.Add(1)
				if count.Load()%128 == 0 {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
	defer func() { done.Store(true); readers.Wait() }()
	for _, ops := range [][]engine.Mutation{items, groups, bulk} {
		writers.Go(func() {
			<-start
			if err := commitCancels(w, r, ops); err != nil {
				errors <- err
			}
		})
	}
	begin := time.Now()
	copied := 0
	for i := range n {
		if i == n/4 {
			close(start)
		}
		if cut == "copying" && i == n/2 {
			writers.Wait()
			check(t, w.FlushSync())
			os.Exit(73)
		}
		refs[i] = -1
		if snapshot[i] {
			continue
		}
		p, err := log.read(r.refs[i])
		check(t, err)
		if !validBody(p, i) {
			t.Fatalf("bad source %d", i)
		}
		refs[i], err = dst.append(0, p)
		check(t, err)
		copied++
	}
	writers.Wait()
	check(t, dst.seal(&dst.streams[0]))
	check(t, out.Fdatasync())
	check(t, fs.SyncDir())
	copyTime := time.Since(begin)
	if cut == "synced" {
		os.Exit(73)
	}
	if !slices.Equal(want, r.deleted) {
		t.Fatal("cancellation mismatch")
	}
	// reopen both files before publication.  recovery must ignore the staged copy.
	check(t, w.Close())
	w = openWAL()
	before := rebuild(t, fs, w, n, want)
	r.mu.Lock()
	err = fs.Rename("copy", "current")
	if err == nil && cut == "renamed" {
		os.Exit(73)
	}
	if err == nil {
		err = fs.SyncDir()
	}
	if err == nil && cut == "published" {
		os.Exit(73)
	}
	if err == nil {
		r.refs = refs
		r.file = out
	}
	r.mu.Unlock()
	check(t, err)
	check(t, w.Close())
	w = openWAL()
	begin = time.Now()
	live := rebuild(t, fs, w, n, want)
	boot := time.Since(begin)
	done.Store(true)
	readers.Wait()
	close(errors)
	for err := range errors {
		check(t, err)
	}
	if before != live || count.Load() == 0 || live >= copied {
		t.Fatalf("live before=%d after=%d copied=%d reads=%d", before, live, copied, count.Load())
	}
	for i := range n {
		if want[i] {
			ok, err := r.read(i, buf)
			check(t, err)
			if ok {
				t.Fatalf("resurrected %d", i)
			}
		}
	}
	source, err := current.Size()
	check(t, err)
	dest, err := out.Size()
	check(t, err)
	t.Logf("gc_jobs=%d item_ops=%d group_ops=%d bulk_ops=%d probes=%d copied=%d live=%d stale_copies_hidden=%d source_bytes=%d gc_write_bytes=%d gc_wa=%.4f gc_ms=%d reopen_scan_ms=%d", n, len(items), len(groups), len(bulk), count.Load(), copied, live, copied-live, source, dest, float64(dest)/float64(n*payloadSize), copyTime.Milliseconds(), boot.Milliseconds())
}
