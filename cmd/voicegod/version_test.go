package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestPrintVersionIncludesBuildInfo(t *testing.T) {
	var b bytes.Buffer
	if err := printVersion(&b); err != nil {
		t.Fatalf("printVersion: %v", err)
	}
	out := b.String()
	if !strings.HasPrefix(out, "voicegod ") {
		t.Fatalf("version output missing prefix:\n%s", out)
	}
	for _, want := range []string{"\ngo=", "\nmod="} {
		if !strings.Contains(out, want) {
			t.Fatalf("version output missing %q:\n%s", want, out)
		}
	}
}
