//go:build !unix

package cluster

func diskSpaceForPath(_ string) (freeBytes, totalBytes uint64) {
	return 0, 0
}
