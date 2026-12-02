package tcp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

// TestMain stops the goroutine that sends the transport metrics.  the tests
// read the dial counters, and that goroutine sets them to zero each second.
func TestMain(m *testing.M) {
	stats.once.Do(func() {})
	os.Exit(m.Run())
}

// testCA signs test certificates.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t testing.TB) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

// leaf is the template of a certificate that a testCA signs.
type leaf struct {
	serial   int64
	name     string
	notAfter time.Time
	usages   []x509.ExtKeyUsage
}

func (ca *testCA) issue(t testing.TB, l leaf) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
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
	der, err := x509.CreateCertificate(cryptorand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// writeTLSFiles writes a certificate, its key and a CA bundle into dir.
func writeTLSFiles(t testing.TB, dir string, certPEM, keyPEM, caPEM []byte) (certFile, keyFile, caFile string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	caFile = filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))
	require.NoError(t, os.WriteFile(caFile, caPEM, 0o600))
	return certFile, keyFile, caFile
}

// logBuffer is a log that tests read.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) logger() logger.Logger {
	return logger.FromSlog(slog.New(slog.NewTextHandler(b, nil)), slog.LevelInfo)
}

func (b *logBuffer) debugLogger() logger.Logger {
	return logger.FromSlog(slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})), slog.LevelDebug)
}

// TestPasswordLengths checks that the listener keeps only the SHA-256
// digests of its passwords, accepts each of them and refuses a password
// that is shorter, longer or different.
func TestPasswordLengths(t *testing.T) {
	long := strings.Repeat("p", authMaxPassLen)
	srv := &Transport{
		Password: "a",
		AcceptedPasswords: []string{
			"abcdefgh",
			long,
			"a",
			"",
		},
	}
	accepted := make(chan cluster.Stream, 8)
	ln, err := srv.Listen("127.0.0.1:0", func(s cluster.Stream) { accepted <- s })
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	l := ln.(*Listener)
	require.Equal(t, [][sha256.Size]byte{
		sha256.Sum256([]byte("a")),
		sha256.Sum256([]byte("abcdefgh")),
		sha256.Sum256([]byte(long)),
	}, l.auth.digests)
	addr := l.Addr().String()

	for _, pw := range []string{"a", "abcdefgh", long} {
		c, err := (&Transport{Password: pw}).Dial(context.Background(), addr)
		require.NoError(t, err, "password of %d bytes", len(pw))
		_ = c.Close()
		_ = soon(t, accepted).Close()
	}
	for _, pw := range []string{"b", "ab", "abcdefg", "abcdefghi", "ABCDEFGH", long[1:], long[1:] + "q"} {
		_, err := (&Transport{Password: pw}).Dial(context.Background(), addr)
		require.ErrorIs(t, err, ErrAuthFailed, "password of %d bytes", len(pw))
	}
}

// TestDialAuthFailedCounter checks that a dial refused for a wrong password
// or a certificate counts as auth_failed and a dial to a closed port counts
// as failed.
func TestDialAuthFailedCounter(t *testing.T) {
	ca := newTestCA(t)
	certPEM, keyPEM := ca.issue(t, leaf{
		serial: 2,
		name:   "constraint-store",
	})
	serverTLS, clientTLS, err := PeerTLSFromPEM(certPEM, keyPEM, ca.pem, "constraint-store")
	require.NoError(t, err)
	ln, err := (&Transport{
		ServerTLS: serverTLS,
		Password:  "right",
		Logger:    logger.VoidLogger(),
	}).Listen("127.0.0.1:0", func(s cluster.Stream) { _ = s.Close() })
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	addr := ln.(*Listener).Addr().String()

	counts := func() (authFailed, failed int64) {
		return stats.dials[dialAuthFailed].Load(), stats.dials[dialFailed].Load()
	}
	authBefore, failedBefore := counts()

	_, err = (&Transport{
		ClientTLS: clientTLS,
		Password:  "wrong",
	}).Dial(context.Background(), addr)
	require.ErrorIs(t, err, ErrAuthFailed)
	a, f := counts()
	require.Equal(t, authBefore+1, a, "wrong password")
	require.Equal(t, failedBefore, f)

	otherTLS, err := ClientTLSFromCA(newTestCA(t).pem, "constraint-store")
	require.NoError(t, err)
	_, err = (&Transport{
		ClientTLS: otherTLS,
		Password:  "right",
	}).Dial(context.Background(), addr)
	require.ErrorIs(t, err, cluster.ErrDialRefused)
	a, f = counts()
	require.Equal(t, authBefore+2, a, "certificate of another CA")
	require.Equal(t, failedBefore, f)

	closed, err := New().Listen("127.0.0.1:0", func(cluster.Stream) {})
	require.NoError(t, err)
	closedAddr := closed.(*Listener).Addr().String()
	require.NoError(t, closed.Close())
	_, err = New().Dial(context.Background(), closedAddr)
	require.ErrorIs(t, err, cluster.ErrDialRefused)
	a, f = counts()
	require.Equal(t, authBefore+2, a)
	require.Equal(t, failedBefore+1, f, "closed port")
}

// TestRefusalLog checks that the listener writes one line for refused
// connections in each 10 seconds, with the address of the peer and the
// reason.
func TestRefusalLog(t *testing.T) {
	var logs logBuffer
	ln, err := (&Transport{
		Password: "right",
		Logger:   logs.logger(),
	}).Listen("127.0.0.1:0", func(s cluster.Stream) { _ = s.Close() })
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	addr := ln.(*Listener).Addr().String()

	for range 3 {
		_, err := (&Transport{Password: "wrong"}).Dial(context.Background(), addr)
		require.ErrorIs(t, err, ErrAuthFailed)
	}
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "wrong password")
	}, 5*time.Second, 10*time.Millisecond)
	out := logs.String()
	require.Equal(t, 1, strings.Count(out, "refused a connection"), out)
	require.Contains(t, out, "remote=127.0.0.1:")

	var tlsLogs logBuffer
	ca := newTestCA(t)
	certPEM, keyPEM := ca.issue(t, leaf{
		serial: 2,
		name:   "constraint-store",
	})
	serverTLS, err := ServerTLSFromPEM(certPEM, keyPEM)
	require.NoError(t, err)
	tlsLn, err := (&Transport{
		ServerTLS: serverTLS,
		Logger:    tlsLogs.logger(),
	}).Listen("127.0.0.1:0", func(s cluster.Stream) { _ = s.Close() })
	require.NoError(t, err)
	t.Cleanup(func() { _ = tlsLn.Close() })
	c, err := New().Dial(context.Background(), tlsLn.(*Listener).Addr().String())
	require.NoError(t, err)
	_ = c.Send(cluster.Ack{LSN: 1})
	_, err = c.Recv()
	require.Error(t, err)
	_ = c.Close()
	require.Eventually(t, func() bool {
		return strings.Contains(tlsLogs.String(), "TLS handshake")
	}, 5*time.Second, 10*time.Millisecond)

	// A peer closing the socket before sending a ClientHello (for example, a
	// cancelled discovery probe) must not emit the scary credentials warning.
	var abortLogs logBuffer
	abortLn, err := (&Transport{
		ServerTLS: serverTLS,
		Logger:    abortLogs.debugLogger(),
	}).Listen("127.0.0.1:0", func(s cluster.Stream) { _ = s.Close() })
	require.NoError(t, err)
	t.Cleanup(func() { _ = abortLn.Close() })
	raw, err := net.Dial("tcp", abortLn.(*Listener).Addr().String())
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	require.Eventually(t, func() bool {
		return strings.Contains(abortLogs.String(), "peer closed connection during handshake")
	}, 5*time.Second, 10*time.Millisecond)
	require.NotContains(t, abortLogs.String(), "refused a connection")
}

// tlsListen starts a listener with serverTLS that accepts every stream.
func tlsListen(t testing.TB, serverTLS *tls.Config) string {
	t.Helper()
	ln, err := (&Transport{
		ServerTLS: serverTLS,
		Logger:    logger.VoidLogger(),
	}).Listen("127.0.0.1:0", func(s cluster.Stream) {
		go func() {
			// the stream ends when the client closes the connection.
			_, _ = s.Recv()
			_ = s.Close()
		}()
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln.(*Listener).Addr().String()
}

// peerSerial runs one TLS handshake with clientTLS and returns the serial
// number of the server certificate.
func peerSerial(t testing.TB, addr string, clientTLS *tls.Config) (int64, error) {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, clientTLS)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	return c.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), nil
}

// TestTLSFilesVerify checks that a client config from TLSFiles does the
// full check of the server certificate.  it refuses a certificate of
// another CA, with another name, that expired, or that is not for servers.
// with client certificates on, the server refuses a client without one and
// a client with a certificate of another CA.
func TestTLSFilesVerify(t *testing.T) {
	ca := newTestCA(t)
	other := newTestCA(t)
	dir := t.TempDir()
	certPEM, keyPEM := ca.issue(t, leaf{
		serial: 2,
		name:   "constraint-store",
	})
	certFile, keyFile, caFile := writeTLSFiles(t, filepath.Join(dir, "good"), certPEM, keyPEM, ca.pem)
	files, err := NewTLSFiles(certFile, keyFile, caFile, logger.VoidLogger())
	require.NoError(t, err)
	clientTLS, err := files.ClientConfig("constraint-store", false)
	require.NoError(t, err)

	server := func(t *testing.T, signer *testCA, l leaf) string {
		certPEM, keyPEM := signer.issue(t, l)
		serverTLS, err := ServerTLSFromPEM(certPEM, keyPEM)
		require.NoError(t, err)
		return tlsListen(t, serverTLS)
	}

	serial, err := peerSerial(t, server(t, ca, leaf{
		serial: 3,
		name:   "constraint-store",
	}), clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(3), serial)

	refused := map[string]string{
		"another CA": server(t, other, leaf{
			serial: 4,
			name:   "constraint-store",
		}),
		"another name": server(t, ca, leaf{
			serial: 5,
			name:   "wrong-name",
		}),
		"expired": server(t, ca, leaf{
			serial:   6,
			name:     "constraint-store",
			notAfter: time.Now().Add(-time.Minute),
		}),
		"client only": server(t, ca, leaf{
			serial: 7,
			name:   "constraint-store",
			usages: []x509.ExtKeyUsage{
				x509.ExtKeyUsageClientAuth,
			},
		}),
	}
	for name, addr := range refused {
		_, err := peerSerial(t, addr, clientTLS)
		var verr *tls.CertificateVerificationError
		require.ErrorAs(t, err, &verr, name)
		require.Equal(t, dialAuthFailed, failedDial(err), name)
	}

	// an empty server name and a dial to an IP address leave no name to
	// check, so the client refuses.
	noName, err := files.ClientConfig("", false)
	require.NoError(t, err)
	_, err = peerSerial(t, server(t, ca, leaf{
		serial: 8,
		name:   "constraint-store",
	}), noName)
	require.ErrorContains(t, err, "no TLS server name")

	// client certificates.
	mtlsServer, err := files.ServerConfig(true)
	require.NoError(t, err)
	mtlsAddr := tlsListen(t, mtlsServer)
	mtlsClient, err := files.ClientConfig("constraint-store", true)
	require.NoError(t, err)
	tr := &Transport{
		ClientTLS: mtlsClient,
	}
	s, err := tr.Dial(context.Background(), mtlsAddr)
	require.NoError(t, err)
	require.NoError(t, s.Send(cluster.Ack{LSN: 1}))
	_ = s.Close()

	recvFails := func(clientTLS *tls.Config) {
		t.Helper()
		s, err := (&Transport{ClientTLS: clientTLS}).Dial(context.Background(), mtlsAddr)
		if err != nil {
			return
		}
		defer s.Close()
		_ = s.Send(cluster.Ack{LSN: 1})
		_, err = s.Recv()
		require.Error(t, err)
	}
	recvFails(clientTLS)
	otherCert, otherKey := other.issue(t, leaf{
		serial: 9,
		name:   "constraint-store",
	})
	otherFiles, err := NewTLSFiles(
		writeFile(t, dir, "other.crt", otherCert),
		writeFile(t, dir, "other.key", otherKey),
		caFile,
		logger.VoidLogger(),
	)
	require.NoError(t, err)
	otherClient, err := otherFiles.ClientConfig("constraint-store", true)
	require.NoError(t, err)
	recvFails(otherClient)
}

func writeFile(t testing.TB, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// TestTLSFilesRotate rotates the certificate and the CA bundle the way a
// Kubernetes secret volume does.  the volume points the ..data symbolic link
// at a new directory.  new handshakes use the new certificate and trust the
// new CA.  a file that does not parse keeps the last good certificate in use
// and writes a log line.
func TestTLSFilesRotate(t *testing.T) {
	dir := t.TempDir()
	ca1 := newTestCA(t)
	ca2 := newTestCA(t)

	// swap points ..data at a new directory with the files, as the kubelet does.
	gen := 0
	swap := func(certPEM, keyPEM, caPEM []byte) {
		gen++
		name := "gen" + string(rune('0'+gen))
		writeTLSFiles(t, filepath.Join(dir, name), certPEM, keyPEM, caPEM)
		tmp := filepath.Join(dir, "..data_tmp")
		require.NoError(t, os.Symlink(name, tmp))
		require.NoError(t, os.Rename(tmp, filepath.Join(dir, "..data")))
	}
	cert1, key1 := ca1.issue(t, leaf{
		serial: 11,
		name:   "constraint-store",
	})
	swap(cert1, key1, ca1.pem)
	for _, name := range []string{"tls.crt", "tls.key", "ca.crt"} {
		require.NoError(t, os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)))
	}

	var logs logBuffer
	files, err := NewTLSFiles(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt"), logs.logger())
	require.NoError(t, err)
	serverTLS, err := files.ServerConfig(false)
	require.NoError(t, err)
	clientTLS, err := files.ClientConfig("constraint-store", false)
	require.NoError(t, err)
	addr := tlsListen(t, serverTLS)

	serial, err := peerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(11), serial)

	// a client with only the first CA refuses the server after the rotation,
	// which shows that the server uses the new certificate.
	oldClient, err := ClientTLSFromCA(ca1.pem, "constraint-store")
	require.NoError(t, err)
	cert2, key2 := ca2.issue(t, leaf{
		serial: 12,
		name:   "constraint-store",
	})
	swap(cert2, key2, ca2.pem)
	serial, err = peerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(12), serial)
	_, err = peerSerial(t, addr, oldClient)
	require.Error(t, err)

	// a half written certificate keeps the last good one in use.
	swap(cert1[:len(cert1)/2], key1, ca2.pem)
	serial, err = peerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(12), serial)
	require.Contains(t, logs.String(), "cannot reload the TLS certificate")

	// the next good files are used again.
	cert3, key3 := ca2.issue(t, leaf{
		serial: 13,
		name:   "constraint-store",
	})
	swap(cert3, key3, ca2.pem)
	serial, err = peerSerial(t, addr, clientTLS)
	require.NoError(t, err)
	require.Equal(t, int64(13), serial)
}
