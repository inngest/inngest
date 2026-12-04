package kvstore

import (
	"encoding/binary"
	"errors"
)

// a list is one value.  the layout is little endian.
//
//	count     u32, the number of items, at least 1
//	dirLen    u32, the byte length of the directory
//	directory, one entry for each item in arrival order
//	  idLen   u8, then idLen bytes
//	  seq     u64, the arrival number
//	  valOff  u32, the offset of the item value in the values
//	  valLen  u32
//	values    the item values in the same order with no gaps
//
// a reader gets every id and every size from the header and the directory,
// without the values.  a list with no items has no value.  its key is
// deleted.

const (
	listHeadLen    = 4 + 4
	listEntryFixed = 1 + 8 + 4 + 4
)

var errBadList = errors.New("statestore/kvstore: malformed list value")

// listView is one list value after parseList checked it.  the zero value is
// a list with no items.
type listView struct {
	count int
	dir   []byte
	vals  []byte
}

// listEntry is one directory entry.  id is a slice of the directory.
type listEntry struct {
	id  []byte
	seq uint64
	off uint32
	n   uint32
}

func listEntryLen(idLen int) int {
	return listEntryFixed + idLen
}

// size returns the byte length of the list value that v was read from.
func (v *listView) size() int {
	return listHeadLen + len(v.dir) + len(v.vals)
}

// parseList checks every field of a list value and returns its parts as
// slices of b.  the arrival numbers must go up and the values must be in
// directory order with no gaps, so one list has one byte form.
func parseList(b []byte) (listView, error) {
	if len(b) < listHeadLen {
		return listView{}, errBadList
	}
	count := binary.LittleEndian.Uint32(b)
	dirLen := binary.LittleEndian.Uint32(b[4:])
	if count == 0 || uint64(dirLen) > uint64(len(b)-listHeadLen) {
		return listView{}, errBadList
	}
	v := listView{
		count: int(count),
		dir:   b[listHeadLen : listHeadLen+int(dirLen)],
		vals:  b[listHeadLen+int(dirLen):],
	}

	dir := v.dir
	var off, prevSeq uint64
	for i := 0; i < v.count; i++ {
		if len(dir) < 1 {
			return listView{}, errBadList
		}
		idLen := int(dir[0])
		if len(dir) < listEntryLen(idLen) || !ValidPart(string(dir[1:1+idLen])) {
			return listView{}, errBadList
		}
		e, rest := nextListEntry(dir)
		if e.seq <= prevSeq || uint64(e.off) != off {
			return listView{}, errBadList
		}
		off += uint64(e.n)
		prevSeq = e.seq
		dir = rest
	}
	if len(dir) != 0 || off != uint64(len(v.vals)) {
		return listView{}, errBadList
	}
	return v, nil
}

// nextListEntry reads the first entry of a directory that parseList
// checked.  it returns the entry and the directory after it.
func nextListEntry(dir []byte) (listEntry, []byte) {
	idLen := int(dir[0])
	p := dir[1+idLen:]
	e := listEntry{
		id:  dir[1 : 1+idLen],
		seq: binary.LittleEndian.Uint64(p),
		off: binary.LittleEndian.Uint32(p[8:]),
		n:   binary.LittleEndian.Uint32(p[12:]),
	}
	return e, dir[listEntryLen(idLen):]
}

// find returns the entry with the given id.
func (v *listView) find(id string) (listEntry, bool) {
	dir := v.dir
	for i := 0; i < v.count; i++ {
		var e listEntry
		e, dir = nextListEntry(dir)
		if string(e.id) == id {
			return e, true
		}
	}
	return listEntry{}, false
}

func listHasID(ids []string, id []byte) bool {
	for i := range ids {
		if ids[i] == string(id) {
			return true
		}
	}
	return false
}

// countDrop returns how many items of v have an id in ids, and the
// directory bytes and the value bytes that these items use.
func (v *listView) countDrop(ids []string) (items, dirBytes, valBytes int) {
	dir := v.dir
	for i := 0; i < v.count; i++ {
		var e listEntry
		e, dir = nextListEntry(dir)
		if listHasID(ids, e.id) {
			items++
			dirBytes += listEntryLen(len(e.id))
			valBytes += int(e.n)
		}
	}
	return items, dirBytes, valBytes
}

func appendListHead(dst []byte, count, dirLen int) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(count))
	return binary.LittleEndian.AppendUint32(dst, uint32(dirLen))
}

func appendListEntry(dst []byte, id []byte, seq uint64, off, n int) []byte {
	dst = append(dst, uint8(len(id)))
	dst = append(dst, id...)
	dst = binary.LittleEndian.AppendUint64(dst, seq)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(off))
	return binary.LittleEndian.AppendUint32(dst, uint32(n))
}

// appendListPush appends the list value that is v with one more item at the
// end.  it adds v.size() bytes when v has items, or listHeadLen bytes when
// it has none, plus listEntryLen(len(id)) and len(val).
func appendListPush(dst []byte, v *listView, id string, seq uint64, val []byte) []byte {
	dst = appendListHead(dst, v.count+1, len(v.dir)+listEntryLen(len(id)))
	dst = append(dst, v.dir...)
	dst = append(dst, uint8(len(id)))
	dst = append(dst, id...)
	dst = binary.LittleEndian.AppendUint64(dst, seq)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(v.vals)))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(val)))
	dst = append(dst, v.vals...)
	return append(dst, val...)
}

// appendListReplace appends the list value that is v with the value of the
// item id replaced by val.  the item keeps its position and its arrival
// number.  the caller checked that v contains id.
func appendListReplace(dst []byte, v *listView, id string, val []byte) []byte {
	dst = appendListHead(dst, v.count, len(v.dir))
	dir := v.dir
	off := 0
	for i := 0; i < v.count; i++ {
		var e listEntry
		e, dir = nextListEntry(dir)
		n := int(e.n)
		if string(e.id) == id {
			n = len(val)
		}
		dst = appendListEntry(dst, e.id, e.seq, off, n)
		off += n
	}
	dir = v.dir
	for i := 0; i < v.count; i++ {
		var e listEntry
		e, dir = nextListEntry(dir)
		if string(e.id) == id {
			dst = append(dst, val...)
		} else {
			dst = append(dst, v.vals[e.off:e.off+e.n]...)
		}
	}
	return dst
}

// appendListDrop appends the list value that is v without the items whose
// id is in ids.  items and dirBytes are the results of countDrop for the
// same ids.  the caller checked that at least one item stays.
func appendListDrop(dst []byte, v *listView, ids []string, items, dirBytes int) []byte {
	dst = appendListHead(dst, v.count-items, len(v.dir)-dirBytes)
	dir := v.dir
	off := 0
	for i := 0; i < v.count; i++ {
		var e listEntry
		e, dir = nextListEntry(dir)
		if listHasID(ids, e.id) {
			continue
		}
		dst = appendListEntry(dst, e.id, e.seq, off, int(e.n))
		off += int(e.n)
	}
	dir = v.dir
	for i := 0; i < v.count; i++ {
		var e listEntry
		e, dir = nextListEntry(dir)
		if !listHasID(ids, e.id) {
			dst = append(dst, v.vals[e.off:e.off+e.n]...)
		}
	}
	return dst
}

// items returns copies of the first limit items of v in arrival order.  a
// limit of zero or less means no limit.  with maxSeq above zero it returns
// only items with an arrival number up to maxSeq.  the result does not use
// the memory of v.
func (v *listView) items(limit int, maxSeq uint64) []Item {
	n, idBytes, valBytes := 0, 0, 0
	dir := v.dir
	for i := 0; i < v.count && (limit <= 0 || n < limit); i++ {
		var e listEntry
		e, dir = nextListEntry(dir)
		if maxSeq > 0 && e.seq > maxSeq {
			break
		}
		n++
		idBytes += len(e.id)
		valBytes += int(e.n)
	}
	if n == 0 {
		return nil
	}

	out := make([]Item, n)
	ids := make([]byte, 0, idBytes)
	vals := make([]byte, 0, valBytes)
	dir = v.dir
	for i := range out {
		var e listEntry
		e, dir = nextListEntry(dir)
		ids = append(ids, e.id...)
		start := len(vals)
		vals = append(vals, v.vals[e.off:e.off+e.n]...)
		out[i].Seq = e.seq
		out[i].Value = vals[start:len(vals):len(vals)]
	}
	// one string contains every id, so the ids cost one allocation.
	all := string(ids)
	pos := 0
	dir = v.dir
	for i := range out {
		var e listEntry
		e, dir = nextListEntry(dir)
		out[i].ID = all[pos : pos+len(e.id)]
		pos += len(e.id)
	}
	return out
}
