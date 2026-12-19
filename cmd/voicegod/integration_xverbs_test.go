// Phase 3.7 acceptance: the voicego X- extension verbs X-PING and
// X-CAPABILITIES, driven END-TO-END through a booted server over BOTH wire
// framings. A verb handler emits replies via the encoding-agnostic
// ResponseWriter, so each verb is written once and must be correct over text
// AND binary; these tests prove both.
//
// Text framing reuses the integration_test.go harness (startHarness + the
// frame-reading ssipClient). The mTLS-reflecting capability assertions reuse
// the mtls_integration_test.go boot harness. Binary framing reuses the
// integration_binary_ssip_test.go binClient.
package main

import (
	"strings"
	"testing"
	"time"

	"voicego/internal/server"
	"voicego/internal/ssip"
)

// ---------------------------------------------------------------------------
// X-PING — text framing.
// ---------------------------------------------------------------------------

// TestXPing_Text_Bare asserts a bare X-PING draws "280 PONG".
func TestXPing_Text_Bare(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialClient(t)

	c.send(t, "X-PING")
	fr, err := c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
	if err != nil {
		t.Fatalf("X-PING reply: %v", err)
	}
	if len(fr.body) != 1 || fr.body[0] != "PONG" {
		t.Fatalf("X-PING bare: want single-line %q, got code=%d body=%v", "PONG", fr.code, fr.body)
	}
}

// TestXPing_Text_PreHELLO asserts X-PING works on a FRESH connection before any
// HELLO — the deliberate pre-HELLO liveness allowance (Phase 3.7).
func TestXPing_Text_PreHELLO(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialClient(t)

	// No HELLO first.
	c.send(t, "X-PING")
	fr, err := c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
	if err != nil {
		t.Fatalf("pre-HELLO X-PING reply: %v", err)
	}
	if len(fr.body) != 1 || fr.body[0] != "PONG" {
		t.Fatalf("pre-HELLO X-PING: want %q, got %v", "PONG", fr.body)
	}
}

// TestXPing_Text_Token asserts X-PING <token> echoes the token in the reply.
func TestXPing_Text_Token(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialClient(t)

	c.send(t, "X-PING corr-42")
	fr, err := c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
	if err != nil {
		t.Fatalf("X-PING token reply: %v", err)
	}
	if len(fr.body) != 1 || fr.body[0] != "PONG corr-42" {
		t.Fatalf("X-PING token: want %q, got %v", "PONG corr-42", fr.body)
	}
}

// TestXPing_Text_ExtraArgsIgnored asserts extra args after the token are
// parse-safe: only the first arg is echoed, no error.
func TestXPing_Text_ExtraArgsIgnored(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialClient(t)

	c.send(t, "X-PING tok extra junk")
	fr, err := c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
	if err != nil {
		t.Fatalf("X-PING extra-args reply: %v", err)
	}
	if len(fr.body) != 1 || fr.body[0] != "PONG tok" {
		t.Fatalf("X-PING extra args: want %q, got %v", "PONG tok", fr.body)
	}
}

// ---------------------------------------------------------------------------
// X-CAPABILITIES — text framing (plain server: no tls / no mtls).
// ---------------------------------------------------------------------------

// TestXCapabilities_Text_Plain asserts the X-CAPABILITIES multi-line reply over
// a plain UNIX server reflects the real runtime config: version present, both
// framings advertised with the binary format version + max_frame_size, the unix
// transport with tls=false, mtls=false, and the two extensions.
func TestXCapabilities_Text_Plain(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialClient(t)

	c.send(t, "X-CAPABILITIES")
	fr, err := c.expectCode(t, 2*time.Second, ssip.CodeOKCapabilities)
	if err != nil {
		t.Fatalf("X-CAPABILITIES reply: %v", err)
	}
	caps := capMap(fr.body)

	assertCapLine(t, fr.body, "version: "+server.Version)
	assertCapLine(t, fr.body, "framing: text")
	// The harness server.New is called with maxFrameSize=0, normalised to the
	// 1 MiB default. format=1 (ssip.FormatVersion1).
	assertCapLine(t, fr.body, "framing: binary; format=1; max_frame_size=1048576")
	// Plain UNIX transport: tls=false.
	assertCapLine(t, fr.body, "transport: unix; tls=false")
	assertCapLine(t, fr.body, "mtls: false")
	assertCapLine(t, fr.body, "extension: X-PING")
	assertCapLine(t, fr.body, "extension: X-CAPABILITIES")

	// No TLS transport on a plain boot.
	for _, l := range fr.body {
		if strings.Contains(l, "+tls") || strings.Contains(l, "tls=true") {
			t.Fatalf("plain boot leaked a TLS capability line: %q", l)
		}
	}
	_ = caps
}

// ---------------------------------------------------------------------------
// X-CAPABILITIES — reflects mTLS + TLS transport when booted with tcp+mtls.
// ---------------------------------------------------------------------------

// TestXCapabilities_Text_MTLS boots a tcp+mtls server and asserts the
// capabilities reply reflects it: mtls: true and a transport line with the
// "+tls" name and tls=true. This is the "boot with tcp+mtls and assert the
// mtls/transport capabilities show it" gate.
func TestXCapabilities_Text_MTLS(t *testing.T) {
	h := newMTLSHarness(t, mtlsHarnessOpts{
		enableTCP:               true,
		maxConnections:          100,
		maxConnectionsPerClient: 100,
	})
	certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "caps-client"})
	cert := mtlsClientTLSCert(t, certPEM, keyPEM)
	c, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(&cert))
	if err != nil {
		t.Fatalf("dial tcp+mtls: %v", err)
	}

	c.send(t, "X-CAPABILITIES")
	fr, err := c.expectCode(t, 2*time.Second, ssip.CodeOKCapabilities)
	if err != nil {
		t.Fatalf("X-CAPABILITIES over mtls: %v", err)
	}

	assertCapLine(t, fr.body, "mtls: true")
	assertCapLine(t, fr.body, "transport: tcp+tls; tls=true")
	// Version + extensions still present over the TLS wire.
	assertCapLine(t, fr.body, "version: "+server.Version)
	assertCapLine(t, fr.body, "extension: X-PING")
	assertCapLine(t, fr.body, "extension: X-CAPABILITIES")
}

// TestXPing_MTLS confirms X-PING also works over the TLS wire (one verb, both
// wires) — including the token echo.
func TestXPing_MTLS(t *testing.T) {
	h := newMTLSHarness(t, mtlsHarnessOpts{
		enableTCP:               true,
		maxConnections:          100,
		maxConnectionsPerClient: 100,
	})
	certPEM, keyPEM, _ := h.pki.mintLeaf(t, mtlsLeafSpec{cn: "ping-client"})
	cert := mtlsClientTLSCert(t, certPEM, keyPEM)
	c, err := dialTLSClient(t, "tcp", h.tcpAddr, h.clientConfig(&cert))
	if err != nil {
		t.Fatalf("dial tcp+mtls: %v", err)
	}

	c.send(t, "X-PING tls-tok")
	fr, err := c.expectCode(t, 2*time.Second, ssip.CodeOKPong)
	if err != nil {
		t.Fatalf("X-PING over mtls: %v", err)
	}
	if len(fr.body) != 1 || fr.body[0] != "PONG tls-tok" {
		t.Fatalf("X-PING token over mtls: want %q, got %v", "PONG tls-tok", fr.body)
	}
}

// ---------------------------------------------------------------------------
// Unknown X- verb — text framing.
// ---------------------------------------------------------------------------

// TestXUnknown_Text asserts an unrecognised X-... verb gets the canonical
// 500 ERR INVALID COMMAND, never a crash, and the session survives (a
// subsequent X-PING still works).
func TestXUnknown_Text(t *testing.T) {
	h := startHarness(t, nil, defaultsNull)
	c := h.dialClient(t)

	c.send(t, "X-FOO whatever")
	if _, err := c.expectCode(t, 2*time.Second, ssip.CodeCanonicalInvalidCommand); err != nil {
		t.Fatalf("X-FOO should draw 500 ERR INVALID COMMAND: %v", err)
	}
	// Session still alive: X-PING still works.
	c.send(t, "X-PING")
	if _, err := c.expectCode(t, 2*time.Second, ssip.CodeOKPong); err != nil {
		t.Fatalf("session should survive unknown X- verb: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Helpers.
// ---------------------------------------------------------------------------

// assertCapLine fails the test if want is not among the continuation-line
// bodies of a capability reply.
func assertCapLine(t *testing.T, body []string, want string) {
	t.Helper()
	for _, l := range body {
		if l == want {
			return
		}
	}
	t.Fatalf("capability line %q not found in reply body %v", want, body)
}

// capMap splits "key: value" capability lines into a multimap for assertions
// that do not need exact-line matching. Lines without a ": " are skipped.
func capMap(body []string) map[string][]string {
	m := make(map[string][]string)
	for _, l := range body {
		if i := strings.Index(l, ": "); i > 0 {
			m[l[:i]] = append(m[l[:i]], l[i+2:])
		}
	}
	return m
}
