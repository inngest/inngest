package tcp

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
)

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
		return nil, fmt.Errorf("tcp: load server TLS certificate: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// ClientTLSFromCA builds a TLS 1.3 client *tls.Config trusting caPEM.
// serverName is verified against the server certificate's SANs.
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
// configs for peer-to-peer transports.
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
