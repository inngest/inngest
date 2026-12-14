//go:build !invariants

package shard

// InvariantsEnabled reports whether build-tag invariant assertions are active.
const InvariantsEnabled = false

// AssertLSNOrder is a no-op when built without the invariants build tag.
func AssertLSNOrder(Watermarks) {}
