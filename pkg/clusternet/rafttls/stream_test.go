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
