//go:build invariants

package queuev2

import "github.com/inngest/inngest/pkg/experimental/statestore/sys"

const invariantsEnabled = true

func assertInvariant(cond bool, msg string) {
	if !cond {
		panic("queue/v2 invariant violation: " + msg)
	}
}

func poisonFreeBytes(b []byte) {
	if len(b) > 0 {
		sys.PoisonFill(b)
	}
}
