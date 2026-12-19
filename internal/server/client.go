package server

import (
	"strconv"
	"strings"
)

// unquote strips a single pair of surrounding double quotes. If the input
// is not doubly quoted, it is returned unchanged.
func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// scopeArg returns the lower-cased scope argument (SELF / ALL / <client_uid>)
// from a SSIP verb's argument list. Defaults to "self" when absent. STOP and
// CANCEL use parseCancelScope instead; PAUSE/RESUME still ignore the scope.
func scopeArg(args []string) string {
	if len(args) == 0 {
		return "self"
	}
	return strings.ToLower(args[0])
}

// parseClampedInt parses value as a signed decimal integer and clamps it
// into [min,max]. Returns ok=false only when value is not an integer at
// all. SPEC §7.5 mandates clamping rather than rejection for out-of-range
// numeric parameters.
func parseClampedInt(value string, min, max int) (int, bool) {
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, false
	}
	if n < min {
		n = min
	}
	if n > max {
		n = max
	}
	return n, true
}

// itoa is a thin alias around strconv.Itoa kept package-local so the
// hot-path code paths can swap to an alloc-free buffer-based emitter in
// Phase 2 without touching call sites.
func itoa(n int) string { return strconv.Itoa(n) }

// itoa64 is the uint64 sibling of itoa.
func itoa64(n uint64) string { return strconv.FormatUint(n, 10) }
