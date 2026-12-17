//go:build !lockrank

package lockrank

import "sync"

// Enabled is true in a build with the tag lockrank.  a test that counts
// allocations skips itself when it is true.
const Enabled = false

// Mutex is a sync.Mutex of rank R.  R is one of the types in ranks.go.
type Mutex[R any] struct {
	sync.Mutex
}

// RWMutex is a sync.RWMutex of rank R.  R is one of the types in ranks.go.
type RWMutex[R any] struct {
	sync.RWMutex
}

func acquire[R any](any, bool) {}
func release(any)              {}
