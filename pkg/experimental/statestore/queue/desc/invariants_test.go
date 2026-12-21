//go:build invariants

package desc

import (
	"math"
	"testing"
)

func mustPanic(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s: expected invariant panic under -tags=invariants", name)
		}
	}()
	fn()
}

func TestCounterOverflowUnderflowPanicsUnderInvariants(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)
	h, _, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}

	mustPanic(t, "SubInProg underflow", func() { _, _ = s.SubInProg(h, 1) })
	mustPanic(t, "SubProvisional underflow", func() { _, _ = s.SubProvisional(h, 1) })
	mustPanic(t, "UnpinEvict underflow", func() { _, _ = s.UnpinEvict(h) })
	mustPanic(t, "SubL0 underflow", func() { _, _ = s.SubL0(h, 1) })

	if _, err := s.AddInProg(h, math.MaxUint32); err != nil {
		t.Fatal(err)
	}
	mustPanic(t, "AddInProg overflow", func() { _, _ = s.AddInProg(h, 1) })

	if _, err := s.AddProvisional(h, math.MaxUint16); err != nil {
		t.Fatal(err)
	}
	mustPanic(t, "AddProvisional overflow", func() { _, _ = s.AddProvisional(h, 1) })

	if _, err := s.AddL0(h, math.MaxUint32); err != nil {
		t.Fatal(err)
	}
	mustPanic(t, "AddL0 overflow", func() { _, _ = s.AddL0(h, 1) })

	d, ok := s.Resolve(h)
	if !ok {
		t.Fatal("Resolve failed")
	}
	d.evictPinCount = math.MaxUint32
	mustPanic(t, "PinEvict overflow", func() { _, _ = s.PinEvict(h) })
}
