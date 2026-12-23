package coldlog

import (
	"context"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
)

const (
	// poolNumTiers covers power-of-two aligned buffer classes from 4 KiB (tier 0)
	// through 4 MiB (tier 10).
	poolNumTiers = 11
	poolMinClass = PageSize
	poolMaxClass = PageSize << (poolNumTiers - 1)
)

// ReadBufferPoolConfig configures a ReadBufferPool.
type ReadBufferPoolConfig struct {
	MaxNodeBytes   int64
	MaxTenantBytes int64 // 0 disables per-tenant cap (bounded only by MaxNodeBytes)
}

type readWaiter struct {
	tenantID uint64
	size     int64
	granted  bool
	closed   bool
	ready    chan struct{}
}

// ReadBufferPool bounds concurrent pinned read-buffer memory across a node and
// per tenant, with context-aware waiting and size-classed aligned buffer reuse.
type ReadBufferPool struct {
	maxNodeBytes   int64
	maxTenantBytes int64

	mu             lockrank.Mutex[lockrank.ColdLogReadPool]
	closed         bool
	inUse          int64
	peakBytes      int64
	waits          int64
	contextCancels int64
	tenantInUse    map[uint64]int64
	waiters        []*readWaiter

	tiers [poolNumTiers]sync.Pool
}

// ReadBufLease represents a borrowed 4 KiB-aligned buffer and its reserved credit.
type ReadBufLease struct {
	pool     *ReadBufferPool
	tenantID uint64
	size     int64
	buf      []byte
	released atomic.Bool
}

// NewReadBufferPool constructs a bounded read-buffer credit pool.
func NewReadBufferPool(cfg ReadBufferPoolConfig) (*ReadBufferPool, error) {
	if cfg.MaxNodeBytes < PageSize || cfg.MaxNodeBytes%PageSize != 0 {
		return nil, fmt.Errorf("%w: MaxNodeBytes (%d) must be a positive multiple of %d", ErrInvalidConfig, cfg.MaxNodeBytes, PageSize)
	}
	if cfg.MaxTenantBytes < 0 || (cfg.MaxTenantBytes > 0 && (cfg.MaxTenantBytes < PageSize || cfg.MaxTenantBytes%PageSize != 0)) {
		return nil, fmt.Errorf("%w: MaxTenantBytes (%d) must be 0 or a positive multiple of %d", ErrInvalidConfig, cfg.MaxTenantBytes, PageSize)
	}
	if cfg.MaxTenantBytes > cfg.MaxNodeBytes {
		return nil, fmt.Errorf("%w: MaxTenantBytes (%d) exceeds MaxNodeBytes (%d)", ErrInvalidConfig, cfg.MaxTenantBytes, cfg.MaxNodeBytes)
	}
	return &ReadBufferPool{
		maxNodeBytes:   cfg.MaxNodeBytes,
		maxTenantBytes: cfg.MaxTenantBytes,
		tenantInUse:    make(map[uint64]int64),
	}, nil
}

// MaxLeaseBytes returns the largest single aligned lease this pool can satisfy.
func (p *ReadBufferPool) MaxLeaseBytes() int64 {
	return p.maxLeaseBytes()
}

// maxLeaseBytes returns the largest single aligned lease this pool can satisfy.
func (p *ReadBufferPool) maxLeaseBytes() int64 {
	if p.maxTenantBytes > 0 && p.maxTenantBytes < p.maxNodeBytes {
		return p.maxTenantBytes
	}
	return p.maxNodeBytes
}

// MaxChunkLeaseBytes returns the largest page-aligned chunk lease size bounded
// by poolMaxClass, MaxNodeBytes, and MaxTenantBytes (if set).
func (p *ReadBufferPool) MaxChunkLeaseBytes() int64 {
	return p.maxChunkLeaseBytes()
}

func (p *ReadBufferPool) maxChunkLeaseBytes() int64 {
	limit := p.maxLeaseBytes()
	if limit > poolMaxClass {
		limit = poolMaxClass
	}
	return limit
}

// Acquire reserves credit for size rounded up to a 4 KiB multiple and returns a
// leased 4 KiB-aligned buffer. It blocks until capacity is available, ctx is
// canceled, or Close is called.
func (p *ReadBufferPool) Acquire(ctx context.Context, tenantID uint64, size int) (*ReadBufLease, error) {
	if size <= 0 {
		return nil, fmt.Errorf("%w: size must be positive", ErrInvalidConfig)
	}
	// Check raw size before rounding to prevent int64 overflow near math.MaxInt.
	if int64(size) > p.maxNodeBytes || (p.maxTenantBytes > 0 && int64(size) > p.maxTenantBytes) {
		return nil, fmt.Errorf("%w: requested %d exceeds limit", ErrBufferTooLarge, size)
	}
	aligned := alignUpInt64(int64(size), PageSize)
	if aligned > p.maxNodeBytes || (p.maxTenantBytes > 0 && aligned > p.maxTenantBytes) {
		return nil, fmt.Errorf("%w: requested %d (aligned %d)", ErrBufferTooLarge, size, aligned)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			p.mu.Lock()
			p.contextCancels++
			p.mu.Unlock()
			return nil, err
		}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	if p.canGrantFastPathLocked(tenantID, aligned) {
		p.grantLocked(tenantID, aligned)
		p.mu.Unlock()
		buf := p.getBufOrRollback(tenantID, aligned)
		return &ReadBufLease{
			pool:     p,
			tenantID: tenantID,
			size:     aligned,
			buf:      buf,
		}, nil
	}

	p.waits++
	w := &readWaiter{
		tenantID: tenantID,
		size:     aligned,
		ready:    make(chan struct{}),
	}
	p.waiters = append(p.waiters, w)
	p.mu.Unlock()

	var doneCh <-chan struct{}
	if ctx != nil {
		doneCh = ctx.Done()
	}

	select {
	case <-w.ready:
		if w.closed {
			return nil, ErrClosed
		}
		buf := p.getBufOrRollback(tenantID, aligned)
		return &ReadBufLease{
			pool:     p,
			tenantID: tenantID,
			size:     aligned,
			buf:      buf,
		}, nil
	case <-doneCh:
		p.mu.Lock()
		p.contextCancels++
		if w.granted {
			// Credit handoff raced with cancellation; return credit and wake others.
			p.returnCreditLocked(tenantID, aligned)
			p.mu.Unlock()
			return nil, ctx.Err()
		}
		if !w.closed {
			p.removeWaiterLocked(w)
			p.wakeWaitersLocked()
		}
		p.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (p *ReadBufferPool) getBufOrRollback(tenantID uint64, aligned int64) []byte {
	ok := false
	defer func() {
		if !ok {
			p.mu.Lock()
			p.returnCreditLocked(tenantID, aligned)
			p.mu.Unlock()
		}
	}()
	buf := p.getBuf(int(aligned))
	ok = true
	return buf
}

// Bytes returns the leased 4 KiB-aligned byte slice with cap == len so callers
// cannot append beyond the leased region.
func (l *ReadBufLease) Bytes() []byte {
	if l == nil || l.released.Load() {
		return nil
	}
	n := len(l.buf)
	return l.buf[:n:n]
}

// Size returns the aligned credit size in bytes held by this lease.
func (l *ReadBufLease) Size() int64 {
	if l == nil {
		return 0
	}
	return l.size
}

// Release returns the buffer to the pool and releases its credit. It is
// idempotent and safe to call in a deferred recovery handler.
func (l *ReadBufLease) Release() {
	if l == nil || l.released.Swap(true) {
		return
	}
	buf := l.buf
	l.buf = nil
	l.pool.putBuf(buf)

	l.pool.mu.Lock()
	l.pool.returnCreditLocked(l.tenantID, l.size)
	l.pool.mu.Unlock()
}

// Close closes the pool and wakes all blocked Acquire callers with ErrClosed.
func (p *ReadBufferPool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	for _, w := range p.waiters {
		w.closed = true
		close(w.ready)
	}
	p.waiters = nil
	p.mu.Unlock()
}

// InUseBytes returns the total bytes currently leased across all tenants.
func (p *ReadBufferPool) InUseBytes() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse
}

// TenantInUseBytes returns the bytes currently leased by tenantID.
func (p *ReadBufferPool) TenantInUseBytes(tenantID uint64) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tenantInUse[tenantID]
}

// Waits returns the cumulative count of Acquire calls that blocked waiting for capacity.
func (p *ReadBufferPool) Waits() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waits
}

// ContextCancels returns the cumulative count of Acquire calls aborted by context cancellation.
func (p *ReadBufferPool) ContextCancels() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contextCancels
}

// PeakBytes returns the high-water mark of simultaneously leased bytes.
func (p *ReadBufferPool) PeakBytes() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peakBytes
}

func (p *ReadBufferPool) canGrantFastPathLocked(tenantID uint64, aligned int64) bool {
	if !p.canGrantLocked(tenantID, aligned) {
		return false
	}
	// Do not barge ahead of a queued waiter blocked on shared node capacity,
	// while still allowing independent tenants to proceed past a waiter blocked
	// only by its own per-tenant cap.
	for _, w := range p.waiters {
		tenantOK := p.maxTenantBytes == 0 || p.tenantInUse[w.tenantID]+w.size <= p.maxTenantBytes
		if tenantOK || w.tenantID == tenantID {
			return false
		}
	}
	return true
}

func (p *ReadBufferPool) canGrantLocked(tenantID uint64, aligned int64) bool {
	if p.inUse+aligned > p.maxNodeBytes {
		return false
	}
	if p.maxTenantBytes > 0 && p.tenantInUse[tenantID]+aligned > p.maxTenantBytes {
		return false
	}
	return true
}

func (p *ReadBufferPool) grantLocked(tenantID uint64, aligned int64) {
	p.inUse += aligned
	p.tenantInUse[tenantID] += aligned
	if p.inUse > p.peakBytes {
		p.peakBytes = p.inUse
	}
	p.checkInvariantsLocked()
}

func (p *ReadBufferPool) returnCreditLocked(tenantID uint64, aligned int64) {
	assertInvariant(p.inUse >= aligned, "ReadBufferPool inUse underflow")
	assertInvariant(p.tenantInUse[tenantID] >= aligned, "ReadBufferPool tenantInUse underflow")
	p.inUse -= aligned
	if rem := p.tenantInUse[tenantID] - aligned; rem == 0 {
		delete(p.tenantInUse, tenantID)
	} else {
		p.tenantInUse[tenantID] = rem
	}
	p.checkInvariantsLocked()
	p.wakeWaitersLocked()
}

func (p *ReadBufferPool) wakeWaitersLocked() {
	if p.closed || len(p.waiters) == 0 {
		return
	}
	// Scan waiters in FIFO order. Stop granting once a waiter blocked on shared
	// node capacity (not its own tenant cap) is kept, so large requests are never
	// starved, while independent tenants can still bypass a tenant-capped waiter.
	nodeBlocked := false
	var blockedTenants map[uint64]struct{}
	dst := 0
	for _, w := range p.waiters {
		_, tenantBlocked := blockedTenants[w.tenantID]
		if !nodeBlocked && !tenantBlocked && p.canGrantLocked(w.tenantID, w.size) {
			p.grantLocked(w.tenantID, w.size)
			w.granted = true
			close(w.ready)
			continue
		}
		p.waiters[dst] = w
		dst++
		tenantOK := p.maxTenantBytes == 0 || p.tenantInUse[w.tenantID]+w.size <= p.maxTenantBytes
		if tenantOK {
			nodeBlocked = true
		} else {
			if blockedTenants == nil {
				blockedTenants = make(map[uint64]struct{})
			}
			blockedTenants[w.tenantID] = struct{}{}
		}
	}
	for i := dst; i < len(p.waiters); i++ {
		p.waiters[i] = nil
	}
	p.waiters = p.waiters[:dst]
}

func (p *ReadBufferPool) removeWaiterLocked(target *readWaiter) {
	for i, w := range p.waiters {
		if w == target {
			copy(p.waiters[i:], p.waiters[i+1:])
			p.waiters[len(p.waiters)-1] = nil
			p.waiters = p.waiters[:len(p.waiters)-1]
			return
		}
	}
}

func (p *ReadBufferPool) checkInvariantsLocked() {
	assertInvariant(p.inUse >= 0 && p.inUse <= p.maxNodeBytes, "ReadBufferPool inUse out of bounds")
	var sum int64
	for _, v := range p.tenantInUse {
		assertInvariant(v > 0, "ReadBufferPool non-positive tenant entry")
		assertInvariant(p.maxTenantBytes == 0 || v <= p.maxTenantBytes, "ReadBufferPool tenant cap exceeded")
		sum += v
	}
	assertInvariant(sum == p.inUse, "ReadBufferPool tenant sum != node inUse")
}

// ceilTier returns the smallest tier index whose buffer size is >= size, or -1 if larger than poolMaxClass.
func ceilTier(size int) int {
	if size <= poolMinClass {
		return 0
	}
	if size > poolMaxClass {
		return -1
	}
	// ceil(log2(size / 4096))
	blocks := uint64((size + poolMinClass - 1) / poolMinClass)
	return bits.Len64(blocks - 1)
}

// floorTier returns the largest tier index whose buffer size is <= capacity, or -1 if smaller than poolMinClass.
// Classifying releases by floor guarantees an undersized buffer never poisons a larger tier.
func floorTier(capacity int) int {
	if capacity < poolMinClass {
		return -1
	}
	if capacity >= poolMaxClass {
		return poolNumTiers - 1
	}
	blocks := uint64(capacity / poolMinClass)
	return bits.Len64(blocks) - 1
}

func tierSize(idx int) int {
	return poolMinClass << idx
}

func (p *ReadBufferPool) getBuf(alignedSize int) []byte {
	assertInvariant(alignedSize > 0 && alignedSize%PageSize == 0, "ReadBufferPool getBuf unaligned")
	idx := ceilTier(alignedSize)
	if idx < 0 {
		return make([]byte, alignedSize)
	}
	if raw := p.tiers[idx].Get(); raw != nil {
		bp := raw.(*[]byte)
		if cap(*bp) >= alignedSize {
			return (*bp)[:alignedSize]
		}
	}
	return make([]byte, alignedSize, tierSize(idx))
}

func (p *ReadBufferPool) putBuf(buf []byte) {
	c := cap(buf)
	if c < poolMinClass || c > poolMaxClass {
		return
	}
	idx := floorTier(c)
	if idx < 0 {
		return
	}
	assertInvariant(c >= tierSize(idx), "ReadBufferPool floor tier underflow")
	full := buf[:c]
	p.tiers[idx].Put(&full)
}
