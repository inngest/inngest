package kvstore

import "io"

// Engine stores committed records for one shard.  the Table is its only
// caller.  Apply is called from one goroutine at a time, in LSN order.
// reads can run at the same time as Apply.
type Engine interface {
	// Apply writes the mutations and records lsn as the applied LSN, as one
	// atomic change.  after a crash the engine contains every mutation up to
	// the applied LSN it reports and none after it.
	Apply(muts []Mutation, lsn uint64) error
	// AppliedLSN returns the LSN of the last Apply the engine contains.  a
	// new engine returns zero.
	AppliedLSN() uint64
	// Flush makes every applied mutation durable.  it returns the applied
	// LSN that is durable when it returns.  the WAL can be reclaimed up to
	// that LSN and not past it.
	Flush() (uint64, error)

	// GetMeta reads the meta record of a key.  it does not read the value.
	// it does not check the expiry.
	GetMeta(k Key) (Meta, bool, error)
	// Get reads the meta record and the value of a key.  the caller must
	// call Release on the returned value when it is done with the bytes.
	// it does not check the expiry.
	Get(k Key) (Meta, Pinned, bool, error)

	// ScanMeta calls fn for meta records in the engine's key order, from
	// the position in cursor, until fn returns false or limit records were
	// read.  it returns the cursor for the next call, or nil at the end.  a
	// nil cursor starts at the first key.  the sweeper uses it.
	ScanMeta(cursor []byte, limit int, fn func(Key, Meta) bool) ([]byte, error)

	Close() error
}

// Pinned is a value that the engine keeps valid until Release.  Bytes must
// not be changed and must not be used after Release.
type Pinned struct {
	Bytes  []byte
	closer io.Closer
}

// NewPinned returns a Pinned that closes c on Release.  c can be nil.
func NewPinned(b []byte, c io.Closer) Pinned {
	return Pinned{
		Bytes:  b,
		closer: c,
	}
}

// Release ends the use of Bytes.
func (p Pinned) Release() {
	if p.closer != nil {
		_ = p.closer.Close()
	}
}
