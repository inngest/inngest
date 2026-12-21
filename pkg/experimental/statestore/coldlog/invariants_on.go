//go:build invariants

package coldlog

func assertInvariant(cond bool, msg string) {
	if !cond {
		panic("coldlog invariant violation: " + msg)
	}
}
