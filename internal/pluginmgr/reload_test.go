package pluginmgr

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"voicego/internal/runtime"
)

type fakeSignaler struct {
	mu    sync.Mutex
	calls []fakeSignal
	hook  func(pid int, sig syscall.Signal) error
}

type fakeSignal struct {
	pid int
	sig syscall.Signal
}

func (f *fakeSignaler) Signal(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	f.calls = append(f.calls, fakeSignal{pid: pid, sig: sig})
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		return hook(pid, sig)
	}
	return nil
}

func (f *fakeSignaler) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSignaler) last(t *testing.T) fakeSignal {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("no signal sent")
	}
	return f.calls[len(f.calls)-1]
}

func reloadOutcomeHook(e *testEnv, rt *runtime.RuntimeFile, outcome string) func(int, syscall.Signal) error {
	return func(pid int, sig syscall.Signal) error {
		if pid != rt.PID {
			return fmt.Errorf("unexpected pid %d (want %d)", pid, rt.PID)
		}
		if sig != syscall.SIGHUP {
			return fmt.Errorf("unexpected signal %v", sig)
		}
		gen := rt.Generation + 1
		updated := *rt
		updated.Generation = gen
		now := time.Now().UTC()
		rec := &runtime.ReloadRecord{
			Generation:  gen,
			RequestedAt: now,
			FinishedAt:  now,
			Outcome:     outcome,
			MTLS:        runtime.MTLSReload{Outcome: runtime.MTLSOutcomeDisabled},
		}
		if outcome == runtime.OutcomeRejected {
			rec.Errors = []runtime.Diagnostic{{Path: e.rootPath, Message: "rejected for test"}}
		}
		if outcome == runtime.OutcomeAcceptedWithWarnings {
			rec.Warnings = []runtime.Diagnostic{{Path: e.rootPath, Message: "warning for test"}}
		}
		updated.LastReload = rec
		if err := runtime.WriteRuntimeFile(e.paths.RuntimeFile(), &updated); err != nil {
			return err
		}
		rt.Generation = gen
		return nil
	}
}

func TestAutoReloadSkipCases(t *testing.T) {
	t.Run("root refused", func(t *testing.T) {
		sig := &fakeSignaler{}
		mgr := &Manager{EUID: 0, SetEUID: false, Signaler: sig}
		out := mgr.AutoReload(t.Context(), ReloadReasons{SymlinkChanged: true})
		if !out.Skipped || out.Attempted || out.Reason != "plugin manager is not available for root" || out.ExitCode != 0 {
			t.Fatalf("root outcome = %+v", out)
		}
		if sig.count() != 0 {
			t.Fatal("root outcome signaled")
		}
	})

	t.Run("daemon not running", func(t *testing.T) {
		e := newTestEnv(t)
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) { o.Signaler = sig })
		out := mgr.AutoReload(t.Context(), ReloadReasons{SymlinkChanged: true})
		if !out.Skipped || out.Attempted || out.Reason != "daemon is not running" || out.ExitCode != 0 {
			t.Fatalf("no-daemon outcome = %+v", out)
		}
		if sig.count() != 0 {
			t.Fatal("no-daemon outcome signaled")
		}
	})

	t.Run("stale runtime", func(t *testing.T) {
		e := newTestEnv(t)
		e.writeRuntimeFixture(t, 1)
		requireNoError(t, os.RemoveAll(filepath.Join(e.procRoot, fmt.Sprintf("%d", rtTestPID))), "remove proc fixture")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) { o.Signaler = sig })
		out := mgr.AutoReload(t.Context(), ReloadReasons{SymlinkChanged: true})
		if !out.Skipped || out.Attempted || out.Reason != "daemon is not running (stale runtime state)" || out.ExitCode != 0 {
			t.Fatalf("stale outcome = %+v", out)
		}
		if sig.count() != 0 {
			t.Fatal("stale outcome signaled")
		}
	})

	t.Run("config path mismatch", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		rt.ConfigPath = e.paths.RootConfig()
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.RootPath = filepath.Join(e.parent, "other-root.toml")
		})
		out := mgr.AutoReload(t.Context(), ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if !out.Skipped || out.Attempted || !strings.HasPrefix(out.Reason, "running daemon uses config ") || out.ExitCode != 0 {
			t.Fatalf("mismatch outcome = %+v", out)
		}
		if sig.count() != 0 {
			t.Fatal("mismatch outcome signaled")
		}
	})

	t.Run("irrelevant changes", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{"/some/other/engines.d"}
		rt.SearchDirs = []string{"/some/other/plugins"}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) { o.Signaler = sig })
		cases := []ReloadReasons{
			{},
			{DropInPaths: []string{e.dropIn("beta")}},
			{SymlinkChanged: true},
			{RootEntry: true},
		}
		for i, reasons := range cases {
			out := mgr.AutoReload(t.Context(), reasons)
			if !out.Skipped || out.Attempted || out.Relevant || out.Reason != "running daemon is not affected by this change" || out.ExitCode != 0 {
				t.Fatalf("case %d outcome = %+v", i, out)
			}
		}
		if sig.count() != 0 {
			t.Fatal("irrelevant changes signaled")
		}
	})
}

func TestAutoReloadRelevantReasons(t *testing.T) {
	e := newTestEnv(t)
	rt := e.writeRuntimeFixture(t, 1)
	rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
	rt.SearchDirs = []string{e.pluginsRoot()}
	requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
	sig := &fakeSignaler{}
	mgr := verifiedManager(e, func(o *Options) {
		o.Signaler = sig
		o.NoWait = true
	})
	cases := []struct {
		name    string
		reasons ReloadReasons
		want    string
	}{
		{"drop-in", ReloadReasons{DropInPaths: []string{e.dropIn("beta")}}, "loaded drop-in directory changed"},
		{"symlink", ReloadReasons{SymlinkChanged: true}, "plugin search directory changed"},
		{"config", ReloadReasons{ConfigPaths: []string{e.paths.EngineConfigPath("beta")}}, "engine config changed"},
		{"root entry", ReloadReasons{RootEntry: true}, "plugin search directory changed"},
	}
	for _, tc := range cases {
		before := sig.count()
		out := mgr.AutoReload(t.Context(), tc.reasons)
		if !out.Attempted || !out.Relevant || out.Skipped || out.ExitCode != 0 {
			t.Fatalf("%s outcome = %+v", tc.name, out)
		}
		if out.Reason != "reload requested (--no-wait)" || out.Result == nil || out.Result.Outcome != "requested" || out.Result.Waited {
			t.Fatalf("%s result = %+v", tc.name, out)
		}
		if sig.count() != before+1 {
			t.Fatalf("%s signal count = %d want %d", tc.name, sig.count(), before+1)
		}
		if last := sig.last(t); last.pid != rtTestPID || last.sig != syscall.SIGHUP {
			t.Fatalf("%s signal = %+v", tc.name, last)
		}
	}
}

func TestAutoReloadWaitOutcomes(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{hook: reloadOutcomeHook(e, rt, runtime.OutcomeAccepted)}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.Wait = 2 * time.Second
		})
		out := mgr.AutoReload(t.Context(), ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if !out.Attempted || out.ExitCode != 0 || out.Reason != "daemon reloaded" {
			t.Fatalf("accepted outcome = %+v", out)
		}
		if out.Result == nil || !out.Result.Waited || out.Result.Outcome != "accepted" ||
			out.Result.Record == nil || out.Result.Record.Generation != 2 {
			t.Fatalf("accepted result = %+v", out.Result)
		}
		if sig.count() != 1 {
			t.Fatalf("signal count = %d", sig.count())
		}
	})

	t.Run("accepted with warnings", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{hook: reloadOutcomeHook(e, rt, runtime.OutcomeAcceptedWithWarnings)}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.Wait = 2 * time.Second
		})
		out := mgr.AutoReload(t.Context(), ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if !out.Attempted || out.ExitCode != 0 || out.Reason != "daemon reloaded with warnings" {
			t.Fatalf("warnings outcome = %+v", out)
		}
		if out.Result == nil || !out.Result.Waited || out.Result.Outcome != "accepted_with_warnings" {
			t.Fatalf("warnings result = %+v", out.Result)
		}
	})

	t.Run("rejected", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{hook: reloadOutcomeHook(e, rt, runtime.OutcomeRejected)}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.Wait = 2 * time.Second
		})
		out := mgr.AutoReload(t.Context(), ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if !out.Attempted || out.ExitCode != 3 || out.Reason != "reload rejected: rejected" {
			t.Fatalf("rejected outcome = %+v", out)
		}
		if out.Result == nil || out.Result.ExitCode() != 3 {
			t.Fatalf("rejected result = %+v", out.Result)
		}
	})

	t.Run("signal error", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{hook: func(int, syscall.Signal) error { return syscall.EPERM }}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.Wait = 2 * time.Second
		})
		out := mgr.AutoReload(t.Context(), ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if !out.Attempted || out.ExitCode != 4 || out.Result != nil || !strings.Contains(out.Error, "send SIGHUP") {
			t.Fatalf("signal-error outcome = %+v", out)
		}
		if out.Reason != "" {
			t.Fatalf("signal-error reason = %q", out.Reason)
		}
	})

	t.Run("wait timeout", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.Wait = 120 * time.Millisecond
		})
		start := time.Now()
		out := mgr.AutoReload(t.Context(), ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("timeout wait took too long: %s", elapsed)
		}
		if !out.Attempted || out.ExitCode != 4 || out.Result != nil || !strings.Contains(out.Error, "timed out") {
			t.Fatalf("timeout outcome = %+v", out)
		}
	})

	t.Run("self pid refused", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.SelfPID = rtTestPID
		})
		out := mgr.AutoReload(t.Context(), ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if !out.Attempted || out.ExitCode != 4 || !strings.Contains(out.Error, "refusing to signal calling process") {
			t.Fatalf("self-pid outcome = %+v", out)
		}
		if sig.count() != 0 {
			t.Fatal("self-pid sent a signal")
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) { o.Signaler = sig })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out := mgr.AutoReload(ctx, ReloadReasons{DropInPaths: []string{e.dropIn("beta")}})
		if !out.Attempted || out.ExitCode != 1 || !strings.Contains(out.Error, "context canceled") {
			t.Fatalf("canceled outcome = %+v", out)
		}
		if sig.count() != 0 {
			t.Fatal("canceled outcome signaled")
		}
	})
}

func TestAutoReloadViaInstallAndRemove(t *testing.T) {
	t.Run("no-reload skips", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		rt.SearchDirs = []string{e.pluginsRoot()}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) { o.Signaler = sig })
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		res, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
		requireNoError(t, err, "install --no-reload")
		if res.Reload == nil || !res.Reload.Skipped || res.Reload.Attempted ||
			res.Reload.Reason != "--no-reload: configuration changed, running daemon not notified" || res.Reload.ExitCode != 0 {
			t.Fatalf("no-reload outcome = %+v", res.Reload)
		}
		if sig.count() != 0 {
			t.Fatal("--no-reload signaled")
		}
	})

	t.Run("install reloads no-wait", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.LoadedDropinDirs = []string{filepath.Dir(e.dropIn("beta"))}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.NoWait = true
		})
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		res, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
		requireNoError(t, err, "install with reload")
		if !res.Changed || res.Reload == nil || !res.Reload.Attempted || res.Reload.ExitCode != 0 {
			t.Fatalf("install result = %+v reload=%+v", res, res.Reload)
		}
		if res.Reload.Reason != "reload requested (--no-wait)" {
			t.Fatalf("reload reason = %q", res.Reload.Reason)
		}
		if sig.count() != 1 {
			t.Fatalf("signal count = %d", sig.count())
		}
	})

	t.Run("reload failure does not fail committed install", func(t *testing.T) {
		e := newTestEnv(t)
		rt := e.writeRuntimeFixture(t, 1)
		rt.SearchDirs = []string{e.pluginsRoot()}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{hook: func(int, syscall.Signal) error { return syscall.EPERM }}
		mgr := verifiedManager(e, func(o *Options) { o.Signaler = sig })
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		res, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
		requireNoError(t, err, "install despite reload failure")
		if !res.Changed || res.Reload == nil || !res.Reload.Attempted || res.Reload.ExitCode != 4 {
			t.Fatalf("install reload outcome = %+v", res.Reload)
		}
		if !pathExists(e.ledgerPath("beta")) || !pathExists(e.symlink("beta")) {
			t.Fatal("committed install was undone by reload failure")
		}
	})

	t.Run("remove reloads relevant root entry", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true})
		mgr0 := e.manager()
		_, err := mgr0.Install(t.Context(), InstallRequest{File: bundle, NoReload: true})
		requireNoError(t, err, "install alpha")
		rt := e.writeRuntimeFixture(t, 1)
		rt.SearchDirs = []string{e.pluginsRoot()}
		requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "rewrite runtime")
		sig := &fakeSignaler{}
		mgr := verifiedManager(e, func(o *Options) {
			o.Signaler = sig
			o.NoWait = true
		})
		res, err := mgr.Remove(t.Context(), RemoveRequest{Name: "alpha"})
		requireNoError(t, err, "remove alpha with reload")
		if !res.Changed || !res.RootEntry || res.Reload == nil || !res.Reload.Attempted || res.Reload.ExitCode != 0 {
			t.Fatalf("remove result = %+v reload=%+v", res, res.Reload)
		}
		if sig.count() != 1 {
			t.Fatalf("signal count = %d", sig.count())
		}
	})
}

func TestAutoReloadFreshInstallWithAssetSingleReload(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	rt := e.writeRuntimeFixture(t, 1)
	sig := &fakeSignaler{hook: reloadOutcomeHook(e, rt, runtime.OutcomeAccepted)}
	mgr := w.manager(func(o *Options) {
		o.EUID = os.Geteuid()
		o.Signaler = sig
		o.Wait = 2 * time.Second
	})
	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
	})
	requireNoError(t, err, "fresh install with asset")
	if !res.Changed || res.Reload == nil || !res.Reload.Attempted || res.Reload.ExitCode != 0 {
		t.Fatalf("install result = %+v reload=%+v", res, res.Reload)
	}
	if res.Reload.Reason != "daemon reloaded" || res.Reload.Result == nil ||
		!res.Reload.Result.Waited || res.Reload.Result.Outcome != runtime.OutcomeAccepted ||
		res.Reload.Result.Record == nil || res.Reload.Result.Record.Generation != 2 {
		t.Fatalf("reload outcome = %+v result=%+v", res.Reload, res.Reload.Result)
	}
	if sig.count() != 1 {
		t.Fatalf("signal count = %d want 1", sig.count())
	}
	if len(res.Assets) != 1 || res.Assets[0].Action != "install" || !res.Assets[0].Installed {
		t.Fatalf("asset actions = %+v", res.Assets)
	}
	if !pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "voice-small", "model.bin")) {
		t.Fatal("asset not installed")
	}
	cfg, err := os.ReadFile(e.paths.EngineConfigPath("custom"))
	requireNoError(t, err, "read seeded runtime config")
	if _, ok := decodeConfigMap(cfg)["data_path"]; !ok {
		t.Fatal("asset seed missing from runtime config")
	}
	if !pathExists(e.ledgerPath("custom")) || !pathExists(e.symlink("custom")) {
		t.Fatal("plugin not active after fresh asset install")
	}
}

func TestAttachAssetResultPreservesAttemptedReloadOutcome(t *testing.T) {
	attempted := &ReloadOutcome{Attempted: true, ExitCode: 0, Reason: "daemon reloaded"}
	res := &OperationResult{Reload: attempted}
	attachAssetResult(res, &AssetResult{Reload: &ReloadOutcome{Attempted: true, ExitCode: 4, Reason: "reload failed"}})
	if res.Reload != attempted {
		t.Fatalf("attempted reload overwritten: %+v", res.Reload)
	}

	incoming := &ReloadOutcome{Attempted: true, ExitCode: 0, Reason: "daemon reloaded"}
	res = &OperationResult{Reload: &ReloadOutcome{Skipped: true, Attempted: false}}
	attachAssetResult(res, &AssetResult{Reload: incoming})
	if res.Reload != incoming {
		t.Fatalf("unattempted reload not replaced: %+v", res.Reload)
	}
}
