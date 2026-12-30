package cluster

import "fmt"

// FutureVersion is the protocol version of the release after this one.  the
// tests run nodes that speak it next to nodes that do not.
const FutureVersion = ProtocolVersion + 1

// FutureSetAddr is a command kind of FutureVersion that only the tests
// know.  it sets the address of a registered node.
type FutureSetAddr struct {
	Node string
	Addr string
}

func (FutureSetAddr) kind() string { return "future_set_addr" }

func (c FutureSetAddr) apply(t *Table) error {
	info, ok := t.Nodes[c.Node]
	if !ok {
		return rejectf("node %q is not registered", c.Node)
	}
	info.Addr = c.Addr
	t.Nodes[c.Node] = info
	return nil
}

// FutureMessage is a message type of FutureVersion that only the tests
// know.
type FutureMessage struct{}

// futureMessageID is outside the ID range of every package.
const futureMessageID = 250

func init() {
	registerCommand[FutureSetAddr](FutureVersion)
	RegisterMessage(futureMessageID, FutureVersion, FutureMessage{}, func(dst []byte, _ Message) ([]byte, error) {
		return dst, nil
	}, func(b []byte) (Message, error) {
		if len(b) != 0 {
			return nil, fmt.Errorf("cluster: %d bytes in a FutureMessage", len(b))
		}
		return FutureMessage{}, nil
	})
}
