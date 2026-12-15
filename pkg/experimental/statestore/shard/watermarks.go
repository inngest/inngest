package shard

import (
	"fmt"
	"math"
)

// RecordID distinguishes writes that use the same LSN after
// truncation.  StageGen is local to the open shard.
type RecordID struct {
	Term     uint64
	LSN      uint64
	StageGen uint64
}

// Valid reports whether r identifies a staged record (LSN > 0).
func (r RecordID) Valid() bool {
	return r.LSN > 0
}

// Equal reports whether r and other identify the exact same staged record.
func (r RecordID) Equal(other RecordID) bool {
	return r.Term == other.Term && r.LSN == other.LSN && r.StageGen == other.StageGen
}

// String formats r for diagnostics and trace output.
func (r RecordID) String() string {
	return fmt.Sprintf("RecordID{term=%d lsn=%d stageGen=%d}", r.Term, r.LSN, r.StageGen)
}

// Watermarks uses the LSN names in spec/ShardLSN.tla so the runtime and the
// model can check the same ordering rules.
type Watermarks struct {
	// S is the last LSN assigned by the WAL.
	S uint64
	// D is the last LSN synced locally.
	D uint64
	// Q is the commit point decided by the primary's replicator.
	Q uint64
	// C is the commit point published to the store.
	C uint64
	// A is the last LSN the engine applied in full.
	A uint64
	// P is the commit point saved in a synced WAL batch or wal.ckpt.
	P uint64
	// K is the last LSN covered by the engine checkpoint.
	K uint64
	// R is the replay position in wal.ckpt.  zero means no position was
	// saved.
	R uint64
	// F is the first LSN the shard needs to retain.  an unregistered shard
	// has no floor.
	F uint64

	// HasQ reports whether Q is populated for this snapshot.
	HasQ bool
	// Primary reports whether this replica is acting as primary.
	Primary bool
	// ApplyNeedsPersistedCommit requires A <= P because apply writes outside
	// the WAL.
	ApplyNeedsPersistedCommit bool
	// WALRegistered tells reclaim to respect F.  forgetting a shard clears F
	// and preserves the recovery positions P and R.
	WALRegistered bool
	// BufferedPrimaryWAL allows C to pass D after follower syncs.  P must
	// stay at or below D so recovery can find every saved commit.
	BufferedPrimaryWAL bool
	// PrimaryPreCommit is the Path B named exception for engines (Runs) that
	// mutate hot slabs on the primary before WAL commit.  It relaxes ONLY
	// A <= C to A <= S when Primary is true; followers (Primary == false)
	// always enforce strict A <= C.
	PrimaryPreCommit bool
}

// CheckLSNOrder reports the first violation of the ordering rules in
// spec/ShardLSN.tla.
func (w Watermarks) CheckLSNOrder() error {
	if w.K > w.P {
		return fmt.Errorf("shard: LSNOrder violated: K=%d > P=%d (%+v)", w.K, w.P, w)
	}
	if w.P > w.C {
		return fmt.Errorf("shard: LSNOrder violated: P=%d > C=%d (%+v)", w.P, w.C, w)
	}
	if w.BufferedPrimaryWAL {
		if w.P > w.D {
			return fmt.Errorf("shard: LSNOrder violated: P=%d > D=%d (%+v)", w.P, w.D, w)
		}
		if w.C > w.S {
			return fmt.Errorf("shard: LSNOrder violated: C=%d > S=%d (%+v)", w.C, w.S, w)
		}
	} else if w.C > w.D {
		return fmt.Errorf("shard: LSNOrder violated: C=%d > D=%d (%+v)", w.C, w.D, w)
	}
	if w.D > w.S {
		return fmt.Errorf("shard: LSNOrder violated: D=%d > S=%d (%+v)", w.D, w.S, w)
	}
	if w.K > w.A {
		return fmt.Errorf("shard: LSNOrder violated: K=%d > A=%d (%+v)", w.K, w.A, w)
	}
	if w.PrimaryPreCommit && w.Primary {
		if w.A > w.S {
			return fmt.Errorf("shard: LSNOrder violated: A=%d > S=%d with PrimaryPreCommit (%+v)", w.A, w.S, w)
		}
	} else if w.A > w.C {
		return fmt.Errorf("shard: LSNOrder violated: A=%d > C=%d (%+v)", w.A, w.C, w)
	}
	if w.ApplyNeedsPersistedCommit && w.A > w.P {
		return fmt.Errorf("shard: LSNOrder violated: A=%d > P=%d with ApplyNeedsPersistedCommit (%+v)", w.A, w.P, w)
	}
	if w.Primary && w.HasQ {
		if w.C > w.Q {
			return fmt.Errorf("shard: LSNOrder violated: C=%d > Q=%d on primary (%+v)", w.C, w.Q, w)
		}
		if w.BufferedPrimaryWAL {
			if w.Q > w.S {
				return fmt.Errorf("shard: LSNOrder violated: Q=%d > S=%d on primary (%+v)", w.Q, w.S, w)
			}
		} else if w.Q > w.D {
			return fmt.Errorf("shard: LSNOrder violated: Q=%d > D=%d on primary (%+v)", w.Q, w.D, w)
		}
	}
	// subtract from R because K + 1 can overflow.
	if w.R > 0 && w.R-1 > w.K {
		return fmt.Errorf("shard: LSNOrder violated: R=%d > K+1 (K=%d) (%+v)", w.R, w.K, w)
	}
	if !w.WALRegistered {
		if w.F != 0 {
			return fmt.Errorf("shard: LSNOrder violated: F=%d != 0 while WALRegistered=false (%+v)", w.F, w)
		}
	} else if w.F > 0 && w.F-1 > w.K {
		return fmt.Errorf("shard: LSNOrder violated: F=%d > K+1 (K=%d) (%+v)", w.F, w.K, w)
	}
	return nil
}

// InitialCommit bounds recovery by the durable WAL.  a nonzero replay position
// also proves that the preceding records were committed.
func InitialCommit(walCommit, p, k, r, d uint64) uint64 {
	var rBound uint64
	if r > 0 {
		rBound = r - 1
	}
	return min(max(walCommit, p, k, rBound), d)
}

// InitialFloor keeps records from the saved replay position or the first LSN
// after the checkpoint.  if a gap separates those positions, replay needs a
// snapshot.
func InitialFloor(k, r uint64) (uint64, error) {
	if r > 0 && r-1 > k {
		return 0, fmt.Errorf("%w: replay start R=%d exceeds K+1 (K=%d)", ErrMissingWALPrefix, r, k)
	}
	if r > 0 {
		return r, nil
	}
	if k == math.MaxUint64 {
		return math.MaxUint64, nil
	}
	return k + 1, nil
}
