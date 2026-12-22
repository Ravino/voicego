package pluginmgr

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"voicego/internal/testutil"
)

func TestMain(m *testing.M) {
	code := m.Run()
	testutil.CleanupBuilds()
	os.Exit(code)
}

func readFakeEngineBytes(t *testing.T) []byte {
	t.Helper()
	path := testutil.FakeEngineBinary(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fake engine binary: %v", err)
	}
	return data
}

func TestConformanceFailureCompensatesInstall(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	mgr := e.manager(func(o *Options) {
		o.NoCheck = false
		o.ConformanceTimeout = 5 * time.Second
	})
	_, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
	assertExitCode(t, err, 4)
	if pathExists(e.versionDir("beta", "1.0.0")) || pathExists(e.symlink("beta")) ||
		pathExists(e.ledgerPath("beta")) || pathExists(e.dropIn("beta")) ||
		pathExists(e.paths.EngineConfigPath("beta")) {
		t.Fatal("failed conformance install left state behind")
	}
	if pending, _ := JournalStatus(e.paths); pending {
		t.Fatal("journal left after failed conformance")
	}
	if entries, _ := os.ReadDir(filepath.Join(e.pluginsRoot(), ".staging")); len(entries) != 0 {
		t.Fatalf("staging content left after failed conformance: %v", entries)
	}
}

func TestConformanceSuccessWithFakeEngine(t *testing.T) {
	e := newTestEnv(t)
	binBytes := readFakeEngineBytes(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "fake", Version: "1.0.0", Sign: true,
		Binary:   binBytes,
		Template: "voice = \"en\"\n",
	})
	mgr := e.manager(func(o *Options) {
		o.NoCheck = false
		o.ConformanceTimeout = 30 * time.Second
	})
	res, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
	requireNoError(t, err, "install with conformance check")
	if !res.Changed || res.Engine != "fake" || res.Version != "1.0.0" {
		t.Fatalf("result = %+v", res)
	}
	if !pathExists(e.symlink("fake")) || !pathExists(e.ledgerPath("fake")) {
		t.Fatal("successful conformance install missing layout")
	}
	if _, err := os.Stat(filepath.Join(e.versionDir("fake", "1.0.0"), "voicego-engine-fake")); err != nil {
		t.Fatalf("installed binary missing: %v", err)
	}
	// The drop-in points at the seeded config; both must exist.
	dropIn, err := os.ReadFile(e.dropIn("fake"))
	requireNoError(t, err, "read drop-in")
	if string(dropIn) == "" {
		t.Fatal("drop-in empty")
	}
	if !pathExists(e.paths.EngineConfigPath("fake")) {
		t.Fatal("seeded config missing")
	}
}

func TestConformanceTimeoutHangingEngine(t *testing.T) {
	e := newTestEnv(t)
	binBytes := readFakeEngineBytes(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "fake", Version: "1.0.0", Sign: true,
		Binary:   binBytes,
		Template: "voice = \"en\"\nhandshake_hang = true\n",
	})
	mgr := e.manager(func(o *Options) {
		o.NoCheck = false
		o.ConformanceTimeout = 700 * time.Millisecond
	})
	start := time.Now()
	_, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
	elapsed := time.Since(start)
	assertExitCode(t, err, 4)
	if elapsed > 15*time.Second {
		t.Fatalf("hanging engine conformance took too long: %s", elapsed)
	}
	if pathExists(e.symlink("fake")) || pathExists(e.ledgerPath("fake")) || pathExists(e.versionDir("fake", "1.0.0")) {
		t.Fatal("timed-out conformance install left state")
	}
}
