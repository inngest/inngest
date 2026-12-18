package util

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/inngest/inngest/pkg/execution/driver/schemes"
)

// NormalizeAppURL normalizes localhost and 127.0.0.1 as the same string.  This
// ensures that we don't add duplicate apps.
func NormalizeAppURL(u string, forceHTTPS bool) string {
	return normalizeAppURL(u, forceHTTPS, true)
}

// LegacyNormalizeAppURL normalizes the URL as NormalizeAppURL did before
// 127.0.0.1 and 0.0.0.0 without a port were mapped to localhost.  Use it only
// to find apps that were saved under that older form.
func LegacyNormalizeAppURL(u string, forceHTTPS bool) string {
	return normalizeAppURL(u, forceHTTPS, false)
}

func normalizeAppURL(u string, forceHTTPS, aliasPortless bool) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return u
	}

	parsed = stripInternalQueryParams(*parsed)

	// a registered scheme is not a network address, so it keeps its scheme.
	if forceHTTPS && !schemes.Registered(parsed.Scheme) {
		isWebSocket := strings.HasPrefix(parsed.Scheme, "ws")
		parsed.Scheme = "https"
		if isWebSocket {
			parsed.Scheme = "wss"
		}
	}

	if strings.Contains(parsed.Host, ":") {
		host, port, err := net.SplitHostPort(parsed.Host)
		if err != nil {
			return parsed.String()
		}

		// Strip default ports so that URLs with and without the default
		// port are treated as identical (e.g. http://host/path and
		// http://host:80/path).
		isDefaultPort := (port == "80" && (parsed.Scheme == "http" || parsed.Scheme == "ws")) ||
			(port == "443" && (parsed.Scheme == "https" || parsed.Scheme == "wss"))
		if isDefaultPort {
			port = ""
		}

		switch host {
		case "localhost", "127.0.0.1", "0.0.0.0":
			if port == "" {
				parsed.Host = "localhost"
			} else {
				parsed.Host = fmt.Sprintf("localhost:%s", port)
			}
			return parsed.String()
		default:
			if port == "" {
				parsed.Host = host
			}
			return parsed.String()
		}
	}

	// Without a port, unify localhost variants the same way as above.
	if aliasPortless && (parsed.Host == "127.0.0.1" || parsed.Host == "0.0.0.0") {
		parsed.Host = "localhost"
	}

	return parsed.String()
}

func stripInternalQueryParams(u url.URL) *url.URL {
	qp := u.Query()
	qp.Del("deployId")
	qp.Del("probe")
	u.RawQuery = qp.Encode()
	return &u
}
