package strduration

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

// UnmarshalJSON implements json.Unmarshaler, accepting string durations or
// nanosecond durations as JSON numbers.
func (d *Duration) UnmarshalJSON(b []byte) error {
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "null" {
		*d = 0
		return nil
	}

	// Parse exact int64 nanoseconds first so values above 2^53 do not lose precision
	// through float64, and reject out-of-range integers immediately.
	if len(trimmed) > 0 && (trimmed[0] >= '0' && trimmed[0] <= '9' || trimmed[0] == '-') {
		if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			*d = Duration(i)
			return nil
		} else if errors.Is(err, strconv.ErrRange) {
			return fmt.Errorf("duration out of range: %s: %w", trimmed, err)
		}

		var num json.Number
		if err := json.Unmarshal([]byte(trimmed), &num); err == nil {
			f, err := num.Float64()
			if err != nil {
				return fmt.Errorf("invalid duration number %s: %w", trimmed, err)
			}
			// 2^63 is the exclusive upper bound for signed 64-bit integers.
			const maxInt64Exclusive = 9223372036854775808.0
			if math.IsNaN(f) || math.IsInf(f, 0) || f >= maxInt64Exclusive || f < -maxInt64Exclusive {
				return fmt.Errorf("duration out of range: %s", trimmed)
			}
			*d = Duration(time.Duration(f))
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
