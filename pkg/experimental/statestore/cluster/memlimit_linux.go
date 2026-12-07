//go:build linux

package cluster

import (
	"math"
	"os"

	"golang.org/x/sys/unix"
)

func detectHostMemoryBytes() int64 {
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		if total, ok := parseProcMemInfoTotal(data); ok {
			return total
		}
	}
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err == nil && info.Totalram > 0 {
		unit := uint64(info.Unit)
		if unit == 0 {
			unit = 1
		}
		totalRam := uint64(info.Totalram)
		if totalRam > math.MaxInt64/unit {
			return math.MaxInt64
		}
		return int64(totalRam * unit)
	}
	return 0
}

func detectSystemMemoryBytes() int64 {
	hostMem := detectHostMemoryBytes()
	return detectCgroupMemoryFromFS("/proc/self/cgroup", "/sys/fs/cgroup", hostMem)
}
