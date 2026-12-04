package memory

import (
	"context"
	"encoding/binary"
	"math"
	"sort"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/gcra"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/oklog/ulid/v2"
)

// constraintSet is one request shape: the account, env, function and app it
// runs for, and its constraints in evaluation order with their configured
// limits and counters resolved.  every request with the same shape shares one
// set, so a request does one hash and one lookup instead of sorting,
// resolving limits and looking up counters.  the key covers the resolved
// limits, so a request carrying different limits under the same function
// version gets its own set, the way the Redis manager stores limits per
// request.  housekeeping drops a set no request used since its last round.
type constraintSet struct {
	accountID     uuid.UUID
	envID         uuid.UUID
	functionID    uuid.UUID
	appID         uuid.UUID
	configVersion int

	// constraints is in evaluation order.  order[i] is where constraints[i]
	// sits in the request's own list.  the request order is part of the key,
	// so every request sharing the set has the same order.
	constraints []resolvedConstraint
	order       []uint8

	used atomic.Bool

	// id names the set in log records.  def is what a follower builds the
	// set from.  logged has one bit per log buffer that already carries def,
	// so a grant writes the definition once per buffer.  dropped is set when
	// housekeeping schedules RecSetDrop so any delayed grant re-emits RecSet.
	id      uint64
	def     *SetDef
	logged  atomic.Uint64
	dropped atomic.Bool

	// hllEpoch records the last topKTracker window epoch in which this set's
	// constraint keys were added to the rolling HLL, so continuously active
	// cached sets are re-recorded once per window instead of aging out.
	hllEpoch atomic.Int64

	// activeLeases tracks the exact number of live lease slots referencing
	// this constraint set.
	activeLeases atomic.Int64
}

// requestState is shared by every lease one Acquire granted.  slots point at
// it, so there is no request ID lookup.  it is garbage collected when the
// last slot that references it is taken.
type requestState struct {
	set atomic.Pointer[constraintSet]

	requestedAmount int32
	grantedAmount   int32

	// active counts leases not yet released.
	active atomic.Int64

	maximumLifetime time.Duration
	source          constraintapi.LeaseSource

	// route picks the log buffer for every record of these leases, so a
	// follower sees the grant before any extend or release of it.
	route uint8
}

// resolvedConstraint is one constraint with its counters and configured
// limits looked up once when the set was built.  counter pointers are
// replaced when housekeeping dropped the counter they point at.
type resolvedConstraint struct {
	item   constraintapi.ConstraintItem
	limits constraintapi.ConstraintLimits

	// usage is the in progress counter for concurrency and semaphores.  a
	// concurrency constraint is a semaphore of weight 1 whose capacity is the
	// request's configured limit instead of a counter.
	usageKey cellKey
	usage    atomic.Pointer[semaphoreCell]

	// capacity is the semaphore capacity counter.  unset for other kinds.
	capacityKey cellKey
	capacity    atomic.Pointer[semaphoreCell]

	// weight is the semaphore weight, at least 1.  1 for concurrency.
	weight int64
	// release is the semaphore release mode.  auto for concurrency.
	release constraintapi.SemaphoreReleaseMode

	// stateKey identifies the TAT entry in m.gcra for rate limits and
	// throttles.  period is in the helper's unit, nanoseconds for rate limits
	// and milliseconds for throttles.  burst is what the helper takes:
	// limit/10 for rate limits and limit + burst - 1 for throttles, so one
	// request can take every unit.
	stateKey cellKey
	period   float64
	burst    int

	// hot is the resolved counter identity precomputed once at set-build time
	// so hot-path Top-K sampling keys by the exact resolved cellKey with zero
	// allocations and accurate scope/function attribution.
	hot hotKey
}

func (rc *resolvedConstraint) isGCRA() bool {
	return rc.item.Kind == constraintapi.ConstraintKindRateLimit || rc.item.Kind == constraintapi.ConstraintKindThrottle
}

// acquireRecord is what one Acquire leaves for replays: seqs and indices, not
// the response.  the response is rebuilt from the record and the replaying
// request, which carries the same keys and constraints by fingerprint.
type acquireRecord struct {
	set *constraintSet

	status    uint8
	nl, ne    uint8
	limiting  [constraintapi.MaxConstraints]uint8
	exhausted [constraintapi.MaxConstraints]uint8

	requested   int32
	granted     int32
	expiresAtMS int64
	retryAtMS   int64

	// seqs are the granted leases in lease key order.
	seqs []uint64
	// usage is one entry per constraint in evaluation order.  a constraint
	// the request skipped has no usage, like the Lua leaves it out.
	usage []usagePair
}

type usagePair struct {
	used  int64
	limit int64
	has   bool
}

// appendSetIdentity appends what makes a constraint set: the IDs, the config
// version, and every constraint's identity and resolved limits in request
// order.
func appendSetIdentity(b []byte, accountID, envID, functionID, appID uuid.UUID, config constraintapi.ConstraintConfig, constraints []constraintapi.ConstraintItem) ([]byte, errs.InternalError) {
	b = appendUUID(b, accountID)
	b = appendUUID(b, envID)
	b = appendUUID(b, functionID)
	b = appendUUID(b, appID)
	b = appendInt(b, config.FunctionVersion)
	b = appendInt(b, len(constraints))
	for _, ci := range constraints {
		limits := ci.ResolveLimits(config)
		var ierr errs.InternalError
		b, ierr = appendConstraintIdentity(b, ci, limits)
		if ierr != nil {
			return nil, ierr
		}
	}
	return b, nil
}

func appendConstraintIdentity(b []byte, ci constraintapi.ConstraintItem, limits constraintapi.ConstraintLimits) ([]byte, errs.InternalError) {
	b = appendStr(b, string(ci.Kind))
	b = appendInt(b, limits.Limit)
	b = appendInt(b, limits.Burst)
	b = appendInt(b, limits.Period)
	switch ci.Kind {
	case constraintapi.ConstraintKindSemaphore:
		b = appendStr(b, ci.Semaphore.ID)
		b = appendStr(b, ci.Semaphore.EvaluatedKeyHash)
		b = appendU64(b, uint64(ci.Semaphore.Weight))
		b = appendInt(b, int(ci.Semaphore.Release))
	case constraintapi.ConstraintKindRateLimit:
		b = appendInt(b, int(ci.RateLimit.Scope))
		b = appendStr(b, ci.RateLimit.KeyExpressionHash)
		b = appendStr(b, ci.RateLimit.EvaluatedKeyHash)
	case constraintapi.ConstraintKindThrottle:
		b = appendInt(b, int(ci.Throttle.Scope))
		b = appendStr(b, ci.Throttle.KeyExpressionHash)
		b = appendStr(b, ci.Throttle.EvaluatedKeyHash)
	case constraintapi.ConstraintKindConcurrency:
		b = appendInt(b, int(ci.Concurrency.Mode))
		b = appendInt(b, int(ci.Concurrency.Scope))
		b = appendStr(b, ci.Concurrency.KeyExpressionHash)
		b = appendStr(b, ci.Concurrency.EvaluatedKeyHash)
	default:
		return nil, errs.Wrap(0, false, "constraint kind %q is not implemented in the memory store", ci.Kind)
	}
	return b, nil
}

// setKeyFromDef recomputes the m.sets map key for a SetDef so promoted
// followers can re-intern live sets into m.sets under their exact identity key.
func setKeyFromDef(def *SetDef) (cellKey, bool) {
	if def == nil || len(def.Items) != len(def.Limits) {
		return cellKey{}, false
	}
	var arr [1024]byte
	b := appendUUID(arr[:0], def.AccountID)
	b = appendUUID(b, def.EnvID)
	b = appendUUID(b, def.FunctionID)
	b = appendUUID(b, def.AppID)
	b = appendInt(b, def.ConfigVersion)
	b = appendInt(b, len(def.Items))
	for i, ci := range def.Items {
		var ierr errs.InternalError
		b, ierr = appendConstraintIdentity(b, ci, def.Limits[i])
		if ierr != nil {
			return cellKey{}, false
		}
	}
	return cellKey{a: xxhash.Sum64(b), b: sumSeeded(b, cellSeed)}, true
}

func hashU64(d *xxhash.Digest, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = d.Write(buf[:])
}

func hashInt(d *xxhash.Digest, v int) {
	hashU64(d, uint64(v))
}

func hashStr(d *xxhash.Digest, s string) {
	hashU64(d, uint64(len(s)))
	_, _ = d.WriteString(s)
}

func hashBytes(d *xxhash.Digest, p []byte) {
	hashU64(d, uint64(len(p)))
	_, _ = d.Write(p)
}

// resolve hashes the request into its set key and its acquire idempotency
// key, and returns the set, building it on first use.  the acquire key adds
// the request fields to the set identity, so a retry with anything changed is
// a new request.
func (m *Manager) resolve(req *constraintapi.CapacityAcquireRequest) (*constraintSet, uint64, errs.InternalError) {
	var arr [1024]byte
	b, ierr := appendSetIdentity(arr[:0], req.AccountID, req.EnvID, req.FunctionID, req.AppID, req.Configuration, req.Constraints)
	if ierr != nil {
		return nil, 0, ierr
	}
	setKey := cellKey{a: xxhash.Sum64(b), b: sumSeeded(b, cellSeed)}

	// Stream the acquire-key fields into a stack-allocated Digest so batch
	// requests with many LeaseIdempotencyKeys / LeaseRunIDs never overflow the
	// scratch buffer onto the heap.
	var d xxhash.Digest
	d.Reset()
	_, _ = d.Write(b)
	hashStr(&d, "acq")
	hashStr(&d, req.IdempotencyKey)
	hashInt(&d, req.Amount)
	hashU64(&d, uint64(req.MaximumLifetime.Milliseconds()))
	hashInt(&d, int(req.Source.Service))
	hashInt(&d, int(req.Source.Location))
	hashInt(&d, int(req.Source.RunProcessingMode))
	hashInt(&d, len(req.LeaseIdempotencyKeys))
	for _, k := range req.LeaseIdempotencyKeys {
		hashStr(&d, k)
	}
	hashInt(&d, len(req.LeaseRunIDs))
	switch len(req.LeaseRunIDs) {
	case 0:
	case 1:
		for k, v := range req.LeaseRunIDs {
			hashStr(&d, k)
			hashBytes(&d, v[:])
		}
	default:
		var stackKeys [8]string
		keys := stackKeys[:0]
		if len(req.LeaseRunIDs) > len(stackKeys) {
			keys = make([]string, 0, len(req.LeaseRunIDs))
		}
		for k := range req.LeaseRunIDs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := req.LeaseRunIDs[k]
			hashStr(&d, k)
			hashBytes(&d, v[:])
		}
	}
	acqKey := d.Sum64()

	set := m.set(setKey, func() *constraintSet {
		return m.buildSet(req.AccountID, req.EnvID, req.FunctionID, req.AppID, req.Configuration, req.Constraints)
	})
	return set, acqKey, nil
}

// set returns the interned set for key, building it on first use.
func (m *Manager) set(key cellKey, build func() *constraintSet) *constraintSet {
	var s *constraintSet
	if v, ok := m.sets.Load(key); ok {
		s = v.(*constraintSet)
		if !s.used.Load() {
			s.used.Store(true)
		}
	} else {
		built := build()
		built.used.Store(true)
		v, _ := m.sets.LoadOrStore(key, built)
		s = v.(*constraintSet)
	}
	if tk := m.topk.Load(); tk != nil {
		tk.ensureSetRecorded(m.nowMS(), s)
	}
	return s
}

func (m *Manager) buildSet(accountID, envID, functionID, appID uuid.UUID, config constraintapi.ConstraintConfig, constraints []constraintapi.ConstraintItem) *constraintSet {
	limits := make([]constraintapi.ConstraintLimits, len(constraints))
	for i, ci := range constraints {
		limits[i] = ci.ResolveLimits(config)
	}
	return m.buildSetFrom(&SetDef{
		ID:            m.setSeq.Add(1),
		AccountID:     accountID,
		EnvID:         envID,
		FunctionID:    functionID,
		AppID:         appID,
		ConfigVersion: config.FunctionVersion,
		Items:         append([]constraintapi.ConstraintItem(nil), constraints...),
		Limits:        limits,
	})
}

// buildSetFrom builds a set from its definition.  a follower builds the same
// set from the definition the primary logged, without the config.
func (m *Manager) buildSetFrom(def *SetDef) *constraintSet {
	accountID, envID, functionID, appID := def.AccountID, def.EnvID, def.FunctionID, def.AppID
	constraints := def.Items
	n := len(constraints)
	order := make([]uint8, n)
	for i := range order {
		order[i] = uint8(i)
	}
	sort.SliceStable(order, func(i, j int) bool {
		return constraintapi.ConstraintLess(constraints[order[i]], constraints[order[j]])
	})

	s := &constraintSet{
		accountID:     accountID,
		envID:         envID,
		functionID:    functionID,
		appID:         appID,
		configVersion: def.ConfigVersion,
		constraints:   make([]resolvedConstraint, n),
		order:         order,
		id:            def.ID,
		def:           def,
	}
	for i, oi := range order {
		ci := constraints[oi]
		rc := &s.constraints[i]
		rc.item = ci
		rc.limits = def.Limits[oi]
		switch ci.Kind {
		case constraintapi.ConstraintKindSemaphore:
			rc.usageKey, rc.capacityKey = semaphoreCells(accountID, ci.Semaphore.ID, ci.Semaphore.EvaluatedKeyHash)
			rc.weight = ci.Semaphore.Weight
			if rc.weight <= 0 {
				rc.weight = 1
			}
			rc.release = ci.Semaphore.Release
			keyHash := ci.Semaphore.ID
			if ci.Semaphore.EvaluatedKeyHash != "" {
				keyHash = ci.Semaphore.ID + ":" + ci.Semaphore.EvaluatedKeyHash
			}
			rc.hot = hotKey{
				cell:      rc.usageKey,
				accountID: accountID,
				scope:     "account",
				kind:      ci.Kind,
				keyHash:   keyHash,
			}
			rc.usage.Store(m.sem(rc.usageKey))
			rc.capacity.Store(m.sem(rc.capacityKey))
		case constraintapi.ConstraintKindConcurrency:
			var entity uuid.UUID
			var hotEnv, hotFn uuid.UUID
			var scope string
			switch ci.Concurrency.Scope {
			case enums.ConcurrencyScopeAccount:
				entity = accountID
				scope = "account"
			case enums.ConcurrencyScopeEnv:
				entity = envID
				hotEnv = envID
				scope = "env"
			case enums.ConcurrencyScopeFn:
				entity = functionID
				hotEnv = envID
				hotFn = functionID
				scope = "fn"
			}
			rc.usageKey = scopedKey('n', accountID, int(ci.Concurrency.Scope), entity, ci.Concurrency.KeyExpressionHash, ci.Concurrency.EvaluatedKeyHash)
			rc.weight = 1
			rc.release = constraintapi.SemaphoreReleaseAuto
			keyHash := ""
			if ci.Concurrency.KeyExpressionHash != "" {
				keyHash = ci.Concurrency.EvaluatedKeyHash
			}
			rc.hot = hotKey{
				cell:       rc.usageKey,
				accountID:  accountID,
				envID:      hotEnv,
				functionID: hotFn,
				scope:      scope,
				kind:       ci.Kind,
				keyHash:    keyHash,
			}
			rc.usage.Store(m.sem(rc.usageKey))
		case constraintapi.ConstraintKindRateLimit:
			var entity uuid.UUID
			var hotEnv, hotFn uuid.UUID
			var scope string
			switch ci.RateLimit.Scope {
			case enums.RateLimitScopeAccount:
				entity = accountID
				scope = "account"
			case enums.RateLimitScopeEnv:
				entity = envID
				hotEnv = envID
				scope = "env"
			case enums.RateLimitScopeFn:
				entity = functionID
				hotEnv = envID
				hotFn = functionID
				scope = "fn"
			}
			rc.stateKey = scopedKey('r', accountID, int(ci.RateLimit.Scope), entity, ci.RateLimit.KeyExpressionHash, ci.RateLimit.EvaluatedKeyHash)
			rc.period = float64(rc.limits.Period)
			rc.burst = rc.limits.Burst
			keyHash := ""
			if ci.RateLimit.KeyExpressionHash != "" {
				keyHash = ci.RateLimit.EvaluatedKeyHash
			}
			rc.hot = hotKey{
				cell:       rc.stateKey,
				accountID:  accountID,
				envID:      hotEnv,
				functionID: hotFn,
				scope:      scope,
				kind:       ci.Kind,
				keyHash:    keyHash,
			}
		case constraintapi.ConstraintKindThrottle:
			var entity uuid.UUID
			var hotEnv, hotFn uuid.UUID
			var scope string
			switch ci.Throttle.Scope {
			case enums.ThrottleScopeAccount:
				entity = accountID
				scope = "account"
			case enums.ThrottleScopeEnv:
				entity = envID
				hotEnv = envID
				scope = "env"
			case enums.ThrottleScopeFn:
				entity = functionID
				hotEnv = envID
				hotFn = functionID
				scope = "fn"
			}
			rc.stateKey = scopedKey('t', accountID, int(ci.Throttle.Scope), entity, ci.Throttle.KeyExpressionHash, ci.Throttle.EvaluatedKeyHash)
			rc.period = float64(rc.limits.Period)
			rc.burst = rc.limits.Limit + rc.limits.Burst - 1
			keyHash := ""
			if ci.Throttle.KeyExpressionHash != "" {
				keyHash = ci.Throttle.EvaluatedKeyHash
			}
			rc.hot = hotKey{
				cell:       rc.stateKey,
				accountID:  accountID,
				envID:      hotEnv,
				functionID: hotFn,
				scope:      scope,
				kind:       ci.Kind,
				keyHash:    keyHash,
			}
		}
	}
	return s
}

// Acquire implements constraintapi.CapacityManager.
func (m *Manager) Acquire(ctx context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	if err := req.Valid(); err != nil {
		return nil, errs.Wrap(0, false, "invalid request: %w", err)
	}

	now := m.clock.Now()
	requestID := m.newRequestID(now)

	m.stats.record(metricEvent{kind: histRequestLatency, value: now.Sub(req.CurrentTime), attempt: req.RequestAttempt})

	leaseExpiryMS := now.Add(req.Duration).UnixMilli()

	set, acqKey, ierr := m.resolve(req)
	if ierr != nil {
		return nil, ierr
	}

	pc := passCtx{nowMS: now.UnixMilli(), nowNS: now.UnixNano()}

	// the lock serializes callers with the same idempotency key.  the first
	// one performs the acquire and every later one replays its record, the
	// way a second Lua call finds the first call's record.
	mu := m.lock(acqKey)
	if m.fenced.Load() {
		mu.Unlock()
		return nil, errs.Wrap(0, true, "%w", ErrFenced)
	}
	rec, hit := m.acqIdem.get(pc.nowMS, acqKey)
	var batch *Batch
	if !hit {
		rec, batch = m.acquire(pc, leaseExpiryMS, req, set, acqKey)
	}
	mu.Unlock()

	// only a grant is kept for replays, so a replay is always a grant
	if hit {
		batch = m.replayBatch()
	}
	if ierr := m.awaitCommit(ctx, batch, req.CommitLevel, constraintapi.CommitLevelTwo); ierr != nil {
		return nil, ierr
	}

	resp := m.response(req, rec, requestID, hit, now)

	m.stats.record(metricEvent{kind: histRetryAfter, value: max(resp.RetryAfter.Sub(now), 0), source: req.Source})

	for _, hook := range m.lifecycles {
		err := hook.OnCapacityLeaseAcquired(ctx, constraintapi.OnCapacityLeaseAcquiredData{
			AccountID:               req.AccountID,
			EnvID:                   req.EnvID,
			AppID:                   req.AppID,
			FunctionID:              req.FunctionID,
			Configuration:           req.Configuration,
			Constraints:             req.Constraints,
			LimitingConstraints:     resp.LimitingConstraints,
			ExhaustedConstraints:    resp.ExhaustedConstraints,
			RetryAfter:              resp.RetryAfter,
			RequestedAmount:         req.Amount,
			Duration:                req.Duration,
			Source:                  req.Source,
			GrantedLeases:           resp.Leases,
			Usage:                   resp.Usage,
			OperationIdempotencyHit: hit,
		})
		if err != nil {
			return nil, errs.Wrap(0, false, "acquire lifecycle failed: %w", err)
		}
	}

	fn := uuid.Nil
	if m.enableHighCardinalityInstrumentation != nil && m.enableHighCardinalityInstrumentation(ctx, req.AccountID, req.EnvID, req.FunctionID) {
		fn = req.FunctionID
	}
	m.stats.acquired(fn, int(rec.status), int(rec.requested), int(rec.granted), resp.LimitingConstraints, resp.ExhaustedConstraints, len(resp.Leases), req.Source)
	m.observeAcquire(pc.nowMS, set, rec)

	return resp, nil
}

// response builds the caller's response from a record and the request.  the
// constraints come from the request's own list so a caller sees the values it
// sent, positioned by the set's evaluation order.
func (m *Manager) response(req *constraintapi.CapacityAcquireRequest, rec *acquireRecord, requestID ulid.ULID, hit bool, now time.Time) *constraintapi.CapacityAcquireResponse {
	set := rec.set
	item := func(sorted uint8) constraintapi.ConstraintItem {
		if oi := int(set.order[sorted]); oi < len(req.Constraints) {
			return req.Constraints[oi]
		}
		return set.constraints[sorted].item
	}

	leases := make([]constraintapi.CapacityLease, len(rec.seqs))
	for i, seq := range rec.seqs {
		leases[i] = constraintapi.CapacityLease{
			LeaseID:        encodeLeaseID(rec.expiresAtMS, seq, m.nonce),
			IdempotencyKey: req.LeaseIdempotencyKeys[i],
		}
	}

	var limiting, exhausted []constraintapi.ConstraintItem
	if rec.nl > 0 {
		limiting = make([]constraintapi.ConstraintItem, rec.nl)
		for i, idx := range rec.limiting[:rec.nl] {
			limiting[i] = item(idx)
		}
	}
	if rec.ne > 0 {
		exhausted = make([]constraintapi.ConstraintItem, rec.ne)
		for i, idx := range rec.exhausted[:rec.ne] {
			exhausted[i] = item(idx)
		}
	}

	usage := make([]constraintapi.ConstraintUsage, 0, len(rec.usage))
	for i, u := range rec.usage {
		if !u.has {
			continue
		}
		usage = append(usage, constraintapi.ConstraintUsage{Constraint: item(uint8(i)), Used: int(u.used), Limit: int(u.limit)})
	}

	retryAfter := time.UnixMilli(rec.retryAtMS)
	if retryAfter.Before(now) {
		retryAfter = time.Time{}
	}

	return &constraintapi.CapacityAcquireResponse{
		RequestID:               requestID,
		Leases:                  leases,
		LimitingConstraints:     limiting,
		ExhaustedConstraints:    exhausted,
		Usage:                   usage,
		RetryAfter:              retryAfter,
		OperationIdempotencyHit: hit,
	}
}

// passCtx is what every pass of one acquire or check shares.
type passCtx struct {
	nowMS int64
	nowNS int64
	// skipGCRA is set when the request's idempotency key was seen before, so
	// rate limits and throttles are not charged again for a retry.
	skipGCRA bool
}

// acquireState collects the limiting and exhausted indices of one acquire and
// what each pass saw of every constraint.  requests hold at most
// constraintapi.MaxConstraints constraints, which Valid enforces, so fixed
// arrays are enough.
type acquireState struct {
	limiting     [constraintapi.MaxConstraints]uint8
	exhausted    [constraintapi.MaxConstraints]uint8
	nl, ne       uint8
	limitingSet  [constraintapi.MaxConstraints]bool
	exhaustedSet [constraintapi.MaxConstraints]bool
	retryAt      int64
	views        [constraintapi.MaxConstraints]view
}

// view is what the passes saw of one constraint.  pass one fills it from
// loads.  pass two updates used with the value the counter update returned,
// so the report needs no second load of a counter other cores are writing.
// has is false when the constraint was skipped and reports no usage.
type view struct {
	units   int
	retryAt int64
	used    int64
	limit   int64
	has     bool
	// tat is the last rate limit or throttle state this acquire stored, nil
	// when it stored none.
	tat    gcraState
	hasTAT bool
	// short is how much a rollback could not give back because the counter
	// was already at zero.  the log carries it so a follower, which adds the
	// grant and nothing else, ends at the same value.
	short int64
}

func (st *acquireState) limit(i int) {
	if !st.limitingSet[i] {
		st.limitingSet[i] = true
		st.limiting[st.nl] = uint8(i)
		st.nl++
	}
}

func (st *acquireState) exhaust(i int, retryAt int64) {
	if !st.exhaustedSet[i] {
		st.exhaustedSet[i] = true
		st.exhausted[st.ne] = uint8(i)
		st.ne++
	}
	if retryAt > st.retryAt {
		st.retryAt = retryAt
	}
}

// acquire is the body of one Acquire.  it runs once per idempotency key.
//
// pass one reads every constraint and computes the grant the way acquire.lua
// does.  pass two takes the grant from each constraint and shrinks it when
// another request got there first, rolling the ones already taken back.
// counters are taken first, exactly, then the rate limit and throttle, so a
// shrink almost never has to roll a TAT back.  the report recomputes each
// constraint from the values pass two left, which is what acquire.lua reads
// back after its own increments.  under no contention the result matches the
// Lua.
//
// the returned handle is set only for a grant with a log attached.  a denied
// acquire logs the rate limit and throttle states it changed and nothing
// waits on them.
func (m *Manager) acquire(pc passCtx, leaseExpiryMS int64, req *constraintapi.CapacityAcquireRequest, set *constraintSet, acqKey uint64) (*acquireRecord, *Batch) {
	var st acquireState
	// KNOWN LIMITATION: checkIdem is primary-local (intentionally omitted from
	// the WAL and Export() because replicating it is too noisy/verbose).  After
	// a shard failover, retries within constraintCheckIdempotencyTTL (5 minutes)
	// will see skipGCRA == false on the new primary and can double-charge rate
	// limits and throttles.
	pc.skipGCRA = m.hasCheckIdem(pc.nowMS, req.AccountID, req.IdempotencyKey)

	available := req.Amount
	for i := range set.constraints {
		rc, v := &set.constraints[i], &st.views[i]
		m.snapshot(pc, rc, v, available)
		if v.units <= 0 {
			st.exhaust(i, v.retryAt)
		}
		if v.units < available {
			available = v.units
			st.limit(i)
		}
	}
	if available <= 0 {
		return m.record(req, set, &st, 0, leaseExpiryMS, nil), nil
	}

	// commit order: counters first, GCRA last
	var order [constraintapi.MaxConstraints]int
	n := 0
	for i := range set.constraints {
		if !set.constraints[i].isGCRA() {
			order[n] = i
			n++
		}
	}
	for i := range set.constraints {
		if set.constraints[i].isGCRA() {
			order[n] = i
			n++
		}
	}

	granted := available
	var taken [constraintapi.MaxConstraints]int
	for k := 0; k < n; k++ {
		i := order[k]
		fit := m.commit(pc, &set.constraints[i], granted, &st.views[i])
		taken[i] = fit
		if fit < granted {
			for j := 0; j < k; j++ {
				oi := order[j]
				m.rollback(pc, &set.constraints[oi], taken[oi]-fit, &st.views[oi])
				taken[oi] = fit
			}
			granted = fit
			st.limit(i)
		}
	}

	st.retryAt = 0
	for i := range set.constraints {
		rc, v := &set.constraints[i], &st.views[i]
		recompute(rc, v)
		if v.units <= 0 {
			st.exhaust(i, v.retryAt)
		}
	}
	l := m.log.Load()
	route := uint8(acqKey % logBuffers)
	if granted == 0 {
		if l != nil {
			m.logAcquire(l, route, set, &st, nil)
		}
		return m.record(req, set, &st, 0, leaseExpiryMS, nil), nil
	}

	reqID, rs := m.reqs.alloc()
	rs.set.Store(set)
	rs.requestedAmount = int32(req.Amount)
	rs.grantedAmount = int32(granted)
	rs.maximumLifetime = req.MaximumLifetime
	rs.source = req.Source
	rs.route = route
	rs.active.Store(int64(granted))
	m.reqs.publish(reqID)

	seqs := make([]uint64, granted)
	for i := range seqs {
		seqs[i], _ = m.slab.alloc(pc.nowMS, leaseExpiryMS, reqID)
	}
	set.activeLeases.Add(int64(granted))

	// the grant is logged before the leases reach the expiry index, which is
	// the only way the sweeper finds them.  a reclaim is therefore always
	// logged after the grant it ends.
	idemExpiryMS := idemExpiry(pc.nowMS, min(m.operationIdempotencyTTL, req.Duration))
	var batch *Batch
	if l != nil {
		batch = m.logAcquire(l, route, set, &st, &Record{
			Kind:            RecGrant,
			SetID:           set.id,
			Seqs:            seqs,
			ExpiresAtMS:     leaseExpiryMS,
			Requested:       rs.requestedAmount,
			Granted:         rs.grantedAmount,
			MaximumLifetime: rs.maximumLifetime,
			Source:          rs.source,
			KeyA:            acqKey,
			Value:           idemExpiryMS,
		})
	}

	// KNOWN LIMITATION: checkIdem entries are intentionally kept primary-local
	// and omitted from the WAL and Export() because replicating an entry for
	// every acquire and every granted lease is too noisy/verbose.  As a result,
	// retries within constraintCheckIdempotencyTTL (5 minutes) of a shard
	// failover can double-charge rate limits and throttles.
	ccExpiry := idemExpiry(pc.nowMS, m.constraintCheckIdempotencyTTL)
	for i, seq := range seqs {
		m.expiry.add(leaseExpiryMS, seq)
		m.checkIdem.set(opKey(req.AccountID, "cc", req.LeaseIdempotencyKeys[i]), struct{}{}, ccExpiry)
	}
	m.checkIdem.set(opKey(req.AccountID, "cc", req.IdempotencyKey), struct{}{}, ccExpiry)

	rec := m.record(req, set, &st, granted, leaseExpiryMS, seqs)
	rec.status = 3
	m.acqIdem.set(acqKey, rec, idemExpiryMS)
	return rec, batch
}

// logAcquire appends what one acquire changed to the buffer of route.  that
// is every rate limit and throttle state the acquire stored, a correction for
// every rollback that was clamped at zero, the set definition when this
// buffer has not carried it, and the grant when there is one.  it returns the
// handle of the grant, nil when grant is nil.
func (m *Manager) logAcquire(l *Log, route uint8, set *constraintSet, st *acquireState, grant *Record) *Batch {
	if grant == nil {
		wrote := false
		for i := range set.constraints {
			if st.views[i].hasTAT || st.views[i].short != 0 {
				wrote = true
				break
			}
		}
		if !wrote {
			return nil
		}
	}

	b := l.buffer(route)
	bit := uint64(1) << (route % logBuffers)
	b.mu.Lock()
	for i := range set.constraints {
		rc, v := &set.constraints[i], &st.views[i]
		if v.short != 0 {
			b.buf = append(b.buf, Record{
				Kind:  RecDelta,
				KeyA:  rc.usageKey.a,
				KeyB:  rc.usageKey.b,
				Value: v.short,
			})
		}
		if !v.hasTAT {
			continue
		}
		b.buf = append(b.buf, Record{
			Kind:        RecTAT,
			KeyA:        rc.stateKey.a,
			KeyB:        rc.stateKey.b,
			TAT:         v.tat.tat,
			ExpiresAtMS: v.tat.expiresAt,
			Version:     v.tat.version,
		})
	}
	var h *Batch
	if grant != nil {
		dropped := set.dropped.Load()
		if dropped || set.logged.Load()&bit == 0 {
			b.buf = append(b.buf, Record{
				Kind:  RecSet,
				SetID: set.id,
				Set:   set.def,
			})
			set.logged.Or(bit)
		}
		b.buf = append(b.buf, *grant)
		// the RecSet above puts a dropped set back on the follower.  without
		// a second drop the follower keeps it until it is promoted.
		if dropped {
			l.appendDrop(set.id)
		}
		h = b.batch
	}
	b.mu.Unlock()
	return h
}

// replayBatch is the handle a replayed operation waits on.  it covers the
// records of the first call.  nil when no log is attached.
func (m *Manager) replayBatch() *Batch {
	if l := m.log.Load(); l != nil {
		return l.newest()
	}
	return nil
}

// awaitCommit makes the caller wait until batch is on as many replicas as
// level asks for.  def is the level of the operation when the request names
// none.  with a Pending in ctx the handle is added to it and nothing waits.
// a nil batch means there is nothing to wait for.
func (m *Manager) awaitCommit(ctx context.Context, batch *Batch, level, def constraintapi.CommitLevel) errs.InternalError {
	if batch == nil {
		return nil
	}
	if level == constraintapi.CommitLevelDefault {
		level = def
	}
	if level <= constraintapi.CommitLevelPrimary {
		return nil
	}
	batch.log.signal()
	if p := pendingFrom(ctx); p != nil {
		p.add(batch, level)
		return nil
	}
	if err := batch.Wait(ctx, level); err != nil {
		return errs.Wrap(0, true, "write is not on enough replicas: %w", err)
	}
	return nil
}

// hasCheckIdem reports whether an acquire with this idempotency key, or a
// lease with it as lease key, was granted within the check idempotency TTL.
func (m *Manager) hasCheckIdem(nowMS int64, accountID uuid.UUID, key string) bool {
	_, ok := m.checkIdem.get(nowMS, opKey(accountID, "cc", key))
	return ok
}

// record builds a status 2 record from what the passes saw.  the caller
// raises the status on a grant.
func (m *Manager) record(req *constraintapi.CapacityAcquireRequest, set *constraintSet, st *acquireState, granted int, expiresAtMS int64, seqs []uint64) *acquireRecord {
	rec := &acquireRecord{
		set:         set,
		status:      2,
		nl:          st.nl,
		ne:          st.ne,
		limiting:    st.limiting,
		exhausted:   st.exhausted,
		requested:   int32(req.Amount),
		granted:     int32(granted),
		expiresAtMS: expiresAtMS,
		retryAtMS:   st.retryAt,
		seqs:        seqs,
		usage:       make([]usagePair, len(set.constraints)),
	}
	for i := range set.constraints {
		v := &st.views[i]
		rec.usage[i] = usagePair{used: max(v.used, 0), limit: v.limit, has: v.has}
	}
	return rec
}

// toInteger rounds the way the Lua toInteger does.
func toInteger(v float64) int64 {
	return int64(math.Floor(v + 0.5))
}

// recompute derives units from used and limit for a counter constraint.
// a concurrency constraint keeps the Lua's limit - usage, which goes negative
// when a limit was lowered below the usage and Check reports it that way; a
// semaphore floors at zero and divides by its weight.  retryAt for
// concurrency is set once by snapshot.  GCRA views hold the helper's result
// and are left alone.
func recompute(rc *resolvedConstraint, v *view) {
	switch rc.item.Kind {
	case constraintapi.ConstraintKindConcurrency:
		v.units = int(v.limit - v.used)
	case constraintapi.ConstraintKindSemaphore:
		v.units = 0
		v.retryAt = 0
		if remaining := v.limit - v.used; remaining >= rc.weight {
			v.units = int(remaining / rc.weight)
		}
	}
}

// gcraStep runs the helper for rc with quantity q on the given TAT.
func (rc *resolvedConstraint) gcraStep(pc passCtx, tat float64, present bool, q int) (gcra.Result, float64, int64, bool) {
	if rc.item.Kind == constraintapi.ConstraintKindRateLimit {
		return gcra.RateLimit(tat, present, float64(pc.nowNS), rc.period, rc.limits.Limit, rc.burst, q)
	}
	return gcra.Throttle(tat, present, float64(pc.nowMS), rc.period, rc.limits.Limit, rc.burst, q)
}

// gcraRetryAt converts the helper's retry_at to unix milliseconds.
func (rc *resolvedConstraint) gcraRetryAt(res gcra.Result) int64 {
	if rc.item.Kind == constraintapi.ConstraintKindRateLimit {
		return toInteger(res.RetryAt / 1_000_000)
	}
	return toInteger(res.RetryAt)
}

// gcraView fills v from a helper result.
func (rc *resolvedConstraint) gcraView(res gcra.Result, v *view) {
	v.units = res.Remaining
	v.retryAt = rc.gcraRetryAt(res)
	v.used = res.Usage
	v.limit = int64(rc.limits.Limit)
	v.has = true
}

// snapshot reads one constraint into v.  nothing is written.  available is
// the grant so far, which a skipped GCRA constraint passes through.
func (m *Manager) snapshot(pc passCtx, rc *resolvedConstraint, v *view, available int) {
	switch rc.item.Kind {
	case constraintapi.ConstraintKindConcurrency:
		v.used = m.loadCell(&rc.usage, rc.usageKey)
		v.limit = int64(rc.limits.Limit)
		v.retryAt = pc.nowMS + constraintapi.ConcurrencyLimitRetryAfter.Milliseconds()
		v.has = true
		recompute(rc, v)
	case constraintapi.ConstraintKindSemaphore:
		v.used = m.loadCell(&rc.usage, rc.usageKey)
		v.limit = m.loadCell(&rc.capacity, rc.capacityKey)
		v.has = true
		recompute(rc, v)
	case constraintapi.ConstraintKindRateLimit, constraintapi.ConstraintKindThrottle:
		if pc.skipGCRA {
			*v = view{units: max(available, 1)}
			return
		}
		tat, present := m.gcra.load(rc.stateKey, pc.nowMS)
		res, _, _, _ := rc.gcraStep(pc, tat, present, 0)
		rc.gcraView(res, v)
	}
}

// commit takes q units from one constraint and returns how many fit.  v is
// left as the constraint reads after the take.
func (m *Manager) commit(pc passCtx, rc *resolvedConstraint, q int, v *view) int {
	switch rc.item.Kind {
	case constraintapi.ConstraintKindSemaphore, constraintapi.ConstraintKindConcurrency:
		for {
			if fit, after, ok := rc.usage.Load().take(v.limit, rc.weight, q); ok {
				v.used = after
				return fit
			}
			rc.usage.Store(m.sem(rc.usageKey))
		}
	case constraintapi.ConstraintKindRateLimit, constraintapi.ConstraintKindThrottle:
		if pc.skipGCRA {
			*v = view{units: 1}
			return q
		}
		return m.commitGCRA(pc, rc, q, v)
	}
	return 0
}

// commitGCRA advances the TAT by q units.  when the helper refuses, the
// refusal is one of two things.  if the TAT is in the past, pass one saw an
// inflated remaining and acquire.lua grants anyway without writing; that is
// kept.  otherwise another request moved the TAT between the passes, and the
// take is retried with what fits now, down to nothing.
func (m *Manager) commitGCRA(pc passCtx, rc *resolvedConstraint, q int, v *view) int {
	for {
		var res gcra.Result
		stored, didStore := m.gcra.update(rc.stateKey, pc.nowMS, m.gcraExpiry, func(tat float64, present bool) (float64, bool, int64) {
			var newTAT float64
			var ttl int64
			var store bool
			res, newTAT, ttl, store = rc.gcraStep(pc, tat, present, q)
			return newTAT, store, ttl
		})
		if didStore {
			v.tat = stored
			v.hasTAT = true
		}
		rc.gcraView(res, v)
		if !res.Limited {
			return q
		}
		fitNow := 0
		if res.Next > -res.EmissionInterval {
			fitNow = int(math.Floor(res.Next / res.EmissionInterval))
		}
		if fitNow >= q || fitNow <= 0 {
			if fitNow >= q {
				return q
			}
			return 0
		}
		q = fitNow
	}
}

// rollback gives units back to one constraint after a later constraint
// shrank the grant.
func (m *Manager) rollback(pc passCtx, rc *resolvedConstraint, units int, v *view) {
	if units <= 0 {
		return
	}
	switch rc.item.Kind {
	case constraintapi.ConstraintKindSemaphore, constraintapi.ConstraintKindConcurrency:
		w := rc.weight * int64(units)
		var applied int64
		v.used, applied = m.giveCell(&rc.usage, rc.usageKey, w)
		v.short += w - applied
	case constraintapi.ConstraintKindRateLimit, constraintapi.ConstraintKindThrottle:
		if pc.skipGCRA {
			return
		}
		m.rollbackGCRA(pc, rc, units, v)
	}
}

// rollbackGCRA moves the TAT back by units emission intervals.  exact when
// nothing else wrote in between, otherwise off by what the other writer did.
func (m *Manager) rollbackGCRA(pc passCtx, rc *resolvedConstraint, units int, v *view) {
	now := float64(pc.nowMS)
	perSecond := 1_000.0
	if rc.item.Kind == constraintapi.ConstraintKindRateLimit {
		now = float64(pc.nowNS)
		perSecond = 1_000_000_000
	}
	var after float64
	stored, didStore := m.gcra.update(rc.stateKey, pc.nowMS, m.gcraExpiry, func(tat float64, present bool) (float64, bool, int64) {
		if !present {
			after = now
			return 0, false, 0
		}
		emission := rc.period / float64(max(rc.limits.Limit, 1))
		after = tat - float64(units)*emission
		return after, true, int64(math.Max((after-now)/perSecond, 1))
	})
	if didStore {
		v.tat = stored
		v.hasTAT = true
	}
	res, _, _, _ := rc.gcraStep(pc, after, true, 0)
	rc.gcraView(res, v)
}

// loadCell reads a counter through its pointer, replacing the pointer when
// housekeeping dropped the counter.
func (m *Manager) loadCell(p *atomic.Pointer[semaphoreCell], key cellKey) int64 {
	for {
		if v, ok := p.Load().load(); ok {
			return v
		}
		p.Store(m.sem(key))
	}
}

// giveCell subtracts w from a counter through its pointer, replacing the
// pointer when housekeeping dropped the counter.  it returns the new value
// and how much it subtracted, which is less than w when the counter was
// clamped at zero.
func (m *Manager) giveCell(p *atomic.Pointer[semaphoreCell], key cellKey, w int64) (v int64, applied int64) {
	for {
		if v, applied, ok := p.Load().giveApplied(w); ok {
			return v, applied
		}
		p.Store(m.sem(key))
	}
}
