package lockrank

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"sync"
	"testing"
)

// TestLockUnlock runs in both builds.  it locks in rank order, so it passes
// with the tag too.
func TestLockUnlock(t *testing.T) {
	var mu Mutex[RuntimeApply]
	var rw RWMutex[RuntimeStage]
	var _ sync.Locker = &mu

	mu.Lock()
	if mu.TryLock() {
		t.Fatal("TryLock got a locked Mutex")
	}
	rw.RLock()
	rw.RUnlock() //nolint:staticcheck // intentional lock-order check
	rw.Lock()
	rw.Unlock() //nolint:staticcheck // intentional lock-order check
	mu.Unlock()

	if !mu.TryLock() {
		t.Fatal("TryLock did not get an unlocked Mutex")
	}
	mu.Unlock()
}

// TestRanksAreInOrder reads ranks.go and checks that the array lengths are
// 1, 2, 3 and so on in declaration order.  without it, a rank added in the
// wrong place gives a file order that is not the order the checker uses.
func TestRanksAreInOrder(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "ranks.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := 1
	ast.Inspect(f, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		arr, ok := ts.Type.(*ast.ArrayType)
		if !ok {
			t.Errorf("%s is not an array type", ts.Name.Name)
			return false
		}
		lit, ok := arr.Len.(*ast.BasicLit)
		if !ok {
			t.Errorf("%s has no literal length", ts.Name.Name)
			return false
		}
		if got, _ := strconv.Atoi(lit.Value); got != want {
			t.Errorf("%s has length %s, want %d", ts.Name.Name, lit.Value, want)
		}
		want++
		return false
	})
	if want == 1 {
		t.Fatal("ranks.go declares no rank")
	}
}
