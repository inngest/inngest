package constraintstore

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/urfave/cli/v3"
)

// passwordEnv carries the cluster password.  it has no flag, so the password
// does not show in the process list.
const passwordEnv = envPrefix + "PASSWORD"

// securityFlags are the password and TLS flags of the node and of the admin
// commands.
func securityFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:      "password-file",
			Sources:   env("PASSWORD_FILE"),
			TakesFile: true,
			Usage:     "File with the cluster password.  " + passwordEnv + " gives the password itself.  Every connection to the cluster and Raft ports sends it.  Empty turns the password check off.",
		},
		&cli.StringFlag{
			Name:      "tls-cert",
			Sources:   env("TLS_CERT"),
			TakesFile: true,
			Usage:     "PEM certificate of the node.  The node reads it again when it changes.",
		},
		&cli.StringFlag{
			Name:      "tls-key",
			Sources:   env("TLS_KEY"),
			TakesFile: true,
			Usage:     "PEM private key of --tls-cert.",
		},
		&cli.StringFlag{
			Name:      "tls-ca",
			Sources:   env("TLS_CA"),
			TakesFile: true,
			Usage:     "PEM CA bundle that signs the certificates of the nodes.  An admin command with it dials the nodes over TLS.",
		},
		&cli.StringFlag{
			Name:    "tls-server-name",
			Sources: env("TLS_SERVER_NAME"),
			Usage:   "Name in the certificate of the nodes.  Each TLS dial checks the certificate against this name and not against the address it dials.  A node with TLS needs it.",
		},
	}
}

// password reads the cluster password from --password-file or from
// CONSTRAINT_STORE_PASSWORD.
func password(cmd *cli.Command) (string, error) {
	file := cmd.String("password-file")
	fromEnv := os.Getenv(passwordEnv)
	if file == "" {
		return fromEnv, nil
	}
	if fromEnv != "" {
		return "", cli.Exit("set --password-file or "+passwordEnv+", not both", 2)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", cli.Exit(fmt.Sprintf("read --password-file: %v", err), 2)
	}
	pw := strings.TrimRight(string(b), "\r\n")
	if pw == "" {
		return "", cli.Exit("--password-file "+file+" is empty", 2)
	}
	return pw, nil
}

// acceptedPasswords reads --accepted-passwords-file.  each line that is not
// empty is one password.
func acceptedPasswords(cmd *cli.Command) ([]string, error) {
	file := cmd.String("accepted-passwords-file")
	if file == "" {
		return nil, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, cli.Exit(fmt.Sprintf("read --accepted-passwords-file: %v", err), 2)
	}
	var out []string
	for line := range strings.SplitSeq(string(b), "\n") {
		if line = strings.TrimRight(line, "\r"); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// nodeTLS is the TLS config of a node.  each field is nil when TLS is off.
type nodeTLS struct {
	server     *tls.Config
	client     *tls.Config
	raftServer *tls.Config
	raftClient *tls.Config
}

// readNodeTLS builds the TLS configs of the node from the flags.  the
// configs read the files again when they change.
func readNodeTLS(cmd *cli.Command, logr logger.Logger) (nodeTLS, error) {
	cert, key, ca := cmd.String("tls-cert"), cmd.String("tls-key"), cmd.String("tls-ca")
	if cert == "" && key == "" && ca == "" {
		if cmd.Bool("raft-mtls") {
			return nodeTLS{}, cli.Exit("--raft-mtls needs --tls-cert, --tls-key and --tls-ca", 2)
		}
		return nodeTLS{}, nil
	}
	if cert == "" || key == "" || ca == "" {
		return nodeTLS{}, cli.Exit("a node with TLS needs --tls-cert, --tls-key and --tls-ca", 2)
	}
	name := cmd.String("tls-server-name")
	if name == "" {
		return nodeTLS{}, cli.Exit("a node with TLS needs --tls-server-name", 2)
	}
	files, err := tcp.NewTLSFiles(cert, key, ca, logr)
	if err != nil {
		return nodeTLS{}, cli.Exit(err.Error(), 2)
	}
	var out nodeTLS
	errs := make([]error, 4)
	out.server, errs[0] = files.ServerConfig(false)
	out.client, errs[1] = files.ClientConfig(name, false)
	if cmd.Bool("raft-mtls") {
		out.raftServer, errs[2] = files.ServerConfig(true)
		out.raftClient, errs[3] = files.ClientConfig(name, true)
	}
	if err := errors.Join(errs...); err != nil {
		return nodeTLS{}, cli.Exit(err.Error(), 2)
	}
	return out, nil
}

// clientTransport returns the transport of an admin command.  it sends the
// cluster password and dials over TLS when --tls-ca is set.
func clientTransport(cmd *cli.Command) (*tcp.Transport, error) {
	pw, err := password(cmd)
	if err != nil {
		return nil, err
	}
	tr := &tcp.Transport{
		Password: pw,
	}
	if ca := cmd.String("tls-ca"); ca != "" {
		files, err := tcp.NewTLSFiles("", "", ca, nil)
		if err != nil {
			return nil, cli.Exit(err.Error(), 2)
		}
		if tr.ClientTLS, err = files.ClientConfig(cmd.String("tls-server-name"), false); err != nil {
			return nil, cli.Exit(err.Error(), 2)
		}
	}
	return tr, nil
}
