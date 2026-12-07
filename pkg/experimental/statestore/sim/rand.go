// Package sim provides a single-threaded, seed-reproducible deterministic
// simulation framework for pkg/statestore.
//
// Design rule: engine and cluster code under test must never call time.Now,
// os.OpenFile, net.Dial, or crypto/rand directly. Injecting Clock, Rand,
// FileStore, and SimNet ensures any failure reproduces identically from a
// single uint64 seed.
package sim

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// PoisonPattern is written into freed off-heap slab memory under simulation
// builds so any use-after-free read is detected immediately.
var PoisonPattern = sys.PoisonPattern

// Rand is a deterministic, seed-reproducible PRNG stream.
// Instances are not safe for concurrent use without external synchronization;
// use Derive to create independent deterministic streams per component.
type Rand struct {
	seed uint64
	r    *rand.Rand
}

// NewRand constructs a deterministic PRNG from a single 64-bit seed.
func NewRand(seed uint64) *Rand {
	// Split seed into two non-trivial PCG state words via xxhash.
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], seed)
	s1 := xxhash.Sum64(buf[:])
	binary.LittleEndian.PutUint64(buf[:], seed^0x9e3779b97f4a7c15)
	s2 := xxhash.Sum64(buf[:])
	return &Rand{
		seed: seed,
		r:    rand.New(rand.NewPCG(s1, s2)),
	}
}

// Seed returns the root seed of this stream.
func (r *Rand) Seed() uint64 {
	return r.seed
}

// Derive creates a deterministic independent child stream keyed by label.
// Adding draws to one derived stream never perturbs another.
func (r *Rand) Derive(label string) *Rand {
	d := xxhash.New()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], r.seed)
	_, _ = d.Write(buf[:])
	_, _ = d.WriteString(label)
	return NewRand(d.Sum64())
}

func (r *Rand) Uint64() uint64       { return r.r.Uint64() }
func (r *Rand) IntN(n int) int       { return r.r.IntN(n) }
func (r *Rand) Int64N(n int64) int64 { return r.r.Int64N(n) }
func (r *Rand) Float64() float64     { return r.r.Float64() }

// Chance returns true with probability p in [0, 1].
func (r *Rand) Chance(p float64) bool {
	if p <= 0 {
		return false
	}
	if p >= 1 {
		return true
	}
	return r.r.Float64() < p
}

// DurationRange returns a uniform duration in [minD, maxD].
func (r *Rand) DurationRange(minD, maxD time.Duration) time.Duration {
	if maxD <= minD {
		return minD
	}
	span := uint64(maxD) - uint64(minD)
	if span == math.MaxUint64 {
		return time.Duration(uint64(minD) + r.r.Uint64())
	}
	return time.Duration(uint64(minD) + r.r.Uint64N(span+1))
}

// Bytes returns n deterministic random bytes.
func (r *Rand) Bytes(n int) []byte {
	b := make([]byte, n)
	r.FillBytes(b)
	return b
}

// FillBytes fills b with deterministic random bytes.
func (r *Rand) FillBytes(b []byte) {
	i := 0
	for i+8 <= len(b) {
		binary.LittleEndian.PutUint64(b[i:], r.r.Uint64())
		i += 8
	}
	if i < len(b) {
		v := r.r.Uint64()
		for ; i < len(b); i++ {
			b[i] = byte(v)
			v >>= 8
		}
	}
}

// NewULID constructs a deterministic ULID stamped with wallMS.
func (r *Rand) NewULID(wallMS uint64) ulid.ULID {
	var id ulid.ULID
	_ = id.SetTime(wallMS)
	r.FillBytes(id[6:])
	return id
}

// NewUUID constructs a deterministic v4-formatted UUID.
func (r *Rand) NewUUID() uuid.UUID {
	var id uuid.UUID
	r.FillBytes(id[:])
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return id
}

// NewBootID constructs a deterministic process boot ID.
func (r *Rand) NewBootID() string {
	return fmt.Sprintf("boot-%016x", r.r.Uint64())
}

// PoisonFill overwrites b with PoisonPattern (0xDEADBEEF) to surface UAF reads.
func PoisonFill(b []byte) { sys.PoisonFill(b) }

// IsPoisoned reports whether a non-empty slice matches PoisonPattern at every byte.
func IsPoisoned(b []byte) bool { return sys.IsPoisoned(b) }
