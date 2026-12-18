package raftcoord

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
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
	"github.com/inngest/inngest/pkg/clusternet/rafttls"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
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

func generateTestRaftPKI(t *testing.T, dnsName string) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-statestore-ca-" + dnsName},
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

	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	return caPEM, certPEM, keyPEM
}

func freeLoopbackAddrs(t *testing.T, n int) []string {
	t.Helper()
	lns := make([]net.Listener, 0, n)
	addrs := make([]string, 0, n)
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		lns = append(lns, ln)
		addrs = append(addrs, ln.Addr().String())
	}
	for _, ln := range lns {
		require.NoError(t, ln.Close())
	}
	return addrs
}

type probeServer struct {
	addr string
	rpcs atomic.Int64
}

func startProbeServer(t *testing.T, cfg Config) *probeServer {
	t.Helper()
	cfg.LoopbackOnly = true
	trans, err := tcpTransport("127.0.0.1:0", 2*time.Second, nil, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = trans.(raft.WithClose).Close() })

	s := &probeServer{addr: string(trans.LocalAddr())}
	go func() {
		for rpc := range trans.Consumer() {
			s.rpcs.Add(1)
			rpc.Respond(&raft.AppendEntriesResponse{Term: 1, Success: true}, nil)
		}
	}()
	return s
}

func probeAppendEntries(t *testing.T, target string, cfg Config) error {
	t.Helper()
	var trans raft.Transport
	var err error
	if cfg.RaftClientTLS != nil || cfg.TLSConfig != nil {
		cliTLS := cfg.RaftClientTLS
		if cliTLS == nil {
			cliTLS = cfg.TLSConfig
		}
		layer, listenErr := rafttls.Listen("127.0.0.1:0", rafttls.Config{
			ClientTLS:    cliTLS,
			LoopbackOnly: true,
		})
		require.NoError(t, listenErr)
		trans = raft.NewNetworkTransport(layer, 3, 2*time.Second, nil)
	} else {
		cfg.LoopbackOnly = true
		trans, err = tcpTransport("127.0.0.1:0", 2*time.Second, nil, cfg)
		require.NoError(t, err)
	}
	defer func() { _ = trans.(raft.WithClose).Close() }()

	var resp raft.AppendEntriesResponse
	return trans.AppendEntries("server", raft.ServerAddress(target), &raft.AppendEntriesRequest{
		RPCHeader: raft.RPCHeader{
			ProtocolVersion: raft.ProtocolVersionMax,
		},
	}, &resp)
}

func TestRaftTLSRequiresMTLS(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "statestore-raft")
	mtlsServer, mtlsClient, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-raft")
	require.NoError(t, err)
	oneWayServer, oneWayClient, err := tcp.PeerTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-raft")
	require.NoError(t, err)

	noCAsServer := mtlsServer.Clone()
	noCAsServer.ClientCAs = nil
	noCAsServer.GetConfigForClient = nil

	cases := []struct {
		name string
		cfg  Config
	}{
		{
			name: "server TLS without client TLS",
			cfg:  Config{RaftServerTLS: mtlsServer},
		},
		{
			name: "client TLS without server TLS",
			cfg:  Config{RaftClientTLS: mtlsClient},
		},
		{
			name: "one-way server TLS without RequireAndVerifyClientCert",
			cfg:  Config{RaftServerTLS: oneWayServer, RaftClientTLS: mtlsClient},
		},
		{
			name: "server mTLS without ClientCAs or GetConfigForClient",
			cfg:  Config{RaftServerTLS: noCAsServer, RaftClientTLS: mtlsClient},
		},
		{
			name: "client TLS without client certificate",
			cfg:  Config{RaftServerTLS: mtlsServer, RaftClientTLS: oneWayClient},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.LoopbackOnly = true
			_, err := tcpTransport("127.0.0.1:0", time.Second, nil, tc.cfg)
			require.Error(t, err)
		})
	}
}

func TestMTLSRejectsUntrustedPeers(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "statestore-raft")
	serverTLS, clientTLS, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-raft")
	require.NoError(t, err)

	// Build a second independent CA to simulate an untrusted peer.
	otherCAPEM, otherCertPEM, otherKeyPEM := generateTestRaftPKI(t, "statestore-raft")
	_, untrustedClientTLS, err := tcp.PeerMTLSFromPEM(otherCertPEM, otherKeyPEM, otherCAPEM, "statestore-raft")
	require.NoError(t, err)

	// Untrusted client cert that still trusts the real server CA.
	otherCert, err := tls.X509KeyPair(otherCertPEM, otherKeyPEM)
	require.NoError(t, err)
	wrongClientCertTLS := clientTLS.Clone()
	wrongClientCertTLS.Certificates = []tls.Certificate{otherCert}

	// Client trusting the server CA but presenting no client cert.
	noClientCertTLS, err := tcp.ClientTLSFromCA(caPEM, "statestore-raft")
	require.NoError(t, err)

	// Client expecting a mismatched ServerName.
	wrongServerNameTLS := clientTLS.Clone()
	wrongServerNameTLS.ServerName = "wrong-raft-name"

	// Client restricted to TLS 1.2 (server enforces TLS 1.3 minimum).
	tls12Client := clientTLS.Clone()
	tls12Client.MinVersion = tls.VersionTLS12
	tls12Client.MaxVersion = tls.VersionTLS12

	var logs syncLogBuf
	s := startProbeServer(t, Config{
		RaftServerTLS: serverTLS,
		RaftClientTLS: clientTLS,
		Logger:        logger.FromSlog(slog.New(slog.NewTextHandler(&logs, nil)), slog.LevelInfo),
	})

	require.Error(t, probeAppendEntries(t, s.addr, Config{}), "plaintext client must be rejected")
	require.Error(t, probeAppendEntries(t, s.addr, Config{RaftClientTLS: noClientCertTLS}), "missing client cert must be rejected")
	require.Error(t, probeAppendEntries(t, s.addr, Config{RaftClientTLS: wrongClientCertTLS}), "untrusted client cert must be rejected")
	require.Error(t, probeAppendEntries(t, s.addr, Config{RaftClientTLS: untrustedClientTLS}), "unknown CA must be rejected")
	require.Error(t, probeAppendEntries(t, s.addr, Config{RaftClientTLS: wrongServerNameTLS}), "wrong ServerName must be rejected")
	require.Error(t, probeAppendEntries(t, s.addr, Config{RaftClientTLS: tls12Client}), "TLS 1.2 client must be rejected")
	require.Zero(t, s.rpcs.Load(), "rejected peers must never reach Raft RPC handler")

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "refused inbound Raft connection")
	}, 5*time.Second, 15*time.Millisecond)

	// Valid mTLS client succeeds.
	require.NoError(t, probeAppendEntries(t, s.addr, Config{RaftClientTLS: clientTLS}))
	require.Equal(t, int64(1), s.rpcs.Load())
}

func TestTLSConfigFallback(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "statestore-raft")
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caPEM))

	sharedTLS := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ServerName:   "statestore-raft",
	}

	s := startProbeServer(t, Config{TLSConfig: sharedTLS})
	require.Error(t, probeAppendEntries(t, s.addr, Config{}))
	require.NoError(t, probeAppendEntries(t, s.addr, Config{TLSConfig: sharedTLS}))
	require.Equal(t, int64(1), s.rpcs.Load())
}

func TestStalledPeerDoesNotBlockAccept(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "statestore-raft")
	serverTLS, clientTLS, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-raft")
	require.NoError(t, err)

	s := startProbeServer(t, Config{
		RaftServerTLS:        serverTLS,
		RaftClientTLS:        clientTLS,
		RaftHandshakeTimeout: 3 * time.Second,
	})

	for range 3 {
		stalled, dialErr := net.Dial("tcp", s.addr)
		require.NoError(t, dialErr)
		defer stalled.Close()
	}
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	require.NoError(t, probeAppendEntries(t, s.addr, Config{RaftClientTLS: clientTLS}))
	require.Less(t, time.Since(start), 2*time.Second)
	require.Equal(t, int64(1), s.rpcs.Load())
}

func TestMTLSClusterElectsLeaderAndReplicates(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "statestore-raft")
	serverTLS, clientTLS, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore-raft")
	require.NoError(t, err)

	raftAddrs := freeLoopbackAddrs(t, 3)
	peers := make([]Peer, 3)
	for i := range 3 {
		id := fmt.Sprintf("tls-n%d", i)
		peers[i] = Peer{
			ID:       id,
			RaftAddr: raftAddrs[i],
			Addr:     fmt.Sprintf("127.0.0.1:%d", 17000+i),
			Voter:    true,
		}
	}

	sp := NewStaticNet(sys.NewRealClock())
	coords := make([]*RaftCoordinator, 3)
	for i, p := range peers {
		c, newErr := sp.Start(Config{
			ID:            p.ID,
			Addr:          p.Addr,
			RaftAddr:      p.RaftAddr,
			Peers:         peers,
			InMemory:      true,
			RaftServerTLS: serverTLS,
			RaftClientTLS: clientTLS,
			LoopbackOnly:  true,
			TuneRaft:      fastInternalRaft,
		})
		require.NoError(t, newErr)
		coords[i] = c
	}
	t.Cleanup(func() {
		for _, c := range coords {
			_ = c.Close()
		}
	})

	var lead *RaftCoordinator
	require.Eventually(t, func() bool {
		lead = nil
		for _, c := range coords {
			if c.IsLeader() {
				lead = c
				break
			}
		}
		if lead == nil {
			return false
		}
		for _, c := range coords {
			if c.LeaderID() == "" {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = lead.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: peers[0].ID, Addr: peers[0].Addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: peers[1].ID, Addr: peers[1].Addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: peers[2].ID, Addr: peers[2].Addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 3,
	})
	require.NoError(t, err)

	for _, c := range coords {
		tbl, watchErr := c.Watch(ctx, 0)
		require.NoError(t, watchErr)
		require.Equal(t, uint64(1), tbl.Version)
	}

	// Plaintext dial to any cluster node must fail.
	require.Error(t, probeAppendEntries(t, raftAddrs[0], Config{}))
}

func TestLoopbackOnlyEnforcement(t *testing.T) {
	require.True(t, IsLoopbackAddr("127.0.0.1:7000"))
	require.True(t, IsLoopbackAddr("[::1]:7000"))
	require.True(t, IsLoopbackAddr("localhost:7000"))
	require.False(t, IsLoopbackAddr("0.0.0.0:7000"))
	require.False(t, IsLoopbackAddr("[::]:7000"))
	require.False(t, IsLoopbackAddr(":7000"))
	require.False(t, IsLoopbackAddr("10.0.0.1:7000"))
	require.False(t, IsLoopbackAddr("example.com:7000"))
	require.False(t, IsLoopbackAddr("not-a-host-port"))

	_, err := tcpTransport("0.0.0.0:0", time.Second, nil, Config{LoopbackOnly: true})
	require.ErrorIs(t, err, ErrLoopbackOnly)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	layer := rafttls.NewStreamLayer(ln, ln.Addr(), rafttls.Config{
		LoopbackOnly: true,
	})
	_, err = layer.Dial("192.0.2.1:7000", 100*time.Millisecond)
	require.ErrorIs(t, err, ErrLoopbackOnly)
}

func TestRaftAdvertiseAddr(t *testing.T) {
	// Plaintext bind on 0.0.0.0:0 with explicit loopback RaftAdvertiseAddr.
	advPort := freeLoopbackAddrs(t, 1)[0]
	trans, err := tcpTransport("0.0.0.0:0", time.Second, nil, Config{
		RaftAdvertiseAddr: advPort,
	})
	require.NoError(t, err)
	require.Equal(t, raft.ServerAddress(advPort), trans.LocalAddr())
	require.NoError(t, trans.(raft.WithClose).Close())

	// Plaintext bind on 0.0.0.0:0 with RaftAdvertiseAddr port 0 substitutes the bound port.
	transZero, err := tcpTransport("0.0.0.0:0", time.Second, nil, Config{
		RaftAdvertiseAddr: "127.0.0.1:0",
	})
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(string(transZero.LocalAddr()))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
	require.NotEqual(t, "0", port)
	require.NoError(t, transZero.(raft.WithClose).Close())

	// LoopbackOnly rejects a non-loopback RaftAdvertiseAddr even when bind is loopback.
	_, err = tcpTransport("127.0.0.1:0", time.Second, nil, Config{
		RaftAdvertiseAddr: "10.0.0.5:7000",
		LoopbackOnly:      true,
	})
	require.ErrorIs(t, err, ErrLoopbackOnly)

	// Full RaftCoordinator binding 0.0.0.0:0 with a separate RaftAdvertiseAddr
	// propagates the advertised address into RaftAddr(), LocalAddr(), and Raft configuration.
	c, err := New(Config{
		ID:                "adv-n1",
		Addr:              "127.0.0.1:17901",
		RaftAddr:          "0.0.0.0:0",
		RaftAdvertiseAddr: advPort,
		Peers: []Peer{
			{ID: "adv-n1", RaftAddr: "0.0.0.0:0", Addr: "127.0.0.1:17901", Voter: true},
		},
		InMemory: true,
		TuneRaft: fastInternalRaft,
	})
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	require.Equal(t, advPort, c.RaftAddr())
	require.Equal(t, raft.ServerAddress(advPort), c.ownedTrans.LocalAddr())

	cfg, err := c.Configuration()
	require.NoError(t, err)
	require.Len(t, cfg.Servers, 1)
	require.Equal(t, raft.ServerAddress(advPort), cfg.Servers[0].Address)
}

func TestRaftAdvertiseAddrPreservesHostname(t *testing.T) {
	const k8sHost = "statestore-0.statestore-headless.inngest.svc.cluster.local:9002"

	// Plaintext tcpTransport preserves a DNS hostname verbatim without eager DNS lookup.
	trans, err := tcpTransport("0.0.0.0:0", time.Second, nil, Config{
		RaftAdvertiseAddr: k8sHost,
	})
	require.NoError(t, err)
	require.Equal(t, raft.ServerAddress(k8sHost), trans.LocalAddr())
	require.NoError(t, trans.(raft.WithClose).Close())

	// Plaintext tcpTransport substitutes port 0 while preserving the DNS hostname.
	const hostOnly = "statestore-1.statestore-headless.inngest.svc.cluster.local"
	transZero, err := tcpTransport("0.0.0.0:0", time.Second, nil, Config{
		RaftAdvertiseAddr: net.JoinHostPort(hostOnly, "0"),
	})
	require.NoError(t, err)
	gotHost, gotPort, err := net.SplitHostPort(string(transZero.LocalAddr()))
	require.NoError(t, err)
	require.Equal(t, hostOnly, gotHost)
	require.NotEqual(t, "0", gotPort)
	require.NoError(t, transZero.(raft.WithClose).Close())

	// mTLS tcpTransport preserves the DNS hostname verbatim.
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "statestore.inngest.svc.cluster.local")
	serverTLS, clientTLS, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore.inngest.svc.cluster.local")
	require.NoError(t, err)
	tlsTrans, err := tcpTransport("0.0.0.0:0", time.Second, nil, Config{
		RaftAdvertiseAddr: k8sHost,
		RaftServerTLS:     serverTLS,
		RaftClientTLS:     clientTLS,
	})
	require.NoError(t, err)
	require.Equal(t, raft.ServerAddress(k8sHost), tlsTrans.LocalAddr())
	require.NoError(t, tlsTrans.(raft.WithClose).Close())

	// Plaintext and mTLS tcpTransport reject legacy numeric shorthands like "0:9002".
	for _, bad := range []string{"0:9002", "0.0:9002", "0x0:9002", "[foo.svc]:9002"} {
		_, err := tcpTransport("127.0.0.1:0", time.Second, nil, Config{RaftAdvertiseAddr: bad})
		require.Error(t, err, "plaintext bad=%q", bad)
		_, err = tcpTransport("127.0.0.1:0", time.Second, nil, Config{
			RaftAdvertiseAddr: bad,
			RaftServerTLS:     serverTLS,
			RaftClientTLS:     clientTLS,
		})
		require.Error(t, err, "mtls bad=%q", bad)
	}

	// Full RaftCoordinator propagates the DNS hostname into RaftAddr() and Raft configuration.
	c, err := New(Config{
		ID:                "statestore-0",
		Addr:              "statestore-0.statestore-headless.inngest.svc.cluster.local:9001",
		RaftAddr:          "0.0.0.0:0",
		RaftAdvertiseAddr: k8sHost,
		Peers: []Peer{
			{
				ID:       "statestore-0",
				RaftAddr: k8sHost,
				Addr:     "statestore-0.statestore-headless.inngest.svc.cluster.local:9001",
				Voter:    true,
			},
		},
		InMemory: true,
		TuneRaft: fastInternalRaft,
	})
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	require.Equal(t, k8sHost, c.RaftAddr())
	require.Equal(t, raft.ServerAddress(k8sHost), c.ownedTrans.LocalAddr())
	cfg, err := c.Configuration()
	require.NoError(t, err)
	require.Len(t, cfg.Servers, 1)
	require.Equal(t, raft.ServerAddress(k8sHost), cfg.Servers[0].Address)
}

// dynamicHostStreamLayer wraps a rafttls.StreamLayer with a dynamic DNS-like
// routing table so Dial resolves stable logical hostnames to changing TCP
// endpoints (simulating Kubernetes StatefulSet pod IP churn behind a headless
// Service DNS record).
type dynamicHostStreamLayer struct {
	inner  *rafttls.StreamLayer
	lookup func(raft.ServerAddress) raft.ServerAddress
}

func (d *dynamicHostStreamLayer) Accept() (net.Conn, error) { return d.inner.Accept() }
func (d *dynamicHostStreamLayer) Close() error              { return d.inner.Close() }
func (d *dynamicHostStreamLayer) Addr() net.Addr            { return d.inner.Addr() }
func (d *dynamicHostStreamLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	return d.inner.Dial(d.lookup(address), timeout)
}

type dnsNetAddr string

func (a dnsNetAddr) Network() string { return "tcp" }
func (a dnsNetAddr) String() string  { return string(a) }

// TestMTLSClusterDNSRedialAfterIPChange verifies end-to-end TCP+mTLS Raft
// replication when all nodes advertise stable DNS hostnames and a follower
// restarts onto a brand-new TCP endpoint behind the same DNS hostname.
func TestMTLSClusterDNSRedialAfterIPChange(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestRaftPKI(t, "statestore.inngest.svc.cluster.local")
	serverTLS, clientTLS, err := tcp.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, "statestore.inngest.svc.cluster.local")
	require.NoError(t, err)

	var (
		dnsMu sync.RWMutex
		dns   = map[raft.ServerAddress]raft.ServerAddress{}
	)
	resolve := func(a raft.ServerAddress) raft.ServerAddress {
		dnsMu.RLock()
		defer dnsMu.RUnlock()
		if target, ok := dns[a]; ok {
			return target
		}
		return a
	}
	setDNS := func(host, tcpAddr string) {
		dnsMu.Lock()
		dns[raft.ServerAddress(host)] = raft.ServerAddress(tcpAddr)
		dnsMu.Unlock()
	}

	makeDNSTransport := func(t *testing.T, dnsHost string) raft.Transport {
		t.Helper()
		ln, lerr := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, lerr)
		setDNS(dnsHost, ln.Addr().String())
		sl := rafttls.NewStreamLayer(ln, dnsNetAddr(dnsHost), rafttls.Config{
			ServerTLS: serverTLS,
			ClientTLS: clientTLS,
		})
		return raft.NewNetworkTransport(&dynamicHostStreamLayer{inner: sl, lookup: resolve}, 3, 2*time.Second, io.Discard)
	}

	hosts := []string{
		"ss-0.ss-headless.inngest.svc.cluster.local:9002",
		"ss-1.ss-headless.inngest.svc.cluster.local:9002",
		"ss-2.ss-headless.inngest.svc.cluster.local:9002",
	}
	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	peers := make([]Peer, 3)
	for i := range 3 {
		peers[i] = Peer{
			ID:       fmt.Sprintf("ss-%d", i),
			RaftAddr: hosts[i],
			Addr:     fmt.Sprintf("127.0.0.1:%d", 17400+i),
			Voter:    true,
		}
	}

	sp := NewStaticNet(sys.NewRealClock())
	coords := make([]*RaftCoordinator, 3)
	transports := make([]raft.Transport, 3)
	startNode := func(i int) *RaftCoordinator {
		trans := makeDNSTransport(t, hosts[i])
		transports[i] = trans
		c, cerr := sp.Start(Config{
			ID:                peers[i].ID,
			Addr:              peers[i].Addr,
			RaftAddr:          hosts[i],
			RaftAdvertiseAddr: hosts[i],
			Peers:             peers,
			RaftTransport:     trans,
			DataDir:           dirs[i],
			TuneRaft:          mdDiskRaft,
		})
		require.NoError(t, cerr)
		return c
	}
	for i := range 3 {
		coords[i] = startNode(i)
	}
	t.Cleanup(func() {
		for i, c := range coords {
			if c != nil {
				_ = c.Close()
			}
			if transports[i] != nil {
				_ = transports[i].(raft.WithClose).Close()
			}
		}
	})

	var leadIdx int
	require.Eventually(t, func() bool {
		for i, c := range coords {
			if c.IsLeader() {
				leadIdx = i
				return true
			}
		}
		return false
	}, 20*time.Second, 20*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err = coords[leadIdx].Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: peers[0].ID, Addr: peers[0].Addr, AZ: "az-a", BootID: "b0", Voter: true},
			{ID: peers[1].ID, Addr: peers[1].Addr, AZ: "az-b", BootID: "b1", Voter: true},
			{ID: peers[2].ID, Addr: peers[2].Addr, AZ: "az-c", BootID: "b2", Voter: true},
		},
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	// Stop a follower (closing its old TCP endpoint), then restart it on a new
	// TCP endpoint behind the exact same DNS hostname and persisted DataDir.
	victimIdx := (leadIdx + 1) % 3
	oldEndpoint := resolve(raft.ServerAddress(hosts[victimIdx]))
	require.NoError(t, coords[victimIdx].Close())
	require.NoError(t, transports[victimIdx].(raft.WithClose).Close())
	coords[victimIdx] = nil
	transports[victimIdx] = nil

	coords[victimIdx] = startNode(victimIdx)
	newEndpoint := resolve(raft.ServerAddress(hosts[victimIdx]))
	require.NotEqual(t, oldEndpoint, newEndpoint, "restarted follower must bind a new underlying TCP endpoint")

	// Commit a new write on the leader; HashiCorp Raft must drop the stale
	// pooled connection, re-resolve DNS via Dial, complete mTLS, and replicate.
	wantTbl, err := coords[leadIdx].Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: cluster.NodeRow{
			ID:     peers[victimIdx].ID,
			Addr:   peers[victimIdx].Addr,
			AZ:     "az-b",
			BootID: "b-restarted",
			Voter:  true,
		},
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		tbl := coords[victimIdx].Table()
		return tbl != nil && tbl.Version >= wantTbl.Version
	}, 15*time.Second, 20*time.Millisecond, "leader must redial DNS hostname over mTLS after underlying IP/port change")
}
