package queue

const (
	// EarliestDuePickInterval is the number of picks in a scheduling cycle.
	// the first pick takes the bucket with the earliest due work.
	//
	// this means that 1 in N picks use the earliest partitions/buckets first,
	// ensuring oldest buckets always get a fair chance of being scheduled.
	EarliestDuePickInterval = 4

	// DefaultReadySelectorTopN is the default limit on the number of L4 scopes
	// considered for a weighted pick.
	DefaultReadySelectorTopN = 64
	// DefaultReadySelectorScopeCap is the default per-L4-scope pointer weight
	// cap in ReadyHub's 2-level weighted-priority selector.
	DefaultReadySelectorScopeCap = 4
)
