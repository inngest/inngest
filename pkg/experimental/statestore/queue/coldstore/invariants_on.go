//go:build invariants

package coldstore

func assertInvariant(cond bool, msg string) {
	if !cond {
		panic("queue/coldstore invariant violation: " + msg)
	}
}
