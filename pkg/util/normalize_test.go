package util

import (
	"net/url"
	"testing"

	"github.com/inngest/inngest/pkg/execution/driver/schemes"
	"github.com/stretchr/testify/require"
)

func init() {
	schemes.Register("test", func(u *url.URL) string {
		return "test"
	})
}

func TestNormalizeAppURL(t *testing.T) {
	tests := []struct {
		name        string
		inputURL    string
		expectedURL string
		forceHTTPS  bool
	}{
		{
			name:        "valid URI should return without modification",
			inputURL:    "https://api.example.com/api/inngest?fnId=hello&step=step",
			expectedURL: "https://api.example.com/api/inngest?fnId=hello&step=step",
		},
		{
			name:        "localhost related identifier should translate to 'localhost'",
			inputURL:    "http://127.0.0.1:3000/api/inngest?fnId=hello&step=step",
			expectedURL: "http://localhost:3000/api/inngest?fnId=hello&step=step",
		},
		{
			name:        "127.0.0.1 without a port should translate to 'localhost'",
			inputURL:    "http://127.0.0.1/api/inngest",
			expectedURL: "http://localhost/api/inngest",
		},
		{
			name:        "0.0.0.0 without a port should translate to 'localhost'",
			inputURL:    "http://0.0.0.0/api/inngest",
			expectedURL: "http://localhost/api/inngest",
		},
		{
			name:        "force https",
			inputURL:    "http://api.example.com/api/inngest",
			expectedURL: "https://api.example.com/api/inngest",
			forceHTTPS:  true,
		},
		{
			name:        "force https keeps a registered scheme",
			inputURL:    "test://serve?fnId=app-hello&stepId=step",
			expectedURL: "test://serve?fnId=app-hello&stepId=step",
			forceHTTPS:  true,
		},
		{
			name:        "force https rewrites an unregistered scheme",
			inputURL:    "foo://serve?fnId=app-hello&stepId=step",
			expectedURL: "https://serve?fnId=app-hello&stepId=step",
			forceHTTPS:  true,
		},
		{
			name:        "strip deployId query param",
			inputURL:    "https://api.example.com/api/inngest?deployId=1234",
			expectedURL: "https://api.example.com/api/inngest",
		},
		{
			name:        "http URL with explicit port 80 should normalize to no port",
			inputURL:    "http://myhost:80/api/inngest",
			expectedURL: "http://myhost/api/inngest",
		},
		{
			name:        "https URL with explicit port 443 should normalize to no port",
			inputURL:    "https://myhost:443/api/inngest",
			expectedURL: "https://myhost/api/inngest",
		},
		{
			name:        "localhost with explicit port 80 should normalize to no port",
			inputURL:    "http://localhost:80/api/inngest",
			expectedURL: "http://localhost/api/inngest",
		},
		{
			name:        "non-default port should be preserved",
			inputURL:    "http://myhost:8080/api/inngest",
			expectedURL: "http://myhost:8080/api/inngest",
		},
		{
			name:        "insecure WebSocket URL should be normalized to wss",
			inputURL:    "ws://api.example.com/api/inngest",
			expectedURL: "wss://api.example.com/api/inngest",
			forceHTTPS:  true,
		},
		{
			name:        "secure WebSocket URL should stay the same with force",
			inputURL:    "wss://api.example.com/api/inngest",
			expectedURL: "wss://api.example.com/api/inngest",
			forceHTTPS:  true,
		},
		{
			name:        "insecure WebSocket URL should stay the same without force",
			inputURL:    "ws://api.example.com/api/inngest",
			expectedURL: "ws://api.example.com/api/inngest",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := NormalizeAppURL(test.inputURL, test.forceHTTPS)
			require.Equal(t, test.expectedURL, result)
		})
	}
}

func TestLegacyNormalizeAppURL(t *testing.T) {
	// Port-less 127.0.0.1 and 0.0.0.0 keep their host, everything else is
	// normalized as in NormalizeAppURL.
	require.Equal(t, "http://127.0.0.1/api/inngest?a=1&b=2", LegacyNormalizeAppURL("http://127.0.0.1/api/inngest?b=2&probe=1&a=1", false))
	require.Equal(t, "http://0.0.0.0/api/inngest", LegacyNormalizeAppURL("http://0.0.0.0/api/inngest?deployId=x", false))
	require.Equal(t, "http://localhost:3000/api/inngest", LegacyNormalizeAppURL("http://127.0.0.1:3000/api/inngest", false))
	require.Equal(t, "http://localhost/api/inngest", LegacyNormalizeAppURL("http://127.0.0.1:80/api/inngest", false))
}
