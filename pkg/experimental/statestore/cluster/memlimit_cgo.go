//go:build cgo

package cluster

// pebbleUsesOffHeapCGO reports whether Pebble's shared block cache and
// memtables are allocated off the Go heap via C malloc when CGO is enabled.
const pebbleUsesOffHeapCGO = true
