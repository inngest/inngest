//go:build !invariants

package desc

import (
	"errors"
	"math"
	"testing"
)

func TestCounterOverflowUnderflowSaturatesInRelease(t *testing.T) {
	s := NewStore()
	seq := NewQueueIDSeq(0)
	h, d, err := s.Create(makeTestPtr(1, 1, 1, 1, 1), seq.Next(0))
	if err != nil {
		t.Fatal(err)
	}

	if v, err := s.SubInProg(h, 1); !errors.Is(err, ErrCounterUnderflow) || v != 0 || d.InProgCount() != 0 {
		t.Fatalf("SubInProg underflow: v=%d err=%v", v, err)
	}
	if v, err := s.AddInProg(h, math.MaxUint32); err != nil || v != math.MaxUint32 {
		t.Fatalf("AddInProg max: v=%d err=%v", v, err)
	}
	if v, err := s.AddInProg(h, 5); !errors.Is(err, ErrCounterOverflow) || v != math.MaxUint32 {
		t.Fatalf("AddInProg overflow: v=%d err=%v", v, err)
	}
	if _, err := s.SubInProg(h, math.MaxUint32); err != nil {
		t.Fatal(err)
	}

	if v, err := s.SubProvisional(h, 1); !errors.Is(err, ErrCounterUnderflow) || v != 0 {
		t.Fatalf("SubProvisional underflow: v=%d err=%v", v, err)
	}
	if v, err := s.AddProvisional(h, math.MaxUint16); err != nil || v != math.MaxUint16 {
		t.Fatalf("AddProvisional max: v=%d err=%v", v, err)
	}
	if v, err := s.AddProvisional(h, 1); !errors.Is(err, ErrCounterOverflow) || v != math.MaxUint16 {
		t.Fatalf("AddProvisional overflow: v=%d err=%v", v, err)
	}
	if _, err := s.SubProvisional(h, math.MaxUint16); err != nil {
		t.Fatal(err)
	}

	if v, err := s.UnpinEvict(h); !errors.Is(err, ErrCounterUnderflow) || v != 0 {
		t.Fatalf("UnpinEvict underflow: v=%d err=%v", v, err)
	}
	d.evictPinCount = math.MaxUint32
	if v, err := s.PinEvict(h); !errors.Is(err, ErrCounterOverflow) || v != math.MaxUint32 {
		t.Fatalf("PinEvict overflow: v=%d err=%v", v, err)
	}
	d.evictPinCount = 0

	if v, err := s.SubL0(h, 1); !errors.Is(err, ErrCounterUnderflow) || v != 0 {
		t.Fatalf("SubL0 underflow: v=%d err=%v", v, err)
	}
	if v, err := s.AddL0(h, math.MaxUint32); err != nil || v != math.MaxUint32 {
		t.Fatalf("AddL0 max: v=%d err=%v", v, err)
	}
	if v, err := s.AddL0(h, 1); !errors.Is(err, ErrCounterOverflow) || v != math.MaxUint32 {
		t.Fatalf("AddL0 overflow: v=%d err=%v", v, err)
	}
}
