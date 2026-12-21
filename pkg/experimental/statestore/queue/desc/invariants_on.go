//go:build invariants

package desc

func assertInvariant(cond bool, msg string) {
	if !cond {
		panic("queue/desc invariant violation: " + msg)
	}
}
