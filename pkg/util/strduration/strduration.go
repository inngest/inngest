package strduration

import (
	"encoding/json"
	"errors"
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

// UnmarshalJSON implements json.Unmarshaler, accepting string durations.
func (d *Duration) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*d = 0
		return nil
	}

	// Numeric durations are nanoseconds. Decode integers directly to avoid
	// rounding large values before converting them to time.Duration.
	if len(b) > 0 && (b[0] >= '0' && b[0] <= '9' || b[0] == '-') {
		if !strings.ContainsAny(string(b), ".eE") {
			var n int64
			if err := json.Unmarshal(b, &n); err != nil {
				return err
			}
			*d = Duration(n)
			return nil
		}

		var n float64
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		if n < -1<<63 || n >= 1<<63 {
			return errors.New("numeric duration is outside the int64 nanosecond range")
		}
		*d = Duration(n)
		return nil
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
