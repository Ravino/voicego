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
	binBytes := readFakeEngineBytes(t)
	configData := []byte("voice = \"en\"\nhandshake_hang = true\n")

	// Bound RunConformance itself: Install additionally hashes, stages and
	// extracts the fairly large fake-engine binary, which scales with host CPU
	// load and is not covered by the conformance timeout. Measuring all of
	// Install made the bound flaky on shared CI runners.
	t.Run("conformance call is bounded", func(t *testing.T) {
		binPath := filepath.Join(t.TempDir(), "voicego-engine-fake")
		if err := os.WriteFile(binPath, binBytes, 0o755); err != nil {
			t.Fatalf("write fake engine: %v", err)
		}
		const timeout = 700 * time.Millisecond
		start := time.Now()
		err := RunConformance(t.Context(), binPath, "fake", configData, timeout, false)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("hanging engine conformance succeeded, want timeout error")
		}
		// The timer must not fire early; it may fire late when the runner is
		// heavily loaded, but a hung handshake must never run unbounded.
		if elapsed < timeout-200*time.Millisecond {
			t.Fatalf("hanging engine conformance returned early after %s (timeout %s): %v", elapsed, timeout, err)
		}
		if elapsed > 10*time.Second {
			t.Fatalf("hanging engine conformance took too long: %s (timeout %s): %v", elapsed, timeout, err)
		}
		t.Logf("hanging engine conformance elapsed: %s (timeout %s)", elapsed, timeout)
	})

	t.Run("failed timeout install leaves no state", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{
			Engine: "fake", Version: "1.0.0", Sign: true,
			Binary:   binBytes,
			Template: string(configData),
		})
		mgr := e.manager(func(o *Options) {
			o.NoCheck = false
			o.ConformanceTimeout = 700 * time.Millisecond
		})
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
		assertExitCode(t, err, 4)
		if pathExists(e.symlink("fake")) || pathExists(e.ledgerPath("fake")) || pathExists(e.versionDir("fake", "1.0.0")) {
			t.Fatal("timed-out conformance install left state")
		}
	})
}
