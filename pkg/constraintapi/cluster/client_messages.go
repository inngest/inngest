package cluster

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/oklog/ulid/v2"
)

// Op names the call one Request carries.
type Op uint8

const (
	OpAcquire Op = iota + 1
	OpExtend
	OpRelease
	OpCheck
	OpSetCapacity
	OpAdjustCapacity
	OpGetCapacity
	OpReleaseSemaphore
	OpAddLeaseConstraints
)

// SemaphoreArgs are the arguments of one SemaphoreManager call.  Value is
// the capacity, the delta or the weight, by op.
type SemaphoreArgs struct {
	AccountID        uuid.UUID
	Name             string
	EvaluatedKeyHash string
	IdempotencyKey   string
	Value            int64
}

// Request is one call inside a RequestFrame.  the field for its Op is set
// and the others are nil.  the commit level travels inside the request.
type Request struct {
	ID               uint64
	Op               Op
	Acquire          *constraintapi.CapacityAcquireRequest
	LeaseConstraints []constraintapi.ConstraintItem
	Extend           *constraintapi.CapacityExtendLeaseRequest
	Release          *constraintapi.CapacityReleaseRequest
	Check            *constraintapi.CapacityCheckRequest
	Semaphore        *SemaphoreArgs
}

// account returns the account the request is for.  ok is false when the
// field for the op is missing.
func (r *Request) account() (id uuid.UUID, ok bool) {
	switch r.Op {
	case OpAcquire:
		if r.Acquire != nil {
			return r.Acquire.AccountID, true
		}
	case OpExtend, OpAddLeaseConstraints:
		if r.Extend != nil {
			return r.Extend.AccountID, true
		}
	case OpRelease:
		if r.Release != nil {
			return r.Release.AccountID, true
		}
	case OpCheck:
		if r.Check != nil {
			return r.Check.AccountID, true
		}
	case OpSetCapacity, OpAdjustCapacity, OpGetCapacity, OpReleaseSemaphore:
		if r.Semaphore != nil {
			return r.Semaphore.AccountID, true
		}
	}
	return uuid.Nil, false
}

// SemaphoreResult is the answer to one SemaphoreManager call.
type SemaphoreResult struct {
	Applied  bool
	Capacity int64
	Usage    int64
}

// ResponseError is a failed request.  NotPrimary is set when the node is not
// the open primary of the request's shard, and names the primary its table
// has.  User marks the user error of a Check.
type ResponseError struct {
	Message    string
	Retryable  bool
	User       bool
	NotPrimary *NotPrimaryError
}

// Response answers the Request with the same ID.  Err is nil on success.
type Response struct {
	ID                        uint64
	Err                       *ResponseError
	Acquire                   *constraintapi.CapacityAcquireResponse
	ExhaustedLeaseConstraints []constraintapi.ConstraintItem
	Extend                    *constraintapi.CapacityExtendLeaseResponse
	Release                   *constraintapi.CapacityReleaseResponse
	Check                     *constraintapi.CapacityCheckResponse
	Semaphore                 *SemaphoreResult
}

// RequestFrame is many requests sent as one message.  a client stream
// carries only these.
type RequestFrame struct {
	Reqs []Request
}

// ResponseFrame carries answers to requests from one or more RequestFrames.
// Responses for different shards or non-waiting ops (reads, primary-level
// writes, denials, errors) may arrive in separate frames and out of order;
// callers match each Response by ID.  Ack is true on the single immediate
// frame the server sends after serving each RequestFrame (even when Resps is
// empty), so the client knows when a RequestFrame has been served.
type ResponseFrame struct {
	Ack   bool
	Resps []Response
}

// TableRequest asks a node for the newest table it has.  a client sends it
// to a seed before it knows the protocol versions of the seed, so its format
// never changes.
type TableRequest struct{}

// TableReply answers a TableRequest.  the table is shared and read only.  a
// client drops a table field that it does not know and routes with the
// fields it knows.  the format of TableReply never changes for the same
// reason as TableRequest.
type TableReply struct {
	Table *Table
}

func init() {
	RegisterMessage(MessageIDClient, 1, RequestFrame{}, encodeRequestFrame, decodeRequestFrame)
	RegisterMessage(MessageIDClient+1, 1, ResponseFrame{}, encodeResponseFrame, decodeResponseFrame)
	RegisterMessage(MessageIDClient+2, 1, TableRequest{}, encodeTableRequest, decodeTableRequest)
	RegisterMessage(MessageIDClient+3, 1, TableReply{}, encodeTableReply, decodeTableReply)
}

var errShortMessage = errors.New("cluster: message is cut short")

// wireReader reads the fields of one message.  the first failure sticks, so
// callers check err once at the end.
type wireReader struct {
	b   []byte
	err error
}

func (r *wireReader) fail() {
	if r.err == nil {
		r.err = errShortMessage
	}
	r.b = nil
}

func (r *wireReader) uvarint() uint64 {
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *wireReader) varint() int64 {
	v, n := binary.Varint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *wireReader) byte() byte {
	if len(r.b) < 1 {
		r.fail()
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

// fixed returns the next n bytes.  the result aliases the message.
func (r *wireReader) fixed(n int) []byte {
	if n < 0 || len(r.b) < n {
		r.fail()
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

// bytes returns a length prefixed field.  the result aliases the message.
func (r *wireReader) bytes() []byte {
	n := r.uvarint()
	if n > uint64(len(r.b)) {
		r.fail()
		return nil
	}
	return r.fixed(int(n))
}

func (r *wireReader) str() string {
	return string(r.bytes())
}

func (r *wireReader) bool() bool {
	return r.byte() != 0
}

// count returns a list length whose entries take at least minElemBytes each.
// a length the rest of the message cannot fit is a failure, so a bad length
// never sizes an allocation.
func (r *wireReader) count(minElemBytes int) int {
	n := r.uvarint()
	if minElemBytes < 1 {
		minElemBytes = 1
	}
	if n > uint64(len(r.b)/minElemBytes) {
		r.fail()
		return 0
	}
	return int(n)
}

func appendString(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func appendBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 1)
	}
	return append(dst, 0)
}

func (r *wireReader) uuid() (id uuid.UUID) {
	copy(id[:], r.fixed(16))
	return id
}

func (r *wireReader) ulid() (id ulid.ULID) {
	copy(id[:], r.fixed(16))
	return id
}

func appendTime(dst []byte, t time.Time) []byte {
	if t.IsZero() {
		return append(dst, 0)
	}
	dst = append(dst, 1)
	return binary.AppendVarint(dst, t.UnixNano())
}

func (r *wireReader) time() time.Time {
	if r.byte() == 0 {
		return time.Time{}
	}
	return time.Unix(0, r.varint()).UTC()
}

func appendSource(dst []byte, s constraintapi.LeaseSource) []byte {
	dst = binary.AppendVarint(dst, int64(s.Service))
	dst = binary.AppendVarint(dst, int64(s.Location))
	return binary.AppendVarint(dst, int64(s.RunProcessingMode))
}

func (r *wireReader) source() constraintapi.LeaseSource {
	return constraintapi.LeaseSource{
		Service:           constraintapi.LeaseService(r.varint()),
		Location:          constraintapi.CallerLocation(r.varint()),
		RunProcessingMode: constraintapi.RunProcessingMode(r.varint()),
	}
}

const (
	wireKindUnknown byte = iota
	wireKindRateLimit
	wireKindConcurrency
	wireKindThrottle
	wireKindSemaphore
)

func encodeKind(k constraintapi.ConstraintKind) byte {
	switch k {
	case constraintapi.ConstraintKindRateLimit:
		return wireKindRateLimit
	case constraintapi.ConstraintKindConcurrency:
		return wireKindConcurrency
	case constraintapi.ConstraintKindThrottle:
		return wireKindThrottle
	case constraintapi.ConstraintKindSemaphore:
		return wireKindSemaphore
	default:
		return wireKindUnknown
	}
}

func decodeKind(b byte) constraintapi.ConstraintKind {
	switch b {
	case wireKindRateLimit:
		return constraintapi.ConstraintKindRateLimit
	case wireKindConcurrency:
		return constraintapi.ConstraintKindConcurrency
	case wireKindThrottle:
		return constraintapi.ConstraintKindThrottle
	case wireKindSemaphore:
		return constraintapi.ConstraintKindSemaphore
	default:
		return ""
	}
}

func appendConstraintItem(dst []byte, item *constraintapi.ConstraintItem) []byte {
	dst = append(dst, encodeKind(item.Kind))
	var mask byte
	if item.Concurrency != nil {
		mask |= 1 << 0
	}
	if item.Throttle != nil {
		mask |= 1 << 1
	}
	if item.RateLimit != nil {
		mask |= 1 << 2
	}
	if item.Semaphore != nil {
		mask |= 1 << 3
	}
	dst = append(dst, mask)
	if c := item.Concurrency; c != nil {
		dst = binary.AppendVarint(dst, int64(c.Mode))
		dst = binary.AppendVarint(dst, int64(c.Scope))
		dst = appendString(dst, c.KeyExpressionHash)
		dst = appendString(dst, c.EvaluatedKeyHash)
	}
	if t := item.Throttle; t != nil {
		dst = binary.AppendVarint(dst, int64(t.Scope))
		dst = appendString(dst, t.KeyExpressionHash)
		dst = appendString(dst, t.EvaluatedKeyHash)
	}
	if rl := item.RateLimit; rl != nil {
		dst = binary.AppendVarint(dst, int64(rl.Scope))
		dst = appendString(dst, rl.KeyExpressionHash)
		dst = appendString(dst, rl.EvaluatedKeyHash)
	}
	if s := item.Semaphore; s != nil {
		dst = appendString(dst, s.ID)
		dst = appendString(dst, s.EvaluatedKeyHash)
		dst = binary.AppendVarint(dst, s.Weight)
		dst = binary.AppendVarint(dst, int64(s.Release))
	}
	return dst
}

func (r *wireReader) constraintItem() constraintapi.ConstraintItem {
	item := constraintapi.ConstraintItem{Kind: decodeKind(r.byte())}
	mask := r.byte()
	if mask&(1<<0) != 0 {
		item.Concurrency = &constraintapi.ConcurrencyConstraint{
			Mode:              enums.ConcurrencyMode(r.varint()),
			Scope:             enums.ConcurrencyScope(r.varint()),
			KeyExpressionHash: r.str(),
			EvaluatedKeyHash:  r.str(),
		}
	}
	if mask&(1<<1) != 0 {
		item.Throttle = &constraintapi.ThrottleConstraint{
			Scope:             enums.ThrottleScope(r.varint()),
			KeyExpressionHash: r.str(),
			EvaluatedKeyHash:  r.str(),
		}
	}
	if mask&(1<<2) != 0 {
		item.RateLimit = &constraintapi.RateLimitConstraint{
			Scope:             enums.RateLimitScope(r.varint()),
			KeyExpressionHash: r.str(),
			EvaluatedKeyHash:  r.str(),
		}
	}
	if mask&(1<<3) != 0 {
		item.Semaphore = &constraintapi.SemaphoreConstraint{
			ID:               r.str(),
			EvaluatedKeyHash: r.str(),
			Weight:           r.varint(),
			Release:          constraintapi.SemaphoreReleaseMode(r.varint()),
		}
	}
	return item
}

func appendConstraintItems(dst []byte, items []constraintapi.ConstraintItem) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(items)))
	for i := range items {
		dst = appendConstraintItem(dst, &items[i])
	}
	return dst
}

func (r *wireReader) constraintItems() []constraintapi.ConstraintItem {
	n := r.count(2)
	if n == 0 {
		return nil
	}
	out := make([]constraintapi.ConstraintItem, 0, min(n, maxPrealloc))
	for i := 0; i < n && r.err == nil; i++ {
		out = append(out, r.constraintItem())
	}
	return out
}

func appendConstraintConfig(dst []byte, cfg *constraintapi.ConstraintConfig) []byte {
	dst = binary.AppendVarint(dst, int64(cfg.FunctionVersion))

	dst = binary.AppendVarint(dst, int64(cfg.Concurrency.AccountConcurrency))
	dst = binary.AppendVarint(dst, int64(cfg.Concurrency.FunctionConcurrency))
	dst = binary.AppendVarint(dst, int64(cfg.Concurrency.AccountRunConcurrency))
	dst = binary.AppendVarint(dst, int64(cfg.Concurrency.FunctionRunConcurrency))
	dst = binary.AppendUvarint(dst, uint64(len(cfg.Concurrency.CustomConcurrencyKeys)))
	for i := range cfg.Concurrency.CustomConcurrencyKeys {
		k := &cfg.Concurrency.CustomConcurrencyKeys[i]
		dst = binary.AppendVarint(dst, int64(k.Mode))
		dst = binary.AppendVarint(dst, int64(k.Scope))
		dst = binary.AppendVarint(dst, int64(k.Limit))
		dst = appendString(dst, k.KeyExpressionHash)
	}

	dst = binary.AppendUvarint(dst, uint64(len(cfg.RateLimit)))
	for i := range cfg.RateLimit {
		rl := &cfg.RateLimit[i]
		dst = binary.AppendVarint(dst, int64(rl.Scope))
		dst = binary.AppendVarint(dst, int64(rl.Limit))
		dst = binary.AppendVarint(dst, int64(rl.Period))
		dst = appendString(dst, rl.KeyExpressionHash)
	}

	dst = binary.AppendUvarint(dst, uint64(len(cfg.Throttle)))
	for i := range cfg.Throttle {
		t := &cfg.Throttle[i]
		dst = binary.AppendVarint(dst, int64(t.Scope))
		dst = appendString(dst, t.KeyExpressionHash)
		dst = binary.AppendVarint(dst, int64(t.Limit))
		dst = binary.AppendVarint(dst, int64(t.Burst))
		dst = binary.AppendVarint(dst, int64(t.Period))
	}

	dst = binary.AppendUvarint(dst, uint64(len(cfg.Semaphores)))
	for i := range cfg.Semaphores {
		s := &cfg.Semaphores[i]
		dst = appendString(dst, s.ID)
		dst = appendString(dst, s.EvaluatedKeyHash)
		dst = binary.AppendVarint(dst, s.Weight)
		dst = binary.AppendVarint(dst, int64(s.Release))
	}
	return dst
}

func (r *wireReader) constraintConfig() constraintapi.ConstraintConfig {
	var cfg constraintapi.ConstraintConfig
	cfg.FunctionVersion = int(r.varint())

	cfg.Concurrency.AccountConcurrency = int(r.varint())
	cfg.Concurrency.FunctionConcurrency = int(r.varint())
	cfg.Concurrency.AccountRunConcurrency = int(r.varint())
	cfg.Concurrency.FunctionRunConcurrency = int(r.varint())
	if n := r.count(4); n > 0 {
		cfg.Concurrency.CustomConcurrencyKeys = make([]constraintapi.CustomConcurrencyLimit, 0, min(n, maxPrealloc))
		for i := 0; i < n && r.err == nil; i++ {
			cfg.Concurrency.CustomConcurrencyKeys = append(cfg.Concurrency.CustomConcurrencyKeys, constraintapi.CustomConcurrencyLimit{
				Mode:              enums.ConcurrencyMode(r.varint()),
				Scope:             enums.ConcurrencyScope(r.varint()),
				Limit:             int(r.varint()),
				KeyExpressionHash: r.str(),
			})
		}
	}

	if n := r.count(4); n > 0 {
		cfg.RateLimit = make([]constraintapi.RateLimitConfig, 0, min(n, maxPrealloc))
		for i := 0; i < n && r.err == nil; i++ {
			cfg.RateLimit = append(cfg.RateLimit, constraintapi.RateLimitConfig{
				Scope:             enums.RateLimitScope(r.varint()),
				Limit:             int(r.varint()),
				Period:            int(r.varint()),
				KeyExpressionHash: r.str(),
			})
		}
	}

	if n := r.count(5); n > 0 {
		cfg.Throttle = make([]constraintapi.ThrottleConfig, 0, min(n, maxPrealloc))
		for i := 0; i < n && r.err == nil; i++ {
			cfg.Throttle = append(cfg.Throttle, constraintapi.ThrottleConfig{
				Scope:             enums.ThrottleScope(r.varint()),
				KeyExpressionHash: r.str(),
				Limit:             int(r.varint()),
				Burst:             int(r.varint()),
				Period:            int(r.varint()),
			})
		}
	}

	if n := r.count(4); n > 0 {
		cfg.Semaphores = make([]constraintapi.Semaphore, 0, min(n, maxPrealloc))
		for i := 0; i < n && r.err == nil; i++ {
			cfg.Semaphores = append(cfg.Semaphores, constraintapi.Semaphore{
				ID:               r.str(),
				EvaluatedKeyHash: r.str(),
				Weight:           r.varint(),
				Release:          constraintapi.SemaphoreReleaseMode(r.varint()),
			})
		}
	}
	return cfg
}

func appendUsage(dst []byte, usage []constraintapi.ConstraintUsage) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(usage)))
	for i := range usage {
		u := &usage[i]
		dst = appendConstraintItem(dst, &u.Constraint)
		dst = binary.AppendVarint(dst, int64(u.Used))
		dst = binary.AppendVarint(dst, int64(u.Limit))
	}
	return dst
}

func (r *wireReader) usage() []constraintapi.ConstraintUsage {
	n := r.count(4)
	if n == 0 {
		return nil
	}
	out := make([]constraintapi.ConstraintUsage, 0, min(n, maxPrealloc))
	for i := 0; i < n && r.err == nil; i++ {
		out = append(out, constraintapi.ConstraintUsage{
			Constraint: r.constraintItem(),
			Used:       int(r.varint()),
			Limit:      int(r.varint()),
		})
	}
	return out
}

func encodeRequestFrame(dst []byte, m Message) ([]byte, error) {
	f := m.(RequestFrame)
	dst = binary.AppendUvarint(dst, uint64(len(f.Reqs)))
	var err error
	for i := range f.Reqs {
		if dst, err = appendRequest(dst, &f.Reqs[i]); err != nil {
			return dst, err
		}
	}
	return dst, nil
}

func appendRequest(dst []byte, q *Request) ([]byte, error) {
	if _, ok := q.account(); !ok {
		return dst, fmt.Errorf("cluster: request %d has no body for op %d", q.ID, q.Op)
	}
	dst = binary.AppendUvarint(dst, q.ID)
	dst = append(dst, byte(q.Op))
	switch q.Op {
	case OpAcquire:
		a := q.Acquire
		dst = append(dst, byte(a.CommitLevel))
		dst = appendString(dst, a.IdempotencyKey)
		dst = append(dst, a.AccountID[:]...)
		dst = append(dst, a.EnvID[:]...)
		dst = append(dst, a.FunctionID[:]...)
		dst = append(dst, a.AppID[:]...)
		dst = appendConstraintConfig(dst, &a.Configuration)
		dst = appendConstraintItems(dst, a.Constraints)
		dst = binary.AppendVarint(dst, int64(a.Amount))
		dst = binary.AppendUvarint(dst, uint64(len(a.LeaseIdempotencyKeys)))
		for _, k := range a.LeaseIdempotencyKeys {
			dst = appendString(dst, k)
		}
		dst = binary.AppendUvarint(dst, uint64(len(a.LeaseRunIDs)))
		switch len(a.LeaseRunIDs) {
		case 0:
		case 1:
			for k, v := range a.LeaseRunIDs {
				dst = appendString(dst, k)
				dst = append(dst, v[:]...)
			}
		default:
			keys := make([]string, 0, len(a.LeaseRunIDs))
			for k := range a.LeaseRunIDs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				v := a.LeaseRunIDs[k]
				dst = appendString(dst, k)
				dst = append(dst, v[:]...)
			}
		}
		dst = appendTime(dst, a.CurrentTime)
		dst = binary.AppendVarint(dst, int64(a.Duration))
		dst = binary.AppendVarint(dst, int64(a.MaximumLifetime))
		dst = binary.AppendVarint(dst, int64(a.BlockingThreshold))
		dst = appendSource(dst, a.Source)
		dst = binary.AppendVarint(dst, int64(a.RequestAttempt))
		dst = appendTime(dst, a.RequestTime)
		return dst, nil
	case OpExtend, OpAddLeaseConstraints:
		e := q.Extend
		dst = append(dst, byte(e.CommitLevel))
		dst = appendString(dst, e.IdempotencyKey)
		dst = append(dst, e.AccountID[:]...)
		dst = append(dst, e.LeaseID[:]...)
		dst = binary.AppendVarint(dst, int64(e.Duration))
		dst = appendSource(dst, e.Source)
		dst = binary.AppendVarint(dst, int64(e.RequestAttempt))
		dst = appendTime(dst, e.LeaseIssuedAt)
		if q.Op == OpAddLeaseConstraints {
			dst = appendConstraintItems(dst, q.LeaseConstraints)
		}
		return dst, nil
	case OpRelease:
		rl := q.Release
		dst = append(dst, byte(rl.CommitLevel))
		dst = appendString(dst, rl.IdempotencyKey)
		dst = append(dst, rl.AccountID[:]...)
		dst = append(dst, rl.LeaseID[:]...)
		dst = appendSource(dst, rl.Source)
		dst = binary.AppendVarint(dst, int64(rl.RequestAttempt))
		dst = appendTime(dst, rl.LeaseIssuedAt)
		dst = appendBool(dst, rl.ForceReleaseSemaphores)
		return dst, nil
	case OpCheck:
		c := q.Check
		dst = append(dst, c.AccountID[:]...)
		dst = append(dst, c.EnvID[:]...)
		dst = append(dst, c.FunctionID[:]...)
		dst = appendConstraintConfig(dst, &c.Configuration)
		dst = appendConstraintItems(dst, c.Constraints)
		return dst, nil
	}
	s := q.Semaphore
	dst = append(dst, s.AccountID[:]...)
	dst = appendString(dst, s.Name)
	dst = appendString(dst, s.EvaluatedKeyHash)
	dst = appendString(dst, s.IdempotencyKey)
	return binary.AppendVarint(dst, s.Value), nil
}

func decodeRequestFrame(b []byte) (Message, error) {
	r := &wireReader{b: b}
	n := r.count(18)
	f := RequestFrame{Reqs: make([]Request, 0, min(n, maxPrealloc))}
	for i := 0; i < n && r.err == nil; i++ {
		var q Request
		readRequest(r, &q)
		f.Reqs = append(f.Reqs, q)
	}
	if r.err != nil {
		return nil, r.err
	}
	return f, nil
}

func readRequest(r *wireReader, q *Request) {
	q.ID = r.uvarint()
	q.Op = Op(r.byte())
	switch q.Op {
	case OpAcquire:
		a := &constraintapi.CapacityAcquireRequest{
			CommitLevel:    constraintapi.CommitLevel(r.byte()),
			IdempotencyKey: r.str(),
			AccountID:      r.uuid(),
			EnvID:          r.uuid(),
			FunctionID:     r.uuid(),
			AppID:          r.uuid(),
			Configuration:  r.constraintConfig(),
			Constraints:    r.constraintItems(),
			Amount:         int(r.varint()),
		}
		if n := r.count(1); n > 0 {
			a.LeaseIdempotencyKeys = make([]string, 0, min(n, maxPrealloc))
			for i := 0; i < n && r.err == nil; i++ {
				a.LeaseIdempotencyKeys = append(a.LeaseIdempotencyKeys, r.str())
			}
		}
		if n := r.count(17); n > 0 {
			a.LeaseRunIDs = make(map[string]ulid.ULID, min(n, maxPrealloc))
			for i := 0; i < n && r.err == nil; i++ {
				k := r.str()
				a.LeaseRunIDs[k] = r.ulid()
			}
		}
		a.CurrentTime = r.time()
		a.Duration = time.Duration(r.varint())
		a.MaximumLifetime = time.Duration(r.varint())
		a.BlockingThreshold = time.Duration(r.varint())
		a.Source = r.source()
		a.RequestAttempt = int(r.varint())
		a.RequestTime = r.time()
		q.Acquire = a
	case OpExtend, OpAddLeaseConstraints:
		q.Extend = &constraintapi.CapacityExtendLeaseRequest{
			CommitLevel:    constraintapi.CommitLevel(r.byte()),
			IdempotencyKey: r.str(),
			AccountID:      r.uuid(),
			LeaseID:        r.ulid(),
			Duration:       time.Duration(r.varint()),
			Source:         r.source(),
			RequestAttempt: int(r.varint()),
			LeaseIssuedAt:  r.time(),
		}
		if q.Op == OpAddLeaseConstraints {
			q.LeaseConstraints = r.constraintItems()
		}
	case OpRelease:
		q.Release = &constraintapi.CapacityReleaseRequest{
			CommitLevel:            constraintapi.CommitLevel(r.byte()),
			IdempotencyKey:         r.str(),
			AccountID:              r.uuid(),
			LeaseID:                r.ulid(),
			Source:                 r.source(),
			RequestAttempt:         int(r.varint()),
			LeaseIssuedAt:          r.time(),
			ForceReleaseSemaphores: r.bool(),
		}
	case OpCheck:
		q.Check = &constraintapi.CapacityCheckRequest{
			AccountID:     r.uuid(),
			EnvID:         r.uuid(),
			FunctionID:    r.uuid(),
			Configuration: r.constraintConfig(),
			Constraints:   r.constraintItems(),
		}
	case OpSetCapacity, OpAdjustCapacity, OpGetCapacity, OpReleaseSemaphore:
		q.Semaphore = &SemaphoreArgs{
			AccountID:        r.uuid(),
			Name:             r.str(),
			EvaluatedKeyHash: r.str(),
			IdempotencyKey:   r.str(),
			Value:            r.varint(),
		}
	default:
		if r.err == nil {
			r.err = fmt.Errorf("cluster: unknown op %d", q.Op)
		}
	}
}

// the body kinds of a Response on the wire.
const (
	bodyNone byte = iota
	bodyAcquire
	bodyExtend
	bodyRelease
	bodyCheck
	bodySemaphore
	bodyExtendConstraints
)

func encodeResponseFrame(dst []byte, m Message) ([]byte, error) {
	f := m.(ResponseFrame)
	dst = appendBool(dst, f.Ack)
	dst = binary.AppendUvarint(dst, uint64(len(f.Resps)))
	var err error
	for i := range f.Resps {
		if dst, err = appendResponse(dst, &f.Resps[i]); err != nil {
			return dst, err
		}
	}
	return dst, nil
}

func appendResponse(dst []byte, p *Response) ([]byte, error) {
	dst = binary.AppendUvarint(dst, p.ID)
	dst = appendBool(dst, p.Err != nil)
	if e := p.Err; e != nil {
		dst = appendString(dst, e.Message)
		dst = appendBool(dst, e.Retryable)
		dst = appendBool(dst, e.User)
		dst = appendBool(dst, e.NotPrimary != nil)
		if np := e.NotPrimary; np != nil {
			dst = binary.AppendVarint(dst, int64(np.Shard))
			dst = appendString(dst, np.Primary)
			dst = appendString(dst, np.Addr)
			dst = binary.AppendUvarint(dst, np.Version)
		}
	}
	switch {
	case p.Acquire != nil:
		a := p.Acquire
		dst = append(dst, bodyAcquire)
		dst = append(dst, a.RequestID[:]...)
		dst = binary.AppendUvarint(dst, uint64(len(a.Leases)))
		for i := range a.Leases {
			dst = append(dst, a.Leases[i].LeaseID[:]...)
			dst = appendString(dst, a.Leases[i].IdempotencyKey)
		}
		dst = appendConstraintItems(dst, a.LimitingConstraints)
		dst = appendConstraintItems(dst, a.ExhaustedConstraints)
		dst = binary.AppendVarint(dst, int64(a.FairnessReduction))
		dst = appendUsage(dst, a.Usage)
		dst = appendBool(dst, a.OperationIdempotencyHit)
		dst = appendTime(dst, a.RetryAfter)
		return dst, nil
	case p.Extend != nil:
		e := p.Extend
		body := bodyExtend
		if len(p.ExhaustedLeaseConstraints) > 0 {
			body = bodyExtendConstraints
		}
		dst = append(dst, body)
		dst = appendBool(dst, e.LeaseID != nil)
		if e.LeaseID != nil {
			dst = append(dst, (*e.LeaseID)[:]...)
		}
		dst = append(dst, e.AccountID[:]...)
		dst = append(dst, e.EnvID[:]...)
		dst = append(dst, e.AppID[:]...)
		dst = append(dst, e.FunctionID[:]...)
		dst = appendUsage(dst, e.Usage)
		dst = appendBool(dst, e.OperationIdempotencyHit)
		if body == bodyExtendConstraints {
			dst = appendConstraintItems(dst, p.ExhaustedLeaseConstraints)
		}
		return dst, nil
	case p.Release != nil:
		rl := p.Release
		dst = append(dst, bodyRelease)
		dst = append(dst, rl.AccountID[:]...)
		dst = append(dst, rl.EnvID[:]...)
		dst = append(dst, rl.AppID[:]...)
		dst = append(dst, rl.FunctionID[:]...)
		dst = appendSource(dst, rl.CreationSource)
		dst = appendUsage(dst, rl.Usage)
		dst = appendBool(dst, rl.OperationIdempotencyHit)
		return dst, nil
	case p.Check != nil:
		c := p.Check
		dst = append(dst, bodyCheck)
		dst = binary.AppendVarint(dst, int64(c.AvailableCapacity))
		dst = appendConstraintItems(dst, c.LimitingConstraints)
		dst = appendConstraintItems(dst, c.ExhaustedConstraints)
		dst = appendUsage(dst, c.Usage)
		dst = binary.AppendVarint(dst, int64(c.FairnessReduction))
		dst = appendTime(dst, c.RetryAfter)
		return dst, nil
	case p.Semaphore != nil:
		dst = append(dst, bodySemaphore)
		dst = appendBool(dst, p.Semaphore.Applied)
		dst = binary.AppendVarint(dst, p.Semaphore.Capacity)
		return binary.AppendVarint(dst, p.Semaphore.Usage), nil
	}
	return append(dst, bodyNone), nil
}

func decodeResponseFrame(b []byte) (Message, error) {
	r := &wireReader{b: b}
	ack := r.bool()
	n := r.count(3)
	f := ResponseFrame{
		Ack:   ack,
		Resps: make([]Response, 0, min(n, maxPrealloc)),
	}
	for i := 0; i < n && r.err == nil; i++ {
		var resp Response
		readResponse(r, &resp)
		f.Resps = append(f.Resps, resp)
	}
	if r.err != nil {
		return nil, r.err
	}
	return f, nil
}

func readResponse(r *wireReader, p *Response) {
	p.ID = r.uvarint()
	if r.byte() != 0 {
		e := &ResponseError{}
		e.Message = r.str()
		e.Retryable = r.byte() != 0
		e.User = r.byte() != 0
		if r.byte() != 0 {
			np := &NotPrimaryError{}
			np.Shard = int(r.varint())
			np.Primary = r.str()
			np.Addr = r.str()
			np.Version = r.uvarint()
			e.NotPrimary = np
		}
		p.Err = e
	}
	switch kind := r.byte(); kind {
	case bodyNone:
	case bodyAcquire:
		a := &constraintapi.CapacityAcquireResponse{
			RequestID: r.ulid(),
		}
		if n := r.count(17); n > 0 {
			a.Leases = make([]constraintapi.CapacityLease, 0, min(n, maxPrealloc))
			for i := 0; i < n && r.err == nil; i++ {
				a.Leases = append(a.Leases, constraintapi.CapacityLease{
					LeaseID:        r.ulid(),
					IdempotencyKey: r.str(),
				})
			}
		}
		a.LimitingConstraints = r.constraintItems()
		a.ExhaustedConstraints = r.constraintItems()
		a.FairnessReduction = int(r.varint())
		a.Usage = r.usage()
		a.OperationIdempotencyHit = r.byte() != 0
		a.RetryAfter = r.time()
		p.Acquire = a
	case bodyExtend, bodyExtendConstraints:
		e := &constraintapi.CapacityExtendLeaseResponse{}
		if r.byte() != 0 {
			id := r.ulid()
			e.LeaseID = &id
		}
		e.AccountID = r.uuid()
		e.EnvID = r.uuid()
		e.AppID = r.uuid()
		e.FunctionID = r.uuid()
		e.Usage = r.usage()
		e.OperationIdempotencyHit = r.byte() != 0
		p.Extend = e
		if kind == bodyExtendConstraints {
			p.ExhaustedLeaseConstraints = r.constraintItems()
		}
	case bodyRelease:
		p.Release = &constraintapi.CapacityReleaseResponse{
			AccountID:               r.uuid(),
			EnvID:                   r.uuid(),
			AppID:                   r.uuid(),
			FunctionID:              r.uuid(),
			CreationSource:          r.source(),
			Usage:                   r.usage(),
			OperationIdempotencyHit: r.byte() != 0,
		}
	case bodyCheck:
		p.Check = &constraintapi.CapacityCheckResponse{
			AvailableCapacity:    int(r.varint()),
			LimitingConstraints:  r.constraintItems(),
			ExhaustedConstraints: r.constraintItems(),
			Usage:                r.usage(),
			FairnessReduction:    int(r.varint()),
			RetryAfter:           r.time(),
		}
	case bodySemaphore:
		p.Semaphore = &SemaphoreResult{
			Applied:  r.byte() != 0,
			Capacity: r.varint(),
			Usage:    r.varint(),
		}
	default:
		if r.err == nil {
			r.err = fmt.Errorf("cluster: unknown response body %d", kind)
		}
	}
}

func encodeTableRequest(dst []byte, _ Message) ([]byte, error) {
	return dst, nil
}

func decodeTableRequest([]byte) (Message, error) {
	return TableRequest{}, nil
}

func encodeTableReply(dst []byte, m Message) ([]byte, error) {
	b, err := json.Marshal(m.(TableReply).Table)
	if err != nil {
		return dst, err
	}
	return append(dst, b...), nil
}

func decodeTableReply(b []byte) (Message, error) {
	var t *Table
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	return TableReply{Table: t}, nil
}
