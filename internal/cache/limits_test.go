package cache

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseTTL(t *testing.T) {
	for s, want := range map[string]time.Duration{
		"30d": 30 * day, "0": 0, "0d": 0, "12h": 12 * time.Hour, "1h30m": 90 * time.Minute, "106751d": 106751 * day,
	} {
		if got, ok := parseTTL(s); !ok || got != want {
			t.Errorf("%q: %v, %v; want %v", s, got, ok, want)
		}
	}
	for _, s := range []string{"d", "30", "-1d", "-1h", "+1d", "1.5d", "1d12h", "30 d", "106752d", "99999999999999999999d", "x"} {
		if got, ok := parseTTL(s); ok {
			t.Errorf("%q is valid: %v", s, got)
		}
	}
}

func TestParseSize(t *testing.T) {
	for s, want := range map[string]int64{
		"0": 0, "0GB": 0, "1073741824": 1 << 30, "500MB": 500_000_000, "500mb": 500_000_000, "1GiB": 1 << 30, "2G": 2 << 30,
		"1.5 KiB": 1536, "7B": 7, "3k": 3 << 10, "1tb": 1_000_000_000_000, "0.1": 1,
	} {
		if got, ok := parseSize(s); !ok || got != want {
			t.Errorf("%q: %d, %v; want %d", s, got, ok, want)
		}
	}
	for _, s := range []string{"GB", "-1", "+1", "1e9", "1.2.3", ".", "1XB", "1 G B", "9223372036854775808", "NaN", "inf", "1GB x"} {
		if got, ok := parseSize(s); ok {
			t.Errorf("%q is valid: %d", s, got)
		}
	}
	if _, ok := parseSize("8388608TiB"); ok || int64(math.MaxInt64)>>40 != 8388607 {
		t.Error("a size that overflows is valid")
	}
}

// TestLimitsFromEnv checks that an invalid variable stands for the default and does not affect the other one,
// and that a store uses the limits.
func TestLimitsFromEnv(t *testing.T) {
	for _, tt := range []struct {
		ttl, size string
		want      Limits
		invalid   []string
	}{
		{want: Limits{30 * day, 1 << 30}},
		{ttl: "7d", size: "1MB", want: Limits{7 * day, 1_000_000}},
		{ttl: "0", size: "0", want: Limits{}},
		{ttl: "a week", size: "2k", want: Limits{30 * day, 2 << 10}, invalid: []string{EnvTTL}},
		{ttl: "1h", size: "much", want: Limits{time.Hour, 1 << 30}, invalid: []string{EnvMax}},
		{ttl: "-1h", size: "-1", want: Limits{30 * day, 1 << 30}, invalid: []string{EnvTTL, EnvMax}},
	} {
		t.Setenv(EnvTTL, tt.ttl)
		t.Setenv(EnvMax, tt.size)
		got, err := LimitsFromEnv()
		if got != tt.want || (err != nil) != (tt.invalid != nil) {
			t.Errorf("%q and %q: %+v, %v; want %+v", tt.ttl, tt.size, got, err, tt.want)
		}
		for _, name := range tt.invalid {
			if err != nil && !strings.Contains(err.Error(), name) {
				t.Errorf("%q and %q: %v, which does not name %s", tt.ttl, tt.size, err, name)
			}
		}
		if got := OpenSegments(t.TempDir(), "", testEnv).Limits(); got != tt.want {
			t.Errorf("%q and %q: the store has the limits %+v", tt.ttl, tt.size, got)
		}
	}
}
