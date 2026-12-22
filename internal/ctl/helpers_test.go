package ctl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/configedit"
	"voicego/internal/runtime"
	"voicego/internal/ssipclient"
)

func testMkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func testWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir parent %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func testRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func quoteTOML(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func shortTempDir(t *testing.T, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", pattern)
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("chmod %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type sigCall struct {
	pid int
	sig syscall.Signal
}

type fakeSignaler struct {
	mu    sync.Mutex
	calls []sigCall
	err   error
	hook  func(pid int, sig syscall.Signal)
}

func (s *fakeSignaler) Signal(pid int, sig syscall.Signal) error {
	s.mu.Lock()
	s.calls = append(s.calls, sigCall{pid: pid, sig: sig})
	hook := s.hook
	err := s.err
	s.mu.Unlock()
	if hook != nil {
		hook(pid, sig)
	}
	return err
}

func (s *fakeSignaler) recorded() []sigCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sigCall(nil), s.calls...)
}

func (s *fakeSignaler) setHook(fn func(pid int, sig syscall.Signal)) {
	s.mu.Lock()
	s.hook = fn
	s.mu.Unlock()
}

func (s *fakeSignaler) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func (s *fakeSignaler) reset() {
	s.mu.Lock()
	s.calls = nil
	s.hook = nil
	s.err = nil
	s.mu.Unlock()
}

// fakeSSIP is a minimal read-only SSIP server for ctl integration tests.
type fakeSSIP struct {
	t    *testing.T
	ln   net.Listener
	path string
	mu   sync.Mutex
	cmds []string
	fail map[string]string
	wg   sync.WaitGroup
}

func newFakeSSIP(t *testing.T, path string) *fakeSSIP {
	t.Helper()
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen %s: %v", path, err)
	}
	s := &fakeSSIP{t: t, ln: ln, path: path}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.close)
	return s
}

func (s *fakeSSIP) close() {
	_ = s.ln.Close()
	s.wg.Wait()
	_ = os.Remove(s.path)
}

func (s *fakeSSIP) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				cmd := sc.Text()
				s.mu.Lock()
				s.cmds = append(s.cmds, cmd)
				failMsg, denied := s.fail[cmd]
				s.mu.Unlock()
				var lines []string
				if denied {
					lines = []string{"403 ERR " + failMsg}
				} else if strings.HasPrefix(cmd, "X-LANGUAGES") {
					lines = okSSIP("en English", "ru Russian")
				} else if strings.HasPrefix(cmd, "X-VOICES") {
					lines = okSSIP("en male", "en-us female lazy")
				} else {
					switch cmd {
					case "HELLO":
						lines = okSSIP("voicego 2.7")
					case "X-CAPABILITIES":
						lines = okSSIP(
							"version: 2.7",
							"framing: text",
							"transport: unix; tls=false",
							"mtls: false",
							"engine: alpha",
						)
					case "X-ENGINES":
						lines = okSSIP("alpha enabled default")
					case "LIST OUTPUT_MODULES":
						lines = okSSIP("null")
					case "LIST SYNTHESIS_VOICES":
						lines = okSSIP("en\tEnglish\tm1")
					case "QUIT", "BYE":
						lines = []string{"250 OK"}
					default:
						if strings.HasPrefix(cmd, "GET ") {
							lines = okSSIP("live-" + strings.TrimPrefix(cmd, "GET "))
						} else {
							lines = []string{"403 ERR not allowed"}
						}
					}
				}
				for _, l := range lines {
					if _, err := c.Write([]byte(l + "\n")); err != nil {
						return
					}
				}
				if cmd == "QUIT" || cmd == "BYE" {
					return
				}
			}
		}(conn)
	}
}

func okSSIP(lines ...string) []string {
	out := make([]string, 0, len(lines)+1)
	for _, l := range lines {
		out = append(out, "250-"+l)
	}
	return append(out, "250 OK")
}

func (s *fakeSSIP) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

func (s *fakeSSIP) setFail(cmd, msg string) {
	s.mu.Lock()
	if s.fail == nil {
		s.fail = map[string]string{}
	}
	if msg == "" {
		delete(s.fail, cmd)
	} else {
		s.fail[cmd] = msg
	}
	s.mu.Unlock()
}

type testFixture struct {
	t          *testing.T
	base       string
	paths      configedit.Paths
	rootPath   string
	outPath    string
	enginePath string
	rootText   string
	outText    string
	engineText string
	pluginDir  string

	sockPath string
	env      map[string]string

	pid       int
	ticks     uint64
	bootID    string
	exePath   string
	uid       int
	procRoot  string
	selfPID   int
	startedAt time.Time
	now       time.Time
	sig       *fakeSignaler
	ssip      *fakeSSIP
}

func newTestFixture(t *testing.T) *testFixture {
	t.Helper()
	base := t.TempDir()
	testMkdir(t, base, 0o700)
	// Sockets live in a short directory so transports.unix.path stays under
	// the 100-byte limit even for long subtest names.
	runtimeBase := shortTempDir(t, "vgc-")

	paths := configedit.Paths{
		Home:        filepath.Join(base, "home"),
		ConfigHome:  filepath.Join(base, "config"),
		DataHome:    filepath.Join(base, "data"),
		StateHome:   filepath.Join(base, "state"),
		CacheHome:   filepath.Join(base, "cache"),
		RuntimeBase: runtimeBase,
	}
	for _, d := range []string{paths.Home, paths.ConfigHome, paths.DataHome, paths.StateHome, paths.CacheHome, paths.RuntimeBase} {
		testMkdir(t, d, 0o700)
	}

	env := map[string]string{
		"HOME":            paths.Home,
		"XDG_CONFIG_HOME": paths.ConfigHome,
		"XDG_DATA_HOME":   paths.DataHome,
		"XDG_STATE_HOME":  paths.StateHome,
		"XDG_CACHE_HOME":  paths.CacheHome,
		"XDG_RUNTIME_DIR": paths.RuntimeBase,
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	// Make sure ambient editor/config env does not leak into tests.
	for _, k := range []string{"VISUAL", "EDITOR", "VOICEGO_CONFIG", "NO_COLOR"} {
		t.Setenv(k, "")
		delete(env, k)
	}

	confDir := paths.ConfigDir()
	testMkdir(t, confDir, 0o700)
	rootPath := filepath.Join(confDir, "voicego.toml")
	outPath := filepath.Join(confDir, "output-null.toml")
	enginePath := paths.EngineConfigPath("alpha")
	testMkdir(t, filepath.Dir(enginePath), 0o700)
	sock := filepath.Join(paths.RuntimeBase, "t.sock")
	pluginDir := filepath.Join(base, "plugins")
	testMkdir(t, pluginDir, 0o700)
	engineBin := filepath.Join(pluginDir, "voicego-engine-alpha")
	testWrite(t, engineBin, []byte("#!/bin/sh\nexit 0\n"), 0o755)

	rootText := "# voicego test config\n" +
		"[transports.unix]\n" +
		"enabled = true\n" +
		"path = " + quoteTOML(sock) + "\n" +
		"\n" +
		"[server]\n" +
		"# keep this comment\n" +
		"log_level = \"info\"\n" +
		"\n" +
		"[engines]\n" +
		"plugin_dir = " + quoteTOML(pluginDir) + "\n" +
		"\n" +
		"[defaults]\n" +
		"engine = \"alpha\"\n" +
		"output_module = \"null\"\n" +
		"\n" +
		"[[include.output]]\n" +
		"path = " + quoteTOML(outPath) + "\n" +
		"\n" +
		"[[engines.engine]]\n" +
		"name = \"alpha\"\n" +
		"enabled = true\n" +
		"config = " + quoteTOML(enginePath) + "\n"
	outText := "# output endpoint\nname = \"null\"\nendpoint = \"null\"\n"
	engineText := "voice = \"en\"\n"

	testWrite(t, rootPath, []byte(rootText), 0o600)
	testWrite(t, outPath, []byte(outText), 0o600)
	testWrite(t, enginePath, []byte(engineText), 0o600)

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	f := &testFixture{
		t:          t,
		base:       base,
		paths:      paths,
		rootPath:   rootPath,
		outPath:    outPath,
		enginePath: enginePath,
		rootText:   rootText,
		outText:    outText,
		engineText: engineText,
		pluginDir:  pluginDir,
		sockPath:   sock,
		env:        env,
		pid:        424242,
		ticks:      987654321,
		bootID:     "11111111-2222-3333-4444-555555555555",
		exePath:    filepath.Join(base, "bin", "voicegod"),
		uid:        os.Geteuid(),
		procRoot:   filepath.Join(base, "proc"),
		selfPID:    999999,
		startedAt:  now.Add(-5 * time.Minute),
		now:        now,
		sig:        &fakeSignaler{},
	}
	testWrite(t, f.exePath, []byte("#!/bin/sh\n"), 0o755)
	f.writeProc(f.pid, f.ticks, f.uid, f.exePath)
	testWrite(t, filepath.Join(f.procRoot, "sys", "kernel", "random", "boot_id"), []byte(f.bootID+"\n"), 0o644)
	return f
}

func (f *testFixture) writeProc(pid int, start uint64, uid int, exe string) {
	f.t.Helper()
	dir := filepath.Join(f.procRoot, fmt.Sprintf("%d", pid))
	testMkdir(f.t, dir, 0o700)
	if err := os.Remove(filepath.Join(dir, "exe")); err != nil && !os.IsNotExist(err) {
		f.t.Fatalf("remove exe link: %v", err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
		f.t.Fatalf("symlink exe: %v", err)
	}
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[19] = fmt.Sprintf("%d", start)
	stat := fmt.Sprintf("%d (voicegod) %s\n", pid, strings.Join(fields, " "))
	testWrite(f.t, filepath.Join(dir, "stat"), []byte(stat), 0o644)
	status := fmt.Sprintf("Name:\tvoicegod\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	testWrite(f.t, filepath.Join(dir, "status"), []byte(status), 0o644)
}

func (f *testFixture) digest() string {
	f.t.Helper()
	loaded, err := config.LoadWithOverlay(context.Background(), f.rootPath, nil)
	if err != nil {
		f.t.Fatalf("LoadWithOverlay: %v", err)
	}
	return config.DigestInputs(loaded)
}

func (f *testFixture) runtimeRT(gen uint64) *runtime.RuntimeFile {
	return &runtime.RuntimeFile{
		SchemaVersion:  runtime.SchemaVersion,
		PID:            f.pid,
		Exe:            f.exePath,
		StartTimeTicks: f.ticks,
		BootID:         f.bootID,
		UID:            f.uid,
		ConfigPath:     f.rootPath,
		ConfigDigest:   f.digest(),
		Generation:     gen,
		StartedAt:      f.startedAt,
		UpdatedAt:      f.now,
		Transport:      runtime.Transport{UnixSocket: f.sockPath},
		Engines: []runtime.EngineRuntime{
			{Name: "alpha", State: "READY"},
		},
	}
}

func (f *testFixture) writeRuntime(gen uint64) *runtime.RuntimeFile {
	f.t.Helper()
	rt := f.runtimeRT(gen)
	if err := runtime.WriteRuntimeFile(f.paths.RuntimeFile(), rt); err != nil {
		f.t.Fatalf("WriteRuntimeFile: %v", err)
	}
	return rt
}

// writeReload completes a reload on generation gen with the given outcome and
// optional record mutation, writing runtime.json atomically.
func (f *testFixture) writeReload(gen uint64, outcome string, mutate func(*runtime.ReloadRecord)) *runtime.RuntimeFile {
	f.t.Helper()
	rt := f.runtimeRT(gen)
	rec := &runtime.ReloadRecord{
		Generation:  gen,
		RequestedAt: f.now,
		FinishedAt:  f.now.Add(10 * time.Millisecond),
		Outcome:     outcome,
	}
	if mutate != nil {
		mutate(rec)
	}
	rt.LastReload = rec
	rt.UpdatedAt = f.now.Add(10 * time.Millisecond)
	if err := runtime.WriteRuntimeFile(f.paths.RuntimeFile(), rt); err != nil {
		f.t.Fatalf("WriteRuntimeFile: %v", err)
	}
	return rt
}

func (f *testFixture) startSSIP() *fakeSSIP {
	f.t.Helper()
	f.ssip = newFakeSSIP(f.t, f.sockPath)
	return f.ssip
}

func (f *testFixture) options() Options {
	return Options{
		In:  strings.NewReader(""),
		Out: &bytes.Buffer{},
		Err: &bytes.Buffer{},
		Getenv: func(k string) string {
			if v, ok := f.env[k]; ok {
				return v
			}
			return ""
		},
		Now:       func() time.Time { return f.now },
		EUID:      f.uid,
		SetEUID:   true,
		SelfPID:   f.selfPID,
		ProcRoot:  f.procRoot,
		Signaler:  f.sig,
		Version:   "test",
		StdinTTY:  false,
		StdoutTTY: false,
	}
}

type runResult struct {
	code int
	out  string
	err  string
}

func (f *testFixture) run(args ...string) runResult {
	return f.runWith(nil, args...)
}

func (f *testFixture) runWith(mod func(*Options), args ...string) runResult {
	f.t.Helper()
	opts := f.options()
	if mod != nil {
		mod(&opts)
	}
	return runOpts(f.t, opts, args...)
}

func runOpts(t *testing.T, opts Options, args ...string) runResult {
	t.Helper()
	out := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	if opts.Out == nil {
		opts.Out = out
	} else {
		out = opts.Out.(*bytes.Buffer)
	}
	if opts.Err == nil {
		opts.Err = errBuf
	} else {
		errBuf = opts.Err.(*bytes.Buffer)
	}
	code := Run(context.Background(), args, opts)
	return runResult{code: code, out: out.String(), err: errBuf.String()}
}

func decodeJSON[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("decode JSON %q: %v", s, err)
	}
	return v
}

func wantCode(t *testing.T, res runResult, code int) {
	t.Helper()
	if res.code != code {
		t.Fatalf("exit code = %d, want %d\nstdout: %s\nstderr: %s", res.code, code, res.out, res.err)
	}
}

func wantContains(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Fatalf("output does not contain %q:\n%s", needle, haystack)
	}
}

func wantNotContains(t *testing.T, haystack, needle string) {
	t.Helper()
	if strings.Contains(haystack, needle) {
		t.Fatalf("output unexpectedly contains %q:\n%s", needle, haystack)
	}
}

func decodeSnapshot(t *testing.T, s string) *ssipclient.Snapshot {
	t.Helper()
	return decodeJSON[*ssipclient.Snapshot](t, s)
}
