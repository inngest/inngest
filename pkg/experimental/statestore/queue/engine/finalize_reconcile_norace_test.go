//go:build !race

package engine

// reconcileRaceEnabled is true in a -race build.  the race detector slows the
// code, so tests skip their timing checks there.
const reconcileRaceEnabled = false
