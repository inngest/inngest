package queue

// KeysPerFunctionBinLabels are the human-readable labels for the 16 log-scale
// histogram bins in TopKSnapshot.KeysPerFunctionBins.
var KeysPerFunctionBinLabels = [16]string{
	"1", "2", "3-4", "5-8", "9-16", "17-32", "33-64", "65-128",
	"129-256", "257-512", "513-1024", "1025-2048", "2049-4096",
	"4097-8192", "8193-16384", "16385+",
}

// TopKOptions configures Table.TelemetrySnapshot.
type TopKOptions struct {
	// TopN limits each returned Top-K list (defaults to 20, capped at 100;
	// bucket rankings default to 16 when TopN <= 0).
	TopN int
	// FilterAccount optionally restricts returned entries to Scope.L1 == FilterAccount.
	FilterAccount *[16]byte
	// FilterScope optionally restricts bucket rankings to pointers matching
	// FilterScope at FilterLevel (ScopeLevelL1..ScopeLevelL4). Zero means all.
	FilterScope *ScopePath
	FilterLevel uint8
	// IncludeLatency returns up to TopN scopes per level, starting at
	// FilterLevel.  the oldest eligible work ranks first.
	IncludeLatency bool
}

// BucketRankingEntry is one active queue bucket (pointer) in the live Top-K
// depth, cardinality, or burndown rankings.
type BucketRankingEntry struct {
	Pointer        PointerKey
	Depth          int64
	HotCount       int64
	L0Count        int64
	ColdCount      int64
	InProgCount    int64
	Parked         bool
	ParkWakeAtMS   int64
	NextAtMS       int64
	EstCardinality float64
	TopKeys        []TopKeyEntry
	TotalObserved  uint64
	MeanExecTimeMS float64
	CompletionRate float64
	EstBurndownSec float64
	BurndownKnown  bool
	BurndownSource string
}

// AccountTrafficEntry is one account (Scope.L1) in the rolling Top-K sketch.
type AccountTrafficEntry struct {
	AccountID      [16]byte
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// EnvTrafficEntry is one environment (Scope.L2) in the rolling Top-K sketch.
type EnvTrafficEntry struct {
	AccountID      [16]byte
	EnvID          [16]byte
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// FunctionTrafficEntry is one function/group (Scope.L4) in the rolling Top-K sketch.
type FunctionTrafficEntry struct {
	Scope          ScopePath
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// HotKeyEntry is one queue pointer/key bucket in the rolling Top-K sketch.
type HotKeyEntry struct {
	Pointer        PointerKey
	Enqueues       int64
	Claims         int64
	Acks           int64
	Scavenges      int64
	Parks          int64
	EstOps         int64
	EstOpsError    int64
	Samples        int64
	EstEnqueueRPS  float64
	EstClaimRPS    float64
	EstAckRPS      float64
	EstScavengeRPS float64
	EstParkRPS     float64
}

// ClientTrafficEntry is one ClientID in the rolling death/scavenge Top-K sketch.
type ClientTrafficEntry struct {
	ClientID          string
	ConfirmedDeaths   int64
	ProvisionalDeaths int64
	StaleTokenRejects int64
	EstOps            int64
	EstOpsError       int64
	Samples           int64
	EstDeathRPS       float64
	EstZombieRPS      float64
}

// LittlesLawMetrics captures live queue occupancy (L), rolling rates (λ, μ),
// observed wait/execution times (W), and derived Little's Law diagnostics for
// one Env (Scope.L2) or Function (Scope.L4).
type LittlesLawMetrics struct {
	Scope ScopePath

	// Exact live L:
	BacklogSize int64 // L_queue
	InProgCount int64 // L_wip
	TotalWIP    int64 // L_queue + L_wip

	// Additive rolling totals (preserved for exact cross-shard merge):
	EnqueueCount     int64
	ClaimCount       int64
	AckCount         int64
	ScavengeCount    int64
	SumSystemWaitMS  int64
	SumSojournWaitMS int64
	SumQueueWaitMS   int64
	SumExecTimeMS    int64

	// Rolling rates (per second):
	ArrivalRate    float64 // λ_in  = EnqueueCount / WindowSeconds
	DispatchRate   float64 // λ_claim = ClaimCount / WindowSeconds
	CompletionRate float64 // μ_ack = AckCount / WindowSeconds
	ScavengeRate   float64 // ScavengeCount / WindowSeconds

	// Observed mean wait/residence times (ms):
	MeanSystemWaitMS  float64
	MeanSojournWaitMS float64
	MeanQueueWaitMS   float64
	MeanExecTimeMS    float64

	// Derived Little's Law metrics:
	ImpliedQueueWaitSec      float64 // L_queue / λ_in
	ImpliedWIPTimeSec        float64 // L_wip / μ_ack
	ImpliedTotalResidenceSec float64 // (L_queue + L_wip) / λ_in
	EstDrainSec              float64 // L_queue / μ_ack
	SaturationRatio          float64 // λ_in / μ_ack
	LittlesLawDrift          float64 // TotalWIP - λ_in * ((MeanQueueWaitMS + MeanExecTimeMS)/1000)
}

// TopKSnapshot is a pure-DRAM, cross-shard mergeable telemetry snapshot
// mirroring pkg/constraintapi/memory/topk.go conventions without importing it.
type TopKSnapshot struct {
	WindowSeconds float64
	Latency       []ScopeLatency `json:"latency,omitempty"`
	// LatencyPartial reports missing observations after eviction, a size
	// limit or an incomplete response from a shard.
	LatencyPartial bool `json:"latency_partial,omitempty"`

	// Global rolling unique keys (HLL p=12 registers preserved for exact merge).
	HLLRegs           [HLLRegisters]uint8
	RollingUniqueKeys uint64

	// Live aggregate L:
	BacklogSize int64
	InProgCount int64
	TotalWIP    int64

	// 16-bin log-scale histograms (mergeable via bin-wise sum):
	BucketDepthBins      [16]int64
	KeysPerFunctionBins  [16]int64
	MaxFunctionKeys      int64
	SystemLatencyBinsMS  [16]int64
	SojournLatencyBinsMS [16]int64
	ExecDurationBinsMS   [16]int64

	// Space-Saving Top-K rankings:
	TopAccounts    []AccountTrafficEntry
	TopEnvs        []EnvTrafficEntry
	TopFunctions   []FunctionTrafficEntry
	TopHotKeys     []HotKeyEntry
	TopDeadClients []ClientTrafficEntry

	// Live per-bucket Top-K rankings:
	TopBucketsByDepth       []BucketRankingEntry
	TopBucketsByCardinality []BucketRankingEntry
	TopBucketsByBurndown    []BucketRankingEntry

	// Little's Law (L = λ · W) per Env (Scope.L2) and per Function (Scope.L4):
	EnvLittlesLaw      []LittlesLawMetrics
	FunctionLittlesLaw []LittlesLawMetrics
}
