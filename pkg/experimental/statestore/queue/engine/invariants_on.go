//go:build invariants

package engine

import "github.com/inngest/inngest/pkg/experimental/statestore/sys"

const invariantsEnabled = true

func assertInvariant(cond bool, msg string) {
	if !cond {
		panic("queue/engine invariant violation: " + msg)
	}
}

func poisonFreeBytes(b []byte) {
	if len(b) > 0 {
		sys.PoisonFill(b)
	}
}
