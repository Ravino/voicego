package configedit

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/config"
	"voicego/internal/lint"
	"voicego/internal/tomlspan"
)

func TestPlanAndApplyRootSetPreservesTextAndMode(t *testing.T) {
	f := newTestFixture(t)
	before := testRead(t, f.rootPath)

	cs := f.plan(Edit{Selector: "server.log_level", Op: OpSet, Value: "debug"})
	if !cs.RestartRequired {
		t.Error("server.log_level should require restart")
	}
	if len(cs.Files) != 1 {
		t.Fatalf("files = %+v, want 1", cs.Files)
	}
	fc := cs.Files[0]
	if fc.LogicalPath != f.rootPath || fc.ResolvedPath != f.rootPath {
		t.Errorf("paths = %q / %q", fc.LogicalPath, fc.ResolvedPath)
	}
	if !fc.Existed || fc.Mode != 0o600 || fc.WriteMode != 0o600 || fc.Delete {
		t.Errorf("mode/pre state = %+v", fc)
	}
	if !bytes.Equal(fc.Before, before) {
		t.Error("Before != original file bytes")
	}
	after := string(fc.After)
	if !strings.Contains(after, "# voicego test config\n") || !strings.Contains(after, "# keep this comment\n") {
		t.Errorf("comments not preserved:\n%s", after)
	}
	if !strings.Contains(after, "log_level = \"debug\"\n") {
		t.Errorf("new value missing:\n%s", after)
	}
	if strings.Count(after, "log_level") != 1 {
		t.Errorf("log_level line duplicated:\n%s", after)
	}
	// Untouched lines keep their exact bytes.
	oldLines := strings.Split(string(before), "\n")
	newLines := strings.Split(after, "\n")
	if len(oldLines) != len(newLines) {
		t.Fatalf("line count changed %d -> %d", len(oldLines), len(newLines))
	}
	for i := range oldLines {
		if strings.HasPrefix(oldLines[i], "log_level") {
			continue
		}
		if oldLines[i] != newLines[i] {
			t.Errorf("line %d changed: %q -> %q", i, oldLines[i], newLines[i])
		}
	}
	if got := testRead(t, f.rootPath); !bytes.Equal(got, before) {
		t.Error("Plan modified the file on disk")
	}
	if fc.PreSHA256 != tomlspan.SHA256Hex(before) || fc.PostSHA256 != tomlspan.SHA256Hex(fc.After) {
		t.Error("hashes do not match before/after")
	}
	// Round-trip semantics are already proven by Plan; verify by reparsing.
	if _, err := tomlspan.DecodeMap(fc.After); err != nil {
		t.Fatalf("planned bytes do not parse: %v", err)
	}

	id, err := f.svc.Apply(context.Background(), cs, ApplyOptions{Command: "ctl set server.log_level debug"})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if id == "" || id != cs.ID {
		t.Errorf("backup id = %q, want %q", id, cs.ID)
	}
	if got := testRead(t, f.rootPath); !bytes.Equal(got, fc.After) {
		t.Error("applied file differs from planned After")
	}
	if got := fileMode(t, f.rootPath); got != 0o600 {
		t.Errorf("mode after apply = %04o, want 0600", got)
	}
	// Backup and manifest exist with safe permissions.
	backupDir := filepath.Join(f.paths.BackupsCTLDir(), cs.ID)
	if fi, err := os.Lstat(backupDir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("backup dir: fi=%v err=%v", fi, err)
	}
	if got := fileMode(t, filepath.Join(backupDir, "manifest.json")); got != 0o600 {
		t.Errorf("manifest mode = %04o", got)
	}
	if got := fileMode(t, filepath.Join(backupDir, "files", "0")); got != 0o600 {
		t.Errorf("backup preimage mode = %04o", got)
	}
	if got := testRead(t, filepath.Join(backupDir, "files", "0")); !bytes.Equal(got, before) {
		t.Error("backup preimage differs from original bytes")
	}
	if exists(f.paths.CTLJournal()) {
		t.Error("journal left behind after successful apply")
	}
	// Backup is listed and decodes.
	backups, err := f.svc.Backups()
	if err != nil || len(backups) != 1 {
		t.Fatalf("Backups: %+v, %v", backups, err)
	}
	if backups[0].ID != id || backups[0].Command != "ctl set server.log_level debug" {
		t.Errorf("backup info = %+v", backups[0])
	}
	// Effective config reflects new value.
	loaded, err := f.svc.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Root.Server.LogLevel != "debug" {
		t.Errorf("loaded log_level = %q", loaded.Root.Server.LogLevel)
	}
}

func TestRootUnsetAndLiveRestartClassification(t *testing.T) {
	f := newTestFixture(t)
	// Live key: no restart.
	cs := f.plan(Edit{Selector: "defaults.voice", Value: "ru"})
	if cs.RestartRequired {
		t.Error("defaults.voice is live; RestartRequired unexpectedly true")
	}
	if !strings.Contains(string(cs.Files[0].After), "voice = \"ru\"") {
		t.Errorf("new key not inserted:\n%s", cs.Files[0].After)
	}
	// Restart key.
	cs = f.plan(Edit{Selector: "server.log_rotate_keep", Value: 3})
	if !cs.RestartRequired {
		t.Error("server.log_rotate_keep should require restart")
	}
	// Unset removes only the key line and keeps the surrounding comment.
	cs = f.plan(Edit{Selector: "server.log_level", Op: OpUnset})
	if !cs.RestartRequired {
		t.Error("unset of restart key should require restart")
	}
	after := string(cs.Files[0].After)
	if strings.Contains(after, "log_level") {
		t.Errorf("unset left log_level:\n%s", after)
	}
	if !strings.Contains(after, "# keep this comment") {
		t.Errorf("unset removed comment:\n%s", after)
	}
	if !strings.Contains(after, "[server]\n") {
		t.Errorf("explicit [server] table should remain:\n%s", after)
	}
}

func TestPlanRootRejectsBadSelectorsAndValues(t *testing.T) {
	f := newTestFixture(t)
	cases := []struct {
		name  string
		edit  Edit
		code  int
		subst string
	}{
		{"empty selector", Edit{Op: OpSet, Value: "x"}, ExitUsage, "requires a selector"},
		{"unknown op", Edit{Op: Op("frobnicate"), Selector: "server.log_level"}, ExitUsage, "unknown edit op"},
		{"empty edits", Edit{}, ExitUsage, ""},
		{"unknown key", Edit{Selector: "server.nope", Value: 1}, ExitValidation, "unknown or unsupported selector"},
		{"bad selector", Edit{Selector: "server..log_level", Value: "debug"}, ExitValidation, ""},
		{"read-only live", Edit{Selector: "live.something", Value: 1}, ExitValidation, "read-only live data"},
		{"read-only voices", Edit{Selector: "voices", Value: 1}, ExitValidation, "read-only"},
		{"read-only status", Edit{Selector: "status", Value: 1}, ExitValidation, "read-only"},
		{"raw include.output", Edit{Selector: "include.output.path", Value: "/x"}, ExitValidation, "endpoint verbs"},
		{"raw include.speech", Edit{Selector: "include.speech.path", Value: "/x"}, ExitValidation, "include/endpoint operations"},
		{"engine table selector", Edit{Selector: "engines.engine", Value: 1}, ExitValidation, "does not name a configured"},
		{"wrong type", Edit{Selector: "server.queue_size", Value: "not-a-number"}, ExitValidation, ""},
		{"below min", Edit{Selector: "server.queue_size", Value: -1}, ExitValidation, "below minimum"},
		{"above max", Edit{Selector: "server.queue_size", Value: 100000}, ExitValidation, "above maximum"},
		{"bad enum", Edit{Selector: "server.log_level", Value: "loud"}, ExitValidation, "not in enum"},
		{"bad duration", Edit{Selector: "engines.recovery_cooldown", Value: "forever"}, ExitValidation, ""},
		{"unset missing", Edit{Selector: "defaults.language", Op: OpUnset}, ExitValidation, "key is not set"},
		{"nil value", Edit{Selector: "defaults.voice", Op: OpSet}, ExitValidation, "value is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			edits := []Edit{tc.edit}
			if tc.name == "empty edits" {
				edits = nil
			}
			_, err := f.svc.Plan(context.Background(), edits)
			if err == nil {
				t.Fatalf("expected error")
			}
			if got := ExitCode(err); got != tc.code {
				t.Fatalf("exit code = %d, want %d (err=%v)", got, tc.code, err)
			}
			if tc.subst != "" {
				wantErrContains(t, err, tc.subst)
			}
		})
	}
}

func TestPlanRejectsQuotedKeyThatConflictsWithSchema(t *testing.T) {
	f := newTestFixture(t)
	// A quoted segment still addresses the same schema key and is accepted.
	cs := f.plan(Edit{Selector: `server."log_level"`, Value: "warn"})
	if !strings.Contains(string(cs.Files[0].After), `log_level = "warn"`) {
		t.Errorf("quoted selector set failed:\n%s", cs.Files[0].After)
	}
	// Case is significant: enum values are checked exactly.
	_, err := f.svc.Plan(context.Background(), []Edit{{Selector: "server.log_level", Value: "DEBUG"}})
	wantExit(t, err, ExitValidation)
}

func TestPlanRootDurationAndListTyping(t *testing.T) {
	f := newTestFixture(t)
	cs := f.plan(
		Edit{Selector: "engines.recovery_cooldown", Value: "30s"},
		Edit{Selector: "engines.recovery_max_attempts", Value: int64(5)},
		Edit{Selector: "transports.tcp.plain_allowed_subnets", Value: "10.0.0.0/8, 127.0.0.0/8"},
	)
	after := string(cs.Files[0].After)
	for _, want := range []string{
		`recovery_cooldown = "30s"`,
		`recovery_max_attempts = 5`,
		`plain_allowed_subnets = ["10.0.0.0/8", "127.0.0.0/8"]`,
	} {
		if !strings.Contains(after, want) {
			t.Errorf("missing %q in:\n%s", want, after)
		}
	}
	// Round-trip proof is enforced in commitDoc; verify resulting loaded schema.
	if _, err := tomlspan.DecodeMap([]byte(after)); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// A raw string value for an integer key is coerced if parseable.
	cs = f.plan(Edit{Selector: "server.log_rotate_mb", Value: "25"})
	if !strings.Contains(string(cs.Files[0].After), "log_rotate_mb = 25") {
		t.Errorf("string integer coercion missing:\n%s", cs.Files[0].After)
	}
}

func TestPlanMultipleEditsSameFileMerge(t *testing.T) {
	f := newTestFixture(t)
	cs := f.plan(
		Edit{Selector: "server.log_level", Value: "warn"},
		Edit{Selector: "server.log_format", Value: "json"},
		Edit{Selector: "defaults.language", Value: "en"},
	)
	if len(cs.Files) != 1 {
		t.Fatalf("files = %d, want 1 merged change", len(cs.Files))
	}
	after := string(cs.Files[0].After)
	for _, want := range []string{`log_level = "warn"`, `log_format = "json"`, `language = "en"`} {
		if !strings.Contains(after, want) {
			t.Errorf("missing %q:\n%s", want, after)
		}
	}
	if len(cs.Summary) != 3 {
		t.Errorf("summary = %v, want 3 entries", cs.Summary)
	}
}

func TestPlanSetRoundTripSemanticDriftRejected(t *testing.T) {
	f := newTestFixture(t)
	// Plant duplicate/incompatible key in an existing table; Plan must not
	// silently produce a semantically different document.
	bad := "[server]\nlog_level = \"info\"\nlog_level = \"warn\"\n"
	testWrite(t, f.rootPath, []byte(bad), 0o600)
	_, err := f.svc.Plan(context.Background(), []Edit{{Selector: "server.log_format", Value: "json"}})
	if err == nil {
		t.Fatal("expected parse/round-trip failure for duplicate keys")
	}
	// Ensure failure did not touch the file.
	if got := string(testRead(t, f.rootPath)); got != bad {
		t.Error("Plan altered bad root")
	}
}

func TestSeedAndReplaceFile(t *testing.T) {
	f := newTestFixture(t)
	newPath := filepath.Join(f.base, "seed", "fresh.toml")
	rootBefore := testRead(t, f.rootPath)
	// Seed a new file; Plan only, no write.
	cs := f.plan(Edit{Op: OpSeedFile, Path: newPath, Content: []byte("a = 1\n")})
	fc := findChange(cs, newPath)
	if fc == nil || !fc.AfterExists || fc.Existed || fc.Delete {
		t.Fatalf("seed change = %+v", cs.Files)
	}
	if fc.Mode != 0o600 || fc.WriteMode != 0o600 || string(fc.After) != "a = 1\n" {
		t.Errorf("seed metadata = %+v", fc)
	}
	if exists(newPath) {
		t.Error("Plan created seeded file")
	}
	// Existing target requires Force.
	testWrite(t, newPath, []byte("old = true\n"), 0o600)
	_, err := f.svc.Plan(context.Background(), []Edit{{Op: OpSeedFile, Path: newPath, Content: []byte("a = 1\n")}})
	wantExit(t, err, ExitConflict)
	cs = f.plan(Edit{Op: OpSeedFile, Path: newPath, Content: []byte("b = 2\n"), Force: true})
	if string(cs.Files[0].After) != "b = 2\n" || string(cs.Files[0].Before) != "old = true\n" {
		t.Errorf("force seed change = %+v", cs.Files[0])
	}
	// Seed from engine template selector.
	f.setEngineResolvers(map[string]EngineMetadata{
		"alpha": {Found: true, HasTemplate: true, Template: []byte("voice = \"en\"\n")},
	})
	cs = f.plan(Edit{Op: OpSeedFile, Path: filepath.Join(f.base, "seed", "tpl.toml"), Selector: "engine.alpha"})
	if string(cs.Files[0].After) != "voice = \"en\"\n" {
		t.Errorf("template seed = %q", cs.Files[0].After)
	}
	// Bad TOML rejected.
	_, err = f.svc.Plan(context.Background(), []Edit{{Op: OpSeedFile, Path: filepath.Join(f.base, "seed", "bad.toml"), Content: []byte("[")}})
	wantExit(t, err, ExitValidation)
	// Missing path usage error and template issues.
	_, err = f.svc.Plan(context.Background(), []Edit{{Op: OpSeedFile, Content: []byte("a=1\n")}})
	wantExit(t, err, ExitUsage)
	_, err = f.svc.Plan(context.Background(), []Edit{{Op: OpSeedFile, Path: filepath.Join(f.base, "seed", "x.toml"), Selector: "engine.unknown"}})
	wantExit(t, err, ExitValidation)
	_, err = f.svc.Plan(context.Background(), []Edit{{Op: OpSeedFile, Path: filepath.Join(f.base, "seed", "x.toml"), Selector: "server.log_level"}})
	wantExit(t, err, ExitValidation)

	// Replace root marks restart required and validates TOML.
	cs = f.plan(Edit{Op: OpReplaceFile, Path: f.rootPath, Content: []byte(strings.Replace(f.rootText, `"info"`, `"warn"`, 1))})
	if !cs.RestartRequired {
		t.Error("root replace should require restart")
	}
	if !bytes.Equal(rootBefore, testRead(t, f.rootPath)) {
		t.Error("replace plan touched disk")
	}
	_, err = f.svc.Plan(context.Background(), []Edit{{Op: OpReplaceFile, Path: f.rootPath, Content: []byte("invalid = [")}})
	wantExit(t, err, ExitValidation)
	_, err = f.svc.Plan(context.Background(), []Edit{{Op: OpReplaceFile, Content: []byte("a = 1\n")}})
	wantExit(t, err, ExitUsage)
}

func TestPlanWithBaseOverlayDoesNotTouchDisk(t *testing.T) {
	f := newTestFixture(t)
	ov := map[string][]byte{
		f.rootPath: []byte(strings.Replace(f.rootText, `"info"`, `"error"`, 1)),
	}
	cs, err := f.svc.PlanWithOptions(context.Background(), []Edit{{Selector: "server.log_rotate_mb", Value: 42}}, PlanOptions{
		BaseOverlay: ov,
		ID:          "fixed-id-1",
	})
	if err != nil {
		t.Fatalf("PlanWithOptions: %v", err)
	}
	if cs.ID != "fixed-id-1" {
		t.Errorf("ID = %q", cs.ID)
	}
	after := string(cs.Files[0].After)
	if !strings.Contains(after, `log_level = "error"`) || !strings.Contains(after, "log_rotate_mb = 42") {
		t.Errorf("base overlay not reflected:\n%s", after)
	}
	if !strings.Contains(string(testRead(t, f.rootPath)), `log_level = "info"`) {
		t.Error("PlanWithOptions wrote to disk")
	}
}

func TestPlanErrorContextAndNilService(t *testing.T) {
	var nilSvc *Service
	_, err := nilSvc.Plan(context.Background(), []Edit{{Selector: "server.log_level", Value: "debug"}})
	wantExit(t, err, ExitOperational)
	_, err = nilSvc.Load(context.Background())
	wantExit(t, err, ExitOperational)
	_, err = nilSvc.Backups(context.Background())
	wantExit(t, err, ExitOperational)

	f := newTestFixture(t)
	_, err = NewService("", f.paths)
	wantExit(t, err, ExitUsage)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = f.svc.Plan(ctx, []Edit{{Selector: "server.log_level", Value: "debug"}})
	wantExit(t, err, ExitOperational)
	_, err = f.svc.Load(ctx)
	wantExit(t, err, ExitOperational)
}

func TestPlanRootParseFailureDoesNotWrite(t *testing.T) {
	f := newTestFixture(t)
	bad := []byte("this is not toml = [\n")
	testWrite(t, f.rootPath, bad, 0o600)
	_, err := f.svc.Plan(context.Background(), []Edit{{Selector: "server.log_level", Value: "debug"}})
	wantExit(t, err, ExitValidation)
	if got := testRead(t, f.rootPath); !bytes.Equal(got, bad) {
		t.Error("bad root modified")
	}
	// Schema validation through Validate reports the parse issue as an error diag.
	diags := f.svc.Validate(context.Background(), nil, ValidateOptions{})
	if !diagsHaveError(diags) {
		t.Errorf("Validate on bad TOML: %+v", diags)
	}
}

func TestValidateBaseConfigHasNoErrors(t *testing.T) {
	f := newTestFixture(t)
	diags := f.svc.Validate(context.Background(), nil, ValidateOptions{})
	if diagsHaveError(diags) {
		t.Fatalf("base config validation errors: %+v", diags)
	}
	if err := config.Validate(context.Background(), mustLoad(t, f.rootPath), nil, nil, nil); err != nil {
		t.Fatalf("fixture itself invalid: %v", err)
	}
	if !hasDiag(diags, lint.SeverityInfo, "no schema metadata") {
		// Engine alpha has no schema; expect informational fallback.
		t.Errorf("missing generic fallback info: %+v", diags)
	}
}

func mustLoad(t *testing.T, root string) *config.Loaded {
	t.Helper()
	loaded, err := config.Load(context.Background(), root)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return loaded
}
