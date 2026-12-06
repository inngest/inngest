package cluster

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// MinAutoRunIndexBudgetBytes is the lower bound applied when auto-deriving
	// a node-wide RunIndex off-heap budget from detected system/cgroup memory
	// (or when memory detection is unavailable).
	MinAutoRunIndexBudgetBytes int64 = 64 << 20 // 64 MiB

	defaultAutoRunIndexBudgetPercent = 40

	// cgroupV1UnlimitedSentinel filters out the Linux cgroup v1 "no limit"
	// sentinel values (typically ~PAGE_ALIGN(LLONG_MAX) ≈ 9.2e18).
	cgroupV1UnlimitedSentinel int64 = 1 << 60
)

// DetectSystemMemoryBytes returns the effective RAM limit in bytes available to
// the current process (respecting Linux cgroup v2/v1 memory limits capped by
// host RAM, macOS hw.memsize, or 0 when unavailable).
func DetectSystemMemoryBytes() int64 {
	return detectSystemMemoryBytes()
}

// DefaultAutoRunIndexBudgetBytes returns 40% of DetectSystemMemoryBytes(),
// clamped to at least MinAutoRunIndexBudgetBytes (64 MiB).
func DefaultAutoRunIndexBudgetBytes() int64 {
	return autoRunIndexBudgetForMemory(DetectSystemMemoryBytes())
}

func autoRunIndexBudgetForMemory(memBytes int64) int64 {
	if memBytes <= 0 {
		return MinAutoRunIndexBudgetBytes
	}
	// Compute 40% without int64 multiplication overflow.
	budget := (memBytes/100)*defaultAutoRunIndexBudgetPercent +
		((memBytes%100)*defaultAutoRunIndexBudgetPercent)/100
	if budget < MinAutoRunIndexBudgetBytes {
		return MinAutoRunIndexBudgetBytes
	}
	return budget
}

// DefaultNodeReplByteBudgetBytes returns the memory-scaled node-wide sender
// replication byte budget: clamp(memBytes/16, 16 MiB, 512 MiB).
func DefaultNodeReplByteBudgetBytes() int64 {
	return replNodeByteBudgetForMemory(DetectSystemMemoryBytes())
}

func replNodeByteBudgetForMemory(memBytes int64) int64 {
	const (
		minBudget     int64 = 16 << 20
		maxBudget     int64 = 512 << 20
		fallbackBytes int64 = 128 << 20
	)
	if memBytes <= 0 {
		return fallbackBytes
	}
	return min(max(memBytes/16, minBudget), maxBudget)
}

// DefaultNodeReplOversizedSlots returns the bounded concurrency cap for
// oversized single-record replication batches: clamp(memBytes/32 MiB, 2, 16).
func DefaultNodeReplOversizedSlots() int {
	return replOversizedSlotsForMemory(DetectSystemMemoryBytes())
}

func replOversizedSlotsForMemory(memBytes int64) int {
	const (
		minSlots      = 2
		maxSlots      = 16
		fallbackSlots = 4
	)
	if memBytes <= 0 {
		return fallbackSlots
	}
	slots := memBytes / (32 << 20)
	if slots < minSlots {
		return minSlots
	}
	if slots > maxSlots {
		return maxSlots
	}
	return int(slots)
}

// DefaultNodeBulkRecvBudgetBytes returns the memory-scaled node-wide TCP bulk
// receive budget: clamp(memBytes/16, 64 MiB, 512 MiB).
func DefaultNodeBulkRecvBudgetBytes() int64 {
	return nodeBulkRecvBudgetForMemory(DetectSystemMemoryBytes())
}

func nodeBulkRecvBudgetForMemory(memBytes int64) int64 {
	const (
		minBudget     int64 = 64 << 20
		maxBudget     int64 = 512 << 20
		fallbackBytes int64 = 256 << 20
	)
	if memBytes <= 0 {
		return fallbackBytes
	}
	return min(max(memBytes/16, minBudget), maxBudget)
}

// DefaultPerPeerReplMaxInFlightBytes returns the memory-scaled per-peer
// in-flight replication byte cap: min(8 MiB, max(1 MiB, memBytes / (40 * max(1, totalShards)))).
func DefaultPerPeerReplMaxInFlightBytes(totalShards int) int {
	return perPeerReplMaxInFlightBytesForMemory(DetectSystemMemoryBytes(), totalShards)
}

func perPeerReplMaxInFlightBytesForMemory(memBytes int64, totalShards int) int {
	const (
		minPerPeer = 1 << 20
		maxPerPeer = 8 << 20
	)
	if memBytes <= 0 {
		return maxPerPeer
	}
	denom := int64(40 * max(1, totalShards))
	perPeer := memBytes / denom
	if perPeer < minPerPeer {
		return minPerPeer
	}
	if perPeer > maxPerPeer {
		return maxPerPeer
	}
	return int(perPeer)
}

// parseCgroupV2MemoryMax parses Linux cgroup v2 /sys/fs/cgroup/memory.max.
// It returns (0, false) for "max", empty, non-positive, huge (>= MaxInt64/2),
// or malformed values.
func parseCgroupV2MemoryMax(data []byte) (int64, bool) {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v >= math.MaxInt64/2 {
		return 0, false
	}
	return v, true
}

// parseCgroupV1MemoryLimit parses Linux cgroup v1
// /sys/fs/cgroup/memory/memory.limit_in_bytes, ignoring non-positive,
// malformed, or unlimited sentinel values (>= 1<<60).
func parseCgroupV1MemoryLimit(data []byte) (int64, bool) {
	s := strings.TrimSpace(string(data))
	if s == "" {
		return 0, false
	}
	u, err := strconv.ParseUint(s, 10, 64)
	if err != nil || u == 0 || u >= uint64(cgroupV1UnlimitedSentinel) {
		return 0, false
	}
	return int64(u), true
}

// parseProcMemInfoTotal extracts MemTotal in bytes from Linux /proc/meminfo.
func parseProcMemInfoTotal(data []byte) (int64, bool) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(rawLine))
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line[len("MemTotal:"):])
		if len(fields) == 0 {
			return 0, false
		}
		v, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || v <= 0 {
			return 0, false
		}
		mult := int64(1024) // /proc/meminfo MemTotal is in kB
		if len(fields) >= 2 {
			switch strings.ToLower(fields[1]) {
			case "b":
				mult = 1
			case "kb", "kib":
				mult = 1024
			case "mb", "mib":
				mult = 1024 * 1024
			case "gb", "gib":
				mult = 1024 * 1024 * 1024
			default:
				return 0, false
			}
		}
		if v > math.MaxInt64/mult {
			return 0, false
		}
		return v * mult, true
	}
	return 0, false
}

// effectiveMemoryLimit combines detected host RAM and cgroup v2/v1 limits:
// cgroup v2 takes precedence over cgroup v1, and any cgroup limit is capped by
// host RAM when host RAM is known and smaller.
func effectiveMemoryLimit(hostMem, cgroupV2, cgroupV1 int64) int64 {
	var cg int64
	if cgroupV2 > 0 {
		cg = cgroupV2
	} else if cgroupV1 > 0 {
		cg = cgroupV1
	}
	if cg > 0 {
		if hostMem > 0 && hostMem < cg {
			return hostMem
		}
		return cg
	}
	if hostMem > 0 {
		return hostMem
	}
	return 0
}

// parseProcSelfCgroup parses Linux /proc/self/cgroup lines (<id>:<controllers>:<path>)
// and extracts the cgroup v2 unified relative path (0::<path>) and/or the cgroup
// v1 memory controller relative path.
func parseProcSelfCgroup(data []byte) (v2Path, v1MemPath string) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(rawLine))
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		hierID, controllers, relPath := parts[0], parts[1], parts[2]
		if hierID == "0" && controllers == "" {
			v2Path = relPath
			continue
		}
		for _, ctrl := range strings.Split(controllers, ",") {
			if ctrl == "memory" {
				v1MemPath = relPath
				break
			}
		}
	}
	return v2Path, v1MemPath
}

// parseCgroupV1HierarchicalMemoryLimit extracts hierarchical_memory_limit from
// Linux cgroup v1 memory.stat, ignoring unlimited sentinels.
func parseCgroupV1HierarchicalMemoryLimit(data []byte) (int64, bool) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		fields := strings.Fields(string(rawLine))
		if len(fields) == 2 && fields[0] == "hierarchical_memory_limit" {
			return parseCgroupV1MemoryLimit([]byte(fields[1]))
		}
	}
	return 0, false
}

func minPositiveInt64(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if b < a {
		return b
	}
	return a
}

// joinCgroupRelPath joins root with a /proc/self/cgroup relative path while
// preventing any path traversal outside root.
func joinCgroupRelPath(root, relPath string) string {
	cleanRoot := filepath.Clean(root)
	if relPath == "" || relPath == "/" {
		return cleanRoot
	}
	cleaned := filepath.Clean("/" + relPath)
	if cleaned == "/" {
		return cleanRoot
	}
	return filepath.Join(cleanRoot, strings.TrimPrefix(cleaned, "/"))
}

// detectCgroupV2LimitFromFS walks from the process's cgroup v2 directory up
// through every ancestor to cgroupRoot, returning the minimum finite memory.max.
func detectCgroupV2LimitFromFS(cgroupRoot, v2RelPath string) int64 {
	root := filepath.Clean(cgroupRoot)
	cur := joinCgroupRelPath(root, v2RelPath)
	var limit int64
	for {
		if data, err := os.ReadFile(filepath.Join(cur, "memory.max")); err == nil {
			if v, ok := parseCgroupV2MemoryMax(data); ok {
				limit = minPositiveInt64(limit, v)
			}
		}
		if cur == root {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return limit
}

// detectCgroupV1LimitFromFS walks from the process's cgroup v1 memory directory
// up to cgroupRoot/memory, reading both memory.limit_in_bytes and
// memory.stat's hierarchical_memory_limit and returning the minimum valid limit.
func detectCgroupV1LimitFromFS(cgroupRoot, v1RelPath string) int64 {
	memRoot := filepath.Join(filepath.Clean(cgroupRoot), "memory")
	cur := joinCgroupRelPath(memRoot, v1RelPath)
	var limit int64
	for {
		if data, err := os.ReadFile(filepath.Join(cur, "memory.limit_in_bytes")); err == nil {
			if v, ok := parseCgroupV1MemoryLimit(data); ok {
				limit = minPositiveInt64(limit, v)
			}
		}
		if data, err := os.ReadFile(filepath.Join(cur, "memory.stat")); err == nil {
			if v, ok := parseCgroupV1HierarchicalMemoryLimit(data); ok {
				limit = minPositiveInt64(limit, v)
			}
		}
		if cur == memRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return limit
}

// detectCgroupMemoryFromFS resolves the effective memory limit for a Linux
// process using /proc/self/cgroup, cgroupRoot (/sys/fs/cgroup), and hostRAM.
func detectCgroupMemoryFromFS(procSelfCgroup, cgroupRoot string, hostRAM int64) int64 {
	var v2Path, v1MemPath string
	if data, err := os.ReadFile(procSelfCgroup); err == nil {
		v2Path, v1MemPath = parseProcSelfCgroup(data)
	}
	cgroupV2 := detectCgroupV2LimitFromFS(cgroupRoot, v2Path)
	var cgroupV1 int64
	if cgroupV2 == 0 {
		cgroupV1 = detectCgroupV1LimitFromFS(cgroupRoot, v1MemPath)
	}
	return effectiveMemoryLimit(hostRAM, cgroupV2, cgroupV1)
}
