package coldlog

import (
	"bytes"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func newVolume(t *testing.T, root string) *volume {
	t.Helper()
	v := &volume{root: root, files: make(map[[16]byte]*stream)}
	t.Cleanup(func() {
		for _, s := range v.files {
			require.NoError(t, s.f.Close())
		}
	})
	return v
}

func TestReferences(t *testing.T) {
	root := t.TempDir()
	v := newVolume(t, root)
	ptr, key := [16]byte{1}, [16]byte{2}
	var refs [][]byte
	for i := range 109 {
		body := bytes.Repeat([]byte{byte(i)}, payloadSize)
		ref, err := v.put(ptr, key, body)
		require.NoError(t, err)
		refs = append(refs, ref)
		read, err := v.readRef(ptr, key, ref)
		require.NoError(t, err)
		require.Equal(t, body, read)
	}
	require.NoError(t, v.sync())
	reopened := newVolume(t, root)
	for i, ref := range refs {
		read, err := reopened.readRef(ptr, key, ref)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{byte(i)}, payloadSize), read)
	}
	require.Equal(t, uint64(3), reopened.reads.Load())
	require.Equal(t, v.written.Load(), reopened.read.Load())
	_, err := reopened.readRef(ptr, [16]byte{3}, refs[0])
	require.Error(t, err)
	_, err = reopened.readRef([16]byte{4}, key, refs[0])
	require.Error(t, err)
	refs[2][13] ^= 1
	_, err = reopened.readRef(ptr, key, refs[2])
	require.Error(t, err)
	require.NoError(t, reopened.files[ptr].f.Truncate(100))
	_, err = newVolume(t, root).readRef(ptr, key, refs[0])
	require.Error(t, err)
}

func TestConcurrentApplyAndDelivery(t *testing.T) {
	v := newVolume(t, t.TempDir())
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			p, k := [16]byte{byte(i % 4)}, [16]byte{byte(i)}
			for j := range 16 {
				payload := bytes.Repeat([]byte{byte(j)}, payloadSize)
				r, err := v.put(p, k, payload)
				if err != nil {
					t.Error(err)
					return
				}
				data, err := v.readRef(p, k, r)
				if err != nil || !bytes.Equal(data, payload) {
					t.Errorf("delivery %d item %d failed %v", i, j, err)
					return
				}
			}
		})
	}
	wg.Wait()
	require.Equal(t, uint64(512), v.deliveries.Load())
}

func TestScatteredReads(t *testing.T) {
	ptr, key := [16]byte{3}, [16]byte{4}
	for _, exact := range []bool{false, true} {
		v := newVolume(t, t.TempDir())
		v.exact = exact
		var refs [][]byte
		for i := range 104 {
			ref, err := v.put(ptr, key, bytes.Repeat([]byte{byte(i)}, payloadSize))
			require.NoError(t, err)
			refs = append(refs, ref)
		}
		for i := range 104 {
			index := i/2 + 52*(i%2)
			data, err := v.readRef(ptr, key, refs[index])
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{byte(index)}, payloadSize), data)
		}
		require.Equal(t, uint64(104), v.reads.Load())
		want := uint64(104 * blockSize)
		if exact {
			want = 104 * payloadSize
		}
		require.Equal(t, want, v.read.Load())
		refs[0][4] = 1
		_, err := v.readRef(ptr, key, refs[0])
		require.Error(t, err)
	}
}
