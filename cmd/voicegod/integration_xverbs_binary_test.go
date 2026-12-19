// Phase 3.7 acceptance: the X-PING and X-CAPABILITIES extension verbs over the
// BINARY wire framing. Reuses the integration_binary_ssip_test.go binClient
// (magic prefix + length-framed verbs). The handlers are written once against
// the encoding-agnostic ResponseWriter, so these assert binary framing yields
// the SAME reply codes + message shape as the text path.
package main

import (
	"strings"
	"testing"
	"time"

	"voicego/internal/ssip"
)

// frameLines returns the SSIP lines (CRLF-split, empty trailing dropped) carried
// in one binary reply frame payload. The payload is the exact bytes the text
// Writer produces: "CCC-..." continuation lines then "CCC ..." terminator.
func frameLines(frame []byte) []string {
	raw := strings.Split(string(frame), "\r\n")
	out := raw[:0]
	for _, l := range raw {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// frameContinuationBodies returns the bodies of the "CCC-<body>" continuation
// lines in a frame (the terminator "CCC <final>" line is excluded), for the
// given code.
func frameContinuationBodies(frame []byte, code int) []string {
	prefix := itoaCode(code) + "-"
	var out []string
	for _, l := range frameLines(frame) {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l[len(prefix):])
		}
	}
	return out
}

// frameTerminatorBody returns the body after "CCC " on the frame's terminator
// line, or "" if absent.
func frameTerminatorBody(frame []byte, code int) string {
	prefix := itoaCode(code) + " "
	for _, l := range frameLines(frame) {
		if strings.HasPrefix(l, prefix) {
			return l[len(prefix):]
		}
	}
	return ""
}

func itoaCode(code int) string {
	// Codes are always 3 digits in this protocol.
	return string([]byte{byte('0' + code/100), byte('0' + (code/10)%10), byte('0' + code%10)})
}

// TestXPing_Binary_Bare asserts a bare X-PING over binary framing yields the
// single-line "280 PONG" frame.
func TestXPing_Binary_Bare(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialBinClient(t)

	c.command(t, "X-PING")
	frame := c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
	if body := frameTerminatorBody(frame, ssip.CodeOKPong); body != "PONG" {
		t.Fatalf("binary X-PING bare: terminator body = %q, want %q (frame=%q)", body, "PONG", frame)
	}
}

// TestXPing_Binary_Token asserts X-PING <token> echoes the token over binary.
func TestXPing_Binary_Token(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialBinClient(t)

	c.command(t, "X-PING bin-99")
	frame := c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
	if body := frameTerminatorBody(frame, ssip.CodeOKPong); body != "PONG bin-99" {
		t.Fatalf("binary X-PING token: terminator body = %q, want %q", body, "PONG bin-99")
	}
}

// TestXCapabilities_Binary asserts the X-CAPABILITIES multi-line reply survives
// binary framing: the continuation lines carry the capability key/value lines
// and the terminator carries the 281 code with "OK CAPABILITIES".
func TestXCapabilities_Binary(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialBinClient(t)

	c.command(t, "X-CAPABILITIES")
	frame := c.expectCode(t, 2*time.Second, ssip.CodeOKCapabilities)

	if term := frameTerminatorBody(frame, ssip.CodeOKCapabilities); term != "OK CAPABILITIES" {
		t.Fatalf("binary X-CAPABILITIES terminator = %q, want %q", term, "OK CAPABILITIES")
	}
	bodies := frameContinuationBodies(frame, ssip.CodeOKCapabilities)
	want := []string{
		"framing: text",
		"framing: binary; format=1; max_frame_size=1048576",
		"transport: unix; tls=false",
		"mtls: false",
		"extension: X-PING",
		"extension: X-CAPABILITIES",
	}
	for _, w := range want {
		if !containsStr(bodies, w) {
			t.Fatalf("binary X-CAPABILITIES missing line %q in %v", w, bodies)
		}
	}
	// version: present (value is server.Version; assert the key shape only here).
	hasVersion := false
	for _, b := range bodies {
		if strings.HasPrefix(b, "version: ") {
			hasVersion = true
		}
	}
	if !hasVersion {
		t.Fatalf("binary X-CAPABILITIES missing version line in %v", bodies)
	}
}

// TestXUnknown_Binary asserts an unknown X-... verb over binary draws the
// canonical 500, and the session survives (a follow-up X-PING still works).
func TestXUnknown_Binary(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialBinClient(t)

	c.command(t, "X-NOPE arg")
	_ = c.expectCode(t, 2*time.Second, ssip.CodeCanonicalInvalidCommand)

	c.command(t, "X-PING")
	_ = c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
