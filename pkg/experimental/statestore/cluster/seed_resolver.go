package cluster

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	defaultSeedResolveTTL    = 30 * time.Second
	defaultSeedLookupTimeout = 2 * time.Second
	minSeedFailureCooldown   = 500 * time.Millisecond
	maxSeedFailureCooldown   = 5 * time.Second
)

type seedKind uint8

const (
	seedKindStatic seedKind = iota
	seedKindHost
	seedKindSRV
)

type classifiedSeed struct {
	raw  string
	kind seedKind
}

// isInMemoryTransport reports whether tr is an in-memory test/simulation
// transport that should not hit real OS DNS for logical host:port seeds when
// no explicit DNSResolver is configured.
func isInMemoryTransport(tr RPCTransport) bool {
	switch tr.(type) {
	case *MemTransport, *memTransportClient:
		return true
	default:
		return false
	}
}

// seedResolver resolves static, DNS A/AAAA, and DNS SRV seed specifications
// with TTL caching, lookup serialization/coalescing, failure cooldowns, and
// last-known-good retention on transient DNS errors. Static IP host:port
// entries and logical test/sim seed addresses bypass DNS completely.
type seedResolver struct {
	seeds         []classifiedSeed
	staticAddrs   []string
	hasDynamic    bool
	resolver      clusternet.DNSResolver
	ttl           time.Duration
	lookupTimeout time.Duration
	clock         sys.Clock

	// lookupSem serializes DNS lookups so concurrent callers coalesce instead
	// of stampeding DNS while still respecting caller context cancellation.
	lookupSem chan struct{}

	mu             sync.RWMutex
	cached         []string
	perSeedGood    [][]string
	resolveGen     uint64
	hasResolved    bool
	lastResolvedAt time.Duration
	hasRetryAfter  bool
	nextRetryAt    time.Duration
}

func newSeedResolver(
	seeds []string,
	resolver clusternet.DNSResolver,
	ttl time.Duration,
	clock sys.Clock,
	skipHostDNS bool,
) *seedResolver {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if ttl <= 0 {
		ttl = defaultSeedResolveTTL
	}
	if clock == nil {
		clock = sys.NewRealClock()
	}

	classified := make([]classifiedSeed, 0, len(seeds))
	seenRaw := make(map[string]bool, len(seeds))
	staticAddrs := make([]string, 0, len(seeds))
	hasDynamic := false

	for _, raw := range seeds {
		s := strings.TrimSpace(raw)
		if s == "" || seenRaw[s] {
			continue
		}
		seenRaw[s] = true
		kind := classifySeed(s)
		if skipHostDNS && kind == seedKindHost {
			kind = seedKindStatic
		}
		classified = append(classified, classifiedSeed{raw: s, kind: kind})
		if kind == seedKindStatic {
			staticAddrs = append(staticAddrs, s)
		} else {
			hasDynamic = true
		}
	}

	sr := &seedResolver{
		seeds:         classified,
		staticAddrs:   staticAddrs,
		hasDynamic:    hasDynamic,
		resolver:      resolver,
		ttl:           ttl,
		lookupTimeout: defaultSeedLookupTimeout,
		clock:         clock,
	}
	if hasDynamic {
		sr.lookupSem = make(chan struct{}, 1)
		sr.perSeedGood = make([][]string, len(classified))
	}
	return sr
}

func classifySeed(seed string) seedKind {
	if isSRVSeed(seed) {
		return seedKindSRV
	}
	if host, port, err := net.SplitHostPort(seed); err == nil && host != "" && port != "" {
		if _, parseErr := netip.ParseAddr(host); parseErr == nil {
			return seedKindStatic
		}
		return seedKindHost
	}
	// Logical test/simulation seed address (e.g. "seed" without port).
	return seedKindStatic
}

func isSRVSeed(seed string) bool {
	return strings.HasPrefix(seed, "srv://") ||
		strings.HasPrefix(seed, "srv+") ||
		(strings.HasPrefix(seed, "_") && !strings.Contains(seed, ":"))
}

// hasSeeds reports whether at least one non-empty seed was configured.
func (r *seedResolver) hasSeeds() bool {
	return r != nil && len(r.seeds) > 0
}

// hasDynamicSeeds reports whether any configured seed requires DNS resolution
// (SRV or hostname A/AAAA).
func (r *seedResolver) hasDynamicSeeds() bool {
	return r != nil && r.hasDynamic
}

// cachedSeeds returns the currently cached seed addresses without performing
// any DNS lookup. Callers with known live voters use this on hot paths to avoid
// blocking on DNS during outages.
func (r *seedResolver) cachedSeeds() []string {
	if r == nil || len(r.seeds) == 0 {
		return nil
	}
	if !r.hasDynamic {
		return slices.Clone(r.staticAddrs)
	}
	r.mu.RLock()
	out := slices.Clone(r.cached)
	r.mu.RUnlock()
	return out
}

// isExpired reports whether a dynamic seed resolver's cached entries are past
// their TTL or retry cooldown (or have never been resolved).
func (r *seedResolver) isExpired() bool {
	if r == nil || !r.hasDynamic {
		return false
	}
	r.mu.RLock()
	fresh := r.cacheFreshLocked(r.clock.MonoNow())
	r.mu.RUnlock()
	return !fresh
}

func (r *seedResolver) failureCooldown() time.Duration {
	d := min(r.ttl/6, maxSeedFailureCooldown)
	if d < minSeedFailureCooldown {
		d = minSeedFailureCooldown
	}
	if d > r.ttl {
		d = r.ttl
	}
	return d
}

func (r *seedResolver) cacheFreshLocked(now time.Duration) bool {
	if r.hasRetryAfter {
		return len(r.cached) > 0 && now < r.nextRetryAt
	}
	return r.hasResolved && now-r.lastResolvedAt < r.ttl
}

// resolve returns the current deduplicated list of seed addresses. When force
// is false and cached entries are within TTL (or failure cooldown), cached
// addresses are returned without hitting DNS. Concurrent callers (including
// concurrent force=true callers) coalesce onto a single in-flight lookup. On
// transient DNS failures, previously resolved addresses are retained rather
// than wiped to empty.
func (r *seedResolver) resolve(ctx context.Context, force bool) []string {
	if r == nil || len(r.seeds) == 0 {
		return nil
	}
	if !r.hasDynamic {
		return slices.Clone(r.staticAddrs)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.RLock()
	genBefore := r.resolveGen
	if !force && r.cacheFreshLocked(r.clock.MonoNow()) {
		out := slices.Clone(r.cached)
		r.mu.RUnlock()
		return out
	}
	r.mu.RUnlock()

	select {
	case r.lookupSem <- struct{}{}:
		defer func() { <-r.lookupSem }()
	case <-ctx.Done():
		return r.cachedOrFallback()
	}

	// Re-check generation and freshness after acquiring lookupSem so concurrent
	// callers (including concurrent force=true callers) coalesce onto the
	// in-flight lookup that just completed.
	r.mu.RLock()
	if r.resolveGen > genBefore || (!force && r.cacheFreshLocked(r.clock.MonoNow())) {
		out := slices.Clone(r.cached)
		r.mu.RUnlock()
		return out
	}
	prevGood := make([][]string, len(r.perSeedGood))
	for i, g := range r.perSeedGood {
		if len(g) > 0 {
			prevGood[i] = slices.Clone(g)
		}
	}
	r.mu.RUnlock()

	if ctx.Err() != nil {
		return r.cachedOrFallback()
	}

	out := make([]string, 0, len(r.seeds)*2)
	addUnique := func(addr string) {
		if addr != "" && !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}

	nextGood := make([][]string, len(r.seeds))
	var (
		srvFailed             bool
		hostFailed            bool
		retainedGoodOnFailure bool
	)

	for i, s := range r.seeds {
		switch s.kind {
		case seedKindStatic:
			addUnique(s.raw)
		case seedKindSRV:
			seedCtx, seedCancel := withClockTimeout(ctx, r.clock, r.lookupTimeout)
			found, err := clusternet.ResolveSeed(seedCtx, r.resolver, s.raw)
			seedCancel()
			if err == nil && len(found) > 0 {
				nextGood[i] = slices.Clone(found)
				for _, a := range found {
					addUnique(a)
				}
			} else {
				srvFailed = true
				if len(prevGood[i]) > 0 {
					nextGood[i] = prevGood[i]
					retainedGoodOnFailure = true
					for _, a := range prevGood[i] {
						addUnique(a)
					}
				}
			}
		case seedKindHost:
			seedCtx, seedCancel := withClockTimeout(ctx, r.clock, r.lookupTimeout)
			found, err := clusternet.ResolveSeed(seedCtx, r.resolver, s.raw)
			seedCancel()
			if err == nil && len(found) > 0 {
				nextGood[i] = slices.Clone(found)
				for _, a := range found {
					addUnique(a)
				}
			} else {
				hostFailed = true
				if len(prevGood[i]) > 0 {
					nextGood[i] = prevGood[i]
					retainedGoodOnFailure = true
					for _, a := range prevGood[i] {
						addUnique(a)
					}
				} else {
					// Fall back to raw host:port so transient DNS errors or
					// in-memory test hostnames still attempt transport delivery.
					addUnique(s.raw)
				}
			}
		}
	}

	now := r.clock.MonoNow()
	anyFailure := srvFailed || hostFailed || retainedGoodOnFailure

	r.mu.Lock()
	defer r.mu.Unlock()

	r.resolveGen++
	for i, g := range nextGood {
		if len(g) > 0 {
			r.perSeedGood[i] = g
		}
	}
	if len(out) > 0 {
		r.cached = out
		if !anyFailure {
			r.hasResolved = true
			r.lastResolvedAt = now
			r.hasRetryAfter = false
		} else {
			r.hasRetryAfter = true
			r.nextRetryAt = now + r.failureCooldown()
		}
		return slices.Clone(r.cached)
	}
	// Transient failure yielded no addresses: retain last known good cache.
	if len(r.cached) > 0 {
		r.hasRetryAfter = true
		r.nextRetryAt = now + r.failureCooldown()
	}
	return slices.Clone(r.cached)
}

func (r *seedResolver) cachedOrFallback() []string {
	r.mu.RLock()
	cached := slices.Clone(r.cached)
	r.mu.RUnlock()
	if len(cached) > 0 {
		return cached
	}
	out := make([]string, 0, len(r.seeds))
	for _, s := range r.seeds {
		if s.kind != seedKindSRV && !slices.Contains(out, s.raw) {
			out = append(out, s.raw)
		}
	}
	return out
}
