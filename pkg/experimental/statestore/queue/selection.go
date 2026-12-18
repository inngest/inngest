package queue

const (
	// EarliestDuePickInterval sets the scheduling cycle length (4) in ReadyHub's
	// 25/75 selection policy: 1 in 4 picks selects the globally earliest-due
	// bucket, and the other 3 use weighted priority. Ensures low-priority
	// backlogs cannot starve indefinitely while keeping priority weights dominant.
	// Higher: stronger strict-priority adherence, at the cost of longer tail
	// sojourn latency for low-priority buckets under saturation.
	// Lower: faster draining of oldest work, at the cost of diluting priority
	// differentiation during bursts.
	EarliestDuePickInterval = 4

	// DefaultReadySelectorTopN is retained for configuration and API
	// compatibility (128). ReadyHub now indexes all due L4 scopes in a weight
	// Fenwick tree so weighted-priority picks sample the entire due set in
	// O(log G) without a TopN starvation cliff.
	DefaultReadySelectorTopN = 128

	// DefaultReadySelectorScopeCap caps how many ready pointers per L4 scope
	// contribute weight to ReadyHub's hierarchical weighted-priority selector (4).
	// Prevents a single L4 scope with thousands of key-queue buckets from
	// drowning out smaller scopes.
	// Higher: gives wide multi-bucket L4 scopes proportionally more dispatch
	// share, at the cost of unfairness toward single-bucket functions.
	// Lower: stricter per-scope fairness (1 = pure per-scope weight), at the cost
	// of slower draining for legitimately wide multi-key functions.
	DefaultReadySelectorScopeCap = 4

	// DefaultReadySelectorL1Cap caps how many child scopes per L1 tenant
	// contribute weight to ReadyHub's top-level weighted-priority selector (1).
	// Strict 1:1 per-tenant fairness prevents a tenant with thousands of active
	// functions from outweighing a single-function tenant at equal priority.
	// Multi-tenant systems MUST populate non-zero Scope.L1 IDs on PointerKeys and
	// pair this selector cap with a bounded ReadyHubOptions.MaxEntriesPerL1 so
	// admission isolation matches dispatch fairness.
	// Higher: gives multi-env/multi-function tenants proportionally more share,
	// at the cost of noisy-neighbor skew against smaller tenants.
	// Lower (1): strict equal share per tenant weighted only by priority.
	DefaultReadySelectorL1Cap = 1

	// DefaultReadySelectorL2Cap caps how many L3 apps per L2 environment
	// contribute weight inside an L1 tenant's subtree (1). Strict 1:1 per-env
	// fairness (Path A default: L1Cap=1, L2Cap=1, L3Cap=4, L4Cap=4) prevents
	// multi-app preview/branch environments from outweighing a single-app
	// production environment within the same account.
	DefaultReadySelectorL2Cap = 1

	// DefaultReadySelectorL3Cap caps how many L4 functions per L3 app
	// contribute weight inside an L2 environment's subtree (4).
	DefaultReadySelectorL3Cap = 4

	// Recommended L1 (account/tenant) billing-tier priority weights (paired with
	// DefaultReadySelectorL1Cap = 1 and strict per-tier priority resolution so
	// L4/L5 overrides never escalate an account's L1 share and low-priority
	// preview/backfill work never drags an account's L1 weight down).
	PriorityAccountFree       uint16 = DefaultScopePriority // 100
	PriorityAccountPro        uint16 = 500
	PriorityAccountEnterprise uint16 = 2000

	// Recommended L2 (environment) priority weights (paired with
	// DefaultReadySelectorL2Cap = 1 so production environments beat preview/branch
	// environments 10:1 within the same account without diluting L1 fairness).
	PriorityEnvProduction uint16 = 500
	PriorityEnvPreview    uint16 = 50
)

// SetAccountPriorityReq constructs an explicit L1 (account/tenant) priority
// request for billing-tier dispatch scheduling (e.g., PriorityAccountFree,
// PriorityAccountPro, PriorityAccountEnterprise).
func SetAccountPriorityReq(accountID [16]byte, priority uint16, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopeLevelL1,
		ScopeID:  accountID,
		Priority: priority,
		Version:  version,
		Explicit: true,
	}
}

// SetProductionEnvPriorityReq constructs an explicit L2 (environment) priority
// request assigning PriorityEnvProduction (500) so production environments
// receive 10:1 dispatch preference over preview environments within the same
// account without affecting cross-account L1 fairness.
func SetProductionEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopeLevelL2,
		ScopeID:  envID,
		Priority: PriorityEnvProduction,
		Version:  version,
		Explicit: true,
	}
}

// SetPreviewEnvPriorityReq constructs an explicit L2 (environment) priority
// request assigning PriorityEnvPreview (50) for preview or branch environments.
func SetPreviewEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopeLevelL2,
		ScopeID:  envID,
		Priority: PriorityEnvPreview,
		Version:  version,
		Explicit: true,
	}
}
