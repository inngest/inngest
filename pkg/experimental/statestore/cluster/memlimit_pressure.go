package cluster

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type memoryPressure struct {
	limit, available, rss int64
	high, critical        bool
	complete, static      bool
}

func parseStatmRSS(data []byte, pageSize int64) (int64, bool) {
	fields := strings.Fields(string(data))
	if len(fields) < 2 || pageSize <= 0 {
		return 0, false
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages <= 0 || pages > math.MaxInt64/pageSize {
		return 0, false
	}
	return pages * pageSize, true
}

func parseCgroupMemoryStat(data []byte, key string) (int64, bool) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		fields := strings.Fields(string(rawLine))
		if len(fields) == 2 && fields[0] == key {
			v, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil || v < 0 {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}

// cgroupWithStat charges non-reclaimable working set (current - inactive file
// cache) so hot OS page cache from WAL/SST I/O does not look like critical
// memory pressure.  when memory.stat is missing, it falls back conservatively
// to raw current and marks the sample incomplete.
func (p *memoryPressure) cgroupWithStat(limit int64, currentPath string, statData []byte, statErr error, reclaimableKey string) {
	p.limit = minPositiveInt64(p.limit, limit)
	data, err := os.ReadFile(currentPath)
	current, parseErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || parseErr != nil || current < 0 {
		p.complete = false
		return
	}
	workingSet := current
	if statErr == nil {
		if reclaimable, ok := parseCgroupMemoryStat(statData, reclaimableKey); ok {
			workingSet = max(0, current-reclaimable)
		} else {
			p.complete = false
		}
	} else {
		p.complete = false
	}
	p.available = min(p.available, limit-workingSet)
	p.high = p.high || workingSet > percentOf(limit, 85)
	p.critical = p.critical || workingSet > percentOf(limit, 92)
}

func readMemoryPressure(total int64) memoryPressure {
	if runtime.GOOS != "linux" {
		return memoryPressure{limit: total, available: total, static: true}
	}
	return linuxMemoryPressure(total, "/proc", "/sys/fs/cgroup")
}

func linuxMemoryPressure(total int64, proc, root string) memoryPressure {
	info, _ := os.ReadFile(filepath.Join(proc, "meminfo"))
	host, _ := parseProcMemInfoTotal(info)
	available, ok := parseProcMemInfo(info, "MemAvailable:")
	p := memoryPressure{limit: minPositiveInt64(total, host), complete: ok && host > 0}
	p.available = p.limit
	if ok {
		p.available = min(p.available, available)
	}
	statm, _ := os.ReadFile(filepath.Join(proc, "self/statm"))
	p.rss, ok = parseStatmRSS(statm, int64(os.Getpagesize()))
	p.complete = p.complete && ok
	data, err := os.ReadFile(filepath.Join(proc, "self/cgroup"))
	v2, v1 := parseProcSelfCgroup(data)
	if err != nil || (v2 == "" && v1 == "") {
		p.complete = false
	}
	var v2Limit int64
	if v2 != "" {
		// probe v2 into a copy so hybrid cgroup v1+v2 hosts without a v2 memory
		// controller do not poison p.complete before falling back to v1.
		v2p := p
		v2Limit = cgroupV2Limits(root, v2, &v2p)
		if v2Limit > 0 || v1 == "" {
			p = v2p
		}
	}
	if v2Limit == 0 && v1 != "" {
		limit := detectCgroupV1LimitFromFS(root, v1, &p)
		p.limit = minPositiveInt64(p.limit, limit)
	}
	p.available = min(p.available, p.limit-p.rss)
	p.high = p.high || p.available < percentOf(p.limit, 5)
	p.critical = p.critical || p.available <= 0
	return p
}
