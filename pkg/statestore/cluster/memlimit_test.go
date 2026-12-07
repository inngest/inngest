package cluster

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMemLimitCgroupV2Parsing(t *testing.T) {
	t.Run("max_unlimited", func(t *testing.T) {
		v, ok := parseCgroupV2MemoryMax([]byte("max\n"))
		require.False(t, ok)
		require.Zero(t, v)
	})

	t.Run("valid_numeric", func(t *testing.T) {
		v, ok := parseCgroupV2MemoryMax([]byte("  4294967296\n"))
		require.True(t, ok)
		require.Equal(t, int64(4<<30), v)
	})

	t.Run("huge_sentinel_ignored", func(t *testing.T) {
		v, ok := parseCgroupV2MemoryMax([]byte("9223372036854771712\n"))
		require.False(t, ok)
		require.Zero(t, v)
	})

	t.Run("malformed_or_non_positive", func(t *testing.T) {
		for _, in := range []string{"", "   ", "0", "-1024", "not-a-number", "123abc"} {
			v, ok := parseCgroupV2MemoryMax([]byte(in))
			require.False(t, ok, "input=%q", in)
			require.Zero(t, v, "input=%q", in)
		}
	})
}

func TestMemLimitCgroupV1Parsing(t *testing.T) {
	t.Run("valid_numeric", func(t *testing.T) {
		v, ok := parseCgroupV1MemoryLimit([]byte("2147483648\n"))
		require.True(t, ok)
		require.Equal(t, int64(2<<30), v)
	})

	t.Run("huge_sentinel_ignored", func(t *testing.T) {
		// Linux cgroup v1 unlimited sentinel: ~PAGE_ALIGN(LLONG_MAX)
		v, ok := parseCgroupV1MemoryLimit([]byte("9223372036854771712\n"))
		require.False(t, ok)
		require.Zero(t, v)

		// Boundary at 1<<60 is also rejected as sentinel.
		v, ok = parseCgroupV1MemoryLimit([]byte("1152921504606846976\n"))
		require.False(t, ok)
		require.Zero(t, v)
	})

	t.Run("malformed_or_zero", func(t *testing.T) {
		for _, in := range []string{"", "0", "-1", "max", "abc"} {
			v, ok := parseCgroupV1MemoryLimit([]byte(in))
			require.False(t, ok, "input=%q", in)
			require.Zero(t, v, "input=%q", in)
		}
	})
}

func TestMemLimitProcMemInfoParsing(t *testing.T) {
	sample := []byte(`MemTotal:       16384000 kB
MemFree:         4096000 kB
MemAvailable:    8192000 kB
`)
	v, ok := parseProcMemInfoTotal(sample)
	require.True(t, ok)
	require.Equal(t, int64(16384000)*1024, v)

	t.Run("malformed_and_missing", func(t *testing.T) {
		for _, in := range []string{
			"",
			"MemFree: 1000 kB\n",
			"MemTotal:\n",
			"MemTotal: 0 kB\n",
			"MemTotal: -10 kB\n",
			"MemTotal: 100 bogus\n",
			"MemTotal: 999999999999999999999 kB\n",
		} {
			v, ok := parseProcMemInfoTotal([]byte(in))
			require.False(t, ok, "input=%q", in)
			require.Zero(t, v, "input=%q", in)
		}
	})
}

func TestMemLimitEffectiveClampingAndAutoBudget(t *testing.T) {
	// Cgroup v2 smaller than host RAM -> uses cgroup v2.
	require.Equal(t, int64(4<<30), effectiveMemoryLimit(16<<30, 4<<30, 8<<30))
	// Cgroup v2 larger than host RAM -> clamped to host RAM.
	require.Equal(t, int64(8<<30), effectiveMemoryLimit(8<<30, 32<<30, 0))
	// Cgroup v2 absent -> falls back to cgroup v1, clamped by host RAM.
	require.Equal(t, int64(2<<30), effectiveMemoryLimit(16<<30, 0, 2<<30))
	require.Equal(t, int64(4<<30), effectiveMemoryLimit(4<<30, 0, 16<<30))
	// Neither cgroup set -> falls back to host RAM.
	require.Equal(t, int64(16<<30), effectiveMemoryLimit(16<<30, 0, 0))
	// Host RAM unknown -> uses cgroup directly.
	require.Equal(t, int64(4<<30), effectiveMemoryLimit(0, 4<<30, 0))
	// All unknown -> 0.
	require.Equal(t, int64(0), effectiveMemoryLimit(0, 0, 0))

	// Auto budget math: 40% with MinAutoRunIndexBudgetBytes floor and no overflow.
	require.Equal(t, MinAutoRunIndexBudgetBytes, autoRunIndexBudgetForMemory(0))
	require.Equal(t, MinAutoRunIndexBudgetBytes, autoRunIndexBudgetForMemory(-1))
	require.Equal(t, MinAutoRunIndexBudgetBytes, autoRunIndexBudgetForMemory(100<<20)) // 40 MiB < 64 MiB floor
	require.Equal(t, int64(4*(1<<30)), autoRunIndexBudgetForMemory(10<<30))            // 40% of 10 GiB = 4 GiB
	require.Greater(t, autoRunIndexBudgetForMemory(math.MaxInt64), int64(0))

	// Live platform check on macOS/Linux.
	detected := DetectSystemMemoryBytes()
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		require.Greater(t, detected, int64(0))
	}
	autoBudget := DefaultAutoRunIndexBudgetBytes()
	require.GreaterOrEqual(t, autoBudget, MinAutoRunIndexBudgetBytes)
	if detected > 0 {
		require.Equal(t, autoRunIndexBudgetForMemory(detected), autoBudget)
	}
}

func TestDetectCgroupMemoryFromFS(t *testing.T) {
	writeFile := func(t *testing.T, path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	const hostRAM int64 = 64 << 30 // 64 GiB

	t.Run("v2_parent_slice_limit_with_leaf_max", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "0::/kubepods.slice/kubepods-burstable.slice/pod123.slice/container.scope\n")
		writeFile(t, filepath.Join(cgRoot, "memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/memory.max"), "32212254720\n")                         // 30 GiB
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/kubepods-burstable.slice/memory.max"), "8589934592\n") // 8 GiB
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/kubepods-burstable.slice/pod123.slice/memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, "kubepods.slice/kubepods-burstable.slice/pod123.slice/container.scope/memory.max"), "max\n")

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(8<<30), got)
	})

	t.Run("v2_nested_child_smaller_than_parent", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "0::/system.slice/app.service\n")
		writeFile(t, filepath.Join(cgRoot, "system.slice/memory.max"), "16106127360\n")            // 15 GiB
		writeFile(t, filepath.Join(cgRoot, "system.slice/app.service/memory.max"), "2147483648\n") // 2 GiB

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(2<<30), got)
	})

	t.Run("v1_hierarchical_memory_limit_smaller_than_limit_in_bytes", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "5:cpu,memory:/kubepods/pod1/c1\n")
		leaf := filepath.Join(cgRoot, "memory/kubepods/pod1/c1")
		writeFile(t, filepath.Join(leaf, "memory.limit_in_bytes"), "9223372036854771712\n") // unlimited sentinel
		writeFile(t, filepath.Join(leaf, "memory.stat"), "cache 100\nhierarchical_memory_limit 4294967296\nrss 50\n")

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(4<<30), got)
	})

	t.Run("v1_container_namespace_root_fallback", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		// Host path in /proc/self/cgroup does not exist under mounted /sys/fs/cgroup/memory;
		// walking up reaches /sys/fs/cgroup/memory/memory.limit_in_bytes.
		writeFile(t, procCgroup, "4:memory:/docker/abcdef123456\n")
		writeFile(t, filepath.Join(cgRoot, "memory/memory.limit_in_bytes"), "3221225472\n") // 3 GiB

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, int64(3<<30), got)
	})

	t.Run("all_unlimited_falls_back_to_host_ram", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(root, "proc_self_cgroup")
		cgRoot := filepath.Join(root, "cgroup")

		writeFile(t, procCgroup, "0::/user.slice\n")
		writeFile(t, filepath.Join(cgRoot, "memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, "user.slice/memory.max"), "max\n")

		got := detectCgroupMemoryFromFS(procCgroup, cgRoot, hostRAM)
		require.Equal(t, hostRAM, got)
	})
}
