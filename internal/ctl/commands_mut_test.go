package ctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"voicego/internal/ctlrt"
	"voicego/internal/runtime"
)

func withInput(in string, tty bool) func(*Options) {
	return func(o *Options) {
		o.In = strings.NewReader(in)
		o.StdinTTY = tty
		o.StdoutTTY = tty
	}
}

func tmpFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, filepath.Join(dir, e.Name()))
	}
	return out
}

func TestBackupsEmptyAndSetUnset(t *testing.T) {
	f := newTestFixture(t)

	res := f.run("backups")
	wantCode(t, res, 0)
	wantContains(t, res.out, "no backups")
	res = f.run("backups", "--json")
	wantCode(t, res, 0)
	if rep := decodeJSON[BackupsReport](t, res.out); rep.Backups == nil || len(rep.Backups) != 0 {
		t.Fatalf("empty backups report = %+v", rep)
	}

	// Dry run reports the change but writes nothing.
	res = f.run("set", "defaults.language", "ru", "--dry-run", "--json")
	wantCode(t, res, 0)
	mr := decodeJSON[MutationResult](t, res.out)
	if !mr.DryRun || mr.BackupID != "" || mr.Message != "dry run: no changes written" || mr.Diff == "" {
		t.Fatalf("dry run result = %+v", mr)
	}
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatalf("dry run modified root config:\n%s", got)
	}

	// Actual set writes, keeps comments, and creates a backup.
	res = f.run("set", "defaults.language", "ru")
	wantCode(t, res, 0)
	wantContains(t, res.out, "config:")
	wantContains(t, res.out, "backup:")
	wantContains(t, res.out, "file:")
	got := string(testRead(t, f.rootPath))
	wantContains(t, got, "# keep this comment")
	wantContains(t, got, `language = "ru"`)
	res = f.run("get", "defaults.language")
	wantCode(t, res, 0)
	if strings.TrimSpace(res.out) != "ru" {
		t.Fatalf("get language = %q", res.out)
	}

	res = f.run("backups", "--json")
	wantCode(t, res, 0)
	rep := decodeJSON[BackupsReport](t, res.out)
	if len(rep.Backups) != 1 || rep.Backups[0].Command != "set defaults.language" {
		t.Fatalf("backups = %+v", rep.Backups)
	}
	res = f.run("backups")
	wantCode(t, res, 0)
	wantContains(t, res.out, "backup "+rep.Backups[0].ID)
	wantContains(t, res.out, `command="set defaults.language"`)

	// Engine selector edit targets the engine file.
	rootBeforeEngine := string(testRead(t, f.rootPath))
	res = f.run("set", "engine.alpha.voice", "de")
	wantCode(t, res, 0)
	wantContains(t, string(testRead(t, f.enginePath)), `voice = "de"`)
	if string(testRead(t, f.rootPath)) != rootBeforeEngine {
		t.Fatal("engine.alpha.voice leaked into root config")
	}

	// Unknown selector is a validation failure.
	res = f.run("set", "bogus.key", "1")
	wantCode(t, res, 3)

	// Unset removes the key; dry-run unset leaves it.
	res = f.run("unset", "defaults.language", "--dry-run", "--json")
	wantCode(t, res, 0)
	if !decodeJSON[MutationResult](t, res.out).DryRun {
		t.Fatal("unset dry-run flag missing")
	}
	wantContains(t, string(testRead(t, f.rootPath)), `language = "ru"`)
	res = f.run("unset", "defaults.language")
	wantCode(t, res, 0)
	if strings.Contains(string(testRead(t, f.rootPath)), "language") {
		t.Fatalf("unset left language:\n%s", string(testRead(t, f.rootPath)))
	}
	wantContains(t, string(testRead(t, f.rootPath)), "# keep this comment")
	res = f.run("get", "defaults.language")
	wantCode(t, res, 0)
	if strings.TrimSpace(res.out) != "" {
		t.Fatalf("language after unset = %q", res.out)
	}

	// Flag validation.
	res = f.run("set", "defaults.language", "ru", "--wait", "1s")
	wantCode(t, res, 2)
	wantContains(t, res.err, "--wait requires --reload")
	res = f.run("set", "defaults.language", "ru", "--reload", "--wait", "abc")
	wantCode(t, res, 2)
}

func TestSetReloadIntegration(t *testing.T) {
	// No runtime.json: config applies, reload fails with runtime exit 4.
	f := newTestFixture(t)
	res := f.run("set", "defaults.language", "ru", "--reload", "--json")
	wantCode(t, res, 4)
	mr := decodeJSON[MutationResult](t, res.out)
	if mr.BackupID == "" || mr.ReloadError == nil || mr.ReloadError.Code != 4 {
		t.Fatalf("reload without runtime = %+v", mr)
	}
	wantContains(t, string(testRead(t, f.rootPath)), `language = "ru"`)
	if len(f.sig.recorded()) != 0 {
		t.Fatalf("signaled without runtime: %+v", f.sig.recorded())
	}

	// Verified runtime, accepted reload.
	g := newTestFixture(t)
	g.writeRuntime(4)
	g.sig.setHook(func(pid int, sig syscall.Signal) {
		g.writeReload(5, runtime.OutcomeAccepted, func(r *runtime.ReloadRecord) {
			r.Changed = []string{"defaults.language"}
		})
	})
	res = g.run("set", "defaults.language", "de", "--reload", "--json")
	wantCode(t, res, 0)
	mr = decodeJSON[MutationResult](t, res.out)
	if mr.Reload == nil || !mr.Reload.Waited || mr.Reload.Outcome != runtime.OutcomeAccepted || mr.Reload.Record == nil || mr.Reload.Record.Generation != 5 {
		t.Fatalf("accepted reload result = %+v", mr.Reload)
	}
	calls := g.sig.recorded()
	if len(calls) != 1 || calls[0].pid != g.pid || calls[0].sig != syscall.SIGHUP {
		t.Fatalf("signal calls = %+v", calls)
	}

	// Rejected reload maps to validation exit 3 but still writes config.
	h := newTestFixture(t)
	h.writeRuntime(1)
	h.sig.setHook(func(pid int, sig syscall.Signal) {
		h.writeReload(2, runtime.OutcomeRejected, func(r *runtime.ReloadRecord) {
			r.Errors = []runtime.Diagnostic{{Path: "defaults.engine", Message: "boom"}}
		})
	})
	res = h.run("set", "defaults.language", "de", "--reload", "--json")
	wantCode(t, res, 3)
	mr = decodeJSON[MutationResult](t, res.out)
	if mr.Reload == nil || mr.Reload.Outcome != runtime.OutcomeRejected {
		t.Fatalf("rejected reload result = %+v", mr.Reload)
	}
	wantContains(t, string(testRead(t, h.rootPath)), `language = "de"`)
}

func TestEditCommand(t *testing.T) {
	f := newTestFixture(t)
	f.env["VISUAL"] = "fake-editor"

	// No changes: removes temp copy, file untouched.
	res := f.runWith(func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error { return nil }
	}, "edit", "defaults.engine")
	wantCode(t, res, 0)
	wantContains(t, res.out, "no changes")
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatal("no-change edit modified config")
	}
	if files := tmpFiles(t, f.paths.TmpDir()); len(files) != 0 {
		t.Fatalf("temp files left after no-change edit: %v", files)
	}
	res = f.runWith(func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error { return nil }
	}, "edit", "defaults.engine", "--json")
	wantCode(t, res, 0)
	if mr := decodeJSON[MutationResult](t, res.out); mr.Message != "no changes" {
		t.Fatalf("no-change JSON = %+v", mr)
	}

	// Non-TTY change without --yes is refused and the copy removed.
	res = f.runWith(func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error {
			appendFile(t, path, "# edited\n")
			return nil
		}
	}, "edit", "defaults.engine")
	wantCode(t, res, 2)
	wantContains(t, res.err, "--yes is required")
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatal("refused edit modified config")
	}
	if files := tmpFiles(t, f.paths.TmpDir()); len(files) != 0 {
		t.Fatalf("temp files left after refusal: %v", files)
	}

	// Non-TTY change with --yes applies, backs up, preserves comments.
	res = f.runWith(func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error {
			appendFile(t, path, "# edited\n")
			return nil
		}
	}, "edit", "defaults.engine", "--yes", "--json")
	wantCode(t, res, 0)
	mr := decodeJSON[MutationResult](t, res.out)
	if mr.BackupID == "" || mr.Command != "edit defaults.engine" || len(mr.Files) != 1 || mr.Files[0] != f.rootPath {
		t.Fatalf("edit result = %+v", mr)
	}
	got := string(testRead(t, f.rootPath))
	wantContains(t, got, "# edited")
	wantContains(t, got, "# keep this comment")
	if files := tmpFiles(t, f.paths.TmpDir()); len(files) != 0 {
		t.Fatalf("temp files left after apply: %v", files)
	}

	// Validation failure keeps the edited copy and reports exit 3.
	res = f.runWith(func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error {
			b := testRead(t, path)
			bad := strings.Replace(string(b), `log_level = "info"`, `log_level = "nope"`, 1)
			if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
				return err
			}
			return nil
		}
	}, "edit", "defaults.engine", "--yes")
	wantCode(t, res, 3)
	wantContains(t, res.err, "edited content failed validation")
	files := tmpFiles(t, f.paths.TmpDir())
	if len(files) != 1 {
		t.Fatalf("expected kept temp copy, got %v", files)
	}
	wantContains(t, res.err, files[0])
	if got := string(testRead(t, f.rootPath)); strings.Contains(got, "nope") {
		t.Fatal("invalid edit modified config")
	}

	// Editor failure keeps the copy and exits 1.
	res = f.runWith(func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error {
			return errors.New("editor exploded")
		}
	}, "edit", "defaults.engine", "--yes")
	wantCode(t, res, 1)
	wantContains(t, res.err, "editor failed; edited copy kept at")

	// TTY confirmation: decline aborts, accept applies.
	f2 := newTestFixture(t)
	f2.env["VISUAL"] = "fake-editor"
	change := func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error {
			appendFile(t, path, "# tty edit\n")
			return nil
		}
	}
	res = f2.runWith(func(o *Options) {
		change(o)
		o.In = strings.NewReader("n\n")
		o.StdinTTY = true
		o.StdoutTTY = true
	}, "edit", "defaults.engine")
	wantCode(t, res, 1)
	wantContains(t, res.out, "aborted")
	if got := string(testRead(t, f2.rootPath)); got != f2.rootText {
		t.Fatal("declined TTY edit modified config")
	}
	res = f2.runWith(func(o *Options) {
		change(o)
		o.In = strings.NewReader("y\n")
		o.StdinTTY = true
		o.StdoutTTY = true
	}, "edit", "defaults.engine")
	wantCode(t, res, 0)
	wantContains(t, string(testRead(t, f2.rootPath)), "# tty edit")

	// Policy refusals.
	res = f2.run("edit", "live.rate")
	wantCode(t, res, 3)
	res = f2.run("edit", "status.files.valid")
	wantCode(t, res, 3)
	f3 := newTestFixture(t)
	res = f3.run("edit", "defaults.engine")
	wantCode(t, res, 2)
	wantContains(t, res.err, "neither VISUAL nor EDITOR")
	f3.env["VISUAL"] = "xclip -selection clipboard"
	res = f3.run("edit", "defaults.engine")
	wantCode(t, res, 2)
	wantContains(t, res.err, "refusing clipboard")
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Errorf("open %s: %v", path, err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Errorf("append %s: %v", path, err)
	}
}

func TestRevertCommand(t *testing.T) {
	f := newTestFixture(t)

	// No backups is a state conflict.
	res := f.run("revert")
	wantCode(t, res, 5)
	wantContains(t, res.err, "no backups")
	res = f.run("revert", "nonexistent")
	wantCode(t, res, 5)
	wantContains(t, res.err, "unknown backup id")

	// Create a backup by changing the config.
	res = f.run("set", "defaults.language", "ru")
	wantCode(t, res, 0)
	changed := string(testRead(t, f.rootPath))
	if changed == f.rootText {
		t.Fatal("set did not change root config")
	}

	// Dry run shows the diff and writes nothing.
	res = f.run("revert", "--dry-run", "--json")
	wantCode(t, res, 0)
	rr := decodeJSON[RevertResult](t, res.out)
	if !rr.DryRun || rr.BackupID == "" || rr.Diff == "" || rr.Message != "dry run: no changes written" {
		t.Fatalf("revert dry run = %+v", rr)
	}
	if string(testRead(t, f.rootPath)) != changed {
		t.Fatal("revert --dry-run modified config")
	}
	res = f.run("revert", "--dry-run")
	wantCode(t, res, 0)
	wantContains(t, res.out, "reverted backup:")
	wantContains(t, res.out, "file: "+f.rootPath)
	wantContains(t, res.out, "dry run: no changes written")

	// Unknown id is rejected even with a backup present.
	res = f.run("revert", "bogus-id")
	wantCode(t, res, 5)

	// TTY decline aborts; accept restores.
	res = f.runWith(withInput("n\n", true), "revert")
	wantCode(t, res, 1)
	wantContains(t, res.out, "aborted")
	if string(testRead(t, f.rootPath)) != changed {
		t.Fatal("declined revert modified config")
	}
	res = f.runWith(withInput("y\n", true), "revert", "--json")
	wantCode(t, res, 0)
	rr = decodeJSON[RevertResult](t, res.out)
	if rr.NewBackupID == "" || rr.BackupID == "" || rr.DryRun {
		t.Fatalf("revert result = %+v", rr)
	}
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatalf("revert did not restore original config:\n%s", got)
	}
	res = f.run("backups", "--json")
	wantCode(t, res, 0)
	if got := decodeJSON[BackupsReport](t, res.out); len(got.Backups) != 2 {
		t.Fatalf("backups after revert = %+v", got.Backups)
	}
}

func TestEngineCommands(t *testing.T) {
	f := newTestFixture(t)

	res := f.run("engine", "list", "--json")
	wantCode(t, res, 0)
	er := decodeJSON[EngineListReport](t, res.out)
	if len(er.Engines) != 1 || er.Engines[0].Name != "alpha" || !er.Engines[0].Enabled || er.Engines[0].Source != "root" {
		t.Fatalf("engine list = %+v", er.Engines)
	}
	res = f.run("engine", "list")
	wantCode(t, res, 0)
	wantContains(t, res.out, "engine alpha: enabled, source=root")
	res = f.run("--quiet", "engine", "list")
	wantCode(t, res, 0)
	if res.out != "" {
		t.Fatalf("quiet engine list wrote %q", res.out)
	}

	// Add a second engine.
	betaCfg := filepath.Join(f.base, "beta.toml")
	testWrite(t, betaCfg, []byte("voice = \"en\"\n"), 0o600)
	testWrite(t, filepath.Join(f.pluginDir, "voicego-engine-beta"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	res = f.run("engine", "add", "beta", "--load", "lazy", "--validate", "warn", "--config", betaCfg, "--enabled", "--json")
	wantCode(t, res, 0)
	mr := decodeJSON[MutationResult](t, res.out)
	if mr.BackupID == "" || mr.Command != "engine add beta" {
		t.Fatalf("engine add result = %+v", mr)
	}
	root := string(testRead(t, f.rootPath))
	wantContains(t, root, `name = "beta"`)
	wantContains(t, root, `load = "lazy"`)
	wantContains(t, root, `validate = "warn"`)
	wantContains(t, root, "# keep this comment")

	// Duplicate root stanza is a conflict.
	res = f.run("engine", "add", "beta")
	wantCode(t, res, 5)
	wantContains(t, res.err, "already exists")

	// Enable/disable toggles the root stanza and preserves comments.
	res = f.run("engine", "disable", "beta")
	wantCode(t, res, 0)
	res = f.run("get", "engines.engine.beta.enabled")
	wantCode(t, res, 0)
	if strings.TrimSpace(res.out) != "false" {
		t.Fatalf("beta enabled after disable = %q", res.out)
	}
	res = f.run("engine", "enable", "beta", "--json")
	wantCode(t, res, 0)
	res = f.run("get", "engines.engine.beta.enabled")
	wantCode(t, res, 0)
	if strings.TrimSpace(res.out) != "true" {
		t.Fatalf("beta enabled after enable = %q", res.out)
	}
	wantContains(t, string(testRead(t, f.rootPath)), "# keep this comment")

	res = f.run("engine", "enable", "nope")
	wantCode(t, res, 3)
	wantContains(t, res.err, `unknown engine "nope"`)

	// TTY remove confirmation.
	res = f.runWith(withInput("n\n", true), "engine", "remove", "beta")
	wantCode(t, res, 1)
	wantContains(t, res.out, "aborted")
	wantContains(t, string(testRead(t, f.rootPath)), `name = "beta"`)
	res = f.runWith(withInput("y\n", true), "engine", "remove", "beta")
	wantCode(t, res, 0)
	if strings.Contains(string(testRead(t, f.rootPath)), `name = "beta"`) {
		t.Fatal("engine remove left beta stanza")
	}

	// Drop-in-only engine cannot be toggled or removed; adding a root stanza
	// shadows it with an explicit warning.
	dropDir := filepath.Join(f.paths.ConfigDir(), "engines.d")
	testMkdir(t, dropDir, 0o700)
	testWrite(t, filepath.Join(dropDir, "delta.toml"), []byte("[[engines.engine]]\nname = \"delta\"\nload = \"lazy\"\n"), 0o600)
	res = f.run("engine", "disable", "delta")
	wantCode(t, res, 5)
	wantContains(t, res.err, "defined only in drop-in")
	res = f.run("engine", "remove", "delta")
	wantCode(t, res, 5)
	wantContains(t, res.err, "defined only in drop-in")
	res = f.run("engine", "add", "delta", "--load", "eager", "--json")
	wantCode(t, res, 0)
	mr = decodeJSON[MutationResult](t, res.out)
	if len(mr.Warnings) == 0 || !strings.Contains(strings.Join(mr.Warnings, "; "), "shadows drop-in") {
		t.Fatalf("shadow warning missing: %+v", mr.Warnings)
	}

	// Engine list can include live engines when a daemon is reachable.
	f2 := newTestFixture(t)
	f2.writeRuntime(1)
	f2.startSSIP()
	res = f2.run("engine", "list", "--json")
	wantCode(t, res, 0)
	er = decodeJSON[EngineListReport](t, res.out)
	if er.Live == nil || len(er.Live.Engines) != 1 || er.Live.Engines[0].Name != "alpha" {
		t.Fatalf("engine list live = %+v", er.Live)
	}
	res = f2.run("engine", "list")
	wantCode(t, res, 0)
	wantContains(t, res.out, "live engine alpha: enabled=true default=true")
}

func TestEndpointCommands(t *testing.T) {
	f := newTestFixture(t)

	res := f.run("endpoint", "list", "--json")
	wantCode(t, res, 0)
	epRep := decodeJSON[EndpointListReport](t, res.out)
	if len(epRep.Endpoints) != 1 || epRep.Endpoints[0].ID != "null" || !epRep.Endpoints[0].DefaultOutputModule {
		t.Fatalf("endpoint list = %+v", epRep.Endpoints)
	}
	res = f.run("endpoint", "list")
	wantCode(t, res, 0)
	wantContains(t, res.out, "endpoint null: kind=null, file="+f.outPath+", default")
	res = f.run("--quiet", "endpoint", "list")
	wantCode(t, res, 0)
	if res.out != "" {
		t.Fatalf("quiet endpoint list wrote %q", res.out)
	}

	res = f.run("endpoint", "show", "null", "--json")
	wantCode(t, res, 0)
	show := decodeJSON[EndpointShowReport](t, res.out)
	if show.Endpoint.ID != "null" || show.Endpoint.Kind != "null" || !show.RestartRequired || show.Endpoint.Keys["endpoint"] != "null" {
		t.Fatalf("endpoint show = %+v", show)
	}
	res = f.run("endpoint", "show", "null")
	wantCode(t, res, 0)
	wantContains(t, res.out, "endpoint: null")
	wantContains(t, res.out, "restart required: true")
	res = f.run("endpoint", "show", "missing")
	wantCode(t, res, 3)
	wantContains(t, res.err, "unknown endpoint id")

	// Set a key in the endpoint file, preserving its header comment.
	res = f.run("endpoint", "set", "endpoint.null.custom", "5", "--json")
	wantCode(t, res, 0)
	mr := decodeJSON[MutationResult](t, res.out)
	if mr.BackupID == "" || !mr.RestartRequired {
		t.Fatalf("endpoint set result = %+v", mr)
	}
	outText := string(testRead(t, f.outPath))
	wantContains(t, outText, "# output endpoint")
	wantContains(t, outText, `custom = "5"`)
	res = f.run("get", "endpoint.null.custom")
	wantCode(t, res, 0)
	if strings.TrimSpace(res.out) != "5" {
		t.Fatalf("get endpoint.null.custom = %q", res.out)
	}

	// Add an endpoint file and include.
	auxPath := filepath.Join(f.paths.ConfigDir(), "aux.toml")
	res = f.run("endpoint", "add", "aux", "--kind", "null", "--path", auxPath, "--json")
	wantCode(t, res, 0)
	mr = decodeJSON[MutationResult](t, res.out)
	if mr.BackupID == "" || !mr.RestartRequired {
		t.Fatalf("endpoint add result = %+v", mr)
	}
	wantText := "# created by `voicego ctl endpoint add aux --kind null`\nendpoint = \"aux\"\nname = \"null\"\n"
	if got := string(testRead(t, auxPath)); got != wantText {
		t.Fatalf("new endpoint file = %q, want %q", got, wantText)
	}
	wantContains(t, string(testRead(t, f.rootPath)), quoteTOML(auxPath))
	res = f.run("endpoint", "list", "--json")
	wantCode(t, res, 0)
	if got := decodeJSON[EndpointListReport](t, res.out); len(got.Endpoints) != 2 {
		t.Fatalf("endpoint list after add = %+v", got.Endpoints)
	}

	// Missing flags are usage errors.
	res = f.run("endpoint", "add", "nope")
	wantCode(t, res, 2)
	// Existing un-included file requires --force.
	foreign := filepath.Join(f.paths.ConfigDir(), "foreign.toml")
	testWrite(t, foreign, []byte("old = 1\n"), 0o600)
	res = f.run("endpoint", "add", "foreign1", "--kind", "null", "--path", foreign)
	wantCode(t, res, 3)
	wantContains(t, res.err, "pass --force")
	res = f.runWith(withInput("n\n", true), "endpoint", "add", "foreign1", "--kind", "null", "--path", foreign, "--force")
	wantCode(t, res, 1)
	wantContains(t, res.out, "aborted")
	if got := string(testRead(t, foreign)); got != "old = 1\n" {
		t.Fatalf("declined force add modified file: %q", got)
	}
	res = f.run("endpoint", "add", "foreign1", "--kind", "null", "--path", foreign, "--force", "--yes")
	wantCode(t, res, 0)
	wantContains(t, string(testRead(t, foreign)), `endpoint = "foreign1"`)

	// Removing the default endpoint needs --force-default.
	res = f.run("endpoint", "remove", "null")
	wantCode(t, res, 3)
	wantContains(t, res.err, "is the default output_module")
	res = f.run("endpoint", "remove", "null", "--force-default", "")
	wantCode(t, res, 2)
	wantContains(t, res.err, "--force-default requires")

	// TTY decline/accept on a non-default endpoint; delete-file removes it.
	res = f.runWith(withInput("n\n", true), "endpoint", "remove", "aux")
	wantCode(t, res, 1)
	wantContains(t, res.out, "aborted")
	wantContains(t, string(testRead(t, f.rootPath)), quoteTOML(auxPath))
	res = f.runWith(withInput("y\n", true), "endpoint", "remove", "aux", "--delete-file")
	wantCode(t, res, 0)
	if _, err := os.Stat(auxPath); !os.IsNotExist(err) {
		t.Fatalf("aux endpoint file still exists: %v", err)
	}
	if strings.Contains(string(testRead(t, f.rootPath)), quoteTOML(auxPath)) {
		t.Fatal("aux include not removed")
	}

	// Remove the remaining endpoints with explicit default handoff.
	res = f.run("endpoint", "remove", "foreign1")
	wantCode(t, res, 0)
	res = f.run("endpoint", "remove", "null", "--force-default", "missing")
	wantCode(t, res, 3)
	res = f.run("endpoint", "remove", "null", "--force-default", "missing")
	// Still only null remains, so force-default to an unknown id is refused.
	res = f.run("endpoint", "remove", "null")
	wantCode(t, res, 3)
	wantContains(t, res.err, "cannot remove the last output include")

	// Removing the last endpoint is refused even with a force-default.
	res = f.run("endpoint", "remove", "null", "--force-default", "other")
	wantCode(t, res, 3)
	if res.code == 0 {
		t.Fatal("last endpoint removal succeeded")
	}
}

func TestReloadCommand(t *testing.T) {
	// Missing runtime.json.
	f := newTestFixture(t)
	res := f.run("reload")
	wantCode(t, res, 4)
	wantContains(t, res.err, "runtime.json")
	if len(f.sig.recorded()) != 0 {
		t.Fatalf("signal sent without runtime.json: %+v", f.sig.recorded())
	}

	// Usage errors.
	res = f.run("reload", "--wait", "1s", "--no-wait")
	wantCode(t, res, 2)
	wantContains(t, res.err, "mutually exclusive")
	res = f.run("reload", "--wait", "abc")
	wantCode(t, res, 2)
	res = f.run("reload", "extra")
	wantCode(t, res, 2)

	// Config path mismatch refuses to signal (exit 5).
	other := filepath.Join(f.base, "other-root.toml")
	testWrite(t, other, []byte(f.rootText), 0o600)
	rt := f.runtimeRT(1)
	rt.ConfigPath = other
	if err := runtime.WriteRuntimeFile(f.paths.RuntimeFile(), rt); err != nil {
		t.Fatal(err)
	}
	res = f.run("reload", "--config", f.rootPath)
	wantCode(t, res, 5)
	wantContains(t, res.err, "refusing to signal")
	if len(f.sig.recorded()) != 0 {
		t.Fatalf("signal sent on config mismatch: %+v", f.sig.recorded())
	}

	// Stale runtime pid refuses to signal.
	g := newTestFixture(t)
	stale := g.runtimeRT(1)
	stale.PID = 777777
	if err := runtime.WriteRuntimeFile(g.paths.RuntimeFile(), stale); err != nil {
		t.Fatal(err)
	}
	res = g.run("reload")
	wantCode(t, res, 4)
	wantContains(t, res.err, "refusing to signal")
	if len(g.sig.recorded()) != 0 {
		t.Fatalf("signal sent for stale pid: %+v", g.sig.recorded())
	}

	// Self pid refuses to signal.
	h := newTestFixture(t)
	self := h.runtimeRT(1)
	self.PID = h.selfPID
	h.writeProc(h.selfPID, h.ticks, h.uid, h.exePath)
	if err := runtime.WriteRuntimeFile(h.paths.RuntimeFile(), self); err != nil {
		t.Fatal(err)
	}
	res = h.run("reload")
	wantCode(t, res, 4)
	wantContains(t, res.err, "refusing to signal calling process")
	if len(h.sig.recorded()) != 0 {
		t.Fatalf("signal sent to self: %+v", h.sig.recorded())
	}

	// --no-wait sends SIGHUP and returns "requested".
	n := newTestFixture(t)
	n.writeRuntime(1)
	res = n.run("reload", "--no-wait", "--json")
	wantCode(t, res, 0)
	rr := decodeJSON[ctlrt.ReloadResult](t, res.out)
	if rr.Waited || rr.Outcome != ctlrt.ReloadRequested || rr.PID != n.pid {
		t.Fatalf("no-wait result = %+v", rr)
	}
	if calls := n.sig.recorded(); len(calls) != 1 || calls[0].pid != n.pid || calls[0].sig != syscall.SIGHUP {
		t.Fatalf("signal calls = %+v", calls)
	}
	res = n.run("reload", "--no-wait")
	wantCode(t, res, 0)
	wantContains(t, res.out, "reload requested; check `voicego ctl status`")

	// Accepted with wait.
	a := newTestFixture(t)
	a.writeRuntime(2)
	a.sig.setHook(func(pid int, sig syscall.Signal) {
		a.writeReload(3, runtime.OutcomeAccepted, nil)
	})
	res = a.run("reload", "--json")
	wantCode(t, res, 0)
	rr = decodeJSON[ctlrt.ReloadResult](t, res.out)
	if !rr.Waited || rr.Outcome != runtime.OutcomeAccepted || rr.Record == nil || rr.Record.Generation != 3 {
		t.Fatalf("accepted reload = %+v", rr)
	}
	a.sig.setHook(func(pid int, sig syscall.Signal) {
		a.writeReload(4, runtime.OutcomeAccepted, nil)
	})
	res = a.run("reload", "--wait", "2s")
	wantCode(t, res, 0)
	wantContains(t, res.out, "reload accepted (pid "+itoa(a.pid)+", generation 4)")

	// Rejected maps to exit 3.
	r := newTestFixture(t)
	r.writeRuntime(1)
	r.sig.setHook(func(pid int, sig syscall.Signal) {
		r.writeReload(2, runtime.OutcomeRejected, func(rec *runtime.ReloadRecord) {
			rec.Errors = []runtime.Diagnostic{{Path: "defaults.engine", Message: "bad"}}
		})
	})
	res = r.run("reload", "--json")
	wantCode(t, res, 3)
	rr = decodeJSON[ctlrt.ReloadResult](t, res.out)
	if rr.Outcome != runtime.OutcomeRejected {
		t.Fatalf("rejected reload = %+v", rr)
	}

	// Timeout maps to exit 4.
	w := newTestFixture(t)
	w.writeRuntime(1)
	res = w.run("reload", "--wait", "80ms")
	wantCode(t, res, 4)
	wantContains(t, res.err, "timed out")
	if calls := w.sig.recorded(); len(calls) != 1 {
		t.Fatalf("timeout signal calls = %+v", calls)
	}

	// Signaler failure maps to exit 4.
	e := newTestFixture(t)
	e.writeRuntime(1)
	e.sig.setErr(errors.New("EPERM"))
	res = e.run("reload")
	wantCode(t, res, 4)
	wantContains(t, res.err, "send SIGHUP")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
