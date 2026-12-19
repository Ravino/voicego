package enginehost

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimeDirTightensModeAndRejectsBadBase(t *testing.T) {
	t.Parallel()
	base := shortRuntimeBase(t)
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	plugins, err := resolveRuntimePluginDir(base)
	if err != nil {
		t.Fatalf("resolveRuntimePluginDir: %v", err)
	}
	for _, dir := range []string{base, plugins} {
		fi, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %o, want 0700", dir, fi.Mode().Perm())
		}
	}

	// A symlink base is rejected rather than followed.
	realDir := t.TempDir()
	link := filepath.Join(shortRuntimeBase(t), "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveRuntimePluginDir(link); err == nil {
		t.Error("resolveRuntimePluginDir accepted a symlink base")
	}

	// A regular file is rejected as a non-directory.
	file := filepath.Join(shortRuntimeBase(t), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveRuntimePluginDir(file); err == nil {
		t.Error("resolveRuntimePluginDir accepted a regular file")
	}
}

// TestRuntimeLockHolderHelperProcess holds the runtime-dir lock like a live
// sibling daemon, creates an old plugin-dir entry, and waits for stdin EOF.
func TestRuntimeLockHolderHelperProcess(t *testing.T) {
	if os.Getenv("VGO_RUNTIME_LOCK_HELPER") != "1" {
		return
	}
	plugins := filepath.Join(os.Getenv("VGO_RUNTIME_LOCK_BASE"), "plugins")
	f, owned, err := acquireRuntimeLock(plugins)
	if err != nil || !owned {
		t.Fatalf("helper acquireRuntimeLock: owned=%v err=%v", owned, err)
	}
	live := filepath.Join(plugins, "plugin-dir-sibling-live")
	if err := os.Mkdir(live, 0o700); err != nil {
		t.Fatalf("helper mkdir live: %v", err)
	}
	old := processStart.Add(-time.Hour)
	if err := os.Chtimes(live, old, old); err != nil {
		t.Fatalf("helper chtimes: %v", err)
	}
	if err := os.WriteFile(os.Getenv("VGO_RUNTIME_LOCK_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatalf("helper ready: %v", err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	releaseRuntimeLock(f)
}

func TestRuntimeDirSiblingDaemonDirsSurvive(t *testing.T) {
	dir := stubDir(t)
	base := shortRuntimeBase(t)
	plugins := filepath.Join(base, "plugins")
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		t.Fatal(err)
	}
	preStale := filepath.Join(plugins, "plugin-dir-prestart-stale")
	fresh := filepath.Join(plugins, "plugin-dir-fresh")
	for _, p := range []string{preStale, fresh} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := processStart.Add(-time.Hour)
	if err := os.Chtimes(preStale, old, old); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "helper.ready")
	helper := exec.Command(exe, "-test.run=^TestRuntimeLockHolderHelperProcess$")
	helper.Env = append(os.Environ(),
		"VGO_RUNTIME_LOCK_HELPER=1",
		"VGO_RUNTIME_LOCK_BASE="+base,
		"VGO_RUNTIME_LOCK_READY="+ready,
	)
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	helperDone := make(chan struct{})
	var helperWaitErr error
	go func() {
		helperWaitErr = helper.Wait()
		close(helperDone)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-helperDone:
		default:
			_ = helper.Process.Kill()
			<-helperDone
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper did not acquire runtime lock")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A second live instance sharing the same runtime base must not acquire
	// the lock and must skip reaping, leaving the sibling's live dir (and the
	// stale dir) untouched.
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	s := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) { c.RuntimeBase = base })
	if s.runtimeLock != nil {
		t.Fatal("second supervisor acquired the runtime lock while sibling holds it")
	}
	s.ReapStaleRuntimeDirs()
	for _, p := range []string{
		filepath.Join(plugins, "plugin-dir-sibling-live"),
		preStale,
	} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s removed by non-owner reap: %v", p, err)
		}
	}

	// Sibling exits and releases the lock; a new owner acquires it and reaps
	// old entries from dead owners, but never its own tracked dir or fresh ones.
	_ = stdin.Close()
	<-helperDone
	if helperWaitErr != nil {
		t.Fatalf("helper exit: %v", helperWaitErr)
	}
	s2 := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) { c.RuntimeBase = base })
	if s2.runtimeLock == nil {
		t.Fatal("new owner failed to acquire runtime lock after sibling exit")
	}
	tracked := filepath.Join(plugins, "plugin-dir-own-tracked")
	if err := os.Mkdir(tracked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tracked, old, old); err != nil {
		t.Fatal(err)
	}
	s2.socketDirs.add(tracked)
	s2.ReapStaleRuntimeDirs()
	for _, gone := range []string{
		filepath.Join(plugins, "plugin-dir-sibling-live"),
		preStale,
	} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s should have been reaped from dead owner (err=%v)", gone, err)
		}
	}
	for _, keep := range []string{fresh, tracked} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("%s should survive reap: %v", keep, err)
		}
	}
}

// TestNonHolderIsolatedRuntimeDirSurvivesOwnerHandoff is the MF-2 residual
// regression: a supervisor that does not hold the shared runtime-dir lock must
// place its plugin-dir* in a private per-owner directory, so after the holder
// exits and a new owner acquires the lock and reaps stale shared dirs, the
// still-live non-holder's socket directory is never reaped.
func TestNonHolderIsolatedRuntimeDirSurvivesOwnerHandoff(t *testing.T) {
	dir := stubDir(t)
	base := shortRuntimeBase(t)
	plugins := filepath.Join(base, "plugins")
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		t.Fatal(err)
	}
	preStale := filepath.Join(plugins, "plugin-dir-prestart-stale")
	if err := os.Mkdir(preStale, 0o700); err != nil {
		t.Fatal(err)
	}
	old := processStart.Add(-time.Hour)
	if err := os.Chtimes(preStale, old, old); err != nil {
		t.Fatal(err)
	}

	// A live holder (separate process) owns the shared lock.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "helper.ready")
	helper := exec.Command(exe, "-test.run=^TestRuntimeLockHolderHelperProcess$")
	helper.Env = append(os.Environ(),
		"VGO_RUNTIME_LOCK_HELPER=1",
		"VGO_RUNTIME_LOCK_BASE="+base,
		"VGO_RUNTIME_LOCK_READY="+ready,
	)
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	helperDone := make(chan struct{})
	var helperWaitErr error
	go func() {
		helperWaitErr = helper.Wait()
		close(helperDone)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-helperDone:
		default:
			_ = helper.Process.Kill()
			<-helperDone
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper did not acquire runtime lock")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Sibling supervisor is a non-holder: it must boot a real engine into an
	// isolated per-owner runtime dir outside the shared plugins/ namespace.
	cfgPath := writeStubConfig(t, `mode = "silence"`)
	sibling := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadEager, ConfigPath: cfgPath},
	}, func(c *Config) { c.RuntimeBase = base })
	if sibling.runtimeLock != nil {
		t.Fatal("sibling acquired the shared runtime lock while holder is live")
	}
	isolated := sibling.runtimePluginDir
	if isolated == plugins || filepath.Dir(isolated) != base {
		t.Fatalf("non-holder runtimePluginDir = %q, want isolated under %q", isolated, base)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sibling.Boot(ctx); err != nil {
		t.Fatalf("sibling Boot: %v", err)
	}
	entries, err := os.ReadDir(isolated)
	if err != nil {
		t.Fatalf("readdir isolated: %v", err)
	}
	var liveDir string
	for _, e := range entries {
		if len(e.Name()) >= len("plugin-dir") && e.Name()[:len("plugin-dir")] == "plugin-dir" {
			liveDir = filepath.Join(isolated, e.Name())
		}
	}
	if liveDir == "" {
		t.Fatalf("sibling created no plugin-dir in isolated dir %s (entries %v)", isolated, entries)
	}

	// Holder exits, releasing the shared lock. A new owner acquires it and
	// reaps stale shared dirs.
	_ = stdin.Close()
	<-helperDone
	if helperWaitErr != nil {
		t.Fatalf("helper exit: %v", helperWaitErr)
	}
	newOwner := newSupervisionSupervisor(t, dir, cfgPath, []EngineSpec{
		{Name: "stub", Load: LoadLazy, ConfigPath: cfgPath},
	}, func(c *Config) { c.RuntimeBase = base })
	if newOwner.runtimeLock == nil {
		t.Fatal("new owner failed to acquire runtime lock after holder exit")
	}
	if newOwner.runtimePluginDir != plugins {
		t.Fatalf("new owner runtimePluginDir = %q, want shared %q", newOwner.runtimePluginDir, plugins)
	}
	newOwner.ReapStaleRuntimeDirs()

	if _, err := os.Lstat(liveDir); err != nil {
		t.Errorf("new owner reaped live sibling's isolated plugin dir %s: %v", liveDir, err)
	}
	if _, err := os.Lstat(preStale); !os.IsNotExist(err) {
		t.Errorf("new owner did not reap stale pre-start shared dir (err=%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(plugins, "plugin-dir-sibling-live")); !os.IsNotExist(err) {
		t.Errorf("new owner did not reap dead holder's shared dir (err=%v)", err)
	}

	// Clean sibling shutdown removes its isolated runtime dir.
	if err := sibling.Shutdown(ctx); err != nil {
		t.Fatalf("sibling Shutdown: %v", err)
	}
	if _, err := os.Lstat(isolated); !os.IsNotExist(err) {
		t.Errorf("isolated runtime dir %s survived clean Shutdown (err=%v)", isolated, err)
	}
}
