package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// hasField reports whether errs contains a FieldError at path.
func hasField(errs *ConfigError, path string) bool {
	for _, f := range errs.Fields {
		if f.Path == path {
			return true
		}
	}
	return false
}

func TestValidateMTLS_DisabledIgnored(t *testing.T) {
	// No transport opts into mTLS → [mtls] is ignored entirely, even if empty.
	root := Root{
		Transports: TransportsSection{
			Unix: UnixTransportSection{Enabled: true, Path: "/tmp/x.sock"},
		},
	}
	errs := &ConfigError{}
	validateMTLS(root, errs)
	if len(errs.Fields) != 0 {
		t.Fatalf("mtls disabled should produce no errors, got %+v", errs.Fields)
	}
}

func TestValidateMTLS_EnabledRequiresCertKeyCA(t *testing.T) {
	root := Root{
		Transports: TransportsSection{
			TCP: TCPTransportSection{Enabled: true, Host: "127.0.0.1", Port: 6560, MTLSEnabled: true},
		},
		MTLS: MTLSSection{MinTLSVersion: "1.3"}, // cert/key/ca all empty
	}
	errs := &ConfigError{}
	validateMTLS(root, errs)
	for _, want := range []string{"mtls.server_cert", "mtls.server_key", "mtls.ca_path"} {
		if !hasField(errs, want) {
			t.Errorf("expected field error %q, got %+v", want, errs.Fields)
		}
	}
}

func TestValidateMTLS_EnabledUnixAlsoTriggers(t *testing.T) {
	root := Root{
		Transports: TransportsSection{
			Unix: UnixTransportSection{Enabled: true, Path: "/tmp/x.sock", MTLSEnabled: true},
		},
		MTLS: MTLSSection{MinTLSVersion: "1.3"},
	}
	errs := &ConfigError{}
	validateMTLS(root, errs)
	if !hasField(errs, "mtls.server_cert") {
		t.Errorf("unix mtls_enabled should require mtls.server_cert, got %+v", errs.Fields)
	}
}

func TestValidateMTLS_AllPresentNoError(t *testing.T) {
	root := Root{
		Transports: TransportsSection{
			TCP: TCPTransportSection{Enabled: true, Host: "127.0.0.1", Port: 6560, MTLSEnabled: true},
		},
		MTLS: MTLSSection{
			ServerCert: "/c", ServerKey: "/k", CAPath: "/ca", MinTLSVersion: "1.3",
		},
	}
	errs := &ConfigError{}
	validateMTLS(root, errs)
	if len(errs.Fields) != 0 {
		t.Fatalf("all-present mtls should be clean, got %+v", errs.Fields)
	}
}

func TestValidateMTLS_RejectsBelowTLS13(t *testing.T) {
	for _, v := range []string{"1.2", "1.0", "tls1.2", "1.1"} {
		root := Root{
			Transports: TransportsSection{
				TCP: TCPTransportSection{Enabled: true, Host: "127.0.0.1", Port: 6560, MTLSEnabled: true},
			},
			MTLS: MTLSSection{ServerCert: "/c", ServerKey: "/k", CAPath: "/ca", MinTLSVersion: v},
		}
		errs := &ConfigError{}
		validateMTLS(root, errs)
		if !hasField(errs, "mtls.min_tls_version") {
			t.Errorf("min_tls_version=%q should be rejected, got %+v", v, errs.Fields)
		}
	}
}

func TestValidateMTLS_DisabledTransportDoesNotTrigger(t *testing.T) {
	// mtls_enabled is true but the transport itself is disabled → no mTLS.
	root := Root{
		Transports: TransportsSection{
			Unix: UnixTransportSection{Enabled: true, Path: "/tmp/x.sock"},
			TCP:  TCPTransportSection{Enabled: false, MTLSEnabled: true},
		},
	}
	errs := &ConfigError{}
	validateMTLS(root, errs)
	if len(errs.Fields) != 0 {
		t.Fatalf("mtls_enabled on a DISABLED transport should not trigger, got %+v", errs.Fields)
	}
}

// TestLoad_MTLSDefaults exercises the Load-time parsing + defaulting of the
// [mtls] block: interval default 5m, min_tls_version default "1.3",
// auto_reload_on_change default true (and an explicit false honoured), and
// env-expansion of the paths.
func TestLoad_MTLSDefaults(t *testing.T) {
	t.Setenv("MTLS_TEST_DIR", "/etc/voicego/tls")

	t.Run("defaults applied when unset", func(t *testing.T) {
		dir := t.TempDir()
		root := writeRootMTLS(t, dir, `
[server]
socket = "/tmp/v.sock"
[transports.unix]
enabled = true
path = "/tmp/v.sock"
mtls_enabled = true
[mtls]
server_cert = "$MTLS_TEST_DIR/server.crt"
server_key = "$MTLS_TEST_DIR/server.key"
ca_path = "$MTLS_TEST_DIR/ca.crt"
[defaults]
engine = "null"
output_module = "null"
`)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		m := loaded.Root.MTLS
		if m.RevokedCheckIntervalDur != 5*time.Minute {
			t.Errorf("revoked_check_interval default = %v, want 5m", m.RevokedCheckIntervalDur)
		}
		if m.MinTLSVersion != "1.3" {
			t.Errorf("min_tls_version default = %q, want 1.3", m.MinTLSVersion)
		}
		if !m.AutoReloadOnChange {
			t.Errorf("auto_reload_on_change default = false, want true")
		}
		if m.ServerCert != "/etc/voicego/tls/server.crt" {
			t.Errorf("server_cert env-expansion = %q", m.ServerCert)
		}
		if m.CAPath != "/etc/voicego/tls/ca.crt" {
			t.Errorf("ca_path env-expansion = %q", m.CAPath)
		}
	})

	t.Run("explicit values honoured", func(t *testing.T) {
		dir := t.TempDir()
		root := writeRootMTLS(t, dir, `
[transports.unix]
enabled = true
path = "/tmp/v.sock"
[mtls]
server_cert = "/c"
server_key = "/k"
ca_path = "/ca"
revoked_serials_path = "/r"
revoked_check_interval = "30s"
auto_reload_on_change = false
[defaults]
engine = "null"
output_module = "null"
`)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		m := loaded.Root.MTLS
		if m.RevokedCheckIntervalDur != 30*time.Second {
			t.Errorf("revoked_check_interval = %v, want 30s", m.RevokedCheckIntervalDur)
		}
		if m.AutoReloadOnChange {
			t.Errorf("explicit auto_reload_on_change=false not honoured")
		}
		if !m.AutoReloadOnChangeSet {
			t.Errorf("AutoReloadOnChangeSet should be true when present in TOML")
		}
	})

	t.Run("bad interval fails Load", func(t *testing.T) {
		dir := t.TempDir()
		root := writeRootMTLS(t, dir, `
[transports.unix]
enabled = true
path = "/tmp/v.sock"
[mtls]
revoked_check_interval = "not-a-duration"
[defaults]
engine = "null"
output_module = "null"
`)
		if _, err := Load(t.Context(), root); err == nil {
			t.Fatal("Load with bad revoked_check_interval should fail")
		}
	})
}

// writeRootMTLS writes a root config file under dir and returns its path.
func writeRootMTLS(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "voicego.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write root config: %v", err)
	}
	return p
}
