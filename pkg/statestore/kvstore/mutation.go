package kvstore

// Op is the kind of change one Mutation makes.
type Op uint8

const (
	// OpPut writes the meta record and the value record of a key.
	OpPut Op = 1
	// OpDelete removes both records of a key.
	OpDelete Op = 2
	// OpSetMeta writes the meta record only.  Extend uses it.
	OpSetMeta Op = 3
)

// Mutation is one resolved change to one key.  the primary computes the
// result, and every replica and every Engine applies it without a read and
// without a clock.  a list operation is an OpPut of the whole list.
//
// a WAL payload contains one or more mutations that apply together.  the
// layout of one mutation is little endian.
//
//	op          u8
//	kind        u8
//	tenant      32 bytes
//	nsLen       u8, then nsLen bytes
//	nameLen     u8, then nameLen bytes
//	OpPut and OpSetMeta only
//	  version     u64
//	  expiresAtMS i64
//	  count       u32
//	  bytes       u64
//	  lastSeq     u64
//	OpPut only
//	  valueLen    u32, then valueLen bytes
type Mutation struct {
	Op  Op
	Key Key
	// Meta is the meta record after the change.  it is not used by OpDelete.
	Meta Meta
	// Value is the value record after the change.  only OpPut uses it.
	Value []byte
}
