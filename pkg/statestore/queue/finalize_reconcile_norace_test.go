//go:build !race

package queue

// reconcileRaceEnabled is true in a -race build, where timing checks do not
// hold.
const reconcileRaceEnabled = false
