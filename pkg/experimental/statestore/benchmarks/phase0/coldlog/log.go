// Package coldlog stores the marked jobs in the RF3 queue benchmark.
package coldlog

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	payloadSize = 1229
	RefSize     = 16
	blockSize   = 52 * payloadSize
	maxFiles    = 1024
)

type volume struct {
	root                             string
	exact                            bool
	mu                               sync.Mutex
	files                            map[[16]byte]*stream
	written, read, deliveries, reads atomic.Uint64
}
type stream struct {
	mu   sync.Mutex
	f    *os.File
	size int64
	base int64
	buf  []byte
}

var (
	store                                = volume{root: os.Getenv("PHASE0_COLD_DIR"), exact: os.Getenv("PHASE0_COLD_EXACT") == "1", files: make(map[[16]byte]*stream)}
	clientIn, clientOut, replIn, replOut atomic.Uint64
	slots                                = make(chan struct{}, 64)
	table                                = crc32.MakeTable(crc32.Castagnoli)
	sources                              sync.Map
)

func RecordRPC(replication bool, in, out int) {
	if replication {
		replIn.Add(uint64(in))
		replOut.Add(uint64(out))
	} else {
		clientIn.Add(uint64(in))
		clientOut.Add(uint64(out))
	}
}

func RegisterIndex(k any, sample func() uint64) { sources.Store(k, sample) }
func UnregisterIndex(k any)                     { sources.Delete(k) }

func stats(w http.ResponseWriter, r *http.Request) {
	var pebble uint64
	sources.Range(func(_, v any) bool { pebble += v.(func() uint64)(); return true })
	_ = json.NewEncoder(w).Encode(map[string]uint64{"cold_written": store.written.Load(), "claim_read_bytes": store.read.Load(), "claim_reads": store.reads.Load(), "delivered": store.deliveries.Load(), "schedule_table_bytes": pebble, "repl_in": replIn.Load(), "repl_out": replOut.Load(), "client_in": clientIn.Load(), "client_out": clientOut.Load()})
}

func init() {
	if store.root == "" {
		return
	}
	if err := os.MkdirAll(store.root, 0700); err != nil {
		panic(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:19090")
	if err != nil {
		panic(err)
	}
	srv := http.Server{Handler: http.HandlerFunc(stats), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l) }()
}

// Marked excludes the unrelated tenant probe and the ordinary hot workload.
func Marked(payload []byte) bool {
	return store.root != "" && len(payload) == payloadSize && string(payload[payloadSize-4:]) == "P0CD"
}

func (v *volume) stream(id [16]byte) (*stream, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if s := v.files[id]; s != nil {
		return s, nil
	}
	if len(v.files) >= maxFiles {
		return nil, errors.New("too many dedicated streams")
	}
	f, err := os.OpenFile(filepath.Join(v.root, fmt.Sprintf("%x.dat", id)), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	s := &stream{f: f, size: info.Size(), base: -1}
	v.files[id] = s
	return s, nil
}

func checksum(key [16]byte, payload []byte) uint32 {
	return crc32.Update(crc32.Checksum(key[:], table), table, payload)
}

// Put leaves the full enqueue in the replicated WAL.  each replica appends
// its own copy before the local queue can publish a reference.
func Put(pointer, key [16]byte, payload []byte) ([]byte, error) {
	return store.put(pointer, key, payload)
}
func (v *volume) put(pointer, key [16]byte, payload []byte) ([]byte, error) {
	if len(payload) != payloadSize {
		return nil, errors.New("wrong payload size")
	}
	s, err := v.stream(pointer)
	if err != nil {
		return nil, err
	}
	ref := make([]byte, RefSize)
	copy(ref, "P0CR")
	binary.LittleEndian.PutUint32(ref[12:], checksum(key, payload))
	s.mu.Lock()
	defer s.mu.Unlock()
	binary.LittleEndian.PutUint64(ref[4:], uint64(s.size))
	n, err := s.f.WriteAt(payload, s.size)
	if err != nil {
		return nil, err
	}
	s.size += int64(n)
	v.written.Add(uint64(n))
	return ref, nil
}

func IsRef(payload []byte) bool { return len(payload) == RefSize && string(payload[:4]) == "P0CR" }
func Acquire()                  { slots <- struct{}{} }
func Release()                  { <-slots }

// Read runs at the primary RPC boundary.  a follower applying a lease
// has no response to encode and never calls Read.
func Read(pointer, key [16]byte, ref []byte) ([]byte, error) { return store.readRef(pointer, key, ref) }
func (v *volume) readRef(pointer, key [16]byte, ref []byte) ([]byte, error) {
	if !IsRef(ref) {
		return nil, errors.New("invalid payload reference")
	}
	s, err := v.stream(pointer)
	if err != nil {
		return nil, err
	}
	off := int64(binary.LittleEndian.Uint64(ref[4:]))
	s.mu.Lock()
	defer s.mu.Unlock()
	if off < 0 || off > s.size-payloadSize {
		return nil, io.ErrUnexpectedEOF
	}
	// equal deadlines use hash order.  adjacent deliveries can come from
	// distant file offsets, so measure the cost of reading one item.
	size := int64(blockSize)
	if v.exact {
		size = payloadSize
	}
	base := off / size * size
	pos := off - base
	if off%payloadSize != 0 {
		return nil, errors.New("invalid stream offset")
	}
	if s.base != base || int64(len(s.buf)) < pos+payloadSize {
		if s.buf == nil {
			s.buf = make([]byte, size)
		}
		s.base = -1
		s.buf = s.buf[:min(size, s.size-base)]
		n, err := s.f.ReadAt(s.buf, base)
		v.reads.Add(1)
		v.read.Add(uint64(n))
		if err != nil {
			return nil, err
		}
		s.base = base
	}
	data := s.buf[pos : pos+payloadSize]
	if checksum(key, data) != binary.LittleEndian.Uint32(ref[12:]) {
		return nil, errors.New("payload reference mismatch")
	}
	v.deliveries.Add(1)
	return append([]byte(nil), data...), nil
}

// Sync covers all streams that existed when the checkpoint cut was taken.
// the queue can reclaim their enqueue records after the checkpoint.
func Sync() error { return store.sync() }
func (v *volume) sync() error {
	if v.root == "" {
		return nil
	}
	v.mu.Lock()
	files := make([]*os.File, 0, len(v.files))
	for _, s := range v.files {
		files = append(files, s.f)
	}
	v.mu.Unlock()
	for _, f := range files {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	d, err := os.Open(v.root)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
