package transport

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"strings"
)

// revokedSet is an immutable set of revoked certificate serial numbers. A
// serial is a big.Int (X.509 serials can exceed 64 bits), keyed in the map by
// its canonical lower-case hex string so lookups are O(1) without allocating a
// big.Int per check on the handshake hot path.
//
// The set is treated as immutable once built: TLSManager swaps the whole set
// atomically on reload, never mutating a live one, so concurrent readers
// (VerifyConnection running on accept goroutines) never see a torn map.
type revokedSet struct {
	serials map[string]struct{}
}

// newRevokedSet builds an empty set. The empty set revokes nothing.
func newRevokedSet() *revokedSet {
	return &revokedSet{serials: make(map[string]struct{})}
}

// contains reports whether serial is revoked. serial is hashed by its
// canonical hex form (see serialKey) so the textual representation in the file
// and the big.Int from a parsed certificate compare equal.
func (r *revokedSet) contains(serial *big.Int) bool {
	if r == nil || serial == nil {
		return false
	}
	_, ok := r.serials[serialKey(serial)]
	return ok
}

// len reports the number of distinct revoked serials (for logging).
func (r *revokedSet) len() int {
	if r == nil {
		return 0
	}
	return len(r.serials)
}

// serialKey is the canonical map key for a serial: lower-case hex with no
// leading zeros (big.Int.Text(16) form), matching the file parser so a serial
// written "0A" or "0a" or "a" in revoked.txt all collapse to the same key as
// the big.Int parsed from a certificate.
func serialKey(serial *big.Int) string {
	return serial.Text(16)
}

// parseRevoked parses the revoked-serials file format from raw bytes:
//
//   - One hex serial per line, no colons / spaces / "0x" prefix, base-16.
//   - "#" introduces a comment: a full-line comment (line starts with #, after
//     trimming leading space) and a trailing comment (everything from the
//     first # on a line) are both stripped.
//   - Blank lines (after trimming) are ignored.
//   - A per-line parse error (not valid base-16, or empty after the prefix
//     check) is reported in the returned skipped slice as a (1-based lineNo,
//     raw-token) pair so the caller can WARN-and-skip; it does NOT fail the
//     whole parse.
//
// Serials are stored by their canonical hex key so "0A" and "a" coalesce.
func parseRevoked(data []byte) (*revokedSet, []revokedParseSkip) {
	set := newRevokedSet()
	var skipped []revokedParseSkip

	sc := bufio.NewScanner(bytes.NewReader(data))
	// Allow long lines (a 4096-bit serial is ~1KB hex); bump the buffer.
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		// Strip a trailing comment: everything from the first '#'.
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		tok := strings.TrimSpace(line)
		if tok == "" {
			continue // blank or full-line comment
		}
		// big.Int.SetString(.., 16) accepts a leading sign and would also
		// accept an "0x" via base 0, but we pin base 16 and reject signs so
		// the format is strict hex digits only.
		if strings.ContainsAny(tok, "+-") {
			skipped = append(skipped, revokedParseSkip{Line: lineNo, Token: tok})
			continue
		}
		n, ok := new(big.Int).SetString(tok, 16)
		if !ok {
			skipped = append(skipped, revokedParseSkip{Line: lineNo, Token: tok})
			continue
		}
		set.serials[serialKey(n)] = struct{}{}
	}
	// A scanner error (e.g. a line longer than the buffer) is surfaced as a
	// synthetic skip so the caller logs it; the partial set is still returned.
	if err := sc.Err(); err != nil {
		skipped = append(skipped, revokedParseSkip{Line: lineNo + 1, Token: "<scan error: " + err.Error() + ">"})
	}
	return set, skipped
}

// revokedParseSkip records one skipped (unparseable) revoked.txt line for the
// WARN-and-skip path.
type revokedParseSkip struct {
	// Line is the 1-based line number in the file.
	Line int
	// Token is the offending token (trailing comment already stripped).
	Token string
}

// loadRevokedFile reads and parses the revoked-serials file at path. A missing
// or unreadable file is reported as an error so the caller can decide policy
// (STARTUP: WARN + empty set; RELOAD: keep last-good set). Per-line parse
// errors do NOT fail the load — they are returned in skipped for WARN logging.
func loadRevokedFile(path string) (*revokedSet, []revokedParseSkip, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("transport: read revoked file %s: %w", path, err)
	}
	set, skipped := parseRevoked(data)
	return set, skipped, nil
}

// logRevokedSkips emits one WARN per skipped line. Factored out so both the
// startup load and the reload paths report skips identically.
func logRevokedSkips(logger *slog.Logger, path string, skipped []revokedParseSkip) {
	for _, s := range skipped {
		logger.Warn("mtls: revoked file: skipping unparseable line",
			slog.String("path", path),
			slog.Int("line", s.Line),
			slog.String("token", s.Token))
	}
}
