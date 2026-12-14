//go:build invariants

package shard

// InvariantsEnabled reports whether build-tag invariant assertions are active.
const InvariantsEnabled = true

// AssertLSNOrder panics when w violates any LSN ordering invariant.
func AssertLSNOrder(w Watermarks) {
	if err := w.CheckLSNOrder(); err != nil {
		panic(err)
	}
}
