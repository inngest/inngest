package queue

const (
	// HLLPrecision is p=12 (4096 registers, ~1.6% standard error).
	HLLPrecision = 12
	// HLLRegisters is 2^12 = 4096 registers per HLL sketch.
	HLLRegisters = 1 << HLLPrecision

	// TopKCapacity is the Space-Saving Top-K tracker capacity per active group.
	TopKCapacity = 64

	// DepthHistBins is the number of log-scale bucket depth histogram bins.
	DepthHistBins = 16
)
