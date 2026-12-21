package coldstore

import (
	"context"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

type recoveryTotals struct {
	exact, minExact, lastExact          uint64
	eligible, minEligible, lastEligible uint64
	hasElig                             bool
}

// freeze checkpoints the cold index before it prohibits writes.
// opening the frozen checkpoint must preserve that cut.
func (s *Store) frozenAtOpen() bool {
	switch b := s.index.(type) {
	case *pebbleBackend:
		return b.h.Meta().State == pebblepool.StateFrozen
	case *memBackend:
		return b.h.Meta().State == pebblepool.StateFrozen
	}
	return s.cfg.Pebble != nil && s.cfg.Pebble.Meta().State == pebblepool.StateFrozen ||
		s.cfg.Mem != nil && s.cfg.Mem.Meta().State == pebblepool.StateFrozen
}

// recoverEligibility runs before the store accepts writes. An SST can
// commit order and exact keys before a concurrent delete's eligibility
// count is repaired, or leave stale bounds or phantom eligibility keys.
func (s *Store) recoverEligibility(totals map[eligKey]recoveryTotals) error {
	low, up := familyBounds(FamilyEligibility)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		atMS, qid, err := DecodeEligibilityKey(k)
		if err != nil {
			return err
		}
		count, lo, hi, err := DecodeEligibilityVal(v)
		if err != nil {
			return err
		}
		ek := eligKey{atMS: atMS, queueID: qid}
		t := totals[ek]
		t.hasElig = true
		t.eligible = uint64(count)
		t.minEligible = lo
		t.lastEligible = hi
		totals[ek] = t
		return nil
	}); err != nil {
		return err
	}
	if len(totals) == 0 {
		return nil
	}

	ctx := context.Background()
	const batchSize = 256
	var repairs []eligKey
	var repaired bool
	for ek, t := range totals {
		if t.hasElig && t.exact > 0 && t.exact == t.eligible && t.lastExact == t.lastEligible && t.minExact == t.minEligible {
			continue
		}
		var cnt uint32
		var minSeq, maxSeq uint64
		oLow, oUp := orderQueueAtMSBounds(ek.queueID, ek.atMS)
		if err := s.scanRange(oLow, oUp, func(_, v []byte) error {
			order, err := DecodeOrderVal(v)
			if err != nil {
				return err
			}
			if cnt == math.MaxUint32 {
				return ErrCorruptIndex
			}
			cnt++
			if minSeq == 0 || (order.EnqueueSeq > 0 && order.EnqueueSeq < minSeq) {
				minSeq = order.EnqueueSeq
			}
			maxSeq = max(maxSeq, order.EnqueueSeq)
			return nil
		}); err != nil {
			return err
		}
		if cnt == 0 {
			if !t.hasElig {
				continue
			}
		} else if t.hasElig && uint64(cnt) == t.eligible && minSeq == t.minEligible && maxSeq == t.lastEligible {
			continue
		}
		repairs = append(repairs, ek)
		if len(repairs) == batchSize {
			if err := s.repairConflictedEligibility(ctx, repairs); err != nil {
				return err
			}
			repaired = true
			repairs = repairs[:0]
		}
	}
	if len(repairs) > 0 {
		if err := s.repairConflictedEligibility(ctx, repairs); err != nil {
			return err
		}
		repaired = true
	}
	if !repaired {
		return nil
	}
	return s.FlushIndex(ctx)
}
