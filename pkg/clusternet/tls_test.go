package clusternet

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t testing.TB, cn string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

type leafSpec struct {
	serial   int64
	name     string
	notAfter time.Time
	usages   []x509.ExtKeyUsage
}

func (ca *testCA) issue(t testing.TB, l leafSpec) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	if l.notAfter.IsZero() {
		l.notAfter = time.Now().Add(time.Hour)
	}
	if l.usages == nil {
		l.usages = []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
			x509.ExtKeyUsageClientAuth,
		}
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(l.serial),
		Subject:      pkix.Name{CommonName: l.name},
		DNSNames:     []string{l.name},
		NotBefore:    l.notAfter.Add(-2 * time.Hour),
		NotAfter:     l.notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  l.usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func writeTestFile(t testing.TB, dir, name string, data []byte) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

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

func (b *syncLogBuf) logger() logger.Logger {
	return logger.FromSlog(slog.New(slog.NewTextHandler(b, nil)), slog.LevelInfo)
}

func startTLSServer(t *testing.T, serverTLS *tls.Config) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				if tc, ok := conn.(*tls.Conn); ok {
					_ = tc.Handshake()
				}
				var b [1]byte
				_, _ = conn.Read(b[:])
			}(c)
		}
	}()
	return ln.Addr().String()
}

func dialPeerSerial(t *testing.T, addr string, clientTLS *tls.Config) (int64, error) {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, clientTLS)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	return c.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), nil
}

func TestIsLoopbackAddrAndNetAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:7000", "127.1.2.3:80", "[::1]:7000", "localhost:7000", "LOCALHOST:7000"} {
		require.True(t, IsLoopbackAddr(ok), ok)
	}
	for _, bad := range []string{"", ":7000", "0.0.0.0:7000", "[::]:7000", "10.0.0.1:7000", "example.com:7000", "not-a-host-port"} {
		require.False(t, IsLoopbackAddr(bad), bad)
	}

	require.False(t, IsLoopbackNetAddr(nil))
	require.True(t, IsLoopbackNetAddr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7000}))
	require.True(t, IsLoopbackNetAddr(&net.TCPAddr{IP: net.ParseIP("::1"), Port: 7000}))
	require.False(t, IsLoopbackNetAddr(&net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 7000}))
	require.False(t, IsLoopbackNetAddr(&net.TCPAddr{Port: 7000}))
}

func TestCloneTLSConfigAndPEMBuilders(t *testing.T) {
	require.Nil(t, CloneTLSConfig(nil))

	base := &tls.Config{ServerName: "cluster.local"}
	cloned := CloneTLSConfig(base)
	require.Equal(t, uint16(tls.VersionTLS13), cloned.MinVersion)
	require.Equal(t, uint16(0), base.MinVersion, "input config must not be mutated")

	explicit := CloneTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12})
	require.Equal(t, uint16(tls.VersionTLS12), explicit.MinVersion)

	ca := newTestCA(t, "test-ca")
	certPEM, keyPEM := ca.issue(t, leafSpec{serial: 10, name: "cluster.local"})

	srvTLS, cliTLS, err := PeerTLSFromPEM(certPEM, keyPEM, ca.pem, "cluster.local")
	require.NoError(t, err)
	require.Equal(t, uint16(tls.VersionTLS13), srvTLS.MinVersion)
	require.Equal(t, uint16(tls.VersionTLS13), cliTLS.MinVersion)
	addr := startTLSServer(t, srvTLS)
	serial, err := dialPeerSerial(t, addr, cliTLS)
	require.NoError(t, err)
	require.Equal(t, int64(10), serial)

	mtlsSrv, mtlsCli, err := PeerMTLSFromPEM(certPEM, keyPEM, ca.pem, "cluster.local")
	require.NoError(t, err)
	require.Equal(t, tls.RequireAndVerifyClientCert, mtlsSrv.ClientAuth)
	mtlsAddr := startTLSServer(t, mtlsSrv)
	serial, err = dialPeerSerial(t, mtlsAddr, mtlsCli)
	require.NoError(t, err)
	require.Equal(t, int64(10), serial)

	// Invalid PEM inputs fail cleanly.
	_, err = ServerTLSFromPEM([]byte("bad"), keyPEM)
	require.Error(t, err)
	_, err = ClientTLSFromCA([]byte("bad"), "cluster.local")
	require.Error(t, err)
	_, _, err = PeerMTLSFromPEM(certPEM, keyPEM, []byte("bad"), "cluster.local")
	require.Error(t, err)
}

func TestTLSFilesHotReloadAndPartialWrite(t *testing.T) {
	dir := t.TempDir()
	ca1 := newTestCA(t, "ca-1")
	ca2 := newTestCA(t, "ca-2")

	// Validation errors.
	_, err := NewTLSFiles("", "", "", nil)
	require.Error(t, err)
	_, err = NewTLSFiles("only-cert.pem", "", "", nil)
	require.Error(t, err)

	// Simulate Kubernetes secret volume ..data symlink rotation.
	gen := 0
	swap := func(certPEM, keyPEM, caPEM []byte) {
		gen++
		sub := filepath.Join(dir, "gen"+string(rune('0'+gen)))
		writeTestFile(t, sub, "tls.crt", certPEM)
		writeTestFile(t, sub, "tls.key", keyPEM)
		writeTestFile(t, sub, "ca.crt", caPEM)
		tmp := filepath.Join(dir, "..data_tmp")
		require.NoError(t, os.Symlink(filepath.Base(sub), tmp))
		require.NoError(t, os.Rename(tmp, filepath.Join(dir, "..data")))
	}

	cert1, key1 := ca1.issue(t, leafSpec{serial: 101, name: "cluster.local"})
	swap(cert1, key1, ca1.pem)
	for _, name := range []string{"tls.crt", "tls.key", "ca.crt"} {
		require.NoError(t, os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)))
	}

	var logs syncLogBuf
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	caPath := filepath.Join(dir, "ca.crt")

	files, err := NewTLSFiles(certPath, keyPath, caPath, logs.logger())
	require.NoError(t, err)

	serverTLS, err := files.ServerConfig(true)
	require.NoError(t, err)
	clientTLS, err := files.ClientConfig("cluster.local", true)
	require.NoError(t, err)
	addr := startTLSServer(t, serverTLS)

	serial, err := dialPeerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(101), serial)

	// Rotate both leaf cert and CA bundle.
	cert2, key2 := ca2.issue(t, leafSpec{serial: 202, name: "cluster.local"})
	swap(cert2, key2, ca2.pem)

	serial, err = dialPeerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(202), serial)

	// A client pinned to the old CA must now fail verification.
	oldCli, err := ClientTLSFromCA(ca1.pem, "cluster.local")
	require.NoError(t, err)
	_, err = dialPeerSerial(t, addr, oldCli)
	require.Error(t, err)

	// Partial/corrupted cert write keeps last good cert active and logs once.
	swap(cert2[:len(cert2)/2], key2, ca2.pem)
	serial, err = dialPeerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(202), serial)
	require.Contains(t, logs.String(), "cannot reload the TLS certificate")

	// Subsequent valid rotation succeeds.
	cert3, key3 := ca2.issue(t, leafSpec{serial: 303, name: "cluster.local"})
	swap(cert3, key3, ca2.pem)
	serial, err = dialPeerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(303), serial)

	// ServerTLSFromFiles and ClientTLSFromCAFile convenience wrappers work.
	fileSrv, err := ServerTLSFromFiles(certPath, keyPath)
	require.NoError(t, err)
	fileCli, err := ClientTLSFromCAFile(caPath, "cluster.local")
	require.NoError(t, err)
	fileAddr := startTLSServer(t, fileSrv)
	serial, err = dialPeerSerial(t, fileAddr, fileCli)
	require.NoError(t, err)
	require.Equal(t, int64(303), serial)
}
