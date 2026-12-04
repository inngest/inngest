package clusternet

import (
	"crypto/sha256"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPasswordDigestsAndMatchSecretDigest(t *testing.T) {
	require.Empty(t, PasswordDigests("", nil))
	require.False(t, MatchSecretDigest([]byte("anything"), nil))

	digests := PasswordDigests("primary-secret", []string{
		"old-secret",
		"",
		"primary-secret", // duplicate of primary
		"old-secret",     // duplicate of accepted
		"next-secret",
	})
	require.Equal(t, [][sha256.Size]byte{
		sha256.Sum256([]byte("primary-secret")),
		sha256.Sum256([]byte("old-secret")),
		sha256.Sum256([]byte("next-secret")),
	}, digests)

	require.True(t, MatchSecretDigest([]byte("primary-secret"), digests))
	require.True(t, MatchSecretDigest([]byte("old-secret"), digests))
	require.True(t, MatchSecretDigest([]byte("next-secret"), digests))
	require.False(t, MatchSecretDigest([]byte("wrong-secret"), digests))
	require.False(t, MatchSecretDigest(nil, digests))
	require.False(t, MatchSecretDigest([]byte("primary-secret "), digests))
}

func TestRefusalLogRateLimiting(t *testing.T) {
	// Nil RefusalLog and nil logger are safe no-ops.
	var nilLog *RefusalLog
	nilLog.Add(nil, errors.New("boom"))
	NewRefusalLog(nil, 10*time.Millisecond).Add(nil, errors.New("boom"))

	var buf syncLogBuf
	rl := NewRefusalLog(buf.logger(), 60*time.Millisecond)
	remote := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345}

	// First refusal logs immediately with refused_without_log=0.
	rl.Add(remote, errors.New("bad token"))
	// Next 3 within the window are suppressed.
	rl.Add(remote, errors.New("bad token 2"))
	rl.Add(remote, errors.New("bad token 3"))
	rl.Add(remote, errors.New("bad token 4"))

	out := buf.String()
	require.Equal(t, 1, strings.Count(out, "refused a connection"), out)
	require.Contains(t, out, "remote=127.0.0.1:12345")
	require.Contains(t, out, "refused_without_log=0")

	// After the window elapses, the next refusal emits and reports 3 skipped.
	time.Sleep(80 * time.Millisecond)
	rl.Add(remote, errors.New("bad token 5"))

	out = buf.String()
	require.Equal(t, 2, strings.Count(out, "refused a connection"), out)
	require.Contains(t, out, "refused_without_log=3")
}
