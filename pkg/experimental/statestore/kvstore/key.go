package kvstore

import "github.com/cespare/xxhash/v2"

// NewKey builds a Key with an empty directory.  it returns ErrInvalidKey when
// kind is not a known kind or a part is not valid.
func NewKey(tenant [32]byte, kind Kind, namespace, name string) (Key, error) {
	return NewDirKey(tenant, kind, namespace, "", name)
}

// NewDirKey builds a Key with an optional directory.  an empty directory
// routes the key by its full name; a non-empty directory routes all keys in
// the same (tenant, kind, namespace, directory) to the same slot.  it returns
// ErrInvalidKey when kind is not a known kind or any component is not valid.
func NewDirKey(tenant [32]byte, kind Kind, namespace, directory, name string) (Key, error) {
	if kind != KindValue && kind != KindList {
		return Key{}, ErrInvalidKey
	}
	if !ValidPart(namespace) || !ValidName(name) {
		return Key{}, ErrInvalidKey
	}
	if directory != "" && !ValidDir(directory) {
		return Key{}, ErrInvalidKey
	}
	k := Key{
		Tenant:  tenant,
		Kind:    kind,
		NSLen:   uint8(len(namespace)),
		DirLen:  uint8(len(directory)),
		NameLen: uint8(len(name)),
	}
	copy(k.NS[:], namespace)
	copy(k.Dir[:], directory)
	copy(k.Name[:], name)
	return k, nil
}

// DirRouteKey builds a routing key for a non-empty directory with NameLen == 0.
// Its RouteHash and Slot match every Key in the same (tenant, kind, namespace,
// directory).  it returns ErrInvalidKey when kind is not a known kind,
// namespace is invalid, or directory is empty or invalid.
func DirRouteKey(tenant [32]byte, kind Kind, namespace, directory string) (Key, error) {
	if kind != KindValue && kind != KindList {
		return Key{}, ErrInvalidKey
	}
	if !ValidPart(namespace) || !ValidDir(directory) {
		return Key{}, ErrInvalidKey
	}
	k := Key{
		Tenant: tenant,
		Kind:   kind,
		NSLen:  uint8(len(namespace)),
		DirLen: uint8(len(directory)),
	}
	copy(k.NS[:], namespace)
	copy(k.Dir[:], directory)
	return k, nil
}

// ValidPart reports whether s can be a namespace or a list item id.  it must
// have 1 to MaxPartLen (32) bytes, each a letter, a digit, '-' or '_'.  no
// part contains a zero byte, so an engine can use one as a separator.
func ValidPart(s string) bool {
	return validIdent(s, MaxPartLen, false)
}

// ValidDir reports whether s can be a non-empty directory.  it must have 1 to
// MaxDirectoryLen (64) bytes, each a letter, a digit, '-', '_' or ':'.
func ValidDir(s string) bool {
	return validIdent(s, MaxDirectoryLen, true)
}

// ValidName reports whether s can be a key name.  it must have 1 to
// MaxNameLen (128) bytes, each a letter, a digit, '-', '_' or ':'.
func ValidName(s string) bool {
	return validIdent(s, MaxNameLen, true)
}

// ValidRangeBound reports whether s is a valid range bound (Prefix, Start,
// End, or After).  it must have 0 to MaxNameLen (128) bytes, each a letter, a
// digit, '-', '_' or ':'.
func ValidRangeBound(s string) bool {
	return len(s) <= MaxNameLen && validIdentBytes(s, true)
}

func validIdent(s string, maxLen int, allowColon bool) bool {
	if len(s) == 0 || len(s) > maxLen {
		return false
	}
	return validIdentBytes(s, allowColon)
}

func validIdentBytes(s string, allowColon bool) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '-', c == '_':
		case allowColon && c == ':':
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

// Directory returns the directory part as a string.  it allocates.
func (k Key) Directory() string {
	return string(k.Dir[:k.DirLen])
}

// PartName returns the name part as a string.  it allocates.
func (k Key) PartName() string {
	return string(k.Name[:k.NameLen])
}

// MaxRouteKeyLen is the maximum byte length written by Key.AppendRouteKey or
// Key.AppendFullKey.
const MaxRouteKeyLen = 32 + 1 + 1 + MaxNamespaceLen + 1 + MaxDirectoryLen + 1 + MaxNameLen

// AppendRouteKey appends the canonical routing bytes of k to dst and returns
// the resulting slice.  every node and every client hashes these exact bytes
// to compute the key's routing slot.  when DirLen > 0, routing stops after the
// directory so every key in a directory maps to the same slot; when DirLen == 0,
// routing includes the name.
func (k Key) AppendRouteKey(dst []byte) []byte {
	dst = append(dst, k.Tenant[:]...)
	dst = append(dst, byte(k.Kind), k.NSLen)
	dst = append(dst, k.NS[:k.NSLen]...)
	dst = append(dst, k.DirLen)
	if k.DirLen > 0 {
		dst = append(dst, k.Dir[:k.DirLen]...)
		return dst
	}
	dst = append(dst, k.NameLen)
	dst = append(dst, k.Name[:k.NameLen]...)
	return dst
}

// AppendFullKey appends the canonical full key bytes (always including both
// directory and name) of k to dst and returns the resulting slice.
func (k Key) AppendFullKey(dst []byte) []byte {
	dst = append(dst, k.Tenant[:]...)
	dst = append(dst, byte(k.Kind), k.NSLen)
	dst = append(dst, k.NS[:k.NSLen]...)
	dst = append(dst, k.DirLen)
	dst = append(dst, k.Dir[:k.DirLen]...)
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

// KeyHash returns a hash of the full key (always including both directory and
// name).  unlike RouteHash, distinct names in the same directory produce
// distinct hashes.
func (k Key) KeyHash() uint64 {
	var buf [MaxRouteKeyLen]byte
	return xxhash.Sum64(k.AppendFullKey(buf[:0]))
}

// Slot returns the routing slot of the key, in the range 0 to SlotCount-1.
func (k Key) Slot() uint16 {
	return uint16(k.RouteHash() & (SlotCount - 1))
}
