package tcp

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
	// ErrAuthFailed is returned by Dial when the server rejects the shared
	// password or closes the connection during the authentication handshake.
	ErrAuthFailed = errors.New("tcp: authentication failed")
	// ErrLoopbackOnly is returned by Listen or Dial when LoopbackOnly is set
	// and the address is not a loopback address.
	ErrLoopbackOnly = errors.New("tcp: non-loopback address rejected")
)

// IsLoopbackAddr reports whether addr is a host:port whose host is a loopback
// IP (127.0.0.0/8, ::1) or "localhost".  Empty hosts (such as ":9000"),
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
// MinVersion is zero.  It returns nil when cfg is nil.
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
		return nil, fmt.Errorf("tcp: load server TLS certificate: %w", err)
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
		return nil, errors.New("tcp: no valid CA certificates found in PEM")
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
// configs for peer-to-peer transports such as Raft.
func PeerMTLSFromPEM(certPEM, keyPEM, caPEM []byte, serverName string) (serverTLS, clientTLS *tls.Config, err error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("tcp: load peer mTLS certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, nil, errors.New("tcp: no valid CA certificates found in PEM")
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
// private key files on disk.  it reads the files again when they change, as
// TLSFiles does.
func ServerTLSFromFiles(certFile, keyFile string) (*tls.Config, error) {
	f, err := NewTLSFiles(certFile, keyFile, "", nil)
	if err != nil {
		return nil, err
	}
	return f.ServerConfig(false)
}

// ClientTLSFromCAFile builds a TLS 1.3 client *tls.Config from a CA bundle
// file on disk.  it reads the file again when it changes, as TLSFiles does.
func ClientTLSFromCAFile(caFile, serverName string) (*tls.Config, error) {
	f, err := NewTLSFiles("", "", caFile, nil)
	if err != nil {
		return nil, err
	}
	return f.ClientConfig(serverName, false)
}

// TLSFiles is a certificate, its key and a CA bundle that come from files.
// each TLS handshake does a stat of each file and reads the files again
// when one changed.  a certificate that cert-manager renews is then used
// without a restart, and new handshakes do not fail when the old one
// expires.  when a changed file does not parse, for example because it is
// half written, the last good certificate and CA bundle stay in use.
type TLSFiles struct {
	certFile string
	keyFile  string
	caFile   string
	logr     logger.Logger

	mu sync.Mutex
	// stamps are the results of the last stat of the cert, key and CA files.
	// a nil entry is a file that the stat did not find.
	stamps [3]os.FileInfo
	cert   *tls.Certificate
	pool   *x509.CertPool
}

// NewTLSFiles reads the files the first time.  certFile and keyFile go
// together and caFile is optional.  a nil logr means the stdlib logger.
func NewTLSFiles(certFile, keyFile, caFile string, logr logger.Logger) (*TLSFiles, error) {
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("tcp: a TLS certificate file needs a key file")
	}
	if certFile == "" && caFile == "" {
		return nil, errors.New("tcp: TLS needs a certificate and key file or a CA file")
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

// ServerConfig returns a server config that uses the current certificate.
// with clientAuth the server refuses a client that has no certificate signed
// by the current CA bundle.
func (f *TLSFiles) ServerConfig(clientAuth bool) (*tls.Config, error) {
	if f.certFile == "" {
		return nil, errors.New("tcp: a TLS server needs a certificate and a key file")
	}
	if clientAuth && f.caFile == "" {
		return nil, errors.New("tcp: client certificate checks need a CA file")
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

// ClientConfig returns a client config that checks the server against the
// current CA bundle and serverName.  an empty serverName means the host name
// that the client dials, and a dial to an IP address then fails.  with
// clientCert the client sends the current certificate when the server asks
// for one.
func (f *TLSFiles) ClientConfig(serverName string, clientCert bool) (*tls.Config, error) {
	if f.caFile == "" {
		return nil, errors.New("tcp: a TLS client needs a CA file")
	}
	if clientCert && f.certFile == "" {
		return nil, errors.New("tcp: a client certificate needs a certificate and a key file")
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
		// WARNING: this turns off only the check of crypto/tls, which reads
		// RootCAs once.  VerifyConnection does the same full check with the
		// CA bundle of now.  without VerifyConnection any server is trusted.
		InsecureSkipVerify: true,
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

// verifyServer checks the chain of the server certificate up to roots, its
// expiry, its server auth key usage and its name.  it is the check that
// crypto/tls does when InsecureSkipVerify is false.
func verifyServer(cs tls.ConnectionState, roots *x509.CertPool, serverName string) error {
	certs := cs.PeerCertificates
	if len(certs) == 0 {
		return errors.New("tcp: the TLS server sent no certificate")
	}
	name := serverName
	if name == "" {
		name = cs.ServerName
	}
	if name == "" {
		return &tls.CertificateVerificationError{
			UnverifiedCertificates: certs,
			Err:                    errors.New("tcp: no TLS server name to check the certificate against.  set the server name"),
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

// current reads the files again when a stat shows a change and returns the
// certificate and the CA bundle to use.
func (f *TLSFiles) current() (*tls.Certificate, *x509.CertPool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stamps := f.stat()
	if sameStamps(stamps, f.stamps) {
		return f.cert, f.pool
	}
	// the new stamps are kept also when a load fails.  the next change of a
	// file loads again, and a broken file gives one log line and not one per
	// handshake.
	f.stamps = stamps
	if f.certFile != "" {
		if cert, err := f.loadCert(); err != nil {
			f.logr.Error("tcp: cannot reload the TLS certificate.  the last good certificate stays in use", "error", err)
		} else {
			f.cert = cert
		}
	}
	if f.caFile != "" {
		if pool, err := f.loadCA(); err != nil {
			f.logr.Error("tcp: cannot reload the TLS CA bundle.  the last good CA bundle stays in use", "error", err)
		} else {
			f.pool = pool
		}
	}
	return f.cert, f.pool
}

// stat follows symbolic links.  Kubernetes changes a secret volume when it
// points a symbolic link at a new directory, so the stat of the same path
// then gives a different file.
func (f *TLSFiles) stat() [3]os.FileInfo {
	var out [3]os.FileInfo
	for i, name := range []string{f.certFile, f.keyFile, f.caFile} {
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
		return nil, fmt.Errorf("tcp: read TLS cert file: %w", err)
	}
	keyPEM, err := os.ReadFile(f.keyFile)
	if err != nil {
		return nil, fmt.Errorf("tcp: read TLS key file: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("tcp: load TLS certificate: %w", err)
	}
	return &cert, nil
}

func (f *TLSFiles) loadCA() (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(f.caFile)
	if err != nil {
		return nil, fmt.Errorf("tcp: read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("tcp: no valid CA certificates found in %s", f.caFile)
	}
	return pool, nil
}
