// Package bytesize parses and formats human-readable byte budgets (e.g.
// "512Mi", "1Gi", "100MB") shared by broadsheet-server and the broadsheet CLI.
package bytesize

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// MinCacheBytes is the minimum byte budget accepted for the CLI/server
// BROADSHEET_CACHE_MAX_SIZE environment variable (16 MiB — room for a handful
// of w1600 master PNGs).
const MinCacheBytes int64 = 16 << 20

// Parse parses an integer byte budget with optional binary (Ki/Mi/Gi/Ti) or
// decimal (K/M/G/T, KB/MB/GB/TB) unit suffixes, enforcing >= minBytes.
func Parse(envName, raw string, minBytes int64) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("%s=%q: want a byte size like \"512Mi\" or \"1Gi\"", envName, raw)
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("%s=%q: want a positive byte size like \"512Mi\" or \"1Gi\"", envName, raw)
	}
	n, err := strconv.ParseInt(s[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: invalid byte size: %w", envName, raw, err)
	}
	unit := strings.ToLower(strings.TrimSpace(s[i:]))
	var mult int64
	switch unit {
	case "", "b":
		mult = 1
	case "k", "kb":
		mult = 1000
	case "ki", "kib":
		mult = 1 << 10
	case "m", "mb":
		mult = 1000 * 1000
	case "mi", "mib":
		mult = 1 << 20
	case "g", "gb":
		mult = 1000 * 1000 * 1000
	case "gi", "gib":
		mult = 1 << 30
	case "t", "tb":
		mult = 1000 * 1000 * 1000 * 1000
	case "ti", "tib":
		mult = 1 << 40
	default:
		return 0, fmt.Errorf("%s=%q: unknown size unit %q (use B, Ki/Mi/Gi/Ti, or K/M/G/T)", envName, raw, s[i:])
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s=%q: must be at least %s", envName, raw, Format(minBytes))
	}
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("%s=%q: byte size overflows int64", envName, raw)
	}
	bytes := n * mult
	if bytes < minBytes {
		return 0, fmt.Errorf("%s=%q: must be at least %s", envName, raw, Format(minBytes))
	}
	return bytes, nil
}

// Format renders n using the largest exact binary suffix (Gi/Mi/Ki) or raw B.
func Format(n int64) string {
	switch {
	case n > 0 && n%(1<<30) == 0:
		return fmt.Sprintf("%dGi", n>>30)
	case n > 0 && n%(1<<20) == 0:
		return fmt.Sprintf("%dMi", n>>20)
	case n > 0 && n%(1<<10) == 0:
		return fmt.Sprintf("%dKi", n>>10)
	default:
		return fmt.Sprintf("%dB", n)
	}
}
