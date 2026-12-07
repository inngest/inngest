//go:build !linux && !darwin

package cluster

func detectSystemMemoryBytes() int64 {
	return 0
}
