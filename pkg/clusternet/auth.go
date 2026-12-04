package clusternet

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/logger"
)

// DefaultRefusalLogInterval is the minimum interval between consecutive
// refusal warning log lines emitted by RefusalLog.
const DefaultRefusalLogInterval = 10 * time.Second

const defaultRefusalMessage = "clusternet: refused a connection; check the password and TLS certificates of the peer"

// RefusalLog rate-limits warning logs emitted when inbound peer connections
// fail TLS or authentication checks. Suppressed refusals are counted and
// reported in the "refused_without_log" field of the next emitted warning.
type RefusalLog struct {
	logr    logger.Logger
	every   time.Duration
	message string

	mu      sync.Mutex
	last    time.Time
	skipped int
}

// NewRefusalLog returns a RefusalLog that emits at most one warning per every
// interval using logr. When every <= 0, DefaultRefusalLogInterval is used.
// When logr is nil, Add is a no-op.
func NewRefusalLog(logr logger.Logger, every time.Duration) *RefusalLog {
	return NewRefusalLogWithMessage(logr, every, defaultRefusalMessage)
}

// NewRefusalLogWithMessage is like NewRefusalLog but overrides the warning log
// message text when message is non-empty.
func NewRefusalLogWithMessage(logr logger.Logger, every time.Duration, message string) *RefusalLog {
	if every <= 0 {
		every = DefaultRefusalLogInterval
	}
	if message == "" {
		message = defaultRefusalMessage
	}
	return &RefusalLog{
		logr:    logr,
		every:   every,
		message: message,
	}
}

// Add records a refused connection from remote with reason, emitting a warning
// log if at least the configured interval has elapsed since the previous log.
func (r *RefusalLog) Add(remote net.Addr, reason error) {
	if r == nil || r.logr == nil {
		return
	}
	every := r.every
	if every <= 0 {
		every = DefaultRefusalLogInterval
	}
	msg := r.message
	if msg == "" {
		msg = defaultRefusalMessage
	}

	r.mu.Lock()
	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < every {
		r.skipped++
		r.mu.Unlock()
		return
	}
	skipped := r.skipped
	r.skipped = 0
	r.last = now
	r.mu.Unlock()

	addr := ""
	if remote != nil {
		addr = remote.String()
	}
	reasonStr := ""
	if reason != nil {
		reasonStr = reason.Error()
	}
	r.logr.Warn(msg,
		"remote", addr,
		"reason", reasonStr,
		"refused_without_log", skipped,
	)
}

// PasswordDigests returns the deduplicated SHA-256 digests of primary and each
// non-empty secret in accepted, preserving order. Storing and comparing
// fixed-size digests avoids leaking the length of accepted secrets through
// timing differences and supports zero-downtime secret rotation.
func PasswordDigests(primary string, accepted []string) [][sha256.Size]byte {
	var out [][sha256.Size]byte
	if primary != "" {
		out = append(out, sha256.Sum256([]byte(primary)))
	}
	for _, secret := range accepted {
		if secret == "" {
			continue
		}
		d := sha256.Sum256([]byte(secret))
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// MatchSecretDigest reports whether the SHA-256 digest of candidate matches
// any digest in digests. It compares against every digest in constant time
// without early exit so verification timing does not reveal which secret
// matched.
func MatchSecretDigest(candidate []byte, digests [][sha256.Size]byte) bool {
	if len(digests) == 0 {
		return false
	}
	sum := sha256.Sum256(candidate)
	matched := 0
	for _, want := range digests {
		matched |= subtle.ConstantTimeCompare(sum[:], want[:])
	}
	return matched == 1
}
