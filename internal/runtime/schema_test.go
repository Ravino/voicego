package runtime

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestRuntimeFileJSONShape(t *testing.T) {
	rt := &RuntimeFile{
		SchemaVersion:    SchemaVersion,
		PID:              23456,
		Exe:              "/usr/bin/voicegod",
		StartTimeTicks:   123456789,
		BootID:           "7c4e",
		UID:              1000,
		ConfigPath:       "/home/u/.config/voicego/voicego.toml",
		ConfigDigest:     "sha256:abc",
		LoadedDropinDirs: []string{"/home/u/.config/voicego/engines.d"},
		SearchDirs:       []string{"/a", "/b"},
		Generation:       3,
		StartedAt:        time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC),
		UpdatedAt:        time.Date(2026, 12, 22, 12, 0, 5, 0, time.UTC),
		Transport:        Transport{UnixSocket: "/run/user/1000/voicego/voicego.sock"},
		Engines: []EngineRuntime{{
			Name: "espeak-ng", State: "READY", PID: 23457,
			ResolvedPath: "/usr/libexec/voicego/voicego-engine-espeak-ng",
			Load:         "eager", OutputModule: "alsa", Fingerprint: "sha256:def",
		}},
		LastReload: &ReloadRecord{
			Generation:           3,
			RequestedAt:          time.Date(2026, 12, 22, 12, 0, 4, 0, time.UTC),
			FinishedAt:           time.Date(2026, 12, 22, 12, 0, 5, 0, time.UTC),
			Outcome:              OutcomeAcceptedWithWarnings,
			Changed:              []string{TokenEnginesReplaced("rhvoice"), TokenDefaults("engine")},
			Errors:               []Diagnostic{},
			Warnings:             []Diagnostic{{Path: "engines.engine[rhvoice]", Message: "validate=warn: excluded"}},
			RestartRequired:      []string{"server.log_level"},
			RestartRequiredFiles: []string{},
			MTLS:                 MTLSReload{Outcome: MTLSOutcomeUnchanged},
		},
	}
	dir := filepath.Join(t.TempDir(), "run")
	path := RuntimeFilePath(dir)
	if err := WriteRuntimeFile(path, rt); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read runtime file: %v", err)
	}

	// Exact top-level key set and documented order.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("decode top-level: %v", err)
	}
	wantTop := []string{
		"schema_version", "pid", "exe", "start_time_ticks", "boot_id", "uid",
		"config_path", "config_digest", "loaded_dropin_dirs", "search_dirs",
		"generation", "started_at", "updated_at", "transport", "engines", "last_reload",
	}
	if got := sortedMapKeys(top); !slices.Equal(got, sortedCopy(wantTop)) {
		t.Fatalf("top-level keys = %v, want %v", got, wantTop)
	}
	assertKeyOrder(t, raw, wantTop)

	var transport map[string]json.RawMessage
	if err := json.Unmarshal(top["transport"], &transport); err != nil {
		t.Fatalf("decode transport: %v", err)
	}
	if got := sortedMapKeys(transport); !slices.Equal(got, []string{"unix_socket"}) {
		t.Fatalf("transport keys = %v, want [unix_socket]", got)
	}

	var engines []map[string]json.RawMessage
	if err := json.Unmarshal(top["engines"], &engines); err != nil || len(engines) != 1 {
		t.Fatalf("decode engines: %v (len %d)", err, len(engines))
	}
	wantEngine := []string{"name", "state", "pid", "resolved_path", "load", "output_module", "fingerprint"}
	if got := sortedMapKeys(engines[0]); !slices.Equal(got, sortedCopy(wantEngine)) {
		t.Fatalf("engine keys = %v, want %v", got, wantEngine)
	}

	var reload map[string]json.RawMessage
	if err := json.Unmarshal(top["last_reload"], &reload); err != nil {
		t.Fatalf("decode last_reload: %v", err)
	}
	wantReload := []string{
		"generation", "requested_at", "finished_at", "outcome", "changed", "errors",
		"warnings", "restart_required", "restart_required_files", "mtls",
	}
	if got := sortedMapKeys(reload); !slices.Equal(got, sortedCopy(wantReload)) {
		t.Fatalf("last_reload keys = %v, want %v", got, wantReload)
	}
	var mtls map[string]json.RawMessage
	if err := json.Unmarshal(reload["mtls"], &mtls); err != nil {
		t.Fatalf("decode mtls: %v", err)
	}
	if got := sortedMapKeys(mtls); !slices.Equal(got, []string{"outcome"}) {
		t.Fatalf("mtls keys = %v, want [outcome] (error omitted when empty)", got)
	}
	var diag []map[string]json.RawMessage
	if err := json.Unmarshal(reload["warnings"], &diag); err != nil || len(diag) != 1 {
		t.Fatalf("decode warnings: %v (len %d)", err, len(diag))
	}
	if got := sortedMapKeys(diag[0]); !slices.Equal(got, []string{"message", "path"}) {
		t.Fatalf("diagnostic keys = %v, want [message path]", got)
	}

	// Round-trip through ReadVerified preserves values and unknown fields are
	// ignored on decode.
	got, err := ReadVerified(path, os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified: %v", err)
	}
	if !reflect.DeepEqual(got, rt) {
		t.Fatalf("round-trip mismatch:\n got %+v\nwant %+v", got, rt)
	}

	extra := []byte(`{"schema_version":1,"pid":7,"future_field":{"x":1},"engines":[]}`)
	extraPath := filepath.Join(t.TempDir(), "runtime.json")
	if err := os.WriteFile(extraPath, extra, 0o600); err != nil {
		t.Fatalf("write extra: %v", err)
	}
	extraRT, err := ReadVerified(extraPath, os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified unknown fields: %v", err)
	}
	if extraRT.PID != 7 || extraRT.SchemaVersion != 1 {
		t.Fatalf("unknown-field runtime = %+v", extraRT)
	}
}

func TestWriterNormalizesNilSlicesAndSchema(t *testing.T) {
	dir := t.TempDir()
	path := RuntimeFilePath(dir)
	src := &RuntimeFile{LastReload: &ReloadRecord{Generation: 2, Outcome: OutcomeAccepted}}
	if err := WriteRuntimeFile(path, src); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}
	if src.SchemaVersion != 0 || src.LoadedDropinDirs != nil || src.LastReload.Changed != nil {
		t.Fatalf("writer mutated caller struct: %+v", src)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var decoded RuntimeFile
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.SchemaVersion != SchemaVersion {
		t.Fatalf("schema_version = %d, want %d", decoded.SchemaVersion, SchemaVersion)
	}
	for _, field := range []string{
		`"loaded_dropin_dirs": []`,
		`"search_dirs": []`,
		`"engines": []`,
		`"changed": []`,
		`"errors": []`,
		`"warnings": []`,
		`"restart_required": []`,
		`"restart_required_files": []`,
	} {
		if !containsString(raw, field) {
			t.Errorf("JSON missing normalized empty array %q:\n%s", field, raw)
		}
	}
	if err := WriteRuntimeFile(path, &RuntimeFile{SchemaVersion: 2}); err == nil {
		t.Fatalf("WriteRuntimeFile schema 2 succeeded")
	}
}

func TestSchemaHelpers(t *testing.T) {
	if SchemaVersion != 1 || RuntimeFileName != "runtime.json" || RuntimeDirName != "voicego" {
		t.Fatalf("unexpected schema constants: %d %q %q", SchemaVersion, RuntimeFileName, RuntimeDirName)
	}
	for _, tc := range []struct {
		state ReloadState
		want  string
	}{
		{ReloadIdle, "idle"},
		{ReloadValidating, "validating"},
		{ReloadPreparing, "preparing"},
		{ReloadCommitting, "committing"},
		{ReloadState(99), "unknown"},
	} {
		if got := tc.state.String(); got != tc.want {
			t.Errorf("ReloadState(%d).String() = %q, want %q", tc.state, got, tc.want)
		}
	}
	if OutcomeAccepted != "accepted" || OutcomeAcceptedWithWarnings != "accepted_with_warnings" ||
		OutcomeRejected != "rejected" {
		t.Fatalf("outcome constants changed")
	}
	if MTLSOutcomeUnchanged != "unchanged" || MTLSOutcomeReloaded != "reloaded" ||
		MTLSOutcomeFailed != "failed" || MTLSOutcomeDisabled != "disabled" ||
		MTLSOutcomeSkipped != "skipped" {
		t.Fatalf("mTLS outcome constants changed")
	}

	accepted := &ReloadRecord{Outcome: OutcomeAccepted}
	if !accepted.Accepted() || accepted.HasWarnings() || accepted.RestartRequiredOnly() {
		t.Fatalf("accepted helpers = %+v", accepted)
	}
	warned := &ReloadRecord{
		Outcome:         OutcomeAcceptedWithWarnings,
		Warnings:        []Diagnostic{{Path: "p", Message: "m"}},
		RestartRequired: []string{"server.log_level"},
	}
	if !warned.Accepted() || !warned.HasWarnings() || !warned.RestartRequiredOnly() {
		t.Fatalf("warned helpers = %+v", warned)
	}
	warnOutcomeNoList := &ReloadRecord{Outcome: OutcomeAcceptedWithWarnings}
	if !warnOutcomeNoList.HasWarnings() {
		t.Fatalf("accepted_with_warnings must report HasWarnings")
	}
	rejected := &ReloadRecord{
		Outcome:         OutcomeRejected,
		Warnings:        []Diagnostic{{Path: "p"}},
		RestartRequired: []string{"x"},
	}
	if rejected.Accepted() || !rejected.HasWarnings() || rejected.RestartRequiredOnly() {
		t.Fatalf("rejected helpers = %+v", rejected)
	}
	restartOnly := &ReloadRecord{Outcome: OutcomeAccepted, RestartRequiredFiles: []string{"/f"}}
	if !restartOnly.RestartRequiredOnly() {
		t.Fatalf("RestartRequiredOnly for files = false")
	}
	var nilRecord *ReloadRecord
	if nilRecord.Accepted() || nilRecord.HasWarnings() || nilRecord.RestartRequiredOnly() {
		t.Fatalf("nil ReloadRecord helpers must be false")
	}

	for got, want := range map[string]string{
		TokenEnginesAdded("espeak"):              "engines.added:espeak",
		TokenEnginesRemoved("espeak"):            "engines.removed:espeak",
		TokenEnginesReplaced("rhvoice"):          "engines.replaced:rhvoice",
		TokenEnginesKept("espeak"):               "engines.kept:espeak",
		TokenEnginesExcluded("bad"):              "engines.excluded:bad",
		TokenDefaults("engine"):                  "defaults.engine",
		TokenEngines("recovery_cooldown"):        "engines.recovery_cooldown",
		TokenEnginesPluginDir():                  "engines.plugin_dir",
		TokenEnginesDropinAdded("/etc/e.toml"):   "engines.d:+/etc/e.toml",
		TokenEnginesDropinRemoved("/etc/e.toml"): "engines.d:-/etc/e.toml",
		TokenEnginesDropinChanged("/etc/e.toml"): "engines.d:~/etc/e.toml",
	} {
		if got != want {
			t.Errorf("token = %q, want %q", got, want)
		}
	}

	rt := &RuntimeFile{Engines: []EngineRuntime{{Name: "a"}, {Name: "b", PID: 9}}}
	if e, ok := rt.FindEngine("b"); !ok || e.PID != 9 {
		t.Fatalf("FindEngine(b) = %+v %v", e, ok)
	}
	if _, ok := rt.FindEngine("missing"); ok {
		t.Fatalf("FindEngine(missing) found")
	}
	var nilRT *RuntimeFile
	if _, ok := nilRT.FindEngine("x"); ok {
		t.Fatalf("nil FindEngine found")
	}
}

func sortedMapKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	slices.Sort(out)
	return out
}

func assertKeyOrder(t *testing.T, raw []byte, keys []string) {
	t.Helper()
	prev := -1
	for _, key := range keys {
		needle := []byte(`"` + key + `"`)
		idx := indexBytes(raw, needle)
		if idx < 0 {
			t.Fatalf("key %q not found in JSON", key)
		}
		if idx <= prev {
			t.Fatalf("key %q appears out of documented order (offset %d after %d)", key, idx, prev)
		}
		prev = idx
	}
}

func indexBytes(haystack, needle []byte) int {
	return bytes.Index(haystack, needle)
}

func containsString(data []byte, sub string) bool {
	return bytes.Contains(data, []byte(sub))
}
