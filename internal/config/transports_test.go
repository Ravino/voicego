package config

import (
	"os"
	"path/filepath"
	"testing"
)

// writeRootText renders a root TOML body (with the include placeholders
// replaced by real fixture paths) to a file in the test's TempDir and
// returns its path. Used by the transport compat-alias tests which need to
// control the [transports]/[server] sections directly rather than via the
// canned root-minimal template.
func writeRootText(t *testing.T, body string) string {
	t.Helper()
	enginePath := fixture(t, "engine-null.toml")
	outputPath := fixture(t, "output-null.toml")
	body += "\n[[include.speech]]\npath = \"" + enginePath + "\"\n"
	body += "\n[[include.output]]\npath = \"" + outputPath + "\"\n"
	dst := filepath.Join(t.TempDir(), "voicego.toml")
	if err := os.WriteFile(dst, []byte(body), 0o600); err != nil {
		t.Fatalf("write root: %v", err)
	}
	return dst
}

// TestLoad_CompatAlias_LegacySocketOnly: a root with only [server].socket and
// NO [transports.*] must synthesise an enabled transports.unix at that path.
func TestLoad_CompatAlias_LegacySocketOnly(t *testing.T) {
	root := writeRootText(t, `
[server]
socket    = "/tmp/legacy-voicego.sock"
log_level = "info"

[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`)

	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !loaded.Root.Transports.Unix.Enabled {
		t.Fatal("compat-alias did not enable transports.unix")
	}
	if got, want := loaded.Root.Transports.Unix.Path, "/tmp/legacy-voicego.sock"; got != want {
		t.Errorf("transports.unix.path = %q, want %q (from server.socket)", got, want)
	}
	if loaded.Root.Transports.TCP.Enabled {
		t.Error("transports.tcp must stay disabled in compat-alias")
	}
	if loaded.ServerSocketIgnored {
		t.Error("ServerSocketIgnored must be false in compat-alias (socket is the source, not ignored)")
	}
}

// TestLoad_CompatAlias_LegacySocketEnvExpanded confirms env expansion still
// flows into the synthesised transports.unix.path.
func TestLoad_CompatAlias_LegacySocketEnvExpanded(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/4242")
	root := writeRootText(t, `
[server]
socket = "$XDG_RUNTIME_DIR/voicego.sock"

[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := loaded.Root.Transports.Unix.Path, "/run/user/4242/voicego.sock"; got != want {
		t.Errorf("transports.unix.path = %q, want env-expanded %q", got, want)
	}
}

// TestLoad_ExplicitTransports_Authoritative: when [transports.*] is present,
// it is authoritative and a co-present [server].socket is ignored (flagged
// via ServerSocketIgnored so the caller can warn). The compat-alias must NOT
// overwrite the explicit transports.unix.path with server.socket.
func TestLoad_ExplicitTransports_Authoritative(t *testing.T) {
	root := writeRootText(t, `
[server]
socket = "/tmp/legacy-IGNORED.sock"

[transports.unix]
enabled = true
path    = "/tmp/explicit-voicego.sock"

[transports.tcp]
enabled = true
host    = "127.0.0.1"
port    = 6560

[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !loaded.ServerSocketIgnored {
		t.Error("ServerSocketIgnored must be true when [transports.*] present and [server].socket also set")
	}
	if got, want := loaded.Root.Transports.Unix.Path, "/tmp/explicit-voicego.sock"; got != want {
		t.Errorf("transports.unix.path = %q, want explicit %q (server.socket must NOT win)", got, want)
	}
	if !loaded.Root.Transports.Unix.Enabled {
		t.Error("explicit transports.unix should be enabled")
	}
	if !loaded.Root.Transports.TCP.Enabled {
		t.Error("explicit transports.tcp should be enabled")
	}
	if loaded.Root.Transports.TCP.Host != "127.0.0.1" || loaded.Root.Transports.TCP.Port != 6560 {
		t.Errorf("transports.tcp = %q:%d, want 127.0.0.1:6560",
			loaded.Root.Transports.TCP.Host, loaded.Root.Transports.TCP.Port)
	}
}

// TestLoad_ExplicitTransports_NoServerSocket: [transports.*] present without
// any [server].socket must NOT flag ServerSocketIgnored.
func TestLoad_ExplicitTransports_NoServerSocket(t *testing.T) {
	root := writeRootText(t, `
[transports.unix]
enabled = true
path    = "/tmp/explicit-voicego.sock"

[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.ServerSocketIgnored {
		t.Error("ServerSocketIgnored must be false when no [server].socket is set")
	}
}

// TestLoad_ExplicitTransports_DisabledStillCounts: an explicit but
// disabled [transports.unix] section still counts as "transports
// configured", so the compat-alias must NOT re-synthesise from
// server.socket. (Validate then rejects the all-disabled config; that is a
// separate check, exercised in validate_test.go.)
func TestLoad_ExplicitTransports_DisabledStillCounts(t *testing.T) {
	root := writeRootText(t, `
[server]
socket = "/tmp/legacy.sock"

[transports.unix]
enabled = false
path    = "/tmp/explicit.sock"

[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"
`)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Root.Transports.Unix.Enabled {
		t.Error("explicit enabled=false must stay disabled (compat-alias must not re-enable)")
	}
	if got := loaded.Root.Transports.Unix.Path; got != "/tmp/explicit.sock" {
		t.Errorf("transports.unix.path = %q, want explicit /tmp/explicit.sock", got)
	}
	if !loaded.ServerSocketIgnored {
		t.Error("ServerSocketIgnored must be true: transports present + server.socket set")
	}
}
