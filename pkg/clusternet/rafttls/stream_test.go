package rafttls

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

type syncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func generateTestPKI(t *testing.T, dnsName string) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-rafttls-ca-" + dnsName},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
}

func TestStreamLayerMTLSAndNonBlockingAccept(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestPKI(t, "raft-peer")
	serverTLS, clientTLS, err := clusternet.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "raft-peer")
	require.NoError(t, err)

	var logs syncLogBuf
	srvLayer, err := Listen("127.0.0.1:0", Config{
		ServerTLS:        serverTLS,
		LoopbackOnly:     true,
		HandshakeTimeout: 2 * time.Second,
		Logger:           logger.FromSlog(slog.New(slog.NewTextHandler(&logs, nil)), slog.LevelInfo),
	})
	require.NoError(t, err)
	srvTrans := raft.NewNetworkTransport(srvLayer, 3, 2*time.Second, io.Discard)
	t.Cleanup(func() { _ = srvTrans.Close() })

	var rpcs atomic.Int64
	go func() {
		for rpc := range srvTrans.Consumer() {
			rpcs.Add(1)
			rpc.Respond(&raft.AppendEntriesResponse{Term: 1, Success: true}, nil)
		}
	}()

	// Open stalled raw TCP connections that never send a TLS ClientHello.
	for range 3 {
		stalled, dialErr := net.Dial("tcp", string(srvTrans.LocalAddr()))
		require.NoError(t, dialErr)
		defer func() { _ = stalled.Close() }()
	}

	probe := func(cfg Config) error {
		cliLayer, lerr := Listen("127.0.0.1:0", cfg)
		require.NoError(t, lerr)
		cliTrans := raft.NewNetworkTransport(cliLayer, 3, 2*time.Second, io.Discard)
		defer func() { _ = cliTrans.Close() }()
		var resp raft.AppendEntriesResponse
		return cliTrans.AppendEntries("n1", srvTrans.LocalAddr(), &raft.AppendEntriesRequest{
			RPCHeader: raft.RPCHeader{ProtocolVersion: raft.ProtocolVersionMax},
		}, &resp)
	}

	// Plaintext client is rejected and emits a rate-limited refusal log.
	require.Error(t, probe(Config{LoopbackOnly: true}))
	require.Zero(t, rpcs.Load())
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "refused inbound Raft connection")
	}, 5*time.Second, 15*time.Millisecond)

	// Valid mTLS client succeeds immediately despite stalled peers.
	start := time.Now()
	require.NoError(t, probe(Config{ClientTLS: clientTLS, LoopbackOnly: true}))
	require.Less(t, time.Since(start), time.Second)
	require.Equal(t, int64(1), rpcs.Load())
}

func TestStreamLayerLoopbackOnly(t *testing.T) {
	_, err := Listen("0.0.0.0:0", Config{LoopbackOnly: true})
	require.ErrorIs(t, err, clusternet.ErrLoopbackOnly)

	layer, err := Listen("127.0.0.1:0", Config{LoopbackOnly: true})
	require.NoError(t, err)
	defer func() { _ = layer.Close() }()

	_, err = layer.Dial("192.0.2.1:7000", 100*time.Millisecond)
	require.ErrorIs(t, err, clusternet.ErrLoopbackOnly)
}

func TestStreamLayerAdvertiseAddr(t *testing.T) {
	// Explicit AdvertiseAddr with port overrides bound address.
	layer, err := Listen("127.0.0.1:0", Config{
		AdvertiseAddr: "127.0.0.1:17420",
		LoopbackOnly:  true,
	})
	require.NoError(t, err)
	defer func() { _ = layer.Close() }()
	require.Equal(t, "127.0.0.1:17420", layer.Addr().String())

	// AdvertiseAddr with port 0 substitutes the bound listener port.
	layerZeroPort, err := Listen("0.0.0.0:0", Config{
		AdvertiseAddr: "127.0.0.1:0",
	})
	require.NoError(t, err)
	defer func() { _ = layerZeroPort.Close() }()
	advTCP, ok := layerZeroPort.Addr().(*net.TCPAddr)
	require.True(t, ok)
	boundTCP, ok := layerZeroPort.ln.Addr().(*net.TCPAddr)
	require.True(t, ok)
	require.Equal(t, net.ParseIP("127.0.0.1").To4(), advTCP.IP.To4())
	require.Equal(t, boundTCP.Port, advTCP.Port)
	require.NotZero(t, advTCP.Port)

	// LoopbackOnly rejects non-loopback AdvertiseAddr even when bind is loopback.
	_, err = Listen("127.0.0.1:0", Config{
		AdvertiseAddr: "192.0.2.10:7000",
		LoopbackOnly:  true,
	})
	require.ErrorIs(t, err, clusternet.ErrLoopbackOnly)
}

func TestStreamLayerRejectsUnspecifiedAdvertiseAddr(t *testing.T) {
	cases := []struct {
		name string
		addr string
		cfg  Config
	}{
		{
			name: "0.0.0.0 bind with empty advertise",
			addr: "0.0.0.0:0",
		},
		{
			name: "ipv6 wildcard bind with empty advertise",
			addr: "[::]:0",
		},
		{
			name: "empty host bind with empty advertise",
			addr: ":0",
		},
		{
			name: "0.0.0.0 explicit advertise",
			addr: "127.0.0.1:0",
			cfg:  Config{AdvertiseAddr: "0.0.0.0:9002"},
		},
		{
			name: "ipv6 wildcard explicit advertise",
			addr: "127.0.0.1:0",
			cfg:  Config{AdvertiseAddr: "[::]:9002"},
		},
		{
			name: "empty host port 0 advertise",
			addr: "127.0.0.1:0",
			cfg:  Config{AdvertiseAddr: ":0"},
		},
		{
			name: "empty host explicit port advertise",
			addr: "127.0.0.1:0",
			cfg:  Config{AdvertiseAddr: ":9002"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layer, err := Listen(tc.addr, tc.cfg)
			require.Nil(t, layer)
			require.ErrorIs(t, err, ErrNotAdvertisable)
		})
	}
}

type stubListener struct {
	addr   net.Addr
	closed atomic.Bool
}

func (l *stubListener) Accept() (net.Conn, error) { return nil, io.EOF }
func (l *stubListener) Close() error              { l.closed.Store(true); return nil }
func (l *stubListener) Addr() net.Addr            { return l.addr }

func TestStreamLayerPostResolutionValidation(t *testing.T) {
	t.Run("loopback only rejects non-loopback resolved advertise address", func(t *testing.T) {
		listenCalled := false
		_, err := listenWith(
			"localhost:0",
			Config{LoopbackOnly: true},
			func(_, _ string) (*net.TCPAddr, error) {
				return &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 0}, nil
			},
			func(_, _ string) (net.Listener, error) {
				listenCalled = true
				return &stubListener{addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 17420}}, nil
			},
		)
		require.ErrorIs(t, err, clusternet.ErrLoopbackOnly)
		require.False(t, listenCalled)
	})

	t.Run("loopback only rejects non-loopback bound listener and closes it", func(t *testing.T) {
		ln := &stubListener{addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 17420}}
		_, err := listenWith(
			"localhost:0",
			Config{LoopbackOnly: true},
			func(_, _ string) (*net.TCPAddr, error) {
				return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0}, nil
			},
			func(_, _ string) (net.Listener, error) {
				return ln, nil
			},
		)
		require.ErrorIs(t, err, clusternet.ErrLoopbackOnly)
		require.True(t, ln.closed.Load())
	})

	t.Run("unspecified bound listener address is rejected and closed", func(t *testing.T) {
		ln := &stubListener{addr: &net.TCPAddr{IP: net.IPv4zero, Port: 17420}}
		_, err := listenWith(
			"localhost:0",
			Config{},
			func(_, _ string) (*net.TCPAddr, error) {
				return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0}, nil
			},
			func(_, _ string) (net.Listener, error) {
				return ln, nil
			},
		)
		require.ErrorIs(t, err, ErrNotAdvertisable)
		require.True(t, ln.closed.Load())
	})
}

func TestStreamLayerHostnameAdvertiseAddr(t *testing.T) {
	t.Run("preserves unresolvable k8s statefulset dns hostname without startup lookup", func(t *testing.T) {
		const k8sHost = "statestore-0.statestore-headless.inngest.svc.cluster.local:9002"
		layer, err := Listen("0.0.0.0:0", Config{
			AdvertiseAddr: k8sHost,
		})
		require.NoError(t, err)
		defer func() { _ = layer.Close() }()
		require.Equal(t, "tcp", layer.Addr().Network())
		require.Equal(t, k8sHost, layer.Addr().String())
	})

	t.Run("substitutes bound listener port for hostname with port 0", func(t *testing.T) {
		const host = "statestore-0.statestore-headless.inngest.svc.cluster.local"
		layer, err := Listen("0.0.0.0:0", Config{
			AdvertiseAddr: net.JoinHostPort(host, "0"),
		})
		require.NoError(t, err)
		defer func() { _ = layer.Close() }()

		boundTCP, ok := layer.ln.Addr().(*net.TCPAddr)
		require.True(t, ok)
		require.NotZero(t, boundTCP.Port)

		advHost, advPort, err := net.SplitHostPort(layer.Addr().String())
		require.NoError(t, err)
		require.Equal(t, host, advHost)
		require.Equal(t, boundTCP.Port, mustAtoi(t, advPort))
	})

	t.Run("loopback only preserves localhost after verifying loopback resolution", func(t *testing.T) {
		layer, err := Listen("127.0.0.1:0", Config{
			AdvertiseAddr: "localhost:17421",
			LoopbackOnly:  true,
		})
		require.NoError(t, err)
		defer func() { _ = layer.Close() }()
		require.Equal(t, "localhost:17421", layer.Addr().String())

		// Poisoned localhost resolving to non-loopback must still be rejected.
		_, err = listenWith(
			"127.0.0.1:0",
			Config{AdvertiseAddr: "localhost:17421", LoopbackOnly: true},
			func(_, _ string) (*net.TCPAddr, error) {
				return &net.TCPAddr{IP: net.ParseIP("192.0.2.55"), Port: 17421}, nil
			},
			func(_, _ string) (net.Listener, error) {
				t.Fatal("listen should not be called when LoopbackOnly rejects resolved advertise addr")
				return nil, nil
			},
		)
		require.ErrorIs(t, err, clusternet.ErrLoopbackOnly)
	})

	t.Run("preserves fqdn hostname with trailing dot", func(t *testing.T) {
		const fqdn = "statestore-0.statestore-headless.inngest.svc.cluster.local.:9002"
		layer, err := Listen("0.0.0.0:0", Config{AdvertiseAddr: fqdn})
		require.NoError(t, err)
		defer func() { _ = layer.Close() }()
		require.Equal(t, fqdn, layer.Addr().String())
		require.True(t, IsHostnameAdvertiseAddr(fqdn))
	})

	t.Run("rejects malformed hostname advertise addresses and legacy numeric shorthands", func(t *testing.T) {
		for _, bad := range []string{
			"statestore-0.svc:99999",
			"statestore-0.svc:-1",
			"bad host:9002",
			"0:9002",
			"0.0:9002",
			"0.0.0:9002",
			"0x0:9002",
			"127.1:9002",
			"[foo.svc]:9002",
			"a/b:9002",
			"a\x00b:9002",
			"..:9002",
			"a..b:9002",
			"-bad:9002",
			"bad-:9002",
			"a@b:9002",
		} {
			require.False(t, IsHostnameAdvertiseAddr(bad), "addr=%q", bad)
			layer, err := Listen("127.0.0.1:0", Config{AdvertiseAddr: bad})
			require.Nil(t, layer, "addr=%q", bad)
			require.Error(t, err, "addr=%q", bad)
		}
	})
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	var n int
	for _, r := range s {
		require.True(t, r >= '0' && r <= '9', "non-digit port %q", s)
		n = n*10 + int(r-'0')
	}
	return n
}
