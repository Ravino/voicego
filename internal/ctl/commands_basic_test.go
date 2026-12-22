package ctl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/runtime"
	"voicego/internal/ssipclient"
)

func TestDispatchUsageAndHelp(t *testing.T) {
	f := newTestFixture(t)

	res := f.run("help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "Usage: voicego ctl")
	wantContains(t, res.out, "reload [--config PATH]")

	res = f.run("--help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "Usage: voicego ctl")

	res = f.run("bogus")
	wantCode(t, res, 2)
	wantContains(t, res.err, `unknown command "bogus"`)

	res = f.run("show", "--bogus")
	wantCode(t, res, 2)
	wantContains(t, res.err, "unknown flag --bogus")

	res = f.run("--color=purple", "status")
	wantCode(t, res, 2)
	wantContains(t, res.err, "invalid --color")

	res = f.run("get")
	wantCode(t, res, 2)
	wantContains(t, res.err, "usage: voicego ctl get")

	res = f.run("validate", "extra")
	wantCode(t, res, 2)

	res = f.run("show", "server", "--help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "usage: voicego ctl show")

	// Unknown subcommands for grouped verbs.
	res = f.run("engine")
	wantCode(t, res, 2)
	wantContains(t, res.err, "usage: voicego ctl engine")

	res = f.run("engine", "bogus")
	wantCode(t, res, 2)
	wantContains(t, res.err, `unknown engine subcommand "bogus"`)

	res = f.run("endpoint", "bogus")
	wantCode(t, res, 2)
	wantContains(t, res.err, `unknown endpoint subcommand "bogus"`)

	// --quiet suppresses the error prefix but keeps the exit code.
	res = f.run("--quiet", "bogus")
	wantCode(t, res, 2)
	if res.err != "" {
		t.Fatalf("quiet error output = %q, want empty", res.err)
	}
}

func TestTargetResolutionPolicies(t *testing.T) {
	f := newTestFixture(t)

	// No --config and no user config: usage error with guidance.
	empty := newTestFixture(t)
	if err := os.Remove(empty.rootPath); err != nil {
		t.Fatal(err)
	}
	res := empty.run("status")
	wantCode(t, res, 2)
	wantContains(t, res.err, "no config found")
	wantContains(t, res.err, "--config")

	// Explicit --config that does not exist is a usage error.
	res = f.runWith(func(o *Options) { o.Global.ConfigPath = filepath.Join(f.base, "missing.toml") }, "validate")
	wantCode(t, res, 2)
	wantContains(t, res.err, "does not exist")

	// euid 0 without explicit --config is refused.
	res = f.runWith(func(o *Options) { o.EUID = 0; o.SetEUID = true }, "validate")
	wantCode(t, res, 2)
	wantContains(t, res.err, "refusing to run as root")

	// euid 0 with explicit --config is allowed.
	res = f.runWith(func(o *Options) {
		o.EUID = 0
		o.SetEUID = true
		o.Global.ConfigPath = f.rootPath
	}, "validate", "--json")
	wantCode(t, res, 0)
	rep := decodeJSON[ValidateReport](t, res.out)
	if !rep.Valid || rep.ConfigSource != "explicit" {
		t.Fatalf("validate report = %+v", rep)
	}

	// VOICEGO_CONFIG env acts as explicit target.
	res = f.runWith(func(o *Options) {
		base := o.Getenv
		o.Getenv = func(k string) string {
			if k == "VOICEGO_CONFIG" {
				return f.rootPath
			}
			return base(k)
		}
	}, "validate", "--json")
	wantCode(t, res, 0)
	if rep := decodeJSON[ValidateReport](t, res.out); rep.ConfigSource != "explicit" {
		t.Fatalf("source = %q", rep.ConfigSource)
	}

	// Explicit --config flag overrides VOICEGO_CONFIG.
	other := filepath.Join(f.base, "other.toml")
	testWrite(t, other, []byte(f.rootText), 0o600)
	res = f.runWith(func(o *Options) {
		base := o.Getenv
		o.Getenv = func(k string) string {
			if k == "VOICEGO_CONFIG" {
				return f.rootPath
			}
			return base(k)
		}
	}, "validate", "--config", other, "--json")
	wantCode(t, res, 0)
	if rep := decodeJSON[ValidateReport](t, res.out); rep.ConfigPath != other {
		t.Fatalf("config path = %q, want %q", rep.ConfigPath, other)
	}
}

func TestShowAndGet(t *testing.T) {
	f := newTestFixture(t)

	// Plain get returns the raw value.
	res := f.run("get", "defaults.engine")
	wantCode(t, res, 0)
	if res.out != "alpha\n" {
		t.Fatalf("get defaults.engine = %q", res.out)
	}

	// JSON get returns the stable FieldValue schema.
	res = f.run("get", "defaults.engine", "--json")
	wantCode(t, res, 0)
	fv := decodeJSON[FieldValue](t, res.out)
	if fv.Selector != "defaults.engine" || fv.Value != "alpha" || fv.Source != "file" ||
		!fv.Modified || fv.Path != f.rootPath {
		t.Fatalf("field value = %+v", fv)
	}

	// Absent key reports the schema default source.
	res = f.run("get", "defaults.language", "--json")
	wantCode(t, res, 0)
	fv = decodeJSON[FieldValue](t, res.out)
	if fv.Source != "default" || fv.Modified {
		t.Fatalf("default field value = %+v", fv)
	}

	// Engine config file keys and endpoint file keys carry their own paths.
	res = f.run("get", "engine.alpha.voice", "--json")
	wantCode(t, res, 0)
	if fv := decodeJSON[FieldValue](t, res.out); fv.Value != "en" || fv.Path != f.enginePath || fv.Source != "file" {
		t.Fatalf("engine value = %+v", fv)
	}
	res = f.run("get", "endpoint.null.name", "--json")
	wantCode(t, res, 0)
	if fv := decodeJSON[FieldValue](t, res.out); fv.Value != "null" || fv.Path != f.outPath {
		t.Fatalf("endpoint value = %+v", fv)
	}

	// Root stanza engine fields.
	res = f.run("get", "engines.engine.alpha.enabled", "--json")
	wantCode(t, res, 0)
	if fv := decodeJSON[FieldValue](t, res.out); fv.Value != true || fv.Path != f.rootPath {
		t.Fatalf("engine stanza value = %+v", fv)
	}

	// Unknown selector is a validation failure.
	res = f.run("get", "defaults.bogus")
	wantCode(t, res, 3)
	wantContains(t, res.err, "unknown selector")

	// Plain show quotes strings and annotates source/reload metadata.
	res = f.run("show", "defaults")
	wantCode(t, res, 0)
	wantContains(t, res.out, `defaults.engine = "alpha"`)
	wantContains(t, res.out, "source: file")
	wantContains(t, res.out, "modified")
	wantContains(t, res.out, "path: "+f.rootPath)

	// JSON show returns an array of FieldValue.
	res = f.run("show", "defaults", "--json")
	wantCode(t, res, 0)
	vals := decodeJSON[[]FieldValue](t, res.out)
	found := false
	for _, v := range vals {
		if v.Selector == "defaults.engine" && v.Value == "alpha" && v.Source == "file" {
			found = true
		}
	}
	if !found {
		t.Fatalf("show defaults JSON missing defaults.engine: %+v", vals)
	}

	// Engine and endpoint sections list entries.
	res = f.run("show", "engines", "--json")
	wantCode(t, res, 0)
	vals = decodeJSON[[]FieldValue](t, res.out)
	foundEn := false
	for _, v := range vals {
		if v.Selector == "engines.engine.alpha.config" && v.Value == f.enginePath {
			foundEn = true
		}
	}
	if !foundEn {
		t.Fatalf("show engines missing stanza: %+v", vals)
	}
	res = f.run("show", "endpoints", "--json")
	wantCode(t, res, 0)
	vals = decodeJSON[[]FieldValue](t, res.out)
	foundEP := false
	for _, v := range vals {
		if v.Selector == "endpoint.null.endpoint" && v.Value == "null" {
			foundEP = true
		}
	}
	if !foundEP {
		t.Fatalf("show endpoints missing endpoint: %+v", vals)
	}

	// Status section is available through get/show with source "merged".
	res = f.run("get", "status.files.valid", "--json")
	wantCode(t, res, 0)
	fv = decodeJSON[FieldValue](t, res.out)
	if fv.Source != "merged" || fv.Value != true {
		t.Fatalf("status field value = %+v", fv)
	}

	// Runtime section reports absent runtime.
	res = f.run("show", "runtime", "--json")
	wantCode(t, res, 0)
	vals = decodeJSON[[]FieldValue](t, res.out)
	if len(vals) != 1 || vals[0].Selector != "runtime.identity" || vals[0].Value != "absent" || vals[0].Source != "runtime" {
		t.Fatalf("runtime values = %+v", vals)
	}

	// Live section is strict: unavailable without a server.
	res = f.run("show", "live")
	wantCode(t, res, 4)
	wantContains(t, res.err, "live SSIP unavailable")

	// All section is soft about live.
	res = f.run("show", "--json")
	wantCode(t, res, 0)
	vals = decodeJSON[[]FieldValue](t, res.out)
	hasRuntime := false
	for _, v := range vals {
		if v.Selector == "runtime.identity" {
			hasRuntime = true
		}
		if strings.HasPrefix(v.Selector, "live.") {
			t.Fatalf("unexpected live value without server: %+v", v)
		}
	}
	if !hasRuntime {
		t.Fatal("show --json missing runtime values")
	}

	// With a fake SSIP server, live values carry source "live".
	srv := f.startSSIP()
	res = f.run("show", "live", "--json")
	wantCode(t, res, 0)
	vals = decodeJSON[[]FieldValue](t, res.out)
	hasLive := false
	for _, v := range vals {
		if v.Source != "live" {
			t.Fatalf("live value source = %q (%+v)", v.Source, v)
		}
		if v.Selector == "live.socket_path" && v.Value == f.sockPath {
			hasLive = true
		}
	}
	if !hasLive {
		t.Fatalf("live values missing socket_path: %+v", vals)
	}
	if cmds := srv.commands(); len(cmds) == 0 || cmds[0] != "HELLO" {
		t.Fatalf("SSIP transcript = %v", cmds)
	}

	// get live.* is strict and reports values without quotes.
	res = f.run("get", "live.capabilities.version")
	wantCode(t, res, 0)
	if res.out != "2.7\n" {
		t.Fatalf("live version = %q", res.out)
	}
	res = f.run("get", "live.capabilities.version", "--json")
	wantCode(t, res, 0)
	fv = decodeJSON[FieldValue](t, res.out)
	if fv.Source != "live" || fv.Value != "2.7" || fv.Path != f.sockPath {
		t.Fatalf("live field value = %+v", fv)
	}

	// get status uses a soft live snapshot.
	res = f.run("get", "status.live.available", "--json")
	wantCode(t, res, 0)
	if fv := decodeJSON[FieldValue](t, res.out); fv.Value != true {
		t.Fatalf("status live available = %+v", fv)
	}

	// help and invalid usage paths.
	res = f.run("show", "--live", "defaults")
	wantCode(t, res, 2)
	wantContains(t, res.err, "--live cannot be combined")
	res = f.run("show", "bogus")
	wantCode(t, res, 2)
	wantContains(t, res.err, "unknown show section")
	res = f.run("show", "--section", "defaults", "defaults")
	wantCode(t, res, 2)
	wantContains(t, res.err, "both")
	res = f.run("show", "--section", "defaults", "--json")
	wantCode(t, res, 0)
	res = f.run("get", "a", "b")
	wantCode(t, res, 2)
	res = f.run("show", "defaults", "--help")
	wantCode(t, res, 0)
}

func TestValidateCommand(t *testing.T) {
	f := newTestFixture(t)

	res := f.run("validate")
	wantCode(t, res, 0)
	wantContains(t, res.out, "config: "+f.rootPath+" (source: user)")
	wantContains(t, res.out, "digest: "+f.digest())
	wantContains(t, res.out, "validation: valid")
	wantNotContains(t, res.err, "error:")

	res = f.run("validate", "--json")
	wantCode(t, res, 0)
	rep := decodeJSON[ValidateReport](t, res.out)
	if !rep.Valid || rep.Digest != f.digest() || rep.ConfigPath != f.rootPath ||
		rep.ConfigSource != "user" || rep.Summary != "valid" {
		t.Fatalf("validate report = %+v", rep)
	}
	for _, d := range rep.Diagnostics {
		if d.Severity == "error" {
			t.Fatalf("valid report contains error diagnostic: %+v", d)
		}
	}

	// Quiet keeps the exit code.
	res = f.run("--quiet", "validate")
	wantCode(t, res, 0)

	// Invalid TOML fails with exit 3 and diagnostics.
	testWrite(t, f.rootPath, []byte("[server\nlog_level = \"info\"\n"), 0o600)
	res = f.run("validate")
	wantCode(t, res, 3)
	wantContains(t, res.out, "validation: ")
	wantContains(t, res.err, "error")
	if strings.Contains(res.err, "error: usage") {
		t.Fatalf("unexpected error prefix: %s", res.err)
	}

	res = f.run("validate", "--json")
	wantCode(t, res, 3)
	rep = decodeJSON[ValidateReport](t, res.out)
	if rep.Valid || len(rep.Diagnostics) == 0 {
		t.Fatalf("invalid report = %+v", rep)
	}
	if res.err != "" {
		t.Fatalf("invalid JSON validate stderr = %q, want empty", res.err)
	}

	// Other read commands surface the validation failure.
	res = f.run("show", "defaults")
	wantCode(t, res, 3)
	wantContains(t, res.err, "is invalid")
	wantContains(t, res.err, "error")

	res = f.run("get", "defaults.engine")
	wantCode(t, res, 3)

	// --deep is accepted as a flag (the deep plugin boot check is exercised
	// by the plugin test suites; the stub plugin binary here cannot handshake).
	testWrite(t, f.rootPath, []byte(f.rootText), 0o600)
	res = f.run("validate", "--deep", "--help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "validate [--deep]")
}

func TestDiffCommand(t *testing.T) {
	f := newTestFixture(t)

	// No runtime.
	res := f.run("diff")
	wantCode(t, res, 0)
	wantContains(t, res.out, "files: valid ("+f.digest()+")")
	wantContains(t, res.out, "runtime: not verified (absent)")
	wantContains(t, res.out, "no verified running daemon")

	res = f.run("diff", "--json")
	wantCode(t, res, 0)
	dr := decodeJSON[DiffReport](t, res.out)
	if !dr.Valid || dr.Summary != "valid" || dr.RuntimeVerified || dr.PendingChanges ||
		dr.ConfigDigest != f.digest() || dr.Message != "no verified running daemon" {
		t.Fatalf("diff absent runtime = %+v", dr)
	}

	// Verified running daemon, matching digest.
	f.writeRuntime(3)
	res = f.run("diff", "--json")
	wantCode(t, res, 0)
	dr = decodeJSON[DiffReport](t, res.out)
	if !dr.RuntimeVerified || dr.PendingChanges || dr.ConfigMismatch ||
		dr.RuntimeConfigPath != f.rootPath || dr.RuntimeConfigDigest != f.digest() ||
		!strings.Contains(dr.Message, "no pending changes") || dr.PendingNote != "" {
		t.Fatalf("diff matched = %+v", dr)
	}

	// Digest drift => pending changes with the exact operator note.
	testWrite(t, f.rootPath, []byte(strings.Replace(f.rootText,
		"output_module = \"null\"\n", "output_module = \"null\"\nlanguage = \"ru\"\n", 1)), 0o600)
	res = f.run("diff", "--json")
	wantCode(t, res, 0)
	dr = decodeJSON[DiffReport](t, res.out)
	if !dr.RuntimeVerified || !dr.PendingChanges || dr.PendingNote != PendingNote ||
		dr.Message != PendingNote || dr.ConfigDigest == dr.RuntimeConfigDigest {
		t.Fatalf("diff pending = %+v", dr)
	}
	res = f.run("diff")
	wantCode(t, res, 0)
	wantContains(t, res.out, "pending changes: "+PendingNote)
	wantContains(t, res.out, PendingNote)

	// Invalid files while daemon is verified: exit 3 and previous-config note.
	testWrite(t, f.rootPath, []byte("[server\n"), 0o600)
	res = f.run("diff", "--json")
	wantCode(t, res, 3)
	dr = decodeJSON[DiffReport](t, res.out)
	if dr.Valid || len(dr.Diagnostics) == 0 || dr.PreviousConfigNote != PreviousConfigNote ||
		dr.PendingChanges || dr.Message != "config files are invalid; fix diagnostics before reload" {
		t.Fatalf("diff invalid = %+v", dr)
	}
	res = f.run("diff")
	wantCode(t, res, 3)
	wantContains(t, res.out, "files: invalid")
	wantContains(t, res.out, PreviousConfigNote)
	wantContains(t, res.err, "error")

	testWrite(t, f.rootPath, []byte(f.rootText), 0o600)

	// Stale runtime (process starttime mismatch) is not verified.
	f.writeProc(f.pid, f.ticks+1, f.uid, f.exePath)
	res = f.run("diff", "--json")
	wantCode(t, res, 0)
	dr = decodeJSON[DiffReport](t, res.out)
	if dr.RuntimeVerified || dr.PendingChanges || dr.Message != "no verified running daemon" {
		t.Fatalf("diff stale runtime = %+v", dr)
	}
	res = f.run("diff")
	wantCode(t, res, 0)
	wantContains(t, res.out, "runtime: not verified (stale)")

	// Config path mismatch is reported explicitly.
	f.writeProc(f.pid, f.ticks, f.uid, f.exePath)
	other := filepath.Join(f.base, "other.toml")
	testWrite(t, other, []byte(f.rootText), 0o600)
	rt := f.runtimeRT(4)
	rt.ConfigPath = other
	if err := writeRuntimeFixture(f, rt); err != nil {
		t.Fatal(err)
	}
	res = f.runWith(func(o *Options) { o.Global.ConfigPath = f.rootPath }, "diff", "--json")
	wantCode(t, res, 0)
	dr = decodeJSON[DiffReport](t, res.out)
	if !dr.RuntimeVerified || !dr.ConfigMismatch || dr.MismatchNote == "" ||
		dr.Message != dr.MismatchNote || dr.RuntimeConfigPath != other {
		t.Fatalf("diff mismatch = %+v", dr)
	}
	res = f.runWith(func(o *Options) { o.Global.ConfigPath = f.rootPath }, "diff")
	wantCode(t, res, 0)
	wantContains(t, res.out, "config mismatch: "+dr.MismatchNote)

	res = f.run("diff", "extra")
	wantCode(t, res, 2)
	res = f.run("diff", "--help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "usage: voicego ctl diff")
}

func TestStatusCommand(t *testing.T) {
	f := newTestFixture(t)

	// Absent runtime, no live server.
	res := f.run("status", "--json")
	wantCode(t, res, 0)
	rep := decodeJSON[StatusReport](t, res.out)
	if rep.ConfigPath != f.rootPath || rep.ConfigSource != "user" {
		t.Fatalf("status target = %+v", rep)
	}
	if !rep.Files.Valid || rep.Files.Digest != f.digest() || rep.Files.Summary != "valid" ||
		len(rep.Files.Engines) != 1 || len(rep.Files.Endpoints) != 1 {
		t.Fatalf("status files = %+v", rep.Files)
	}
	if rep.Files.Defaults["engine"] != "alpha" || rep.Files.Defaults["output_module"] != "null" {
		t.Fatalf("status defaults = %+v", rep.Files.Defaults)
	}
	if rep.Runtime.State != "absent" || rep.Runtime.Present || rep.Runtime.Verified || rep.Runtime.Stale {
		t.Fatalf("status runtime = %+v", rep.Runtime)
	}
	if rep.Live.Available || rep.Live.Reason == "" || rep.PendingChanges {
		t.Fatalf("status live/pending = %+v pending=%v", rep.Live, rep.PendingChanges)
	}
	if !strings.Contains(rep.Live.Reason, "live SSIP unavailable") {
		t.Fatalf("live reason = %q", rep.Live.Reason)
	}
	if rep.PreviousConfigNote != "" || rep.ConfigMismatch {
		t.Fatalf("status notes = %+v", rep)
	}

	// Plain output.
	res = f.run("status")
	wantCode(t, res, 0)
	wantContains(t, res.out, "config: "+f.rootPath+" (source: user)")
	wantContains(t, res.out, "files: valid ("+f.digest()+")")
	wantContains(t, res.out, "defaults: engine=alpha")
	wantContains(t, res.out, "engines: alpha(root,enabled)")
	wantContains(t, res.out, "endpoints: null(null,default)")
	wantContains(t, res.out, "runtime: absent")
	wantContains(t, res.out, "live: unavailable")

	// --require-live fails with exit 4 when unavailable.
	res = f.run("status", "--require-live")
	wantCode(t, res, 4)
	wantContains(t, res.err, "live SSIP required")
	wantContains(t, res.out, "runtime: absent")

	res = f.run("status", "--require-live", "--json")
	wantCode(t, res, 4)
	if res.err != "" {
		t.Fatalf("JSON require-live stderr = %q", res.err)
	}
	_ = decodeJSON[StatusReport](t, res.out)

	// Quiet writes nothing to stdout.
	res = f.run("--quiet", "status")
	wantCode(t, res, 0)
	if res.out != "" {
		t.Fatalf("quiet status stdout = %q", res.out)
	}

	// Live server populates the snapshot.
	srv := f.startSSIP()
	res = f.run("status", "--require-live", "--json")
	wantCode(t, res, 0)
	rep = decodeJSON[StatusReport](t, res.out)
	if !rep.Live.Available || rep.Live.Socket != f.sockPath || rep.Live.Snapshot == nil ||
		rep.Live.Snapshot.Capabilities.Version != "2.7" || len(rep.Live.Snapshot.Engines) != 1 {
		t.Fatalf("status live = %+v", rep.Live)
	}
	for _, cmd := range srv.commands() {
		upper := strings.ToUpper(cmd)
		if strings.HasPrefix(upper, "SET ") || strings.HasPrefix(upper, "SPEAK") ||
			strings.HasPrefix(upper, "STOP") || strings.HasPrefix(upper, "CANCEL") {
			t.Fatalf("ctl status issued mutating SSIP command %q", cmd)
		}
	}
	res = f.run("status")
	wantCode(t, res, 0)
	wantContains(t, res.out, "live: connected "+f.sockPath+" (version 2.7, 1 engine(s),")

	// Verified runtime with matching digest.
	f.writeRuntime(5)
	res = f.run("status", "--json")
	wantCode(t, res, 0)
	rep = decodeJSON[StatusReport](t, res.out)
	rs := rep.Runtime
	if rs.State != "verified" || !rs.Verified || !rs.Present || rs.Stale ||
		rs.PID != f.pid || rs.Exe != f.exePath || rs.Generation != 5 ||
		rs.ConfigPath != f.rootPath || rs.ConfigDigest != f.digest() ||
		rs.UnixSocket != f.sockPath || rs.UptimeSeconds != 300 ||
		rs.StartedAt != f.startedAt.Format("2006-01-02T15:04:05Z07:00") ||
		len(rs.Engines) != 1 || rs.Engines[0].Name != "alpha" {
		t.Fatalf("status runtime verified = %+v", rs)
	}
	res = f.run("status")
	wantCode(t, res, 0)
	wantContains(t, res.out, "runtime: verified (pid 424242")
	wantContains(t, res.out, "engine alpha: READY")

	// Pending changes after disk drift.
	testWrite(t, f.rootPath, []byte(strings.Replace(f.rootText,
		"output_module = \"null\"\n", "output_module = \"null\"\nlanguage = \"ru\"\n", 1)), 0o600)
	res = f.run("status", "--json")
	wantCode(t, res, 0)
	rep = decodeJSON[StatusReport](t, res.out)
	if !rep.PendingChanges || rep.PendingNote != PendingNote {
		t.Fatalf("status pending = %+v", rep)
	}
	res = f.run("status")
	wantCode(t, res, 0)
	wantContains(t, res.out, "pending changes: "+PendingNote)

	// Invalid files while daemon is verified: exit 3 and previous-config note.
	testWrite(t, f.rootPath, []byte("[server\n"), 0o600)
	res = f.run("status", "--json")
	wantCode(t, res, 3)
	rep = decodeJSON[StatusReport](t, res.out)
	if rep.Files.Valid || len(rep.Files.Diagnostics) == 0 ||
		rep.PreviousConfigNote != PreviousConfigNote || rep.Runtime.State != "verified" {
		t.Fatalf("status invalid = %+v", rep)
	}
	res = f.run("status")
	wantCode(t, res, 3)
	wantContains(t, res.out, "files: invalid")
	wantContains(t, res.out, PreviousConfigNote)
	wantContains(t, res.err, "error")

	// Stale runtime (identity mismatch).
	testWrite(t, f.rootPath, []byte(f.rootText), 0o600)
	f.writeProc(f.pid, f.ticks+7, f.uid, f.exePath)
	res = f.run("status", "--json")
	wantCode(t, res, 0)
	rep = decodeJSON[StatusReport](t, res.out)
	rs = rep.Runtime
	if rs.State != "stale" || rs.Verified || !rs.Present || !rs.Stale ||
		rs.PID != f.pid || rs.Exe != "" || rs.Generation != 0 || rs.Reason == "" {
		t.Fatalf("status stale = %+v", rs)
	}
	res = f.run("status")
	wantCode(t, res, 0)
	wantContains(t, res.out, "runtime: stale runtime.json (pid 424242)")

	// Missing process (dead pid) is also stale.
	f.writeProc(f.pid, f.ticks, f.uid, f.exePath)
	if err := os.RemoveAll(filepath.Join(f.procRoot, "424242")); err != nil {
		t.Fatal(err)
	}
	res = f.run("status", "--json")
	wantCode(t, res, 0)
	if rep := decodeJSON[StatusReport](t, res.out); rep.Runtime.State != "stale" {
		t.Fatalf("status dead pid runtime = %+v", rep.Runtime)
	}
	f.writeProc(f.pid, f.ticks, f.uid, f.exePath)

	// Config path mismatch with explicit target.
	other := filepath.Join(f.base, "other.toml")
	testWrite(t, other, []byte(f.rootText), 0o600)
	rt := f.runtimeRT(6)
	rt.ConfigPath = other
	if err := writeRuntimeFixture(f, rt); err != nil {
		t.Fatal(err)
	}
	res = f.runWith(func(o *Options) { o.Global.ConfigPath = f.rootPath }, "status", "--json")
	wantCode(t, res, 0)
	rep = decodeJSON[StatusReport](t, res.out)
	if !rep.ConfigMismatch || rep.MismatchNote == "" || !rep.Runtime.Verified {
		t.Fatalf("status mismatch = %+v", rep)
	}
	res = f.runWith(func(o *Options) { o.Global.ConfigPath = f.rootPath }, "status")
	wantCode(t, res, 0)
	wantContains(t, res.out, "config mismatch: "+rep.MismatchNote)

	// Runtime resolution: without explicit --config, runtime.config_path wins.
	res = f.run("status", "--json")
	wantCode(t, res, 0)
	rep = decodeJSON[StatusReport](t, res.out)
	if rep.ConfigPath != other || rep.ConfigSource != "runtime" || rep.ConfigMismatch {
		t.Fatalf("status runtime-sourced target = %+v", rep)
	}

	res = f.run("status", "extra")
	wantCode(t, res, 2)
	res = f.run("status", "--help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "usage: voicego ctl status")
}

func TestVoicesCommand(t *testing.T) {
	f := newTestFixture(t)

	// Unavailable socket => exit 4.
	res := f.run("voices")
	wantCode(t, res, 4)
	wantContains(t, res.err, "daemon socket unavailable")

	// Invalid socket config (unix disabled) => exit 4 with config reason.
	disabled := strings.Replace(f.rootText, "enabled = true\npath =", "enabled = false\npath =", 1)
	tmp := newTestFixture(t)
	testWrite(t, tmp.rootPath, []byte(disabled), 0o600)
	res = tmp.run("voices")
	wantCode(t, res, 4)
	wantContains(t, res.err, "unix transport is disabled")

	// Live server present.
	srv := f.startSSIP()
	res = f.run("voices")
	wantCode(t, res, 0)
	wantContains(t, res.out, "source: live ("+f.sockPath+")")
	wantContains(t, res.out, "languages:")
	wantContains(t, res.out, "en\tEnglish")
	wantContains(t, res.out, "voices:")
	wantContains(t, res.out, "en\tmale")
	wantContains(t, res.out, "synthesis voices:")
	wantContains(t, res.out, "en\tEnglish\tm1")

	// Engine argument narrows X-LANGUAGES/X-VOICES.
	res = f.run("voices", "alpha", "--json")
	wantCode(t, res, 0)
	snap := decodeJSON[ssipclient.Snapshot](t, res.out)
	if snap.RequestedEngine != "alpha" || len(snap.Languages) != 2 || len(snap.Voices) != 2 ||
		len(snap.SynthesisVoices) != 1 || len(snap.Engines) != 0 {
		t.Fatalf("voices snapshot = %+v", snap)
	}
	// The Voices transcript only issues allowlisted read-only verbs.
	allowed := map[string]bool{
		"HELLO": true, "QUIT": true, "BYE": true, "X-LANGUAGES": true,
		"X-VOICES": true, "LIST SYNTHESIS_VOICES": true,
	}
	for _, cmd := range srv.commands() {
		if strings.HasPrefix(cmd, "X-LANGUAGES") || strings.HasPrefix(cmd, "X-VOICES") {
			continue
		}
		if !allowed[cmd] && cmd != "LIST SYNTHESIS_VOICES" {
			t.Fatalf("unexpected SSIP command %q", cmd)
		}
	}

	// A per-verb SSIP error makes voices fail with exit 3.
	srv.setFail("X-VOICES", "voices unavailable")
	res = f.run("voices", "--json")
	wantCode(t, res, 3)
	snap = decodeJSON[ssipclient.Snapshot](t, res.out)
	if snap.Errors["X-VOICES"] == "" {
		t.Fatalf("expected X-VOICES error in snapshot: %+v", snap.Errors)
	}
	res = f.run("voices")
	wantCode(t, res, 3)
	wantContains(t, res.err, "live error X-VOICES")
	wantContains(t, res.out, "source: live")

	// Quiet suppresses plain output but still exits cleanly.
	srv.setFail("X-VOICES", "")
	res = f.runWith(func(o *Options) { o.Global.Quiet = true }, "voices")
	wantCode(t, res, 0)
	if res.out != "" {
		t.Fatalf("quiet voices stdout = %q", res.out)
	}

	res = f.run("voices", "a", "b")
	wantCode(t, res, 2)
	res = f.run("voices", "--help")
	wantCode(t, res, 0)
	wantContains(t, res.out, "usage: voicego ctl voices")
}

func writeRuntimeFixture(f *testFixture, rt *runtime.RuntimeFile) error {
	f.t.Helper()
	return runtime.WriteRuntimeFile(f.paths.RuntimeFile(), rt)
}
