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
	// contribute weight inside an L1 tenant's subtree (4). Set to 1 in
	// ReadyHubOptions.L2ScopeCap if accounts commonly run many multi-app preview
	// environments alongside a single-app production environment.
	DefaultReadySelectorL2Cap = 4

	// DefaultReadySelectorL3Cap caps how many L4 functions per L3 app
	// contribute weight inside an L2 environment's subtree (4).
	DefaultReadySelectorL3Cap = 4
)
