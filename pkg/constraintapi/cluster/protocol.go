package cluster

import (
	"errors"
	"fmt"
	"strconv"
)

// ProtocolVersion is the newest protocol version this binary speaks.  a new
// table command kind, a new table field or a new binary message type that an
// older binary cannot read raises it, and the change is registered with the
// new version.  the Raft leader uses the new version only after every node
// in the table speaks it.
const ProtocolVersion = 2

// leaseConstraintsProtocol introduces the lease constraints request and WAL record.
const leaseConstraintsProtocol = 2

// ProtocolRange is the protocol versions one binary speaks.  a zero Min or
// Max is version 1.
type ProtocolRange struct {
	Min int `json:",omitempty"`
	Max int `json:",omitempty"`
}

// Protocols returns the range of this binary.  it speaks ProtocolVersion and
// the version before it, so it runs in one cluster with the previous release
// during a rolling deploy.
func Protocols() ProtocolRange {
	return ProtocolRange{
		Min: max(ProtocolVersion-1, 1),
		Max: ProtocolVersion,
	}
}

// Low returns the oldest version in the range.
func (r ProtocolRange) Low() int {
	return max(r.Min, 1)
}

// High returns the newest version in the range.
func (r ProtocolRange) High() int {
	return max(r.Max, 1)
}

// Speaks reports whether v is in the range.
func (r ProtocolRange) Speaks(v int) bool {
	return r.Low() <= v && v <= r.High()
}

func (r ProtocolRange) String() string {
	if r.Low() == r.High() {
		return strconv.Itoa(r.Low())
	}
	return fmt.Sprintf("%d-%d", r.Low(), r.High())
}

// orBinary returns the range of this binary when r is zero.
func (r ProtocolRange) orBinary() ProtocolRange {
	if r == (ProtocolRange{}) {
		return Protocols()
	}
	return r
}

// ErrUnsupportedProtocol is returned to a node whose protocol versions do not
// include the active version of the table.  it wraps ErrRejected.  the node
// cannot read what the cluster sends, so it must stop.
var ErrUnsupportedProtocol = fmt.Errorf("%w: the node does not speak the active protocol version", ErrRejected)

// errPeerProtocol is returned when a stream would start with a message type
// that the peer cannot read.  the sender does not dial.  without the check
// the peer closes the stream on the unknown message ID.
var errPeerProtocol = errors.New("cluster: the peer does not speak the protocol version of the message")

// checkSend returns an error when a stream that starts with first cannot be
// opened to a peer with the range peer.  the two ranges must share a
// version, and the type of first must not be newer than the newest shared
// version.  a sender calls it once per stream, so a request on the stream
// pays nothing for it.
func checkSend(first Message, own, peer ProtocolRange) error {
	lo, hi := max(own.Low(), peer.Low()), min(own.High(), peer.High())
	if lo > hi {
		return fmt.Errorf("%w: this node speaks %s and the peer speaks %s", errPeerProtocol, own, peer)
	}
	if v := messageVersion(first); v > hi {
		return fmt.Errorf("%w: %T is from version %d and the peer speaks %s", errPeerProtocol, first, v, peer)
	}
	return nil
}
