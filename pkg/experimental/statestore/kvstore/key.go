package kvstore

import "github.com/cespare/xxhash/v2"

// NewKey builds a Key.  it returns ErrInvalidKey when kind is not a known
// kind or a part is not valid.
func NewKey(tenant [32]byte, kind Kind, namespace, name string) (Key, error) {
	if kind != KindValue && kind != KindList {
		return Key{}, ErrInvalidKey
	}
	if !ValidPart(namespace) || !ValidName(name) {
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

// ValidPart reports whether s can be a namespace or a list item id.  it must
// have 1 to MaxPartLen (32) bytes, each a letter, a digit, '-' or '_'.  no
// part contains a zero byte, so an engine can use one as a separator.
func ValidPart(s string) bool {
	return validIdent(s, MaxPartLen)
}

// ValidName reports whether s can be a key name.  it must have 1 to
// MaxNameLen (128) bytes, each a letter, a digit, '-' or '_'.
func ValidName(s string) bool {
	return validIdent(s, MaxNameLen)
}

func validIdent(s string, maxLen int) bool {
	if len(s) == 0 || len(s) > maxLen {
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

// MaxRouteKeyLen is the maximum byte length written by Key.AppendRouteKey.
const MaxRouteKeyLen = 32 + 1 + 1 + MaxNamespaceLen + 1 + MaxNameLen

// AppendRouteKey appends the canonical routing bytes of k to dst and returns
// the resulting slice.  every node and every client hashes these exact bytes
// to compute the key's routing slot.
func (k Key) AppendRouteKey(dst []byte) []byte {
	dst = append(dst, k.Tenant[:]...)
	dst = append(dst, byte(k.Kind), k.NSLen)
	dst = append(dst, k.NS[:k.NSLen]...)
	dst = append(dst, k.NameLen)
	dst = append(dst, k.Name[:k.NameLen]...)
	return dst
}

// RouteHash returns the hash that routes the key to a shard.  every node
// and every client must compute the same value for the same key.
func (k Key) RouteHash() uint64 {
	var buf [MaxRouteKeyLen]byte
	return xxhash.Sum64(k.AppendRouteKey(buf[:0]))
}

// Slot returns the routing slot of the key, in the range 0 to SlotCount-1.
func (k Key) Slot() uint16 {
	return uint16(k.RouteHash() & (SlotCount - 1))
}
