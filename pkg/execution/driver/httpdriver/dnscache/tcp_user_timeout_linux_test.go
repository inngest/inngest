//go:build linux

package dnscache

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestDialerSetsTCPUserTimeout(t *testing.T) {
	tests := []struct {
		name    string
		network string
		listen  string
		dialer  func(*resolver) Dialer
	}{
		{name: "ipv4", network: "tcp4", listen: "127.0.0.1:0", dialer: (*resolver).Dialer},
		{name: "ipv6", network: "tcp6", listen: "[::1]:0", dialer: (*resolver).Dialer},
		{name: "ipv4 with nat64 fallback", network: "tcp4", listen: "127.0.0.1:0", dialer: (*resolver).DialerWithNAT64Fallback},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen(tt.network, tt.listen)
			if err != nil {
				t.Skipf("cannot listen on %s: %v", tt.network, err)
			}
			defer ln.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			conn, err := tt.dialer(New())(ctx, "tcp", ln.Addr().String())
			require.NoError(t, err)
			defer conn.Close()

			require.Equal(t, int(tcpUserTimeout.Milliseconds()), tcpUserTimeoutMillis(t, conn))
		})
	}
}

func tcpUserTimeoutMillis(t *testing.T, conn net.Conn) int {
	t.Helper()
	tcp, ok := conn.(*net.TCPConn)
	require.True(t, ok, "expected *net.TCPConn, got %T", conn)
	raw, err := tcp.SyscallConn()
	require.NoError(t, err)

	var got int
	var gerr error
	require.NoError(t, raw.Control(func(fd uintptr) {
		got, gerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	}))
	require.NoError(t, gerr)
	return got
}
