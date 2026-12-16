package statestore

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/urfave/cli/v3"
)

// authTokenEnv carries the cluster auth token via environment variable rather
// than a CLI flag so the secret does not appear in process listings.
const authTokenEnv = envPrefix + "AUTH_TOKEN"

// debugAuthTokenEnv carries an optional dedicated auth token for HTTP /debug/*
// endpoints via environment variable.
const debugAuthTokenEnv = envPrefix + "DEBUG_AUTH_TOKEN"

// TLSFiles manages PEM certificate, private key, and CA bundle files on disk
// with transparent stat-on-handshake hot-reloading.
type TLSFiles = clusternet.TLSFiles

// NewTLSFiles loads and validates the initial PEM files from disk. certFile
// and keyFile must be supplied together, and at least one of (certFile+keyFile)
// or caFile must be non-empty.
func NewTLSFiles(certFile, keyFile, caFile string, logr logger.Logger) (*TLSFiles, error) {
	return clusternet.NewTLSFiles(certFile, keyFile, caFile, logr)
}

func securityFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "auth-token",
			Usage: "Shared cluster auth token for RPC connections. Prefer --auth-token-file or " + authTokenEnv + " so secrets do not appear in process listings.",
		},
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

// readAuthToken reads the shared cluster auth token from --auth-token,
// --auth-token-file, or STATE_STORE_AUTH_TOKEN, rejecting conflicting sources.
func readAuthToken(cmd *cli.Command) (string, error) {
	fromFlag := cmd.String("auth-token")
	file := cmd.String("auth-token-file")
	fromEnv := os.Getenv(authTokenEnv)
	if fromFlag != "" && file != "" {
		return "", cli.Exit("set --auth-token or --auth-token-file, not both", 2)
	}
	if file != "" && fromEnv != "" {
		return "", cli.Exit("set --auth-token-file or "+authTokenEnv+", not both", 2)
	}
	if fromFlag != "" {
		return fromFlag, nil
	}
	if file == "" {
		return fromEnv, nil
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

// readAcceptedAuthTokens reads additional accepted cluster auth tokens for
// rotation from --accepted-auth-tokens-file (one per line) or
// --accepted-auth-tokens (comma- or newline-separated), rejecting conflicts.
func readAcceptedAuthTokens(cmd *cli.Command) ([]string, error) {
	file := cmd.String("accepted-auth-tokens-file")
	inline := cmd.String("accepted-auth-tokens")
	if file != "" && inline != "" {
		return nil, cli.Exit("set --accepted-auth-tokens or --accepted-auth-tokens-file, not both", 2)
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, cli.Exit(fmt.Sprintf("read --accepted-auth-tokens-file: %v", err), 2)
		}
		var out []string
		for line := range strings.SplitSeq(string(b), "\n") {
			if tok := strings.TrimSpace(line); tok != "" {
				out = append(out, tok)
			}
		}
		return out, nil
	}
	if inline == "" {
		return nil, nil
	}
	var out []string
	for part := range strings.FieldsFuncSeq(inline, func(r rune) bool { return r == ',' || r == '\n' }) {
		if tok := strings.TrimSpace(part); tok != "" {
			out = append(out, tok)
		}
	}
	return out, nil
}

// readDebugAuthToken reads the dedicated HTTP /debug/* auth token from
// --debug-auth-token-file or STATE_STORE_DEBUG_AUTH_TOKEN, rejecting conflicts.
func readDebugAuthToken(cmd *cli.Command) (string, error) {
	file := cmd.String("debug-auth-token-file")
	fromEnv := os.Getenv(debugAuthTokenEnv)
	if file != "" && fromEnv != "" {
		return "", cli.Exit("set --debug-auth-token-file or "+debugAuthTokenEnv+", not both", 2)
	}
	if file == "" {
		return fromEnv, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", cli.Exit(fmt.Sprintf("read --debug-auth-token-file: %v", err), 2)
	}
	tok := strings.TrimRight(string(b), "\r\n")
	if tok == "" {
		return "", cli.Exit("--debug-auth-token-file "+file+" is empty", 2)
	}
	return tok, nil
}

type nodeTLS struct {
	server     *tls.Config
	client     *tls.Config
	raftServer *tls.Config
	raftClient *tls.Config
}

// readNodeTLS builds the node's server and client TLS 1.3 configs from the CLI
// security flags. Both fields are nil when TLS is disabled. When TLS is
// enabled, Raft always uses mutual TLS even if --tls-mtls is disabled for
// cluster RPC traffic.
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
	raftServerCfg, raftServerErr := files.ServerConfig(true)
	raftClientCfg, raftClientErr := files.ClientConfig(serverName, true)
	if err := errors.Join(serverErr, clientErr, raftServerErr, raftClientErr); err != nil {
		return nodeTLS{}, cli.Exit(err.Error(), 2)
	}
	return nodeTLS{
		server:     serverCfg,
		client:     clientCfg,
		raftServer: raftServerCfg,
		raftClient: raftClientCfg,
	}, nil
}

// clientTCPConfig builds the tcp.Config used by admin and debug CLI commands.
// It sends the cluster auth token when configured and dials over TLS 1.3 (or
// mTLS when --tls-cert/--tls-key or --tls-mtls are set) when --tls-ca is set.
func clientTCPConfig(cmd *cli.Command) (tcp.Config, error) {
	tok, err := readAuthToken(cmd)
	if err != nil {
		return tcp.Config{}, err
	}
	cfg := tcp.Config{
		AuthToken: tok,
	}
	ca := cmd.String("tls-ca")
	cert := cmd.String("tls-cert")
	key := cmd.String("tls-key")
	mtls := cmd.Bool("tls-mtls")
	if ca == "" && cert == "" && key == "" {
		if mtls {
			return tcp.Config{}, cli.Exit("--tls-mtls requires --tls-cert, --tls-key, and --tls-ca", 2)
		}
		return cfg, nil
	}
	if ca == "" {
		return tcp.Config{}, cli.Exit("TLS client requires --tls-ca", 2)
	}
	if (cert == "") != (key == "") {
		return tcp.Config{}, cli.Exit("TLS client requires both --tls-cert and --tls-key", 2)
	}
	if mtls && (cert == "" || key == "") {
		return tcp.Config{}, cli.Exit("--tls-mtls requires --tls-cert, --tls-key, and --tls-ca", 2)
	}
	files, err := NewTLSFiles(cert, key, ca, nil)
	if err != nil {
		return tcp.Config{}, cli.Exit(err.Error(), 2)
	}
	presentCert := mtls || (cert != "" && key != "")
	cfg.ClientTLSConfig, err = files.ClientConfig(cmd.String("tls-server-name"), presentCert)
	if err != nil {
		return tcp.Config{}, cli.Exit(err.Error(), 2)
	}
	return cfg, nil
}
