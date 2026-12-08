//go:build !unix

package engine

// mmapAnon allocates a zeroed buffer of size bytes on non-Unix platforms.
func mmapAnon(size int) ([]byte, error) {
	return make([]byte, size), nil
}

// munmapAnon is a no-op for heap-backed buffers on non-Unix platforms.
func munmapAnon(b []byte) error {
	return nil
}
