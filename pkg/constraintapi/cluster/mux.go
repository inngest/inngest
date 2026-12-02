package cluster

import (
	"reflect"
	"sync"
	"time"
)

const defaultMuxHandshakeTimeout = 10 * time.Second

// readDeadliner is implemented by streams (such as tcp.stream) that support
// bounding the initial handshake read.
type readDeadliner interface {
	SetReadDeadline(time.Time) error
}

// Mux routes each inbound stream by the type of its first message.  one
// listener then serves replication, the client API and the coordinator.
type Mux struct {
	// HandshakeTimeout bounds how long Accept waits for the first message
	// on a stream that supports read deadlines.  default 10s.
	HandshakeTimeout time.Duration

	mu       sync.RWMutex
	handlers map[reflect.Type]func(first Message, s Stream)
}

// NewMux returns an empty Mux.  pass its Accept to Transport.Listen.
func NewMux() *Mux {
	return &Mux{handlers: map[reflect.Type]func(first Message, s Stream){}}
}

// Handle registers h for streams whose first message has the type of
// example.  h owns the stream and closes it.
func (m *Mux) Handle(example Message, h func(first Message, s Stream)) {
	m.mu.Lock()
	m.handlers[reflect.TypeOf(example)] = h
	m.mu.Unlock()
}

// Accept reads the first message of s and calls the handler for its type.
// a stream with no handler is closed.
func (m *Mux) Accept(s Stream) {
	defer crashOnPanic(nil, "a stream handler")
	rd, hasDeadline := s.(readDeadliner)
	if hasDeadline {
		timeout := m.HandshakeTimeout
		if timeout <= 0 {
			timeout = defaultMuxHandshakeTimeout
		}
		_ = rd.SetReadDeadline(time.Now().Add(timeout))
	}
	first, err := s.Recv()
	if err != nil {
		_ = s.Close()
		return
	}
	if hasDeadline {
		_ = rd.SetReadDeadline(time.Time{})
	}
	m.mu.RLock()
	h := m.handlers[reflect.TypeOf(first)]
	m.mu.RUnlock()
	if h == nil {
		_ = s.Close()
		return
	}
	h(first, s)
}
