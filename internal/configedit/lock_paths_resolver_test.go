package configedit

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
)

func TestAcquireLockLifecycleAndTimeout(t *testing.T) {
	base := t.TempDir()
	lockPath := filepath.Join(base, "state", "voicego", "mutation.lock")

	lock, err := AcquireLock(lockPath, 0)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if lock.Path() != lockPath {
		t.Fatalf("Lock.Path() = %q, want %q", lock.Path(), lockPath)
	}
	if fi, err := os.Stat(filepath.Dir(lockPath)); err != nil {
		t.Fatalf("stat state dir: %v", err)
	} else if fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %o, want 0700", fi.Mode().Perm())
	}
	if fi, err := os.Stat(lockPath); err != nil {
		t.Fatalf("stat lock file: %v", err)
	} else if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock file mode = %v, want regular 0600", fi.Mode())
	}
	wantPID := strings.TrimSpace(string(testRead(t, lockPath)))
	if wantPID != strconv.Itoa(os.Getpid()) {
		t.Fatalf("lock pid = %q, want %d", wantPID, os.Getpid())
	}

	// Immediate second acquisition reports the holder PID.
	_, err = AcquireLock(lockPath, 0)
	wantExit(t, err, ExitConflict)
	if !strings.Contains(err.Error(), "another voicego operation is running") ||
		!strings.Contains(err.Error(), "pid "+wantPID) {
		t.Fatalf("busy error = %v", err)
	}

	// A non-numeric or empty pid file still reports busy, without a pid.
	if err := os.Truncate(lockPath, 0); err != nil {
		t.Fatal(err)
	}
	_, err = AcquireLock(lockPath, 0)
	wantExit(t, err, ExitConflict)
	if strings.Contains(err.Error(), "(pid") {
		t.Fatalf("empty pid unexpectedly reported: %v", err)
	}
	if err := os.WriteFile(lockPath, []byte("not-a-pid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = AcquireLock(lockPath, 0)
	wantExit(t, err, ExitConflict)
	if strings.Contains(err.Error(), "(pid") {
		t.Fatalf("garbage pid unexpectedly reported: %v", err)
	}

	// Positive timeout retries until the deadline and then conflicts.
	start := time.Now()
	_, err = AcquireLock(lockPath, 60*time.Millisecond)
	wantExit(t, err, ExitConflict)
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Fatalf("timeout acquisition returned too early: %v", elapsed)
	}

	lock.Release()
	lock.Release() // idempotent
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file removed on release: %v", err)
	}

	// Reacquire after release and restore the pid payload.
	reacquired, err := AcquireLock(lockPath, 0)
	if err != nil {
		t.Fatalf("reacquire: %v", err)
	}
	if got := strings.TrimSpace(string(testRead(t, lockPath))); got != strconv.Itoa(os.Getpid()) {
		t.Fatalf("reacquired pid = %q", got)
	}
	reacquired.Release()

	// A positive timeout succeeds once a concurrent holder releases.
	holder, err := AcquireLock(lockPath, 0)
	if err != nil {
		t.Fatalf("holder: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(40 * time.Millisecond)
		holder.Release()
		close(released)
	}()
	start = time.Now()
	waiter, err := AcquireLock(lockPath, time.Second)
	if err != nil {
		t.Fatalf("waiter: %v", err)
	}
	elapsed := time.Since(start)
	<-released
	waiter.Release()
	if elapsed < 25*time.Millisecond {
		t.Fatalf("waiter acquired before holder release: %v", elapsed)
	}
}

func TestAcquireLockRejectsUnsafePathsAndErrors(t *testing.T) {
	if _, err := AcquireLock("", 0); err == nil {
		t.Fatal("empty lock path accepted")
	} else {
		wantExit(t, err, ExitOperational)
		if !strings.Contains(err.Error(), "empty lock path") {
			t.Fatalf("empty path error = %v", err)
		}
	}

	base := t.TempDir()
	realPath := filepath.Join(base, "real.lock")
	testWrite(t, realPath, []byte("sentinel\n"), 0o600)
	linkPath := filepath.Join(base, "link.lock")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(linkPath, 0); err == nil {
		t.Fatal("symlink lock path accepted")
	} else {
		wantExit(t, err, ExitOperational)
		if !strings.Contains(err.Error(), "open lock file") {
			t.Fatalf("symlink error = %v", err)
		}
	}
	if got := string(testRead(t, realPath)); got != "sentinel\n" {
		t.Fatalf("symlink target modified: %q", got)
	}

	fifoPath := filepath.Join(base, "fifo.lock")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := AcquireLock(fifoPath, 0); err == nil {
		t.Fatal("fifo lock path accepted")
	} else {
		wantExit(t, err, ExitConflict)
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("fifo error = %v", err)
		}
	}

	// A pre-existing broad-mode lock file is tightened to 0600.
	widePath := filepath.Join(base, "wide.lock")
	testWrite(t, widePath, nil, 0o666)
	wideLock, err := AcquireLock(widePath, 0)
	if err != nil {
		t.Fatalf("wide lock: %v", err)
	}
	defer wideLock.Release()
	if fi, err := os.Stat(widePath); err != nil {
		t.Fatalf("stat wide lock: %v", err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("wide lock mode = %o, want 0600", fi.Mode().Perm())
	}

	var nilLock *Lock
	nilLock.Release()
	if nilLock.Path() != "" {
		t.Fatalf("nil lock path = %q", nilLock.Path())
	}
	var zeroLock Lock
	zeroLock.Release()
}

func TestServiceViewsFallBackWhenLockBusy(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	lock, err := AcquireLock(f.paths.MutationLock(), 0)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	defer lock.Release()

	// Read-only views wait for the 200ms grace period and then proceed without
	// reconciliation while the lock remains held.
	start := time.Now()
	loaded, err := f.svc.Load(ctx)
	loadElapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Load with busy lock: %v", err)
	}
	if loaded == nil || loaded.Root.Defaults.Engine != "alpha" {
		t.Fatalf("loaded config = %+v", loaded)
	}
	if loadElapsed < 150*time.Millisecond {
		t.Fatalf("Load did not wait for read-only grace period: %v", loadElapsed)
	}

	// The view did not release the holder's lock.
	if _, err := AcquireLock(f.paths.MutationLock(), 0); err == nil {
		t.Fatal("lock acquired while still held")
	} else {
		wantExit(t, err, ExitConflict)
	}

	start = time.Now()
	backups, err := f.svc.Backups(ctx)
	backupElapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Backups with busy lock: %v", err)
	}
	if len(backups) != 0 {
		t.Fatalf("unexpected backups: %+v", backups)
	}
	if backupElapsed < 150*time.Millisecond {
		t.Fatalf("Backups did not wait for read-only grace period: %v", backupElapsed)
	}

	// Context cancellation is honoured before touching the lock.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	if _, err := f.svc.Load(canceled); err == nil {
		t.Fatal("canceled Load succeeded")
	} else {
		wantExit(t, err, ExitOperational)
		if !strings.Contains(err.Error(), "context") {
			t.Fatalf("canceled Load error = %v", err)
		}
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("canceled Load waited %v", elapsed)
	}
}

func TestResolvePathsFromEnvXDGRules(t *testing.T) {
	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	p, err := ResolvePathsFromEnv(envMap(map[string]string{
		"HOME":            "  /home/alice/ ",
		"XDG_CONFIG_HOME": " /x/config/ ",
		"XDG_DATA_HOME":   "/x//data/.",
		"XDG_STATE_HOME":  "/x/state/",
		"XDG_CACHE_HOME":  "/x/cache/",
		"XDG_RUNTIME_DIR": "/run/user/1000/",
	}))
	if err != nil {
		t.Fatalf("ResolvePathsFromEnv: %v", err)
	}
	want := Paths{
		Home:        "/home/alice",
		ConfigHome:  "/x/config",
		DataHome:    "/x/data",
		StateHome:   "/x/state",
		CacheHome:   "/x/cache",
		RuntimeBase: "/run/user/1000",
	}
	if p != want {
		t.Fatalf("paths = %+v, want %+v", p, want)
	}
	if got := p.StagingDir(); got != "/x/cache/voicego/tmp" {
		t.Fatalf("StagingDir = %q, want /x/cache/voicego/tmp", got)
	}

	// Relative, empty and root XDG values fall back to HOME defaults.
	p, err = ResolvePathsFromEnv(envMap(map[string]string{
		"HOME":            "/home/alice",
		"XDG_CONFIG_HOME": "relative/config",
		"XDG_DATA_HOME":   "/",
		"XDG_STATE_HOME":  "   ",
		"XDG_CACHE_HOME":  "/tmp/..",
		"XDG_RUNTIME_DIR": "/",
	}))
	if err != nil {
		t.Fatalf("fallback ResolvePathsFromEnv: %v", err)
	}
	want = Paths{
		Home:        "/home/alice",
		ConfigHome:  "/home/alice/.config",
		DataHome:    "/home/alice/.local/share",
		StateHome:   "/home/alice/.local/state",
		CacheHome:   "/home/alice/.cache",
		RuntimeBase: "",
	}
	if p != want {
		t.Fatalf("fallback paths = %+v, want %+v", p, want)
	}

	if rt, err := ResolvePathsFromEnv(envMap(map[string]string{
		"HOME":            "/home/alice",
		"XDG_RUNTIME_DIR": "relative/run",
	})); err != nil || rt.RuntimeBase != "" {
		t.Fatalf("relative runtime dir = %+v, %v", rt, err)
	}

	for _, badHome := range []string{"", "   ", "/", "relative/home", "//", "/tmp/.."} {
		if _, err := ResolvePathsFromEnv(envMap(map[string]string{"HOME": badHome})); err == nil {
			t.Errorf("HOME %q accepted", badHome)
		} else {
			wantExit(t, err, ExitOperational)
			if !strings.Contains(err.Error(), "HOME is missing or unusable") {
				t.Errorf("HOME %q error = %v", badHome, err)
			}
		}
	}
}

func TestWithDefaultsRuntimeAndLayout(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cfg := filepath.Join(base, "cfg")
	data := filepath.Join(base, "data")
	state := filepath.Join(base, "state")
	cache := filepath.Join(base, "cache")
	runtime := filepath.Join(base, "run")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_RUNTIME_DIR", runtime)

	envPaths, err := ResolvePaths()
	if err != nil {
		t.Fatalf("ResolvePaths: %v", err)
	}
	if got, err := (Paths{}).withDefaults(); err != nil || got != envPaths {
		t.Fatalf("zero withDefaults = %+v, %v; want %+v", got, err, envPaths)
	}

	customCfg := filepath.Join(base, "custom-cfg")
	partial := Paths{ConfigHome: customCfg}
	wantPartial := envPaths
	wantPartial.ConfigHome = customCfg
	if got, err := partial.withDefaults(); err != nil || got != wantPartial {
		t.Fatalf("partial withDefaults = %+v, %v; want %+v", got, err, wantPartial)
	}

	// An explicitly complete Paths set works even when HOME is unusable.
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	explicit := Paths{
		ConfigHome: "/cfg",
		DataHome:   "/data",
		StateHome:  "/state",
		CacheHome:  "/cache",
	}
	if got, err := explicit.withDefaults(); err != nil || got != explicit {
		t.Fatalf("explicit withDefaults = %+v, %v; want %+v", got, err, explicit)
	}
	if _, err := (Paths{ConfigHome: "/cfg"}).withDefaults(); err == nil {
		t.Fatal("partial Paths with unusable HOME accepted")
	} else {
		wantExit(t, err, ExitOperational)
	}
	if _, err := (Paths{}).withDefaults(); err == nil {
		t.Fatal("zero Paths with unusable HOME accepted")
	}

	p := Paths{
		Home:        home,
		ConfigHome:  cfg,
		DataHome:    data,
		StateHome:   state,
		CacheHome:   cache,
		RuntimeBase: runtime,
	}
	layout := []struct {
		name string
		got  string
		want string
	}{
		{"ConfigDir", p.ConfigDir(), filepath.Join(cfg, "voicego")},
		{"RootConfig", p.RootConfig(), filepath.Join(cfg, "voicego", "voicego.toml")},
		{"SystemRootConfig", p.SystemRootConfig(), "/etc/voicego/voicego.toml"},
		{"EngineConfigDir", p.EngineConfigDir(), filepath.Join(cfg, "voicego", "engines")},
		{"EngineConfigPath", p.EngineConfigPath("espeak"), filepath.Join(cfg, "voicego", "engines", "espeak.toml")},
		{"PluginDataDir", p.PluginDataDir(), filepath.Join(data, "voicego", "plugins")},
		{"StateDir", p.StateDir(), filepath.Join(state, "voicego")},
		{"MutationLock", p.MutationLock(), filepath.Join(state, "voicego", "mutation.lock")},
		{"BackupsDir", p.BackupsDir(), filepath.Join(state, "voicego", "backups")},
		{"BackupsCTLDir", p.BackupsCTLDir(), filepath.Join(state, "voicego", "backups", "ctl")},
		{"CTLJournal", p.CTLJournal(), filepath.Join(state, "voicego", "ctl-journal.json")},
		{"PluginJournal", p.PluginJournal(), filepath.Join(state, "voicego", "plugin-journal.json")},
		{"LedgerDir", p.LedgerDir(), filepath.Join(state, "voicego", "plugins")},
		{"TmpDir", p.TmpDir(), filepath.Join(state, "voicego", "tmp")},
		{"DownloadsDir", p.DownloadsDir(), filepath.Join(cache, "voicego", "downloads")},
		{"CatalogDir", p.CatalogDir(), filepath.Join(cache, "voicego", "catalog")},
		{"RuntimeDir", p.RuntimeDir(), filepath.Join(runtime, "voicego")},
		{"RuntimeFile", p.RuntimeFile(), filepath.Join(runtime, "voicego", "runtime.json")},
	}
	for _, tc := range layout {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
	p2 := p
	p2.RuntimeBase = ""
	if got, want := p2.RuntimeDir(), filepath.Join(state, "voicego", "run"); got != want {
		t.Errorf("RuntimeDir fallback = %q, want %q", got, want)
	}
	if got, want := p2.RuntimeFile(), filepath.Join(state, "voicego", "run", "runtime.json"); got != want {
		t.Errorf("RuntimeFile fallback = %q, want %q", got, want)
	}

	engineDirs := p.EngineDirs()
	wantEngineDirs := []string{filepath.Join(cfg, "voicego", "engines.d"), "/etc/voicego/engines.d"}
	if !reflect.DeepEqual(engineDirs, wantEngineDirs) {
		t.Fatalf("EngineDirs = %#v, want %#v", engineDirs, wantEngineDirs)
	}
	if got := p.DropInDirs(p.RootConfig()); !reflect.DeepEqual(got, []string{wantEngineDirs[0]}) {
		t.Fatalf("DropInDirs(root) = %#v", got)
	}
	if got := p.DropInDirs(""); !reflect.DeepEqual(got, []string{wantEngineDirs[0]}) {
		t.Fatalf("DropInDirs(empty) = %#v", got)
	}
	siblingRoot := filepath.Join(base, "srv", "voicego.toml")
	if got, want := p.DropInDirs(siblingRoot), []string{wantEngineDirs[0], filepath.Join(base, "srv", "engines.d")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DropInDirs(sibling) = %#v, want %#v", got, want)
	}
}

func TestNewServicePathResolution(t *testing.T) {
	base := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	p := Paths{
		Home:        filepath.Join(base, "home"),
		ConfigHome:  filepath.Join(base, "cfg"),
		DataHome:    filepath.Join(base, "data"),
		StateHome:   filepath.Join(base, "state"),
		CacheHome:   filepath.Join(base, "cache"),
		RuntimeBase: filepath.Join(base, "run"),
	}
	svc, err := NewService("relative/voicego.toml", p)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	wantRoot := filepath.Join(wd, "relative", "voicego.toml")
	if svc.RootPath != wantRoot {
		t.Fatalf("RootPath = %q, want %q", svc.RootPath, wantRoot)
	}
	if svc.Paths != p {
		t.Fatalf("Paths = %+v, want %+v", svc.Paths, p)
	}
	if len(svc.Schema) == 0 || svc.IDs == nil || svc.Now == nil {
		t.Fatalf("service defaults not initialised: %+v", svc)
	}
	if svc.ActorUID != os.Geteuid() {
		t.Fatalf("ActorUID = %d, want %d", svc.ActorUID, os.Geteuid())
	}

	for _, root := range []string{"", "   "} {
		if _, err := NewService(root, p); err == nil {
			t.Errorf("NewService(%q) succeeded", root)
		} else {
			wantExit(t, err, ExitUsage)
		}
	}

	// Missing RuntimeBase is filled from the environment when usable.
	t.Setenv("HOME", filepath.Join(base, "envhome"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "ecfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "edata"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "estate"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "ecache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "erun"))
	partial := p
	partial.RuntimeBase = ""
	svc, err = NewService("voicego.toml", partial)
	if err != nil {
		t.Fatalf("NewService partial: %v", err)
	}
	wantPartial := partial
	wantPartial.RuntimeBase = filepath.Join(base, "erun")
	if svc.Paths != wantPartial {
		t.Fatalf("partial service Paths = %+v, want %+v", svc.Paths, wantPartial)
	}

	// Zero Paths resolve all roots from the environment.
	envPaths, err := ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	svc, err = NewService("voicego.toml")
	if err != nil {
		t.Fatalf("NewService env: %v", err)
	}
	if svc.Paths != envPaths {
		t.Fatalf("env service Paths = %+v, want %+v", svc.Paths, envPaths)
	}

	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	if _, err := NewService("voicego.toml"); err == nil {
		t.Fatal("NewService without usable HOME succeeded")
	} else {
		wantExit(t, err, ExitOperational)
	}
}

func TestReadTemplateSafety(t *testing.T) {
	base := t.TempDir()
	pluginDir := filepath.Join(base, "plugin")
	testMkdir(t, pluginDir, 0o700)
	manifestPath := filepath.Join(pluginDir, "plugin.json")
	testWrite(t, manifestPath, []byte("{}"), 0o600)

	content := []byte("voice = \"en\"\n")
	tplPath := filepath.Join(pluginDir, "example.toml")
	testWrite(t, tplPath, content, 0o644)
	got, err := readTemplate(manifestPath, "example.toml")
	if err != nil {
		t.Fatalf("readTemplate valid: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("template = %q, want %q", got, content)
	}
	if _, err := readTemplate(manifestPath, "./example.toml"); err != nil {
		t.Fatalf("readTemplate clean relative: %v", err)
	}

	// A symlink that stays inside the plugin directory is accepted.
	insideLink := filepath.Join(pluginDir, "inside-link.toml")
	if err := os.Symlink(tplPath, insideLink); err != nil {
		t.Fatal(err)
	}
	if got, err := readTemplate(manifestPath, "inside-link.toml"); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("inside symlink = %q, %v", got, err)
	}

	outsideDir := filepath.Join(base, "outside")
	testMkdir(t, outsideDir, 0o700)
	outsideFile := filepath.Join(outsideDir, "secret.toml")
	testWrite(t, outsideFile, []byte("secret = true\n"), 0o644)
	escapeLink := filepath.Join(pluginDir, "escape-link.toml")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatal(err)
	}
	if _, err := readTemplate(manifestPath, "escape-link.toml"); err == nil {
		t.Fatal("escaping symlink accepted")
	} else if !strings.Contains(err.Error(), "resolves outside plugin directory") {
		t.Fatalf("escape link error = %v", err)
	}

	if _, err := readTemplate(manifestPath, outsideFile); err == nil {
		t.Fatal("absolute template accepted")
	} else if !strings.Contains(err.Error(), "must be a relative path") {
		t.Fatalf("absolute error = %v", err)
	}
	for _, bad := range []string{"", ".", "..", "../outside/secret.toml", "sub/../../outside/secret.toml"} {
		if _, err := readTemplate(manifestPath, bad); err == nil {
			t.Errorf("template %q accepted", bad)
		}
	}
	if _, err := readTemplate("", "example.toml"); err == nil {
		t.Fatal("empty manifest path accepted")
	} else if !strings.Contains(err.Error(), "manifest path unavailable") {
		t.Fatalf("empty manifest error = %v", err)
	}
	if _, err := readTemplate(manifestPath, "missing.toml"); err == nil {
		t.Fatal("missing template accepted")
	}
	if _, err := readTemplate(filepath.Join(base, "missing", "plugin.json"), "example.toml"); err == nil {
		t.Fatal("missing plugin dir accepted")
	}

	subDir := filepath.Join(pluginDir, "sub")
	testMkdir(t, subDir, 0o700)
	if _, err := readTemplate(manifestPath, "sub"); err == nil {
		t.Fatal("directory template accepted")
	} else if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory template error = %v", err)
	}

	unsafePath := filepath.Join(pluginDir, "unsafe.toml")
	testWrite(t, unsafePath, []byte("x = 1\n"), 0o664)
	if _, err := readTemplate(manifestPath, "unsafe.toml"); err == nil {
		t.Fatal("group-writable template accepted")
	} else if !strings.Contains(err.Error(), "unsafe mode") {
		t.Fatalf("unsafe template error = %v", err)
	}

	largePath := filepath.Join(pluginDir, "large.toml")
	testWrite(t, largePath, bytes.Repeat([]byte{'a'}, 1<<20+1), 0o644)
	if _, err := readTemplate(manifestPath, "large.toml"); err == nil {
		t.Fatal("oversized template accepted")
	} else if !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized template error = %v", err)
	}
}

func TestResolveEngineMetadataAndDefaultResolver(t *testing.T) {
	base := t.TempDir()
	core := filepath.Join(base, "core")
	opts := enginehost.ManifestLookupOptions{
		StateHome: filepath.Join(base, "state"),
		DataHome:  filepath.Join(base, "data"),
		CoreDirs:  []string{core},
	}

	writeEngineManifest := func(engine, body string) string {
		t.Helper()
		dir := filepath.Join(core, engine)
		testMkdir(t, dir, 0o700)
		path := filepath.Join(dir, "plugin.json")
		testWrite(t, path, []byte(body), 0o644)
		return path
	}

	alphaManifest := writeEngineManifest("alpha", `{
  "schema_version": 1,
  "engine": "alpha",
  "plugin_version": "1.0.0",
  "engine_defaults": {"load": "eager", "config_template": "template.toml"},
  "config_schema": {"schema": 1, "fields": [
    {"key": "voice", "type": "string"},
    {"key": "rate", "type": "integer", "min": 10, "max": 100}
  ]}
}`)
	template := []byte("voice = \"en\"\nrate = 50\n")
	testWrite(t, filepath.Join(core, "alpha", "template.toml"), template, 0o644)

	md := resolveEngineMetadata("alpha", opts)
	if !md.Found || md.Manifest == nil || md.Manifest.Engine != "alpha" {
		t.Fatalf("alpha metadata = %+v", md)
	}
	if md.Location != alphaManifest {
		t.Fatalf("Location = %q, want %q", md.Location, alphaManifest)
	}
	if !md.HasSchema || md.SchemaVersion != 1 || md.Schema == nil || len(md.Schema.Fields) != 2 {
		t.Fatalf("schema = %+v, version=%d, has=%v", md.Schema, md.SchemaVersion, md.HasSchema)
	}
	if !md.HasTemplate || !bytes.Equal(md.Template, template) || md.TemplateErr != nil {
		t.Fatalf("template = %q, err=%v, has=%v", md.Template, md.TemplateErr, md.HasTemplate)
	}
	if md.Warning != "" || md.LookupErr != nil {
		t.Fatalf("unexpected warning/lookup error: %+v", md)
	}

	// DefaultResolver delegates to the same options.
	if got := (DefaultResolver{Options: opts}).ResolveEngineConfig("alpha"); !got.Found || got.Location != alphaManifest {
		t.Fatalf("DefaultResolver metadata = %+v", got)
	}

	// Missing manifests are normal: no lookup error is surfaced.
	missing := resolveEngineMetadata("missing", opts)
	if missing.Found || missing.LookupErr != nil || missing.TemplateErr != nil || missing.Warning != "" {
		t.Fatalf("missing metadata = %+v", missing)
	}

	// Invalid engine names surface a lookup error rather than not-found.
	invalid := resolveEngineMetadata("bad name", opts)
	if invalid.Found || invalid.LookupErr == nil {
		t.Fatalf("invalid-name metadata = %+v", invalid)
	}

	// Unsupported schema versions keep the warning and expose no v1 schema.
	writeEngineManifest("beta", `{
  "schema_version": 1,
  "engine": "beta",
  "plugin_version": "1.0.0",
  "config_schema": {"schema": 2, "fields": []}
}`)
	beta := resolveEngineMetadata("beta", opts)
	if !beta.Found || !beta.HasSchema || beta.SchemaVersion != 2 || beta.Schema != nil ||
		!strings.Contains(beta.Warning, "unsupported config_schema version") {
		t.Fatalf("beta metadata = %+v", beta)
	}

	// A template error is recorded without failing manifest resolution.
	writeEngineManifest("gamma", `{
  "schema_version": 1,
  "engine": "gamma",
  "plugin_version": "1.0.0",
  "engine_defaults": {"config_template": "../outside.toml"}
}`)
	gamma := resolveEngineMetadata("gamma", opts)
	if !gamma.Found || gamma.HasTemplate || gamma.TemplateErr == nil {
		t.Fatalf("gamma metadata = %+v", gamma)
	}
	if !strings.Contains(gamma.TemplateErr.Error(), "escapes plugin directory") {
		t.Fatalf("gamma template error = %v", gamma.TemplateErr)
	}

	// A manifest with no schema/template stays generic.
	writeEngineManifest("delta", `{"schema_version":1,"engine":"delta","plugin_version":"1.0.0"}`)
	delta := resolveEngineMetadata("delta", opts)
	if !delta.Found || delta.HasSchema || delta.HasTemplate || delta.SchemaVersion != 0 || delta.Warning != "" {
		t.Fatalf("delta metadata = %+v", delta)
	}
}

func TestEUIDPolicy(t *testing.T) {
	if os.Geteuid() == 0 {
		if err := CheckEUID(false); err == nil {
			t.Fatal("CheckEUID(false) succeeded as root")
		} else {
			wantExit(t, err, ExitUsage)
			if !strings.Contains(err.Error(), "explicit --config") {
				t.Fatalf("CheckEUID(false) error = %v", err)
			}
		}
		if err := CheckEUID(true); err != nil {
			t.Fatalf("CheckEUID(true) as root: %v", err)
		}
		if err := CheckPluginEUID(); err == nil {
			t.Fatal("CheckPluginEUID succeeded as root")
		} else {
			wantExit(t, err, ExitUsage)
		}
		return
	}
	if err := CheckEUID(false); err != nil {
		t.Fatalf("CheckEUID(false): %v", err)
	}
	if err := CheckEUID(true); err != nil {
		t.Fatalf("CheckEUID(true): %v", err)
	}
	if err := CheckPluginEUID(); err != nil {
		t.Fatalf("CheckPluginEUID: %v", err)
	}
}
