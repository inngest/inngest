package tcp

import (
	"crypto/tls"
	"net"

	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/logger"
)

// ErrLoopbackOnly is returned by Listen or Call/Dial when LoopbackOnly is set
// and the target or peer address is not a loopback address.
var ErrLoopbackOnly = clusternet.ErrLoopbackOnly

// TLSFiles manages PEM certificate, private key, and CA bundle files on disk
// with transparent stat-on-handshake hot-reloading.
type TLSFiles = clusternet.TLSFiles

// IsLoopbackAddr reports whether addr is a host:port whose host is a loopback
// IP (127.0.0.0/8, ::1) or "localhost".
func IsLoopbackAddr(addr string) bool {
	return clusternet.IsLoopbackAddr(addr)
}

// IsLoopbackNetAddr reports whether a resolved net.Addr is a loopback address.
func IsLoopbackNetAddr(addr net.Addr) bool {
	return clusternet.IsLoopbackNetAddr(addr)
}

// CloneTLSConfig clones cfg and enforces TLS 1.3 as the minimum version when
// MinVersion is zero. It returns nil when cfg is nil.
func CloneTLSConfig(cfg *tls.Config) *tls.Config {
	return clusternet.CloneTLSConfig(cfg)
}

// ServerTLSFromPEM builds a TLS 1.3 server *tls.Config from PEM-encoded
// certificate and private key bytes.
func ServerTLSFromPEM(certPEM, keyPEM []byte) (*tls.Config, error) {
	return clusternet.ServerTLSFromPEM(certPEM, keyPEM)
}

// ClientTLSFromCA builds a TLS 1.3 client *tls.Config trusting caPEM.
// serverName is verified against the server certificate's SANs.
func ClientTLSFromCA(caPEM []byte, serverName string) (*tls.Config, error) {
	return clusternet.ClientTLSFromCA(caPEM, serverName)
}

// PeerTLSFromPEM builds server and client TLS 1.3 configs for cluster nodes
// sharing a certificate/key and CA bundle.
func PeerTLSFromPEM(certPEM, keyPEM, caPEM []byte, serverName string) (serverTLS, clientTLS *tls.Config, err error) {
	return clusternet.PeerTLSFromPEM(certPEM, keyPEM, caPEM, serverName)
}

// PeerMTLSFromPEM builds mutually-authenticated TLS 1.3 server and client
// configs for peer-to-peer transports.
func PeerMTLSFromPEM(certPEM, keyPEM, caPEM []byte, serverName string) (serverTLS, clientTLS *tls.Config, err error) {
	return clusternet.PeerMTLSFromPEM(certPEM, keyPEM, caPEM, serverName)
}

// ServerTLSFromFiles builds a TLS 1.3 server *tls.Config from certificate and
// private key files on disk, reloading them when modified.
func ServerTLSFromFiles(certFile, keyFile string) (*tls.Config, error) {
	return clusternet.ServerTLSFromFiles(certFile, keyFile)
}

// ClientTLSFromCAFile builds a TLS 1.3 client *tls.Config from a CA bundle
// file on disk, reloading it when modified.
func ClientTLSFromCAFile(caFile, serverName string) (*tls.Config, error) {
	return clusternet.ClientTLSFromCAFile(caFile, serverName)
}

// NewTLSFiles loads and validates the initial PEM files from disk.
func NewTLSFiles(certFile, keyFile, caFile string, logr logger.Logger) (*TLSFiles, error) {
	return clusternet.NewTLSFiles(certFile, keyFile, caFile, logr)
}
