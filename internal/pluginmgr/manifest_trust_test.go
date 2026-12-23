package pluginmgr

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
	enginehost "voicego/internal/plugin"
	"voicego/internal/pluginmgr/archive"
)

func TestParseManifestRejectsBadInput(t *testing.T) {
	cases := map[string][]byte{
		"empty":      nil,
		"not json":   []byte("{"),
		"trailing":   []byte(`{"schema_version":1} {}`),
		"bad schema": []byte(`{"schema_version":2}`),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseManifest(data); err == nil {
				t.Fatalf("ParseManifest(%s) succeeded, want error", name)
			}
		})
	}
}

func TestValidateManifestValidAndWarnings(t *testing.T) {
	m := testManifest("alpha", "1.2.3")
	if err := ValidateManifest(m, "2.7.0"); err != nil {
		t.Fatalf("ValidateManifest valid: %v", err)
	}
	if ws := ManifestWarnings(m); len(ws) != 0 {
		t.Fatalf("unexpected warnings: %v", ws)
	}
	m.Runtime = &ManifestRuntime{ModelRequirements: json.RawMessage(`{"downloads":"deferred"}`)}
	if ws := ManifestWarnings(m); len(ws) != 1 || !strings.Contains(ws[0], "model_requirements describe") || !strings.Contains(ws[0], "manual model installation remains supported") {
		t.Fatalf("model warning = %v", ws)
	}
	m.ConfigSchema = &enginehost.PluginConfigSchema{Schema: 2}
	if ws := ManifestWarnings(m); len(ws) != 2 || !strings.Contains(ws[0], "config_schema version 2") {
		t.Fatalf("schema warning = %v", ws)
	}
}

func TestValidateManifestRejects(t *testing.T) {
	mutate := map[string]func(*Manifest){
		"bad engine":      func(m *Manifest) { m.Engine = "../x" },
		"bad version":     func(m *Manifest) { m.PluginVersion = "v1" },
		"missing source":  func(m *Manifest) { m.Source = nil },
		"protocol major":  func(m *Manifest) { m.Compatibility.EngineProtocol.Major = 2 },
		"protocol minor":  func(m *Manifest) { m.Compatibility.EngineProtocol.MinMinor = 999 },
		"min voicego":     func(m *Manifest) { m.Compatibility.MinVoicego = "9.0.0" },
		"bad min voicego": func(m *Manifest) { m.Compatibility.MinVoicego = "nope" },
		"missing compat":  func(m *Manifest) { m.Compatibility = nil },
		"bad load":        func(m *Manifest) { m.EngineDefaults.Load = "sometimes" },
		"no files":        func(m *Manifest) { m.Files = map[string]ManifestFile{} },
		"no binary":       func(m *Manifest) { delete(m.Files, "voicego-engine-alpha") },
		"binary not executable": func(m *Manifest) {
			m.Files["voicego-engine-alpha"] = ManifestFile{SHA256: strings.Repeat("a", 64), Size: 3, Mode: "0644"}
		},
		"missing license":  func(m *Manifest) { delete(m.Files, "alpha-LICENSE.txt") },
		"template missing": func(m *Manifest) { m.EngineDefaults.ConfigTemplate = "missing.toml" },
		"template mode": func(m *Manifest) {
			f := m.Files["alpha.toml"]
			f.Mode = "0755"
			m.Files["alpha.toml"] = f
		},
		"path traversal": func(m *Manifest) {
			m.Files["../evil"] = ManifestFile{SHA256: strings.Repeat("a", 64), Size: 1, Mode: "0644"}
		},
		"bad sha": func(m *Manifest) {
			f := m.Files["voicego-engine-alpha"]
			f.SHA256 = "zz"
			m.Files["voicego-engine-alpha"] = f
		},
		"manifest in files": func(m *Manifest) {
			m.Files["plugin.json"] = ManifestFile{SHA256: strings.Repeat("a", 64), Size: 1, Mode: "0644"}
		},
		"duplicate requirement": func(m *Manifest) {
			m.Runtime = &ManifestRuntime{Requirements: []Requirement{
				{ID: "a", Kind: "library", ProvidedBy: []string{"system"}},
				{ID: "a", Kind: "library", ProvidedBy: []string{"system"}},
			}}
		},
		"bad requirement kind": func(m *Manifest) {
			m.Runtime = &ManifestRuntime{Requirements: []Requirement{{ID: "a", Kind: "magic", ProvidedBy: []string{"system"}}}}
		},
		"bundled missing file": func(m *Manifest) {
			m.Runtime = &ManifestRuntime{Requirements: []Requirement{
				{ID: "a", Kind: "data_dir", ProvidedBy: []string{"bundled"}, BundledPath: "data/x"},
			}}
		},
		"bad voices mode":  func(m *Manifest) { m.Voices.Mode = "weird" },
		"bad engine empty": func(m *Manifest) { delete(m.Files, "voicego-engine-alpha"); m.Engine = "" },
	}
	for name, fn := range mutate {
		t.Run(name, func(t *testing.T) {
			m := testManifest("alpha", "1.0.0")
			fn(m)
			if err := ValidateManifest(m, "2.7.0"); err == nil {
				t.Fatalf("ValidateManifest(%s) succeeded", name)
			}
		})
	}
}

func TestSemVer(t *testing.T) {
	order := []string{"1.0.0-alpha.1", "1.0.0-alpha.2", "1.0.0-beta", "1.0.0", "1.0.1", "1.2.0", "2.0.0"}
	for i := 0; i < len(order)-1; i++ {
		a, err := ParseSemVer(order[i])
		if err != nil {
			t.Fatalf("parse %s: %v", order[i], err)
		}
		b, err := ParseSemVer(order[i+1])
		if err != nil {
			t.Fatalf("parse %s: %v", order[i+1], err)
		}
		if CompareSemVer(a, b) >= 0 {
			t.Fatalf("expected %s < %s", order[i], order[i+1])
		}
	}
	if !SameSemVer("1.0.0+build1", "1.0.0") {
		t.Fatal("build metadata should compare equal")
	}
	for _, bad := range []string{"", "1", "1.2", "01.2.3", "1.2.3-", "v1.2.3"} {
		if _, err := ParseSemVer(bad); err == nil {
			t.Fatalf("ParseSemVer(%q) succeeded", bad)
		}
	}
}

func TestSignatureEnvelopeAndKeyRing(t *testing.T) {
	keyID, priv, pub, _ := newTestKey(t)
	data := []byte("hello world")
	sig := Sign(IndexSignatureDomain, data, keyID, priv)
	parsedID, sigBytes, err := ParseSignature(sig)
	if err != nil || parsedID != keyID || len(sigBytes) != ed25519.SignatureSize {
		t.Fatalf("ParseSignature = %q %d %v", parsedID, len(sigBytes), err)
	}
	ring := NewKeyRing()
	if err := ring.Add(keyID, pub); err != nil {
		t.Fatal(err)
	}
	id, err := ring.Verify(IndexSignatureDomain, data, sig)
	if err != nil || id != keyID {
		t.Fatalf("Verify = %q %v", id, err)
	}
	if _, err := ring.Verify(ManifestSignatureDomain, data, sig); err == nil {
		t.Fatal("domain separation failed")
	}
	// Tampered data must fail.
	if _, err := ring.Verify(IndexSignatureDomain, []byte("hello worlD"), sig); err == nil {
		t.Fatal("tampered signature verification succeeded")
	}
	// Bare base64 signature with no key_id is rejected unless a wildcard
	// trust key is configured.
	bare := []byte(base64.StdEncoding.EncodeToString(sigBytes) + "\n")
	if _, err := ring.Verify(IndexSignatureDomain, data, bare); err == nil {
		t.Fatal("bare signature accepted without wildcard key")
	}
	// Unknown key id.
	_, priv2, pub2, _ := newTestKey(t)
	otherSig := Sign(IndexSignatureDomain, data, "other", priv2)
	if _, err := ring.Verify(IndexSignatureDomain, data, otherSig); err == nil {
		t.Fatal("unknown key accepted")
	}
	// Wildcard ring accepts publisher key_id.
	wild, werr := PublisherKeyRing(base64.StdEncoding.EncodeToString(pub2))
	if werr != nil || wild == nil {
		t.Fatalf("PublisherKeyRing: %v", werr)
	}
	if _, err := wild.Verify(IndexSignatureDomain, data, otherSig); err != nil {
		t.Fatalf("wildcard verify: %v", err)
	}
	if _, err := wild.Verify(IndexSignatureDomain, data, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv2, append([]byte(IndexSignatureDomain), data...)))+"\n")); err != nil {
		t.Fatalf("wildcard bare verify: %v", err)
	}
	if _, _, err := ParseSignature([]byte("not json or base64!!")); err == nil {
		t.Fatal("bad signature parsed")
	}
	if _, _, err := ParseSignature(append(sig, []byte("{}")...)); err == nil {
		t.Fatal("trailing signature JSON accepted")
	}
}

func TestTrustKeyFileAndEnvForms(t *testing.T) {
	keyID, _, pub, b64 := newTestKey(t)
	dir := t.TempDir()
	hexKey := hex.EncodeToString(pub)
	pemKey := "-----BEGIN PUBLIC KEY-----\n" + base64.StdEncoding.EncodeToString(pub) + "\n-----END PUBLIC KEY-----\n"
	// PEM body is not raw PKIX; use the hex and base64 forms.
	_ = pemKey
	forms := map[string]string{
		"single": `{"key_id":"k1","public_key":"` + b64 + `"}`,
		"alias":  `{"key_id":"k1","key":"ed25519:` + hexKey + `"}`,
		"keys":   `{"keys":[{"key_id":"k1","public_key":"` + b64 + `"}]}`,
		"array":  `[{"key_id":"k1","public_key":"` + b64 + `"}]`,
	}
	for name, body := range forms {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, name+".json")
			writeTestFile(t, p, []byte(body), 0o600)
			ring, err := LoadTrustKeyFile(p)
			if err != nil {
				t.Fatalf("LoadTrustKeyFile: %v", err)
			}
			if ring.Len() != 1 {
				t.Fatalf("ring length %d", ring.Len())
			}
		})
	}
	// Bad forms.
	if _, err := LoadTrustKeyFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing trust file accepted")
	}
	badPath := filepath.Join(dir, "bad.json")
	writeTestFile(t, badPath, []byte(`{"key_id":"k","public_key":"not-a-key"}`), 0o600)
	if _, err := LoadTrustKeyFile(badPath); err == nil {
		t.Fatal("bad trust file accepted")
	}
	// Env: colon-separated files and inline JSON data.
	envRing, err := TrustKeysFromEnv(func(k string) string {
		if k == "VOICEGO_PLUGIN_TRUST_KEYS" {
			return filepath.Join(dir, "single.json")
		}
		return ""
	})
	if err != nil || envRing.Len() != 1 {
		t.Fatalf("env file ring len=%d err=%v", envRing.Len(), err)
	}
	inlineRing, err := TrustKeysFromEnv(func(k string) string {
		if k == "VOICEGO_PLUGIN_TRUST_KEYS" {
			return `{"keys":[{"key_id":"` + keyID + `","public_key":"` + b64 + `"}]}`
		}
		return ""
	})
	if err != nil || inlineRing.Len() != 1 {
		t.Fatalf("env JSON ring len=%d err=%v", inlineRing.Len(), err)
	}
	indexKeyRing, err := TrustKeysFromEnv(func(k string) string {
		if k == "VOICEGO_PLUGIN_INDEX_KEY" {
			return "k1:" + b64
		}
		return ""
	})
	if err != nil || indexKeyRing.Len() != 1 {
		t.Fatalf("index key ring len=%d err=%v", indexKeyRing.Len(), err)
	}
	plainIndexRing, err := TrustKeysFromEnv(func(k string) string {
		if k == "VOICEGO_PLUGIN_INDEX_KEY" {
			return b64
		}
		return ""
	})
	if err != nil || plainIndexRing.Len() != 1 {
		t.Fatalf("plain index key ring len=%d err=%v", plainIndexRing.Len(), err)
	}
}

func TestLocalTrustRingMergesSources(t *testing.T) {
	e := newTestEnv(t)
	extra := NewKeyRing()
	_, _, pub2, _ := newTestKey(t)
	if err := extra.Add("extra", pub2); err != nil {
		t.Fatal(err)
	}
	ring, err := LocalTrustRing(e.trustKeyPath, extra, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if ring.Len() < 2 {
		t.Fatalf("merged ring len %d", ring.Len())
	}
	// Env key also merges.
	t.Setenv("VOICEGO_PLUGIN_TRUST_KEYS", `{"keys":[{"key_id":"envkey","public_key":"`+e.pubB64+`"}]}`)
	ring, err = LocalTrustRing(e.trustKeyPath, nil, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ring.keys["envkey"]; !ok {
		t.Fatalf("env key not merged: keys=%v", ring.keys)
	}
}

func TestDefaultKeyRingEmptyPlaceholder(t *testing.T) {
	origID, origKey := EmbeddedKeyID, EmbeddedPublicKeyB64
	t.Cleanup(func() { EmbeddedKeyID, EmbeddedPublicKeyB64 = origID, origKey })
	EmbeddedKeyID, EmbeddedPublicKeyB64 = "voicego-project-placeholder", ""
	ring := DefaultKeyRing()
	if ring.Len() != 0 {
		t.Fatalf("embedded placeholder ring len = %d, want 0", ring.Len())
	}
	if EmbeddedPublicKeyB64 != "" {
		t.Fatalf("placeholder embedded key unexpectedly set")
	}
	if _, ok := embeddedProjectKeys()[EmbeddedKeyID]; ok {
		t.Fatalf("placeholder key id should not be present in map")
	}
}

func TestEmbeddedProjectKeyInjection(t *testing.T) {
	_, _, pub, pubB64 := newTestKey(t)
	origID, origKey := EmbeddedKeyID, EmbeddedPublicKeyB64
	t.Cleanup(func() { EmbeddedKeyID, EmbeddedPublicKeyB64 = origID, origKey })

	EmbeddedKeyID, EmbeddedPublicKeyB64 = "voicego-project-test", pubB64
	ring := DefaultKeyRing()
	if ring.Len() != 1 {
		t.Fatalf("injected ring len = %d, want 1", ring.Len())
	}
	got, ok := ring.keys["voicego-project-test"]
	if !ok || !bytes.Equal(got, pub) {
		t.Fatalf("injected key missing or wrong: ok=%v", ok)
	}
	// Invalid injected key fails closed instead of installing a bogus key.
	EmbeddedPublicKeyB64 = "not-a-key"
	if n := DefaultKeyRing().Len(); n != 0 {
		t.Fatalf("invalid injected key ring len = %d, want 0", n)
	}
	// Default catalog resolution without a key is a clear usage error (exit 2).
	EmbeddedPublicKeyB64 = ""
	if DefaultKeyRing().Len() != 0 {
		t.Fatal("empty placeholder produced trust keys")
	}
	opts := IndexOptions{Getenv: func(string) string { return "" }, CacheDir: t.TempDir()}
	_, err := LoadIndex(context.Background(), opts)
	assertExitCode(t, err, configedit.ExitUsage)
	if !strings.Contains(err.Error(), "trust key") || !strings.Contains(err.Error(), "release build") {
		t.Fatalf("missing-key error is not actionable: %v", err)
	}
}

func TestKeyRingAddValidation(t *testing.T) {
	ring := NewKeyRing()
	if err := ring.Add("", make(ed25519.PublicKey, 32)); err == nil {
		t.Fatal("empty key id accepted")
	}
	if err := ring.Add("k", []byte("short")); err == nil {
		t.Fatal("short key accepted")
	}
	_, _, pub, _ := newTestKey(t)
	if err := ring.Add("k", pub); err != nil {
		t.Fatal(err)
	}
	if err := ring.Add("k", append(ed25519.PublicKey(nil), pub...)); err != nil {
		t.Fatalf("re-adding same key id: %v", err)
	}
}

func TestLoadRootStateInvalidRoot(t *testing.T) {
	e := newTestEnv(t)
	bad := filepath.Join(e.parent, "bad-root.toml")
	writeTestFile(t, bad, []byte("[transports.unix\n"), 0o600)
	if _, err := LoadRootState(t.Context(), bad); err == nil {
		t.Fatal("invalid root accepted")
	}
	if _, err := LoadRootState(t.Context(), filepath.Join(e.parent, "missing.toml")); err == nil {
		t.Fatal("missing root accepted")
	}
}

func TestMapArchiveErrorCodes(t *testing.T) {
	if ExitCode(mapArchiveError(errors.New("x"), "test")) == 0 {
		t.Fatal("plain error mapped to exit 0")
	}
	wrapped := fmt.Errorf("outer: %w", archive.ErrInvalid)
	if ExitCode(mapArchiveError(wrapped, "test")) != 3 {
		t.Fatal("archive ErrInvalid not mapped to exit 3")
	}
}
