//go:build !cgo

package cluster

// pebbleUsesOffHeapCGO reports whether Pebble's shared block cache and
// memtables are allocated off the Go heap. Without CGO, Pebble allocates its
// cache buffers on the Go heap, so they must be accounted against Go heap
// reservations rather than subtracted from GOMEMLIMIT.
const pebbleUsesOffHeapCGO = false
