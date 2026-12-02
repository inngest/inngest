package constraintstore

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

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// writeTestPKI writes a CA and a certificate for dnsName that the CA signs
// into dir.
func writeTestPKI(t *testing.T, dir, dnsName string) (certFile, keyFile, caFile string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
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
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certFile = writeFile(t, dir, "tls.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyFile = writeFile(t, dir, "tls.key", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	caFile = writeFile(t, dir, "ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	return certFile, keyFile, caFile
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// nodeConfigOf parses args with the node command and returns the config
// that the node would start with and the exit code.
func nodeConfigOf(t *testing.T, args ...string) (clusterfx.Config, int) {
	t.Helper()
	root := Command()
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	var cfg clusterfx.Config
	for _, c := range root.Commands {
		if c.Name == "node" {
			c.Action = func(ctx context.Context, cmd *cli.Command) error {
				var err error
				cfg, err = nodeConfig(ctx, cmd)
				return err
			}
		}
	}
	base := []string{
		"constraint-store",
		"node",
		"--addr", "127.0.0.1:9001",
		"--raft-addr", "127.0.0.1:9002",
	}
	err := root.Run(context.Background(), append(base, args...))
	if exit, ok := err.(cli.ExitCoder); ok {
		return cfg, exit.ExitCode()
	}
	require.NoError(t, err)
	return cfg, 0
}

// TestNodeSecurityFlags checks how the node reads the password, the
// accepted passwords and the TLS files.
func TestNodeSecurityFlags(t *testing.T) {
	t.Setenv(passwordEnv, "")
	dir := t.TempDir()
	certFile, keyFile, caFile := writeTestPKI(t, dir, "constraint-store")

	cfg, code := nodeConfigOf(t)
	require.Zero(t, code)
	require.Empty(t, cfg.Password)
	require.Nil(t, cfg.ServerTLS)

	pwFile := writeFile(t, dir, "password", []byte("from-file\n"))
	cfg, code = nodeConfigOf(t, "--password-file", pwFile)
	require.Zero(t, code)
	require.Equal(t, "from-file", cfg.Password)

	acceptedFile := writeFile(t, dir, "accepted", []byte("old-1\r\n\nold-2\n"))
	cfg, code = nodeConfigOf(t, "--password-file", pwFile, "--accepted-passwords-file", acceptedFile)
	require.Zero(t, code)
	require.Equal(t, []string{
		"old-1",
		"old-2",
	}, cfg.AcceptedPasswords)

	_, code = nodeConfigOf(t, "--password-file", writeFile(t, dir, "empty", []byte("\n")))
	require.Equal(t, 2, code, "empty password file")
	_, code = nodeConfigOf(t, "--password-file", filepath.Join(dir, "missing"))
	require.Equal(t, 2, code, "missing password file")

	tlsArgs := []string{
		"--tls-cert", certFile,
		"--tls-key", keyFile,
		"--tls-ca", caFile,
		"--tls-server-name", "constraint-store",
	}
	cfg, code = nodeConfigOf(t, tlsArgs...)
	require.Zero(t, code)
	require.NotNil(t, cfg.ServerTLS)
	require.NotNil(t, cfg.ClientTLS)
	require.Nil(t, cfg.RaftServerTLS)
	require.Nil(t, cfg.RaftClientTLS)

	cfg, code = nodeConfigOf(t, append(tlsArgs, "--raft-mtls")...)
	require.Zero(t, code)
	require.Equal(t, tls.RequireAndVerifyClientCert, cfg.RaftServerTLS.ClientAuth)
	require.NotNil(t, cfg.RaftClientTLS.GetClientCertificate)
	require.Equal(t, tls.NoClientCert, cfg.ServerTLS.ClientAuth)

	_, code = nodeConfigOf(t, "--tls-cert", certFile, "--tls-key", keyFile, "--tls-server-name", "constraint-store")
	require.Equal(t, 2, code, "no CA")
	_, code = nodeConfigOf(t, "--tls-cert", certFile, "--tls-key", keyFile, "--tls-ca", caFile)
	require.Equal(t, 2, code, "no server name")
	_, code = nodeConfigOf(t, "--raft-mtls")
	require.Equal(t, 2, code, "mTLS with no TLS")
	_, code = nodeConfigOf(t, "--tls-cert", caFile, "--tls-key", keyFile, "--tls-ca", caFile, "--tls-server-name", "constraint-store")
	require.Equal(t, 2, code, "key of another certificate")

	t.Setenv(passwordEnv, "from-env")
	t.Setenv(envPrefix+"TLS_CERT", certFile)
	t.Setenv(envPrefix+"TLS_KEY", keyFile)
	t.Setenv(envPrefix+"TLS_CA", caFile)
	t.Setenv(envPrefix+"TLS_SERVER_NAME", "constraint-store")
	cfg, code = nodeConfigOf(t)
	require.Zero(t, code)
	require.Equal(t, "from-env", cfg.Password)
	require.NotNil(t, cfg.ServerTLS)

	_, code = nodeConfigOf(t, "--password-file", pwFile)
	require.Equal(t, 2, code, "password in the file and in the environment")
}

// TestAdminWithPasswordAndTLS checks that an admin command reaches a node
// that asks for TLS and a password, with the flags before or after the
// command name and with the password in the environment.
func TestAdminWithPasswordAndTLS(t *testing.T) {
	t.Setenv(passwordEnv, "")
	dir := t.TempDir()
	certFile, keyFile, caFile := writeTestPKI(t, dir, "constraint-store")
	serverTLS, err := tcp.ServerTLSFromFiles(certFile, keyFile)
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	mux := cluster.NewMux()
	admin.NewServer(nil, &fakeRecoverer{}, mux)
	closer, err := (&tcp.Transport{
		ServerTLS: serverTLS,
		Password:  "admin-secret",
	}).Listen(addr, mux.Accept)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	pwFile := writeFile(t, dir, "password", []byte("admin-secret\n"))
	out, code := runCLI(t, "--node-addr", addr, "--tls-ca", caFile, "--tls-server-name", "constraint-store", "--password-file", pwFile, "recover", "--dry-run")
	require.Equal(t, 0, code)
	require.Contains(t, out, "Raft voters dropped: n1, n2")

	out, code = runCLI(t, "recover", "--dry-run", "--node-addr", addr, "--tls-ca", caFile, "--tls-server-name", "constraint-store", "--password-file", pwFile)
	require.Equal(t, 0, code)
	require.Contains(t, out, "Raft voters dropped: n1, n2")

	_, code = runCLI(t, "--node-addr", addr, "--tls-ca", caFile, "--tls-server-name", "constraint-store", "recover", "--dry-run")
	require.Equal(t, -1, code, "no password")
	_, code = runCLI(t, "--node-addr", addr, "--password-file", pwFile, "recover", "--dry-run")
	require.Equal(t, -1, code, "no TLS")

	t.Setenv(passwordEnv, "admin-secret")
	_, code = runCLI(t, "--node-addr", addr, "--tls-ca", caFile, "--tls-server-name", "constraint-store", "recover", "--dry-run")
	require.Equal(t, 0, code)
}
