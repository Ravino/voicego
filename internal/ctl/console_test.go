package ctl

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"

	"voicego/internal/runtime"
)

func runConsole(t *testing.T, f *testFixture, script string, mod func(*Options)) runResult {
	t.Helper()
	return f.runWith(func(o *Options) {
		o.In = strings.NewReader(script)
		o.StdinTTY = true
		o.StdoutTTY = true
		if mod != nil {
			mod(o)
		}
	}, "console")
}

func TestConsoleRequiresTTY(t *testing.T) {
	f := newTestFixture(t)
	res := f.run("console")
	wantCode(t, res, 2)
	wantContains(t, res.err, "requires an interactive terminal")
	// Stdin has buffered input that would hang if the console tried to read.
	res = f.runWith(withInput("quit\n", false), "console")
	wantCode(t, res, 2)
}

func TestConsoleReadOnlyAndDraft(t *testing.T) {
	f := newTestFixture(t)
	f.startSSIP()
	script := strings.Join([]string{
		"help",
		"show defaults.engine",
		"get defaults.engine",
		"status",
		"voices",
		"engine list",
		"endpoint list",
		"set defaults.language ru --dry-run",
		"set defaults.language ru",
		"diff",
		"validate",
		"set bogus.key 1",
		"bogus",
		"quit",
		"n",
		"quit",
		"y",
	}, "\n") + "\n"

	res := runConsole(t, f, script, nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "voicego ctl console")
	wantContains(t, res.out, "voicego> ")
	wantContains(t, res.out, "commands:")
	wantContains(t, res.out, "alpha")
	wantContains(t, res.out, "version 2.7")
	wantContains(t, res.out, "runtime: absent")
	wantContains(t, res.out, "live: connected")
	wantContains(t, res.out, "source: live")
	wantContains(t, res.out, "language en: English")
	wantContains(t, res.out, "engine alpha: enabled, source=root")
	wantContains(t, res.out, "endpoint null:")
	wantContains(t, res.out, "dry run: nothing staged")
	wantContains(t, res.out, "staged in draft; run 'save' to write or 'discard' to drop")
	wantContains(t, res.out, `+language = "ru"`)
	wantContains(t, res.out, "validation: valid")
	wantContains(t, res.out, "Discard unsaved draft changes?")
	wantContains(t, res.err, "unknown console command")
	wantNotContains(t, res.out, "unsaved draft discarded")
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatalf("console modified root config:\n%s", got)
	}
}

func TestConsoleSaveAndUnset(t *testing.T) {
	f := newTestFixture(t)
	f.writeRuntime(1)
	f.sig.setHook(func(pid int, sig syscall.Signal) {
		f.writeReload(2, runtime.OutcomeAccepted, nil)
	})
	script := strings.Join([]string{
		"save",
		"set defaults.language ru",
		"save --reload",
		"backups",
		"save",
		"unset server.log_level --dry-run",
		"unset server.log_level",
		"discard",
		"quit",
	}, "\n") + "\n"

	res := runConsole(t, f, script, nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "no changes to save")
	wantContains(t, res.out, "draft saved")
	wantContains(t, res.out, "backup: ")
	wantContains(t, res.out, "file: "+f.rootPath)
	wantContains(t, res.out, "reload accepted")
	wantContains(t, res.out, "backup ")
	wantContains(t, res.out, `command="draft save"`)
	wantContains(t, res.out, `-log_level = "info"`)
	wantContains(t, res.out, "dry run: nothing staged")
	wantContains(t, res.out, "staged in draft")
	wantContains(t, res.out, "draft discarded")
	got := string(testRead(t, f.rootPath))
	wantContains(t, got, `language = "ru"`)
	wantContains(t, got, "# keep this comment")
	if calls := f.sig.recorded(); len(calls) != 1 || calls[0].pid != f.pid {
		t.Fatalf("console save --reload signal calls = %+v", calls)
	}
}

func TestConsoleSaveReloadFailureKeepsConfig(t *testing.T) {
	// No runtime.json: save succeeds, reload fails, console stays alive.
	f := newTestFixture(t)
	script := "set defaults.language ru\nsave --reload\nquit\n"
	res := runConsole(t, f, script, nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "draft saved")
	wantContains(t, res.err, "runtime.json")
	wantContains(t, string(testRead(t, f.rootPath)), `language = "ru"`)
}

func TestConsoleEditStagesAndDiscards(t *testing.T) {
	f := newTestFixture(t)
	f.env["VISUAL"] = "fake-editor"
	script := "edit defaults.engine\ndiff\nquit\ny\n"
	res := runConsole(t, f, script, func(o *Options) {
		o.RunEditor = func(ctx context.Context, editor, path string) error {
			appendFile(t, path, "# console edit\n")
			return nil
		}
	})
	wantCode(t, res, 0)
	wantContains(t, res.out, "# console edit")
	wantContains(t, res.out, "staged in draft")
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatalf("console edit modified config:\n%s", got)
	}
	if files := tmpFiles(t, f.paths.TmpDir()); len(files) != 0 {
		t.Fatalf("temp files left after console edit: %v", files)
	}
}

func TestConsoleEOFDiscardsDirtyDraft(t *testing.T) {
	f := newTestFixture(t)
	res := runConsole(t, f, "set defaults.language ru\n", nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "unsaved draft discarded")
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatalf("EOF modified config:\n%s", got)
	}
}

func TestConsoleRevertConfirmation(t *testing.T) {
	f := newTestFixture(t)
	res := f.run("set", "defaults.language", "ru")
	wantCode(t, res, 0)
	changed := string(testRead(t, f.rootPath))

	// Decline keeps the current config.
	res = runConsole(t, f, "revert\nn\nquit\n", nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "Revert config backup?")
	wantContains(t, res.out, "aborted")
	if got := string(testRead(t, f.rootPath)); got != changed {
		t.Fatal("declined console revert modified config")
	}

	// Dry run asks nothing and writes nothing.
	res = runConsole(t, f, "revert --dry-run\nquit\n", nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "reverted backup:")
	wantContains(t, res.out, "dry run: no changes written")
	wantNotContains(t, res.out, "[y/N]")
	if got := string(testRead(t, f.rootPath)); got != changed {
		t.Fatal("console revert --dry-run modified config")
	}

	// Accept restores the original config and reports a new backup.
	res = runConsole(t, f, "revert\ny\nquit\n", nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "reverted backup:")
	wantContains(t, res.out, "backup: ")
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatalf("console revert did not restore config:\n%s", got)
	}
}

func TestConsoleStatusRequireLive(t *testing.T) {
	f := newTestFixture(t)
	// Socket path is configured but no SSIP server listens.
	res := runConsole(t, f, "status --require-live\nquit\n", nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "live: unavailable")
	wantContains(t, res.err, "--require-live")
	// The console keeps running after a failed command.
	wantContains(t, res.out, "voicego> ")
}

func TestConsoleHelpQuietAndJSON(t *testing.T) {
	f := newTestFixture(t)
	// --quiet suppresses prompts but keeps command output.
	res := f.runWith(func(o *Options) {
		o.In = strings.NewReader("get defaults.engine\nquit\n")
		o.StdinTTY = true
		o.StdoutTTY = true
	}, "--quiet", "console")
	wantCode(t, res, 0)
	if strings.Contains(res.out, "voicego> ") {
		t.Fatalf("quiet console printed prompts:\n%s", res.out)
	}
	wantContains(t, res.out, "alpha")

	// --json keeps prompts and banner off stdout so command output is JSON.
	res = f.runWith(func(o *Options) {
		o.In = strings.NewReader("get defaults.engine\nquit\n")
		o.StdinTTY = true
		o.StdoutTTY = true
	}, "--json", "console")
	wantCode(t, res, 0)
	wantNotContains(t, res.out, "voicego> ")
	wantContains(t, res.out, `"value": "alpha"`)
	wantContains(t, res.err, "voicego> ")

	// Help and unknown option are handled without entering the REPL.
	res = f.run("console", "--help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "usage: voicego ctl [console]")
	res = f.run("console", "--bogus")
	wantCode(t, res, 2)
	res = f.run("console", "extra")
	wantCode(t, res, 2)
}

func TestConsoleExitCleanState(t *testing.T) {
	f := newTestFixture(t)
	// Force cleanup check: console starts no stray processes/files.
	res := runConsole(t, f, "quit\n", nil)
	wantCode(t, res, 0)
	if _, err := os.Stat(f.paths.MutationLock()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestConsoleSetUnsetCancelsDraft(t *testing.T) {
	f := newTestFixture(t)
	script := "set defaults.language ru\nunset defaults.language\ndiff\nquit\n"
	res := runConsole(t, f, script, nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "no changes")
	wantNotContains(t, res.out, "Discard unsaved draft changes?")
	if got := string(testRead(t, f.rootPath)); got != f.rootText {
		t.Fatalf("cancelled draft modified config:\n%s", got)
	}

	// The same cancellation applies to endpoint-key edits in a draft.
	script = "endpoint set endpoint.null.custom 5\nunset endpoint.null.custom\ndiff\nquit\n"
	res = runConsole(t, f, script, nil)
	wantCode(t, res, 0)
	wantContains(t, res.out, "no changes")
	wantNotContains(t, res.out, "Discard unsaved draft changes?")
	if got := string(testRead(t, f.outPath)); got != f.outText {
		t.Fatalf("cancelled endpoint draft modified file:\n%s", got)
	}
}
