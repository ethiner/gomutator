package cache

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// EnvTTL and EnvMax are the environment variables that set the Limits of a SegmentStore. Like EnvDir, the
// runner removes them from the environment of the tests.
const (
	EnvTTL = "GOMUTATOR_CACHE_TTL"
	EnvMax = "GOMUTATOR_CACHE_MAX"
)

const day = 24 * time.Hour

// Limits says how much a SegmentStore keeps in its own directory (SegmentStore.Prune).
type Limits struct {
	// TTL is for how long the results with a package hash are kept after they were last used. 0 means
	// forever. Uses are recorded only every few days (useDays), so with a shorter TTL, results that are
	// in use can be removed too. Results that are newer than others of the package stay as long as those.
	TTL time.Duration
	// MaxBytes is the size that all files together may have. 0 means that there is no limit.
	MaxBytes int64
}

// DefaultLimits are the limits without EnvTTL and EnvMax.
var DefaultLimits = Limits{TTL: 30 * day, MaxBytes: 1 << 30}

// LimitsFromEnv returns the limits that EnvTTL and EnvMax set. A variable that is not set, is empty, or has
// an invalid value stands for the default. err names the invalid ones.
func LimitsFromEnv() (l Limits, err error) {
	l = DefaultLimits
	var errs []error
	if v := os.Getenv(EnvTTL); v != "" {
		if ttl, ok := parseTTL(v); ok {
			l.TTL = ttl
		} else {
			errs = append(errs, fmt.Errorf("%s: %q is not a duration such as 30d or 12h (0 means no limit)", EnvTTL, v))
		}
	}
	if v := os.Getenv(EnvMax); v != "" {
		if n, ok := parseSize(v); ok {
			l.MaxBytes = n
		} else {
			errs = append(errs, fmt.Errorf("%s: %q is not a size such as 500MB, 1GiB or a number of bytes (0 means no limit)", EnvMax, v))
		}
	}
	return l, errors.Join(errs...)
}

// parseTTL parses a number of days (30d) or anything that time.ParseDuration accepts, if it is not negative.
func parseTTL(s string) (time.Duration, bool) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 64)
		if err != nil || n > uint64(math.MaxInt64/day) {
			return 0, false
		}
		return time.Duration(n) * day, true
	}
	d, err := time.ParseDuration(s)
	return d, err == nil && d >= 0
}

// sizeUnits has the units of parseSize in lower case. As usual, kB and the like are powers of 1000, and KiB
// and the like are powers of 1024. So are the single letters.
var sizeUnits = map[string]float64{
	"": 1, "b": 1,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"k": 1 << 10, "m": 1 << 20, "g": 1 << 30, "t": 1 << 40,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
}

// parseSize parses a number of bytes with an optional unit (sizeUnits) in any case, such as 500MB or 1.5 GiB.
func parseSize(s string) (int64, bool) {
	number := s[:len(s)-len(strings.TrimLeft(s, "0123456789."))]
	unit, ok := sizeUnits[strings.ToLower(strings.TrimSpace(s[len(number):]))]
	n, err := strconv.ParseFloat(number, 64)
	if !ok || err != nil || n*unit >= math.MaxInt64 {
		return 0, false
	}
	// Less than a byte must not become 0, which means no limit.
	return int64(math.Ceil(n * unit)), true
}
