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
	// contribute weight to ReadyHub's 2-level weighted-priority selector (4).
	// Prevents a single L4 scope with thousands of key-queue buckets from
	// drowning out smaller scopes.
	// Higher: gives wide multi-bucket L4 scopes proportionally more dispatch
	// share, at the cost of unfairness toward single-bucket tenants.
	// Lower: stricter per-scope fairness (1 = pure per-scope weight), at the cost
	// of slower draining for legitimately wide multi-key functions.
	DefaultReadySelectorScopeCap = 4
)
