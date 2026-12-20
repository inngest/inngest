package point

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotTrust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filter")
	p := Initial(1024)
	p.Through = 3
	f := NewFilter(p.Capacity)
	member := Key{2, 4, 8}
	f.Add(member)
	f.Save(path, p)
	valid, err := os.ReadFile(path)
	check(err)
	later := p
	later.Through++
	if restored, through := Load(path, later); restored == nil || through != 3 || !restored.MayContain(member) {
		t.Fatal("valid checkpoint not recovered")
	}
	reject := func(p Position) {
		t.Helper()
		if restored, _ := Load(path, p); restored != nil || !restored.MayContain(member) {
			t.Fatal("untrusted filter answered a negative")
		}
	}
	for _, change := range []func(*Position){
		func(q *Position) { q.ID[0]++ }, func(q *Position) { q.Generation++ }, func(q *Position) { q.Through-- }, func(q *Position) { q.Capacity++ },
	} {
		q := p
		change(&q)
		reject(q)
	}
	for _, i := range []int{0, 30, 44, 50, len(valid) - 1} {
		valid[i] ^= 1
		Publish(path, valid)
		reject(p)
		valid[i] ^= 1
	}
	Publish(path, valid[:len(valid)-1])
	reject(p)
	Publish(path, valid, []byte{0})
	reject(p)
	check(os.Remove(path))
	reject(p)
}
