package queue

// BlockType identifies the 4 MiB block format written to Page 0 (write-once).
type BlockType uint8

// ColdLocHint records the physical block location and epoch of a spilled
// ColdItem as an optional fast-read hint for ColdIndex and ReadItemAt without
// ever reading a recycled block belonging to another pointer.
type ColdLocHint struct {
	BlockID    uint32
	BlockEpoch uint64
	SlotOrPage uint16
	BlockType  BlockType
	Valid      bool
}
