package kvstore

import "github.com/cespare/xxhash/v2"

// NewKey builds a Key.  it returns ErrInvalidKey when kind is not a known
// kind or a part is not valid.
func NewKey(tenant [32]byte, kind Kind, namespace, name string) (Key, error) {
	if kind != KindValue && kind != KindList {
		return Key{}, ErrInvalidKey
	}
	if !ValidPart(namespace) || !ValidPart(name) {
		return Key{}, ErrInvalidKey
	}
	k := Key{
		Tenant:  tenant,
		Kind:    kind,
		NSLen:   uint8(len(namespace)),
		NameLen: uint8(len(name)),
	}
	copy(k.NS[:], namespace)
	copy(k.Name[:], name)
	return k, nil
}

// ValidPart reports whether s can be a namespace, a name or an item id.  it
// must have 1 to MaxPartLen bytes, each a letter, a digit, '-' or '_'.  no
// part contains a zero byte, so an engine can use one as a separator.
func ValidPart(s string) bool {
	if len(s) == 0 || len(s) > MaxPartLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// Namespace returns the namespace part as a string.  it allocates.
func (k Key) Namespace() string {
	return string(k.NS[:k.NSLen])
}

// PartName returns the name part as a string.  it allocates.
func (k Key) PartName() string {
	return string(k.Name[:k.NameLen])
}

// RouteHash returns the hash that routes the key to a shard.  every node
// and every client must compute the same value for the same key.
func (k Key) RouteHash() uint64 {
	var buf [32 + 1 + 1 + MaxPartLen + 1 + MaxPartLen]byte
	n := copy(buf[:], k.Tenant[:])
	buf[n] = byte(k.Kind)
	n++
	buf[n] = k.NSLen
	n++
	n += copy(buf[n:], k.NS[:k.NSLen])
	buf[n] = k.NameLen
	n++
	n += copy(buf[n:], k.Name[:k.NameLen])
	return xxhash.Sum64(buf[:n])
}

// Slot returns the routing slot of the key, in the range 0 to SlotCount-1.
func (k Key) Slot() uint16 {
	return uint16(k.RouteHash() & (SlotCount - 1))
}
