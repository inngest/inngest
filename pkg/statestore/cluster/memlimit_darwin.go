//go:build darwin

package cluster

import (
	"math"

	"golang.org/x/sys/unix"
)

func detectSystemMemoryBytes() int64 {
	v, err := unix.SysctlUint64("hw.memsize")
	if err != nil || v == 0 {
		return 0
	}
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
