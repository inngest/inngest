package statestore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/stretchr/testify/require"
)

type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

func newTestCA(t *testing.T, cn string) *testCA {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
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
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{
		cert:    cert,
		key:     caKey,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (ca *testCA) issueLeaf(t *testing.T, serial int64, dnsName string) (certPEM, keyPEM []byte) {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
			x509.ExtKeyUsageClientAuth,
		},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &leafKey.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func writeTestPKI(t *testing.T, dir, dnsName string) (certFile, keyFile, caFile string) {
	t.Helper()
	ca := newTestCA(t, "test-statestore-ca")
	certPEM, keyPEM := ca.issueLeaf(t, 2, dnsName)
	certFile = writeSecFile(t, dir, "tls.crt", certPEM)
	keyFile = writeSecFile(t, dir, "tls.key", keyPEM)
	caFile = writeSecFile(t, dir, "ca.crt", ca.certPEM)
	return certFile, keyFile, caFile
}

func writeSecFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

func nodeConfigWithSecurity(t *testing.T, args ...string) (clusterfx.Config, int) {
	t.Helper()
	dataDir := t.TempDir()
	base := []string{
		"node",
		"--node-id", "sec-node",
		"--bind-addr", "127.0.0.1:9001",
		"--raft-addr", "127.0.0.1:9002",
		"--data-dir", dataDir,
	}
	cfg, code, err := parseNodeConfig(t, append(base, args...)...)
	if code == 0 {
		require.NoError(t, err)
	}
	return cfg, code
}

func TestSecurityFlagsAuthTokenAndTLS(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dir := t.TempDir()
	certFile, keyFile, caFile := writeTestPKI(t, dir, "statestore.internal")

	// Defaults: no auth token and no TLS.
	cfg, code := nodeConfigWithSecurity(t)
	require.Zero(t, code)
	require.Empty(t, cfg.AuthToken)
	require.Nil(t, cfg.ServerTLS)
	require.Nil(t, cfg.ClientTLS)

	// Auth token loaded from file with trailing newline stripped.
	tokFile := writeSecFile(t, dir, "token", []byte("cluster-secret-token\r\n"))
	cfg, code = nodeConfigWithSecurity(t, "--auth-token-file", tokFile)
	require.Zero(t, code)
	require.Equal(t, "cluster-secret-token", cfg.AuthToken)

	// Empty or missing auth token file rejected.
	_, code = nodeConfigWithSecurity(t, "--auth-token-file", writeSecFile(t, dir, "empty-tok", []byte("\n")))
	require.Equal(t, 2, code)
	_, code = nodeConfigWithSecurity(t, "--auth-token-file", filepath.Join(dir, "missing-tok"))
	require.Equal(t, 2, code)

	// Server-auth TLS (no client cert required).
	tlsArgs := []string{
		"--tls-cert", certFile,
		"--tls-key", keyFile,
		"--tls-ca", caFile,
		"--tls-server-name", "statestore.internal",
	}
	cfg, code = nodeConfigWithSecurity(t, tlsArgs...)
	require.Zero(t, code)
	require.NotNil(t, cfg.ServerTLS)
	require.NotNil(t, cfg.ClientTLS)
	require.Equal(t, tls.NoClientCert, cfg.ServerTLS.ClientAuth)
	require.Nil(t, cfg.ClientTLS.GetClientCertificate)

	// Mutual TLS requires client certs on server and presents them on client.
	cfg, code = nodeConfigWithSecurity(t, append(tlsArgs, "--tls-mtls")...)
	require.Zero(t, code)
	require.Equal(t, tls.RequireAndVerifyClientCert, cfg.ServerTLS.ClientAuth)
	require.NotNil(t, cfg.ClientTLS.GetClientCertificate)

	// Incomplete or invalid TLS flag combinations are rejected with exit code 2.
	_, code = nodeConfigWithSecurity(t, "--tls-cert", certFile, "--tls-key", keyFile, "--tls-server-name", "statestore.internal")
	require.Equal(t, 2, code, "missing --tls-ca")

	_, code = nodeConfigWithSecurity(t, "--tls-cert", certFile, "--tls-key", keyFile, "--tls-ca", caFile)
	require.Equal(t, 2, code, "missing --tls-server-name")

	_, code = nodeConfigWithSecurity(t, "--tls-mtls")
	require.Equal(t, 2, code, "--tls-mtls without TLS files")

	_, code = nodeConfigWithSecurity(t, "--tls-cert", caFile, "--tls-key", keyFile, "--tls-ca", caFile, "--tls-server-name", "statestore.internal")
	require.Equal(t, 2, code, "mismatched cert and key")

	badCA := writeSecFile(t, dir, "bad-ca.crt", []byte("not-pem-data"))
	_, code = nodeConfigWithSecurity(t, "--tls-cert", certFile, "--tls-key", keyFile, "--tls-ca", badCA, "--tls-server-name", "statestore.internal")
	require.Equal(t, 2, code, "invalid CA bundle")

	// Environment variable overrides work for auth token and TLS paths.
	t.Setenv(authTokenEnv, "env-secret-token")
	t.Setenv(envPrefix+"TLS_CERT", certFile)
	t.Setenv(envPrefix+"TLS_KEY", keyFile)
	t.Setenv(envPrefix+"TLS_CA", caFile)
	t.Setenv(envPrefix+"TLS_SERVER_NAME", "statestore.internal")
	cfg, code = nodeConfigWithSecurity(t)
	require.Zero(t, code)
	require.Equal(t, "env-secret-token", cfg.AuthToken)
	require.NotNil(t, cfg.ServerTLS)
	require.NotNil(t, cfg.ClientTLS)

	// Specifying both --auth-token-file and STATE_STORE_AUTH_TOKEN is rejected.
	_, code = nodeConfigWithSecurity(t, "--auth-token-file", tokFile)
	require.Equal(t, 2, code)
}

func TestSecurityMTLSHandshakeOverTransport(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dir := t.TempDir()
	certFile, keyFile, caFile := writeTestPKI(t, dir, "statestore.local")

	cfg, code := nodeConfigWithSecurity(t,
		"--tls-cert", certFile,
		"--tls-key", keyFile,
		"--tls-ca", caFile,
		"--tls-server-name", "statestore.local",
		"--tls-mtls",
	)
	require.Zero(t, code)

	serverTr := tcp.New(tcp.Config{
		ServerTLSConfig: cfg.ServerTLS,
		AuthToken:       "mtls-token",
	})
	t.Cleanup(func() { _ = serverTr.Close() })

	addr, err := serverTr.Listen("127.0.0.1:0", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Valid mTLS client with matching auth token succeeds.
	okClient := tcp.New(tcp.Config{
		ClientTLSConfig: cfg.ClientTLS,
		AuthToken:       "mtls-token",
	})
	t.Cleanup(func() { _ = okClient.Close() })

	respID, respPayload, err := okClient.Call(ctx, addr, 42, []byte("ping"))
	require.NoError(t, err)
	require.Equal(t, uint8(42), respID)
	require.Equal(t, []byte("ping"), respPayload)

	// Client without a client certificate is rejected by the mTLS server.
	noCertFiles, err := NewTLSFiles("", "", caFile, logger.VoidLogger())
	require.NoError(t, err)
	noCertTLS, err := noCertFiles.ClientConfig("statestore.local", false)
	require.NoError(t, err)

	noCertClient := tcp.New(tcp.Config{
		ClientTLSConfig: noCertTLS,
		AuthToken:       "mtls-token",
	})
	t.Cleanup(func() { _ = noCertClient.Close() })

	_, _, err = noCertClient.Call(ctx, addr, 42, []byte("ping"))
	require.Error(t, err)

	// Client expecting a different server name rejects the server certificate.
	wrongNameTLS, err := noCertFiles.ClientConfig("wrong.local", false)
	require.NoError(t, err)
	wrongNameClient := tcp.New(tcp.Config{
		ClientTLSConfig: wrongNameTLS,
		AuthToken:       "mtls-token",
	})
	t.Cleanup(func() { _ = wrongNameClient.Close() })

	_, _, err = wrongNameClient.Call(ctx, addr, 42, []byte("ping"))
	require.Error(t, err)
}

func TestTLSFilesHotReload(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, "reload-ca")
	certPEM1, keyPEM1 := ca.issueLeaf(t, 101, "reload.local")

	certFile := writeSecFile(t, dir, "tls.crt", certPEM1)
	keyFile := writeSecFile(t, dir, "tls.key", keyPEM1)
	caFile := writeSecFile(t, dir, "ca.crt", ca.certPEM)

	files, err := NewTLSFiles(certFile, keyFile, caFile, logger.VoidLogger())
	require.NoError(t, err)

	srvTLS, err := files.ServerConfig(false)
	require.NoError(t, err)
	cliTLS, err := files.ClientConfig("reload.local", false)
	require.NoError(t, err)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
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
				_ = conn.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	dialSerial := func() int64 {
		c, err := tls.Dial("tcp", ln.Addr().String(), cliTLS)
		require.NoError(t, err)
		defer func() { _ = c.Close() }()
		state := c.ConnectionState()
		require.NotEmpty(t, state.PeerCertificates)
		return state.PeerCertificates[0].SerialNumber.Int64()
	}

	require.Equal(t, int64(101), dialSerial())

	// Rotate certificate on disk with a future mtime so stat detects the change.
	certPEM2, keyPEM2 := ca.issueLeaf(t, 202, "reload.local")
	writeSecFile(t, dir, "tls.crt", certPEM2)
	writeSecFile(t, dir, "tls.key", keyPEM2)
	future := time.Now().Add(5 * time.Second)
	require.NoError(t, os.Chtimes(certFile, future, future))
	require.NoError(t, os.Chtimes(keyFile, future, future))

	require.Equal(t, int64(202), dialSerial())

	// Corrupting the cert file transiently preserves the last valid certificate.
	writeSecFile(t, dir, "tls.crt", []byte("partial-write"))
	future2 := future.Add(5 * time.Second)
	require.NoError(t, os.Chtimes(certFile, future2, future2))

	require.Equal(t, int64(202), dialSerial())
}

func TestCLITLSAlwaysEnforcesRaftMTLS(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, "cli-raft-mtls-ca")
	certPEM, keyPEM := ca.issueLeaf(t, 303, "statestore.local")

	certFile := writeSecFile(t, dir, "tls.crt", certPEM)
	keyFile := writeSecFile(t, dir, "tls.key", keyPEM)
	caFile := writeSecFile(t, dir, "ca.crt", ca.certPEM)

	// With --tls-mtls=false (default), RPC uses one-way TLS while Raft still requires mTLS.
	cfg, code, err := parseNodeConfig(t,
		"node",
		"--node-id", "node-tls",
		"--bind-addr", "127.0.0.1:7100",
		"--raft-addr", "127.0.0.1:7101",
		"--data-dir", t.TempDir(),
		"--tls-cert", certFile,
		"--tls-key", keyFile,
		"--tls-ca", caFile,
		"--tls-server-name", "statestore.local",
	)
	require.NoError(t, err)
	require.Equal(t, 0, code)
	require.NotNil(t, cfg.ServerTLS)
	require.Equal(t, tls.NoClientCert, cfg.ServerTLS.ClientAuth, "RPC TLS should follow --tls-mtls=false")
	require.NotNil(t, cfg.RaftServerTLS)
	require.Equal(t, tls.RequireAndVerifyClientCert, cfg.RaftServerTLS.ClientAuth, "Raft must always require mTLS")
	require.NotNil(t, cfg.RaftClientTLS)
	require.NotNil(t, cfg.RaftClientTLS.GetClientCertificate, "Raft client must always present a client cert")
}
