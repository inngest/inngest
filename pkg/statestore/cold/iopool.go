package cold

import (
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/statestore/sys"
)

type ioOpKind uint8

const (
	ioOpPread ioOpKind = iota
	ioOpPwrite
	ioOpFdatasync
	ioOpTruncate
	ioOpSyncDir
)

type ioResp struct {
	n   int
	err error
}

type ioReq struct {
	kind ioOpKind
	file sys.File
	fs   sys.FileStore
	buf  []byte
	off  int64
	resp chan ioResp
}

// IOPool dispatches page-aligned block I/O either synchronously (for 100%
// deterministic simulation with zero extra goroutines) or across a fixed pool
// of runtime.LockOSThread()-pinned worker goroutines (matching Plan §3.3).
type IOPool struct {
	syncMode bool
	mu       sync.RWMutex
	closed   bool
	reqCh    chan ioReq
	wg       sync.WaitGroup

	bytesRead    atomic.Int64
	bytesWritten atomic.Int64
	preadCount   atomic.Int64
	pwriteCount  atomic.Int64
}

// NewIOPool creates an IOPool. When syncMode is true or workers <= 0, all I/O
// executes inline on the calling goroutine without spawning worker goroutines.
func NewIOPool(workers int, syncMode bool) *IOPool {
	if syncMode || workers <= 0 {
		return &IOPool{syncMode: true}
	}
	p := &IOPool{
		syncMode: false,
		reqCh:    make(chan ioReq, workers*8),
	}
	p.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go p.workerLoop()
	}
	return p
}

func (p *IOPool) workerLoop() {
	defer p.wg.Done()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for req := range p.reqCh {
		n, err := p.exec(req)
		req.resp <- ioResp{n: n, err: err}
	}
}

func (p *IOPool) exec(req ioReq) (int, error) {
	switch req.kind {
	case ioOpPread:
		n, err := req.file.Pread(req.buf, req.off)
		p.preadCount.Add(1)
		if n > 0 {
			p.bytesRead.Add(int64(n))
		}
		return n, err
	case ioOpPwrite:
		n, err := req.file.Pwrite(req.buf, req.off)
		p.pwriteCount.Add(1)
		if n > 0 {
			p.bytesWritten.Add(int64(n))
		}
		return n, err
	case ioOpFdatasync:
		return 0, req.file.Fdatasync()
	case ioOpTruncate:
		return 0, req.file.Truncate(req.off)
	case ioOpSyncDir:
		return 0, req.fs.SyncDir()
	default:
		return 0, nil
	}
}

func (p *IOPool) submit(req ioReq) (int, error) {
	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return 0, ErrStoreClosed
	}
	if p.syncMode {
		n, err := p.exec(req)
		p.mu.RUnlock()
		return n, err
	}
	req.resp = make(chan ioResp, 1)
	p.reqCh <- req
	p.mu.RUnlock()
	res := <-req.resp
	return res.n, res.err
}

// Pread reads len(buf) bytes from f at off through the I/O pool.
func (p *IOPool) Pread(f sys.File, buf []byte, off int64) (int, error) {
	return p.submit(ioReq{kind: ioOpPread, file: f, buf: buf, off: off})
}

// Pwrite writes buf to f at off through the I/O pool.
func (p *IOPool) Pwrite(f sys.File, buf []byte, off int64) (int, error) {
	return p.submit(ioReq{kind: ioOpPwrite, file: f, buf: buf, off: off})
}

// Fdatasync flushes pending writes on f through the I/O pool.
func (p *IOPool) Fdatasync(f sys.File) error {
	_, err := p.submit(ioReq{kind: ioOpFdatasync, file: f})
	return err
}

// Truncate resizes f to size through the I/O pool.
func (p *IOPool) Truncate(f sys.File, size int64) error {
	_, err := p.submit(ioReq{kind: ioOpTruncate, file: f, off: size})
	return err
}

// SyncDir persists directory entries on fs through the I/O pool.
func (p *IOPool) SyncDir(fs sys.FileStore) error {
	_, err := p.submit(ioReq{kind: ioOpSyncDir, fs: fs})
	return err
}

// Close shuts down any worker goroutines cleanly.
func (p *IOPool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	ch := p.reqCh
	if !p.syncMode && ch != nil {
		close(ch)
	}
	p.mu.Unlock()
	if !p.syncMode && ch != nil {
		p.wg.Wait()
	}
}

// BytesRead returns total bytes read through this pool.
func (p *IOPool) BytesRead() int64 { return p.bytesRead.Load() }

// BytesWritten returns total bytes written through this pool.
func (p *IOPool) BytesWritten() int64 { return p.bytesWritten.Load() }

// PreadCount returns total Pread calls issued through this pool.
func (p *IOPool) PreadCount() int64 { return p.preadCount.Load() }

// PwriteCount returns total Pwrite calls issued through this pool.
func (p *IOPool) PwriteCount() int64 { return p.pwriteCount.Load() }
