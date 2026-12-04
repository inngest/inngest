// Package clusternet provides domain-free cluster transport security,
// credential verification, refusal rate-limiting, and DNS seed discovery
// primitives shared across cluster implementations.
package clusternet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/inngest/inngest/pkg/logger"
)

var (
	// ErrAuthFailed is returned when a peer rejects the shared secret or
	// closes the connection during the authentication handshake.
	ErrAuthFailed = errors.New("clusternet: authentication failed")

	// ErrLoopbackOnly is returned when LoopbackOnly is enabled and a listen,
	// dial, or peer address is not a loopback address.
	ErrLoopbackOnly = errors.New("clusternet: non-loopback address rejected")
)

// IsLoopbackAddr reports whether addr is a host:port whose host is a loopback
// IP (127.0.0.0/8, ::1) or "localhost". Empty hosts (such as ":9000"),
// wildcard addresses ("0.0.0.0:9000", "[::]:9000"), and non-loopback hosts
// return false.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackNetAddr reports whether a resolved net.Addr is a loopback address.
func IsLoopbackNetAddr(addr net.Addr) bool {
	if addr == nil {
		return false
	}
	if ta, ok := addr.(*net.TCPAddr); ok {
		return ta.IP != nil && ta.IP.IsLoopback()
	}
	return IsLoopbackAddr(addr.String())
}

// CloneTLSConfig clones cfg and enforces TLS 1.3 as the minimum version when
// MinVersion is zero. It returns nil when cfg is nil.
func CloneTLSConfig(cfg *tls.Config) *tls.Config {
	if cfg == nil {
		return nil
	}
	c := cfg.Clone()
	if c.MinVersion == 0 {
		c.MinVersion = tls.VersionTLS13
	}
	return c
}

// ServerTLSFromPEM builds a TLS 1.3 server *tls.Config from PEM-encoded
// certificate and private key bytes.
func ServerTLSFromPEM(certPEM, keyPEM []byte) (*tls.Config, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("clusternet: load server TLS certificate: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// ClientTLSFromCA builds a TLS 1.3 client *tls.Config trusting caPEM.
// serverName is verified against the server certificate's SANs so clients can
// dial pod IPs while validating a shared server certificate.
func ClientTLSFromCA(caPEM []byte, serverName string) (*tls.Config, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("clusternet: no valid CA certificates found in PEM")
	}
	return &tls.Config{
		RootCAs:    pool,
		ServerName: serverName,
		MinVersion: tls.VersionTLS13,
	}, nil
}

// PeerTLSFromPEM builds server and client TLS 1.3 configs for cluster nodes
// sharing a certificate/key and CA bundle.
func PeerTLSFromPEM(certPEM, keyPEM, caPEM []byte, serverName string) (serverTLS, clientTLS *tls.Config, err error) {
	serverTLS, err = ServerTLSFromPEM(certPEM, keyPEM)
	if err != nil {
		return nil, nil, err
	}
	clientTLS, err = ClientTLSFromCA(caPEM, serverName)
	if err != nil {
		return nil, nil, err
	}
	return serverTLS, clientTLS, nil
}

// PeerMTLSFromPEM builds mutually-authenticated TLS 1.3 server and client
// configs for peer-to-peer transports such as Raft or mTLS RPC.
func PeerMTLSFromPEM(certPEM, keyPEM, caPEM []byte, serverName string) (serverTLS, clientTLS *tls.Config, err error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("clusternet: load peer mTLS certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, nil, errors.New("clusternet: no valid CA certificates found in PEM")
	}
	serverTLS = &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
	}
	clientTLS = &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS13,
	}
	return serverTLS, clientTLS, nil
}

// ServerTLSFromFiles builds a TLS 1.3 server *tls.Config from certificate and
// private key files on disk. It reloads modified files on handshake via
// TLSFiles.
func ServerTLSFromFiles(certFile, keyFile string) (*tls.Config, error) {
	f, err := NewTLSFiles(certFile, keyFile, "", nil)
	if err != nil {
		return nil, err
	}
	return f.ServerConfig(false)
}

// ClientTLSFromCAFile builds a TLS 1.3 client *tls.Config from a CA bundle
// file on disk. It reloads the modified file on handshake via TLSFiles.
func ClientTLSFromCAFile(caFile, serverName string) (*tls.Config, error) {
	f, err := NewTLSFiles("", "", caFile, nil)
	if err != nil {
		return nil, err
	}
	return f.ClientConfig(serverName, false)
}

// TLSFiles manages PEM certificate, private key, and CA bundle files on disk.
// Each TLS handshake stats each file and reloads them when any file changes so
// certificates renewed by cert-manager or Kubernetes secret volumes take
// effect without a restart. When a modified file fails to parse (for example,
// during a partial write), the last valid certificate and CA bundle remain in
// use.
type TLSFiles struct {
	certFile string
	keyFile  string
	caFile   string
	logr     logger.Logger

	mu sync.Mutex
	// stamps records the last os.Stat results for cert, key, and CA files.
	// A nil entry represents a file that was absent or unconfigured.
	stamps [3]os.FileInfo
	cert   *tls.Certificate
	pool   *x509.CertPool
}

// NewTLSFiles loads and validates the initial PEM files from disk. certFile
// and keyFile must be supplied together, and at least one of (certFile+keyFile)
// or caFile must be non-empty. A nil logr defaults to the stdlib logger.
func NewTLSFiles(certFile, keyFile, caFile string, logr logger.Logger) (*TLSFiles, error) {
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("clusternet: a TLS certificate file needs a key file")
	}
	if certFile == "" && caFile == "" {
		return nil, errors.New("clusternet: TLS needs a certificate and key file or a CA file")
	}
	if logr == nil {
		logr = logger.StdlibLogger(context.Background())
	}
	f := &TLSFiles{
		certFile: certFile,
		keyFile:  keyFile,
		caFile:   caFile,
		logr:     logr,
	}
	f.stamps = f.stat()
	if certFile != "" {
		cert, err := f.loadCert()
		if err != nil {
			return nil, err
		}
		f.cert = cert
	}
	if caFile != "" {
		pool, err := f.loadCA()
		if err != nil {
			return nil, err
		}
		f.pool = pool
	}
	return f, nil
}

// ServerConfig returns a TLS 1.3 server *tls.Config that serves the current
// certificate from disk. When clientAuth is true, the server requires and
// verifies client certificates signed by the current CA bundle.
func (f *TLSFiles) ServerConfig(clientAuth bool) (*tls.Config, error) {
	if f.certFile == "" {
		return nil, errors.New("clusternet: a TLS server needs a certificate and a key file")
	}
	if clientAuth && f.caFile == "" {
		return nil, errors.New("clusternet: client certificate checks need a CA file")
	}
	base := &tls.Config{
		MinVersion: tls.VersionTLS13,
	}
	if clientAuth {
		base.ClientAuth = tls.RequireAndVerifyClientCert
	}
	cfg := base.Clone()
	cfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		cert, pool := f.current()
		c := base.Clone()
		c.Certificates = []tls.Certificate{*cert}
		c.ClientCAs = pool
		return c, nil
	}
	return cfg, nil
}

// ClientConfig returns a TLS 1.3 client *tls.Config that verifies the server
// against the current CA bundle and serverName. An empty serverName uses the
// dialed hostname (so dialing an IP address fails). When clientCert is true,
// the client presents its current certificate when requested by the server.
func (f *TLSFiles) ClientConfig(serverName string, clientCert bool) (*tls.Config, error) {
	if f.caFile == "" {
		return nil, errors.New("clusternet: a TLS client needs a CA file")
	}
	if clientCert && f.certFile == "" {
		return nil, errors.New("clusternet: a client certificate needs a certificate and a key file")
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
		// Disable crypto/tls's static RootCAs verification so VerifyConnection
		// can perform full x509 chain, expiry, server-auth EKU, and hostname
		// verification against the live reloaded CA bundle on every handshake.
		InsecureSkipVerify: true, //nolint:gosec // full x509 verification is enforced in VerifyConnection below.
		VerifyConnection: func(cs tls.ConnectionState) error {
			_, pool := f.current()
			return verifyServer(cs, pool, serverName)
		},
	}
	if clientCert {
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, _ := f.current()
			return cert, nil
		}
	}
	return cfg, nil
}

// verifyServer validates the server's certificate chain against roots, expiry,
// server-auth EKU, and serverName, matching crypto/tls's standard checks.
func verifyServer(cs tls.ConnectionState, roots *x509.CertPool, serverName string) error {
	certs := cs.PeerCertificates
	if len(certs) == 0 {
		return errors.New("clusternet: the TLS server sent no certificate")
	}
	name := serverName
	if name == "" {
		name = cs.ServerName
	}
	if name == "" {
		return &tls.CertificateVerificationError{
			UnverifiedCertificates: certs,
			Err:                    errors.New("clusternet: no TLS server name to check the certificate against; set the server name"),
		}
	}
	opts := x509.VerifyOptions{
		Roots:         roots,
		DNSName:       name,
		Intermediates: x509.NewCertPool(),
		KeyUsages: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
		},
	}
	for _, c := range certs[1:] {
		opts.Intermediates.AddCert(c)
	}
	if _, err := certs[0].Verify(opts); err != nil {
		return &tls.CertificateVerificationError{
			UnverifiedCertificates: certs,
			Err:                    err,
		}
	}
	return nil
}

// current reloads changed files on disk and returns the active certificate and
// CA pool.
func (f *TLSFiles) current() (*tls.Certificate, *x509.CertPool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stamps := f.stat()
	if sameStamps(stamps, f.stamps) {
		return f.cert, f.pool
	}
	// Keep the updated stamps even when a reload fails so a broken file emits
	// one log line instead of logging on every handshake, while subsequent
	// file updates trigger another reload attempt.
	f.stamps = stamps
	if f.certFile != "" {
		if cert, err := f.loadCert(); err != nil {
			f.logr.Error("clusternet: cannot reload the TLS certificate; the last good certificate stays in use", "error", err)
		} else {
			f.cert = cert
		}
	}
	if f.caFile != "" {
		if pool, err := f.loadCA(); err != nil {
			f.logr.Error("clusternet: cannot reload the TLS CA bundle; the last good CA bundle stays in use", "error", err)
		} else {
			f.pool = pool
		}
	}
	return f.cert, f.pool
}

// stat follows symbolic links so Kubernetes secret volume rotations (which
// repoint the ..data symlink at a new directory) are detected via os.SameFile.
func (f *TLSFiles) stat() [3]os.FileInfo {
	var out [3]os.FileInfo
	for i, name := range [3]string{f.certFile, f.keyFile, f.caFile} {
		if name == "" {
			continue
		}
		if fi, err := os.Stat(name); err == nil {
			out[i] = fi
		}
	}
	return out
}

func sameStamps(a, b [3]os.FileInfo) bool {
	for i := range a {
		if (a[i] == nil) != (b[i] == nil) {
			return false
		}
		if a[i] == nil {
			continue
		}
		if !os.SameFile(a[i], b[i]) || !a[i].ModTime().Equal(b[i].ModTime()) || a[i].Size() != b[i].Size() {
			return false
		}
	}
	return true
}

func (f *TLSFiles) loadCert() (*tls.Certificate, error) {
	certPEM, err := os.ReadFile(f.certFile)
	if err != nil {
		return nil, fmt.Errorf("clusternet: read TLS cert file: %w", err)
	}
	keyPEM, err := os.ReadFile(f.keyFile)
	if err != nil {
		return nil, fmt.Errorf("clusternet: read TLS key file: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("clusternet: load TLS certificate: %w", err)
	}
	return &cert, nil
}

func (f *TLSFiles) loadCA() (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(f.caFile)
	if err != nil {
		return nil, fmt.Errorf("clusternet: read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("clusternet: no valid CA certificates found in %s", f.caFile)
	}
	return pool, nil
}
