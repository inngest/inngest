package strduration

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	str2duration "github.com/xhit/go-str2duration/v2"
)

// Duration wraps time.Duration to marshal to and from JSON using
// string representations such as "1d30m".
type Duration time.Duration

// MarshalJSON implements json.Marshaler, emitting the string version of the duration.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(str2duration.String(time.Duration(d)))
}

func isPlainIntLiteral(s string) bool {
	if s == "" {
		return false
	}
	start := 0
	if s[0] == '-' {
		if len(s) == 1 {
			return false
		}
		start = 1
	}
	for i := start; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// UnmarshalJSON implements json.Unmarshaler, accepting string durations or
// nanosecond durations as JSON numbers.
func (d *Duration) UnmarshalJSON(b []byte) error {
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "null" {
		*d = 0
		return nil
	}

	if len(trimmed) > 0 && ((trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-') {
		var num json.Number
		if err := json.Unmarshal([]byte(trimmed), &num); err == nil {
			raw := num.String()
			if isPlainIntLiteral(raw) {
				i, err := strconv.ParseInt(raw, 10, 64)
				if err != nil {
					if errors.Is(err, strconv.ErrRange) {
						return fmt.Errorf("duration out of range: %s: %w", trimmed, err)
					}
					return fmt.Errorf("invalid duration number %s: %w", trimmed, err)
				}
				*d = Duration(i)
				return nil
			}

			r, ok := new(big.Rat).SetString(raw)
			if !ok {
				return fmt.Errorf("invalid duration number %s", trimmed)
			}
			minBound := new(big.Rat).SetInt64(math.MinInt64)
			maxBound := new(big.Rat).SetInt64(math.MaxInt64)
			if r.Cmp(minBound) < 0 || r.Cmp(maxBound) > 0 {
				return fmt.Errorf("duration out of range: %s", trimmed)
			}
			quot := new(big.Int).Quo(r.Num(), r.Denom())
			*d = Duration(quot.Int64())
			return nil
		}
	}

	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}

	if strings.TrimSpace(s) == "" {
		*d = 0
		return nil
	}

	dur, err := str2duration.ParseDuration(s)
	if err != nil {
		return err
	}

	*d = Duration(dur)
	return nil
}
