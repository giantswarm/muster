package expr

import (
	"fmt"
	"math"
	"time"
)

// ParseDuration parses a Go duration that may also use d (24h) as a unit:
// "1d", "1d12h", "30m", "1h", "1.5h". A duration that is negative or zero is
// an error.
func ParseDuration(s string) (time.Duration, error) {
	switch {
	case s == "":
		return 0, fmt.Errorf("duration %q: empty", s)
	case s[0] == '-':
		return 0, fmt.Errorf("duration %q: negative", s)
	}
	var total time.Duration
	for rest := s; rest != ""; {
		num, unit, next := segment(rest)
		if num == "" || unit == "" {
			return 0, fmt.Errorf("duration %q: want numbers with units such as 30m, 1h or 1d", s)
		}
		var d time.Duration
		var err error
		if unit == "d" {
			d, err = days(num)
		} else {
			d, err = time.ParseDuration(num + unit)
		}
		if err != nil {
			return 0, fmt.Errorf("duration %q: %w", s, err)
		}
		if total > math.MaxInt64-d {
			return 0, fmt.Errorf("duration %q: too long", s)
		}
		total += d
		rest = next
	}
	if total <= 0 {
		return 0, fmt.Errorf("duration %q: must be longer than zero", s)
	}
	return total, nil
}

// segment splits a number and its unit off the front of s.
func segment(s string) (num, unit, rest string) {
	i := 0
	for i < len(s) && isNumber(s[i]) {
		i++
	}
	j := i
	for j < len(s) && !isNumber(s[j]) {
		j++
	}
	return s[:i], s[i:j], s[j:]
}

// isNumber says whether c belongs to a number.
func isNumber(c byte) bool { return c >= '0' && c <= '9' || c == '.' }

// days parses a number of days.
func days(num string) (time.Duration, error) {
	hours, err := time.ParseDuration(num + "h")
	if err != nil {
		return 0, err
	}
	if hours > math.MaxInt64/24 {
		return 0, fmt.Errorf("%sd is too long", num)
	}
	return hours * 24, nil
}
