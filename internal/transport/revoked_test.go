package transport

import (
	"math/big"
	"testing"
)

func TestParseRevoked_Format(t *testing.T) {
	data := []byte(
		"# full-line comment\n" +
			"\n" + // blank line
			"   \n" + // whitespace-only line
			"0a\n" + // lowercase hex
			"FF\n" + // uppercase hex
			"deadBEEF   # trailing comment with spaces\n" +
			"   1A2B   \n" + // surrounding whitespace
			"# another comment\n" +
			"00ff\n", // leading zeros -> same as ff? no, ff already present; 00ff == ff
	)
	set, skipped := parseRevoked(data)
	if len(skipped) != 0 {
		t.Fatalf("unexpected skips: %+v", skipped)
	}
	// Expect serials: 0x0a, 0xff, 0xdeadbeef, 0x1a2b. 0x00ff collapses onto
	// 0xff, so distinct count is 4.
	if set.len() != 4 {
		t.Fatalf("revoked len = %d, want 4 (serials: %v)", set.len(), set.serials)
	}
	for _, s := range []string{"a", "ff", "deadbeef", "1a2b"} {
		n, _ := new(big.Int).SetString(s, 16)
		if !set.contains(n) {
			t.Errorf("expected serial %s to be revoked", s)
		}
	}
	// 00ff and ff must be the same key.
	n1, _ := new(big.Int).SetString("00ff", 16)
	n2, _ := new(big.Int).SetString("ff", 16)
	if !set.contains(n1) || !set.contains(n2) {
		t.Errorf("00ff and ff should both be revoked (same canonical key)")
	}
}

func TestParseRevoked_InvalidLinesSkipped(t *testing.T) {
	data := []byte(
		"0a\n" +
			"xyz\n" + // not hex
			"0xFF\n" + // 0x prefix rejected (x is not a hex digit)
			"-5\n" + // sign rejected
			"12:34\n" + // colons rejected (: not hex)
			"ABCDEF\n",
	)
	set, skipped := parseRevoked(data)
	// Valid: 0a, ABCDEF. Skipped: xyz, 0xFF, -5, 12:34.
	if set.len() != 2 {
		t.Fatalf("revoked len = %d, want 2", set.len())
	}
	if len(skipped) != 4 {
		t.Fatalf("skipped count = %d, want 4: %+v", len(skipped), skipped)
	}
	// Confirm the good ones are present.
	for _, s := range []string{"a", "abcdef"} {
		n, _ := new(big.Int).SetString(s, 16)
		if !set.contains(n) {
			t.Errorf("expected %s revoked", s)
		}
	}
}

func TestParseRevoked_EmptyFileEmptySet(t *testing.T) {
	set, skipped := parseRevoked(nil)
	if set.len() != 0 {
		t.Fatalf("empty file: len = %d, want 0", set.len())
	}
	if len(skipped) != 0 {
		t.Fatalf("empty file: skipped = %+v, want none", skipped)
	}
	// contains on nil/empty is safe and false.
	if set.contains(big.NewInt(1)) {
		t.Fatalf("empty set should revoke nothing")
	}
}

func TestParseRevoked_CommentsOnlyEmptySet(t *testing.T) {
	data := []byte("# a\n# b\n   # c\n\n")
	set, skipped := parseRevoked(data)
	if set.len() != 0 || len(skipped) != 0 {
		t.Fatalf("comments-only: len=%d skipped=%d, want 0/0", set.len(), len(skipped))
	}
}

func TestLoadRevokedFile_MissingIsError(t *testing.T) {
	_, _, err := loadRevokedFile("/nonexistent/path/revoked.txt")
	if err == nil {
		t.Fatal("loadRevokedFile on missing path: want error, got nil")
	}
}

func TestRevokedSet_NilSafe(t *testing.T) {
	var r *revokedSet
	if r.contains(big.NewInt(5)) {
		t.Fatal("nil set contains should be false")
	}
	if r.len() != 0 {
		t.Fatal("nil set len should be 0")
	}
}
