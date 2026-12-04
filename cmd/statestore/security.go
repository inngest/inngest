package statestore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/urfave/cli/v3"
)

// authTokenEnv carries the cluster auth token via environment variable rather
// than a CLI flag so the secret does not appear in process listings.
const authTokenEnv = envPrefix + "AUTH_TOKEN"

func securityFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:      "auth-token-file",
			Sources:   env("AUTH_TOKEN_FILE"),
			TakesFile: true,
			Usage:     "File containing the shared cluster auth token. " + authTokenEnv + " sets the token directly. Empty disables token authentication.",
		},
		&cli.StringFlag{
			Name:      "tls-cert",
			Sources:   env("TLS_CERT"),
			TakesFile: true,
			Usage:     "PEM certificate file for the node. Reloaded automatically when modified on disk.",
		},
		&cli.StringFlag{
			Name:      "tls-key",
			Sources:   env("TLS_KEY"),
			TakesFile: true,
			Usage:     "PEM private key file matching --tls-cert.",
		},
		&cli.StringFlag{
			Name:      "tls-ca",
			Sources:   env("TLS_CA"),
			TakesFile: true,
			Usage:     "PEM CA bundle file used to verify cluster peer certificates.",
		},
		&cli.StringFlag{
			Name:    "tls-server-name",
			Sources: env("TLS_SERVER_NAME"),
			Usage:   "Expected TLS server name (SAN) verified on outbound peer dials. Required when TLS is enabled.",
		},
		&cli.BoolFlag{
			Name:    "tls-mtls",
			Sources: env("TLS_MTLS"),
			Usage:   "Require and verify client certificates signed by --tls-ca on cluster RPC connections.",
		},
	}
}

// readAuthToken reads the shared cluster auth token from --auth-token-file or
// STATE_STORE_AUTH_TOKEN, rejecting configurations that specify both.
func readAuthToken(cmd *cli.Command) (string, error) {
	file := cmd.String("auth-token-file")
	fromEnv := os.Getenv(authTokenEnv)
	if file == "" {
		return fromEnv, nil
	}
	if fromEnv != "" {
		return "", cli.Exit("set --auth-token-file or "+authTokenEnv+", not both", 2)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", cli.Exit(fmt.Sprintf("read --auth-token-file: %v", err), 2)
	}
	tok := strings.TrimRight(string(b), "\r\n")
	if tok == "" {
		return "", cli.Exit("--auth-token-file "+file+" is empty", 2)
	}
	return tok, nil
}

type nodeTLS struct {
	server *tls.Config
	client *tls.Config
}

// readNodeTLS builds the node's server and client TLS 1.3 configs from the CLI
// security flags. Both fields are nil when TLS is disabled.
func readNodeTLS(cmd *cli.Command, logr logger.Logger) (nodeTLS, error) {
	cert := cmd.String("tls-cert")
	key := cmd.String("tls-key")
	ca := cmd.String("tls-ca")
	mtls := cmd.Bool("tls-mtls")

	if cert == "" && key == "" && ca == "" {
		if mtls {
			return nodeTLS{}, cli.Exit("--tls-mtls requires --tls-cert, --tls-key, and --tls-ca", 2)
		}
		return nodeTLS{}, nil
	}
	if cert == "" || key == "" || ca == "" {
		return nodeTLS{}, cli.Exit("TLS requires --tls-cert, --tls-key, and --tls-ca", 2)
	}
	serverName := cmd.String("tls-server-name")
	if serverName == "" {
		return nodeTLS{}, cli.Exit("TLS requires --tls-server-name", 2)
	}

	files, err := NewTLSFiles(cert, key, ca, logr)
	if err != nil {
		return nodeTLS{}, cli.Exit(err.Error(), 2)
	}

	serverCfg, serverErr := files.ServerConfig(mtls)
	clientCfg, clientErr := files.ClientConfig(serverName, mtls)
	if err := errors.Join(serverErr, clientErr); err != nil {
		return nodeTLS{}, cli.Exit(err.Error(), 2)
	}
	return nodeTLS{
		server: serverCfg,
		client: clientCfg,
	}, nil
}

// TLSFiles manages PEM certificate, private key, and CA bundle files on disk.
// Each TLS handshake checks file metadata and reloads modified files
// transparently; if a reloaded file cannot be parsed (e.g. during an in-flight
// rotation), the last valid credentials remain active.
type TLSFiles struct {
	certFile string
	keyFile  string
	caFile   string
	logr     logger.Logger

	mu     sync.Mutex
	stamps [3]os.FileInfo
	cert   *tls.Certificate
	pool   *x509.CertPool
}

// NewTLSFiles loads and validates the initial PEM files from disk. certFile
// and keyFile must be supplied together, and at least one of (certFile+keyFile)
// or caFile must be non-empty.
func NewTLSFiles(certFile, keyFile, caFile string, logr logger.Logger) (*TLSFiles, error) {
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("statestore tls: certificate file and key file must both be set")
	}
	if certFile == "" && caFile == "" {
		return nil, errors.New("statestore tls: at least one of cert/key or CA file is required")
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
	f.stamps = f.statAll()

	var (
		certPEM, keyPEM, caPEM []byte
		err                    error
	)
	if certFile != "" {
		certPEM, err = os.ReadFile(certFile)
		if err != nil {
			return nil, fmt.Errorf("statestore tls: read cert %q: %w", certFile, err)
		}
		keyPEM, err = os.ReadFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("statestore tls: read key %q: %w", keyFile, err)
		}
		// Validate through cluster/tcp so initial certificate checks match the
		// transport's exact PEM rules.
		if _, err := tcp.ServerTLSFromPEM(certPEM, keyPEM); err != nil {
			return nil, fmt.Errorf("statestore tls: %w", err)
		}
		parsed, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, fmt.Errorf("statestore tls: parse keypair: %w", err)
		}
		f.cert = &parsed
	}
	if caFile != "" {
		caPEM, err = os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("statestore tls: read ca %q: %w", caFile, err)
		}
		if _, err := tcp.ClientTLSFromCA(caPEM, ""); err != nil {
			return nil, fmt.Errorf("statestore tls: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("statestore tls: no valid CA certificates in %q", caFile)
		}
		f.pool = pool
	}
	return f, nil
}

// ServerConfig returns a TLS 1.3 server *tls.Config that serves the current
// certificate from disk. When requireClientCert is true, clients must present a
// certificate signed by the current CA bundle.
func (f *TLSFiles) ServerConfig(requireClientCert bool) (*tls.Config, error) {
	if f.certFile == "" {
		return nil, errors.New("statestore tls: server config requires certificate and key files")
	}
	if requireClientCert && f.caFile == "" {
		return nil, errors.New("statestore tls: mTLS server config requires a CA file")
	}

	base := &tls.Config{
		MinVersion: tls.VersionTLS13,
	}
	if requireClientCert {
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

// ClientConfig returns a TLS 1.3 client *tls.Config that verifies server
// certificates against the current CA bundle and serverName. When
// sendClientCert is true, the client presents its current certificate for mTLS.
func (f *TLSFiles) ClientConfig(serverName string, sendClientCert bool) (*tls.Config, error) {
	if f.caFile == "" {
		return nil, errors.New("statestore tls: client config requires a CA file")
	}
	if sendClientCert && f.certFile == "" {
		return nil, errors.New("statestore tls: mTLS client config requires certificate and key files")
	}

	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
		// Disable Go's static RootCAs verification so VerifyConnection can
		// perform full x509 chain + hostname verification against the live
		// reloaded CA pool on every handshake.
		InsecureSkipVerify: true, //nolint:gosec // full x509 verification is enforced in VerifyConnection below.
		VerifyConnection: func(cs tls.ConnectionState) error {
			_, pool := f.current()
			return verifyServerChain(cs, pool, serverName)
		},
	}
	if sendClientCert {
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, _ := f.current()
			return cert, nil
		}
	}
	return cfg, nil
}

func (f *TLSFiles) current() (*tls.Certificate, *x509.CertPool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	next := f.statAll()
	if f.certFile != "" && (stampChanged(f.stamps[0], next[0]) || stampChanged(f.stamps[1], next[1])) {
		if cert, err := tls.LoadX509KeyPair(f.certFile, f.keyFile); err == nil {
			f.cert = &cert
			f.stamps[0], f.stamps[1] = next[0], next[1]
		} else {
			f.logr.Warn("failed to reload TLS certificate; keeping previous certificate", "err", err)
		}
	}
	if f.caFile != "" && stampChanged(f.stamps[2], next[2]) {
		if b, err := os.ReadFile(f.caFile); err == nil {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(b) {
				f.pool = pool
				f.stamps[2] = next[2]
			} else {
				f.logr.Warn("reloaded TLS CA file contained no valid certificates; keeping previous bundle")
			}
		} else {
			f.logr.Warn("failed to reload TLS CA file; keeping previous bundle", "err", err)
		}
	}
	return f.cert, f.pool
}

func (f *TLSFiles) statAll() [3]os.FileInfo {
	var out [3]os.FileInfo
	for i, p := range [3]string{f.certFile, f.keyFile, f.caFile} {
		if p == "" {
			continue
		}
		if fi, err := os.Stat(p); err == nil {
			out[i] = fi
		}
	}
	return out
}

func stampChanged(prev, next os.FileInfo) bool {
	if prev == nil || next == nil {
		return prev != next
	}
	return !prev.ModTime().Equal(next.ModTime()) || prev.Size() != next.Size()
}

func verifyServerChain(cs tls.ConnectionState, roots *x509.CertPool, serverName string) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("statestore tls: server presented no certificates")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range cs.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	name := serverName
	if name == "" {
		name = cs.ServerName
	}
	opts := x509.VerifyOptions{
		DNSName:       name,
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	_, err := cs.PeerCertificates[0].Verify(opts)
	return err
}
