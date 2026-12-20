package enginehost

import (
	"strings"
	"testing"
)

func TestValidEngineNameMaxLength(t *testing.T) {
	exact := strings.Repeat("a", 64)
	over := strings.Repeat("a", 65)
	if !ValidEngineName(exact) {
		t.Errorf("ValidEngineName(64 chars) = false, want true")
	}
	if ValidEngineName(over) {
		t.Errorf("ValidEngineName(65 chars) = true, want false")
	}
	if ValidEngineName("") {
		t.Errorf("ValidEngineName(empty) = true, want false")
	}
}

func TestDiscoverSkipsOverLongEngineName(t *testing.T) {
	t.Parallel()
	dir := safeDir(t)
	writeExec(t, dir, "voicego-engine-short", 0o755)
	over := strings.Repeat("x", 65)
	writeExec(t, dir, "voicego-engine-"+over, 0o755)
	exact := strings.Repeat("y", 64)
	writeExec(t, dir, "voicego-engine-"+exact, 0o755)

	got, err := Discover(dir, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, ok := got["short"]; !ok {
		t.Error("missing short engine")
	}
	if _, ok := got[exact]; !ok {
		t.Error("missing 64-char engine")
	}
	if _, ok := got[over]; ok {
		t.Error("over-long engine name was discovered")
	}
	if len(got) != 2 {
		t.Fatalf("discovered %d engines, want 2", len(got))
	}
}
