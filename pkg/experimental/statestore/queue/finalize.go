package queue

import "bytes"

const (
	// FinalizeBucketID is the dedicated Pointer.BucketID for queue-generated
	// finalize jobs F.  it is separate from step/edge buckets so step
	// constraints, throttle, CancelPointer, and PauseScope never block F.
	FinalizeBucketID uint64 = 0xFFFFFFFFFFFFFFFF
)

var finalizeIDPrefix = [8]byte{'f', 'i', 'n', 'a', 'l', 'i', 'z', 'e'}

// FinalizePointer builds the dedicated finalize pointer for scope.
func FinalizePointer(scope ScopePath) PointerKey {
	return PointerKey{
		Scope:    scope,
		BucketID: FinalizeBucketID,
	}
}

// IsFinalizePointer reports whether ptr is a dedicated finalize pointer.
func IsFinalizePointer(ptr PointerKey) bool {
	return ptr.BucketID == FinalizeBucketID
}

// FinalizeItemIDBuf writes the finalize item ID to a fixed-size array.
func FinalizeItemIDBuf(groupID [16]byte) [24]byte {
	var buf [24]byte
	copy(buf[0:8], finalizeIDPrefix[:])
	copy(buf[8:24], groupID[:])
	return buf
}

// FinalizeItemID returns the deterministic ItemID bytes for the finalize job
// of groupID ("finalize" || groupID).
func FinalizeItemID(groupID [16]byte) []byte {
	buf := FinalizeItemIDBuf(groupID)
	out := make([]byte, len(buf))
	copy(out, buf[:])
	return out
}

// FinalizeItemKey returns the deterministic 128-bit ItemKey for the finalize
// job of groupID without heap allocation.
func FinalizeItemKey(groupID [16]byte) ItemKey {
	buf := FinalizeItemIDBuf(groupID)
	return HashItemID(buf[:])
}

// IsFinalizeItemKey reports whether itemKey is the finalize job key for groupID.
func IsFinalizeItemKey(groupID [16]byte, itemKey ItemKey) bool {
	return itemKey == FinalizeItemKey(groupID)
}

// HashSingletonKey computes the deterministic 128-bit hash of an opaque
// singleton key string using the same 128-bit xxh3 scheme as HashItemID.
func HashSingletonKey(key string) [16]byte {
	return HashItemID([]byte(key))
}

// InspectRunResp reports the exact WAL-tracked state of a run.
type InspectRunResp struct {
	NormalJobs   uint32
	Finalizing   bool
	Tracked      bool
	HasSingleton bool
}

// IsFinalizeItemID reports whether itemID has the form of a finalize job ID,
// "finalize" followed by 16 bytes.  a customer job with this ID would share
// its ItemKey with the F of a run and be skipped by cancels as if it were F.
func IsFinalizeItemID(itemID []byte) bool {
	return len(itemID) == len(finalizeIDPrefix)+16 && bytes.Equal(itemID[:len(finalizeIDPrefix)], finalizeIDPrefix[:])
}

// FinalizeGroupIDFromItemID extracts the 16-byte GroupID from a finalize job
// ItemID ("finalize" || groupID).
func FinalizeGroupIDFromItemID(itemID []byte) ([16]byte, bool) {
	if !IsFinalizeItemID(itemID) {
		return [16]byte{}, false
	}
	var gid [16]byte
	copy(gid[:], itemID[len(finalizeIDPrefix):])
	return gid, true
}
