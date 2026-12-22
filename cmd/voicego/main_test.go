package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"voicego/internal/ctl"
)

func testMainOptions() (ctl.Options, *bytes.Buffer, *bytes.Buffer) {
	out := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	opts := ctl.Options{
		In:      strings.NewReader(""),
		Out:     out,
		Err:     errBuf,
		Getenv:  func(string) string { return "" },
		Version: "2.7.0",
	}
	return opts, out, errBuf
}

func runMainTest(args ...string) (int, string, string) {
	opts, out, errBuf := testMainOptions()
	code := runMain(context.Background(), args, opts)
	return code, out.String(), errBuf.String()
}

func TestRunMainHelpAndUsage(t *testing.T) {
	code, out, errOut := runMainTest("--help")
	if code != 0 || !strings.Contains(out, "Usage: voicego") || !strings.Contains(out, "ctl <command>") || errOut != "" {
		t.Fatalf("--help = code %d, out %q, err %q", code, out, errOut)
	}
	// The ctl command line appears exactly once in usage.
	if strings.Count(out, "ctl <command>") != 1 {
		t.Fatalf("duplicated ctl usage line:\n%s", out)
	}
	code, out, _ = runMainTest("-h")
	if code != 0 || !strings.Contains(out, "Usage: voicego") {
		t.Fatalf("-h = code %d, out %q", code, out)
	}
	code, out, errOut = runMainTest("help")
	if code != 0 || !strings.Contains(out, "Commands:") || errOut != "" {
		t.Fatalf("help = code %d, out %q, err %q", code, out, errOut)
	}
	// No command prints usage to stderr and exits 2.
	code, out, errOut = runMainTest()
	if code != 2 || out != "" || !strings.Contains(errOut, "Usage: voicego") {
		t.Fatalf("no args = code %d, out %q, err %q", code, out, errOut)
	}
}

func TestRunMainHelpCtl(t *testing.T) {
	code, out, _ := runMainTest("help", "ctl")
	if code != 0 || !strings.Contains(out, "Usage: voicego ctl") {
		t.Fatalf("help ctl = code %d, out %q", code, out)
	}
	code, out, _ = runMainTest("ctl", "--help")
	if code != 0 || !strings.Contains(out, "Usage: voicego ctl") {
		t.Fatalf("ctl --help = code %d, out %q", code, out)
	}
	code, out, _ = runMainTest("ctl", "show", "--help")
	if code != 0 || !strings.Contains(out, "usage: voicego ctl show") {
		t.Fatalf("ctl show --help = code %d, out %q", code, out)
	}
	code, out, _ = runMainTest("help", "ctl", "status")
	if code != 0 || !strings.Contains(out, "Usage: voicego ctl") {
		t.Fatalf("help ctl status = code %d, out %q", code, out)
	}
}

func TestRunMainVersion(t *testing.T) {
	code, out, errOut := runMainTest("version")
	if code != 0 || out != "voicego 2.7.0\n" || errOut != "" {
		t.Fatalf("version = code %d, out %q, err %q", code, out, errOut)
	}
	code, out, errOut = runMainTest("--json", "version")
	if code != 0 || errOut != "" {
		t.Fatalf("version --json = code %d, err %q", code, errOut)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("version JSON %q: %v", out, err)
	}
	if payload["version"] != "2.7.0" {
		t.Fatalf("version JSON = %v", payload)
	}
	// Default version when unset.
	opts, o, e := testMainOptions()
	opts.Version = ""
	code = runMain(context.Background(), []string{"version"}, opts)
	if code != 0 || !strings.Contains(o.String(), "voicego dev") || e.String() != "" {
		t.Fatalf("default version = code %d, out %q, err %q", code, o.String(), e.String())
	}
}

func TestRunMainGlobalErrorsAndUnknownCommand(t *testing.T) {
	code, out, errOut := runMainTest("--bogus")
	if code != 2 || out != "" || !strings.Contains(errOut, "unknown flag --bogus") {
		t.Fatalf("unknown global = code %d, out %q, err %q", code, out, errOut)
	}
	code, out, errOut = runMainTest("frobnicate")
	if code != 2 || out != "" || !strings.Contains(errOut, `unknown command "frobnicate"`) {
		t.Fatalf("unknown command = code %d, out %q, err %q", code, out, errOut)
	}
	code, out, errOut = runMainTest("--color=rainbow", "version")
	if code != 2 || out != "" || !strings.Contains(errOut, "invalid --color") {
		t.Fatalf("invalid color = code %d, out %q, err %q", code, out, errOut)
	}
	// ctl exit codes propagate (usage error before touching config files).
	code, out, errOut = runMainTest("ctl", "show", "--bogus")
	if code != 2 || out != "" || !strings.Contains(errOut, "unknown flag --bogus") {
		t.Fatalf("ctl usage = code %d, out %q, err %q", code, out, errOut)
	}
}

func TestRunMainCustomCommandRegistration(t *testing.T) {
	const name = "testplugincmd"
	defer delete(customCommands, name)

	var gotArgs []string
	var gotJSON bool
	var gotConfig string
	registerCommand(name, func(ctx context.Context, args []string, opts ctl.Options) int {
		gotArgs = append([]string(nil), args...)
		gotJSON = opts.Global.JSON
		gotConfig = opts.Global.ConfigPath
		return 5
	})

	opts, out, errBuf := testMainOptions()
	code := runMain(context.Background(), []string{"--json", "--config", "/tmp/example.toml", name, "list", "--all"}, opts)
	if code != 5 || out.String() != "" || errBuf.String() != "" {
		t.Fatalf("custom command = code %d, out %q, err %q", code, out.String(), errBuf.String())
	}
	if !gotJSON || gotConfig != "/tmp/example.toml" {
		t.Fatalf("custom command globals: json=%v config=%q", gotJSON, gotConfig)
	}
	if len(gotArgs) != 2 || gotArgs[0] != "list" || gotArgs[1] != "--all" {
		t.Fatalf("custom command args = %v", gotArgs)
	}
	// A later registration with the same name replaces the earlier one.
	replaced := false
	registerCommand(name, func(ctx context.Context, args []string, opts ctl.Options) int {
		replaced = true
		return 0
	})
	code, _, _ = runMainTest(name)
	if code != 0 || !replaced {
		t.Fatalf("replaced handler not called (code %d, replaced %v)", code, replaced)
	}
}

func TestRunMainCtlErrorPropagation(t *testing.T) {
	// ctl status with no config found maps to usage exit 2.
	home := t.TempDir()
	opts, out, errBuf := testMainOptions()
	opts.Getenv = func(key string) string {
		switch key {
		case "HOME":
			return home
		case "XDG_CONFIG_HOME":
			return home + "/config"
		case "XDG_DATA_HOME":
			return home + "/data"
		case "XDG_RUNTIME_DIR":
			return home + "/run"
		case "XDG_STATE_HOME":
			return home + "/state"
		case "XDG_CACHE_HOME":
			return home + "/cache"
		}
		return ""
	}
	code := runMain(context.Background(), []string{"ctl", "status"}, opts)
	if code != 2 {
		t.Fatalf("ctl status without config = %d, out %q, err %q", code, out.String(), errBuf.String())
	}
	// An explicit missing config file also maps to usage exit 2.
	opts, out, errBuf = testMainOptions()
	opts.Getenv = func(key string) string {
		switch key {
		case "HOME":
			return home
		case "XDG_CONFIG_HOME":
			return home + "/config"
		case "XDG_DATA_HOME":
			return home + "/data"
		case "XDG_RUNTIME_DIR":
			return home + "/run"
		case "XDG_STATE_HOME":
			return home + "/state"
		case "XDG_CACHE_HOME":
			return home + "/cache"
		}
		return ""
	}
	opts.Global.ConfigPath = home + "/missing.toml"
	code = runMain(context.Background(), []string{"ctl", "show"}, opts)
	if code != 2 || out.String() != "" {
		t.Fatalf("ctl show missing config = %d, out %q, err %q", code, out.String(), errBuf.String())
	}
}
