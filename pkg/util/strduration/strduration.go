package strduration

import (
	"bytes"
	"encoding/json"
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

// UnmarshalJSON implements json.Unmarshaler, accepting string durations
// and numeric nanosecond values.
func (d *Duration) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return fmt.Errorf("empty duration")
	}
	if bytes.Equal(b, []byte("null")) {
		*d = 0
		return nil
	}

	// If the value is a JSON number, parse it as exact nanoseconds within int64 bounds.
	if (b[0] >= '0' && b[0] <= '9') || b[0] == '-' {
		dur, err := parseJSONNumberDuration(b)
		if err != nil {
			return err
		}
		*d = Duration(dur)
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

func parseJSONNumberDuration(b []byte) (time.Duration, error) {
	i := 0
	neg := false
	if i < len(b) && b[i] == '-' {
		neg = true
		i++
	}

	// Integer part: '0' or [1-9][0-9]*
	intStart := i
	if i >= len(b) || b[i] < '0' || b[i] > '9' {
		return 0, fmt.Errorf("invalid numeric duration %q: %w", string(b), strconv.ErrSyntax)
	}
	if b[i] == '0' {
		i++
		if i < len(b) && b[i] >= '0' && b[i] <= '9' {
			return 0, fmt.Errorf("invalid numeric duration %q: %w", string(b), strconv.ErrSyntax)
		}
	} else {
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	intPart := b[intStart:i]

	// Optional fractional part: '.' [0-9]+
	var fracPart []byte
	if i < len(b) && b[i] == '.' {
		i++
		fracStart := i
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		if i == fracStart {
			return 0, fmt.Errorf("invalid numeric duration %q: %w", string(b), strconv.ErrSyntax)
		}
		fracPart = b[fracStart:i]
	}

	// Optional exponent part: ('e' | 'E') ['+' | '-'] [0-9]+
	var exp int64
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		expNeg := false
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			expNeg = b[i] == '-'
			i++
		}
		expStart := i
		// Clamp exponent magnitude once it exceeds what any digit offset in b
		// can cancel out, avoiding int64 overflow and huge-exponent DoS.
		expLimit := int64(len(b)) + 100
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			if exp <= expLimit {
				exp = exp*10 + int64(b[i]-'0')
			}
			i++
		}
		if i == expStart {
			return 0, fmt.Errorf("invalid numeric duration %q: %w", string(b), strconv.ErrSyntax)
		}
		if expNeg {
			exp = -exp
		}
	}

	if i != len(b) {
		return 0, fmt.Errorf("invalid numeric duration %q: %w", string(b), strconv.ErrSyntax)
	}

	// Locate first and last non-zero digits across intPart || fracPart.
	totalDigits := len(intPart) + len(fracPart)
	digitAt := func(idx int) byte {
		if idx < len(intPart) {
			return intPart[idx]
		}
		return fracPart[idx-len(intPart)]
	}

	sigStart := -1
	sigEnd := 0
	for idx := 0; idx < totalDigits; idx++ {
		if digitAt(idx) != '0' {
			if sigStart == -1 {
				sigStart = idx
			}
			sigEnd = idx + 1
		}
	}
	if sigStart == -1 {
		return 0, nil
	}

	// Place value of the most significant non-zero digit is 10^msdExp.
	msdExp := int64(len(intPart)-1-sigStart) + exp
	if msdExp > 18 {
		return 0, fmt.Errorf("numeric duration %q: %w", string(b), strconv.ErrRange)
	}
	if msdExp < 0 {
		// Magnitude is strictly less than 1 nanosecond; truncates toward zero.
		return 0, nil
	}

	numIntDigits := int(msdExp) + 1 // 1..19; fits in uint64 without overflow
	var mag uint64
	for k := 0; k < numIntDigits; k++ {
		var d byte
		if sigStart+k < sigEnd {
			d = digitAt(sigStart+k) - '0'
		}
		mag = mag*10 + uint64(d)
	}
	hasFrac := sigStart+numIntDigits < sigEnd

	if neg {
		const maxNegMag = uint64(1) << 63 // |math.MinInt64|
		if mag > maxNegMag || (mag == maxNegMag && hasFrac) {
			return 0, fmt.Errorf("numeric duration %q: %w", string(b), strconv.ErrRange)
		}
		if mag == maxNegMag {
			return time.Duration(math.MinInt64), nil
		}
		return time.Duration(-int64(mag)), nil
	}

	if mag > math.MaxInt64 || (mag == math.MaxInt64 && hasFrac) {
		return 0, fmt.Errorf("numeric duration %q: %w", string(b), strconv.ErrRange)
	}
	return time.Duration(mag), nil
}
