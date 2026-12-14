package shard

import (
	"fmt"
	"math"
)

// RecordID uniquely identifies a staged WAL record across truncations and term
// changes. LSN alone is insufficient because truncation lets a later term reuse
// the same LSN.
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

// Watermarks captures a point-in-time snapshot of the nine LSN watermarks and
// role flags defined in shard/doc.go and shard/spec/ShardLSN.tla.
type Watermarks struct {
	// S (Staged): highest LSN assigned by the WAL to the shard.
	S uint64
	// D (Durable): highest LSN in a local fsync.
	D uint64
	// Q (Quorum commit): highest LSN decided as committed by the primary's replicator (Q_decided).
	Q uint64
	// C (Committed): store commit point.
	C uint64
	// A (Applied): highest LSN with complete engine application.
	A uint64
	// P (Persisted): highest committed LSN held by a synced WAL batch or wal.ckpt.
	P uint64
	// K (Checkpoint): engine state outside the WAL is complete up to K.
	K uint64
	// R (Replay start): durable WAL checkpoint in wal.ckpt (0 means none written).
	R uint64
	// F (Reclaim floor): in-memory lowest LSN still needed in WAL (0 when !WALRegistered).
	F uint64

	// HasQ reports whether Q is populated for this snapshot.
	HasQ bool
	// Primary reports whether this replica is acting as primary.
	Primary bool
	// ApplyNeedsPersistedCommit enforces A <= P (true for engines such as KV
	// whose Apply writes outside the WAL).
	ApplyNeedsPersistedCommit bool
	// WALRegistered reports whether the shard is currently registered with the
	// shared WAL coordinator (false after ForgetShard, when F == 0 while P and R
	// remain preserved).
	WALRegistered bool
	// BufferedPrimaryWAL reports that this primary operates with buffered
	// group-commit WAL (T_wal > 0, RF >= 2, !IsAutoSync), where follower fsyncs
	// provide quorum durability while the primary's local WAL flushes on its
	// timer. In that mode C <= S and P <= D still hold (nothing outside the WAL
	// may exceed D), while followers and non-buffered primaries enforce C <= D.
	BufferedPrimaryWAL bool
}

// CheckLSNOrder validates every watermark ordering invariant from shard/doc.go
// and shard/spec/ShardLSN.tla. It returns nil if all invariants hold.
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
	if w.A > w.C {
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
	// Overflow-safe check for R <= K + 1 when R > 0.
	if w.R > 0 && w.R-1 > w.K {
		return fmt.Errorf("shard: LSNOrder violated: R=%d > K+1 (K=%d) (%+v)", w.R, w.K, w)
	}
	if !w.WALRegistered {
		if w.F != 0 {
			return fmt.Errorf("shard: LSNOrder violated: F=%d != 0 while WALRegistered=false (%+v)", w.F, w)
		}
	} else if w.F > 0 && w.F-1 > w.K {
		// Overflow-safe check for F <= K + 1 when WALRegistered.
		return fmt.Errorf("shard: LSNOrder violated: F=%d > K+1 (K=%d) (%+v)", w.F, w.K, w)
	}
	return nil
}

// InitialCommit computes the single recovery initial-commit point defined in
// shard/doc.go and ShardLSN.tla:
//
//	C = min(max(walCommit, P, K, R-1 when R > 0), D)
func InitialCommit(walCommit, p, k, r, d uint64) uint64 {
	var rBound uint64
	if r > 0 {
		rBound = r - 1
	}
	return min(max(walCommit, p, k, rBound), d)
}

// InitialFloor computes the initial in-memory WAL reclaim floor F on open from
// durable checkpoint K and durable WAL replay start R:
//   - R > K + 1 -> ErrMissingWALPrefix
//   - R > 0     -> R
//   - R == 0    -> K + 1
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
