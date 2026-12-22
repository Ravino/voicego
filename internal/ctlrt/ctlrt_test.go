package ctlrt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/runtime"
)

const (
	testPID        = 424242
	testStartTicks = uint64(987654321)
	testBootID     = "11111111-2222-3333-4444-555555555555"
	testExe        = "/usr/bin/voicegod"
)

type sigCall struct {
	pid int
	sig syscall.Signal
}

type recSignaler struct {
	mu    sync.Mutex
	calls []sigCall
	err   error
	hook  func(pid int, sig syscall.Signal)
}

func (s *recSignaler) Signal(pid int, sig syscall.Signal) error {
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

func (s *recSignaler) recorded() []sigCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sigCall(nil), s.calls...)
}

func statLine(pid int, comm string, start uint64) string {
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[19] = fmt.Sprintf("%d", start)
	return fmt.Sprintf("%d (%s) %s\n", pid, comm, strings.Join(fields, " "))
}

type fixture struct {
	dir       string
	procRoot  string
	rtPath    string
	configPth string
	euid      int
}

func writeProc(t *testing.T, root string, pid int, boot, exe string, start uint64, statusUID *int) {
	t.Helper()
	bootPath := filepath.Join(root, "sys", "kernel", "random", "boot_id")
	if err := os.MkdirAll(filepath.Dir(bootPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bootPath, []byte(boot+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pidDir := filepath.Join(root, fmt.Sprintf("%d", pid))
	if err := os.RemoveAll(pidDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(pidDir, "exe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "stat"), []byte(statLine(pid, "voicegod", start)), 0o644); err != nil {
		t.Fatal(err)
	}
	if statusUID != nil {
		u := *statusUID
		body := fmt.Sprintf("Name:\tvoicegod\nUid:\t%d\t%d\t%d\t%d\n", u, u, u, u)
		if err := os.WriteFile(filepath.Join(pidDir, "status"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	cfgDir := filepath.Join(dir, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(cfgDir, "voicego.toml")
	if err := os.WriteFile(cfg, []byte("[server]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	euid := os.Geteuid()
	writeProc(t, procRoot, testPID, testBootID, testExe, testStartTicks, &euid)
	rtPath := filepath.Join(dir, "run", "runtime.json")
	f := &fixture{dir: dir, procRoot: procRoot, rtPath: rtPath, configPth: cfg, euid: euid}
	f.writeRuntime(t, runtime.RuntimeFile{
		SchemaVersion:  runtime.SchemaVersion,
		PID:            testPID,
		Exe:            testExe,
		StartTimeTicks: testStartTicks,
		BootID:         testBootID,
		UID:            euid,
		ConfigPath:     cfg,
		ConfigDigest:   "sha256:abc",
		Generation:     7,
		StartedAt:      time.Now().UTC().Add(-time.Minute),
		UpdatedAt:      time.Now().UTC(),
		Transport:      runtime.Transport{UnixSocket: filepath.Join(dir, "run", "voicego.sock")},
	})
	return f
}

func (f *fixture) writeRuntime(t *testing.T, rt runtime.RuntimeFile) {
	t.Helper()
	if err := runtime.WriteRuntimeFile(f.rtPath, &rt); err != nil {
		t.Fatalf("write runtime: %v", err)
	}
}

func (f *fixture) readRuntime(t *testing.T) runtime.RuntimeFile {
	t.Helper()
	rt, err := runtime.ReadVerified(f.rtPath, f.euid)
	if err != nil {
		t.Fatalf("read runtime: %v", err)
	}
	return *rt
}

func (f *fixture) opts(sig Signaler) ReloadOptions {
	return ReloadOptions{
		RuntimePath:      f.rtPath,
		TargetConfigPath: f.configPth,
		EUID:             f.euid,
		ProcRoot:         f.procRoot,
		Signaler:         sig,
		Wait:             150 * time.Millisecond,
	}
}

func TestReadStateVerified(t *testing.T) {
	f := newFixture(t)
	st := ReadState(f.rtPath, f.euid, f.procRoot)
	if !st.Present || !st.Verified || st.Stale {
		t.Fatalf("state = %+v, want verified", st)
	}
	if st.Reason() != "" {
		t.Errorf("Reason() = %q, want empty", st.Reason())
	}
	if st.Runtime == nil || st.Runtime.PID != testPID || st.Runtime.Generation != 7 {
		t.Errorf("runtime = %+v", st.Runtime)
	}
}

func TestReadStateAbsentAndUnsafe(t *testing.T) {
	f := newFixture(t)
	missing := filepath.Join(f.dir, "run", "missing.json")
	st := ReadState(missing, f.euid, f.procRoot)
	if st.Present || st.Verified || st.ReadErr == nil || !errors.Is(st.ReadErr, os.ErrNotExist) {
		t.Errorf("missing state = %+v", st)
	}
	if st.Reason() == "" {
		t.Error("missing Reason() is empty")
	}

	link := filepath.Join(f.dir, "run", "link.json")
	if err := os.Symlink(f.rtPath, link); err != nil {
		t.Fatal(err)
	}
	st = ReadState(link, f.euid, f.procRoot)
	if st.Present || st.Verified || st.ReadErr == nil {
		t.Errorf("symlink state = %+v", st)
	}
}

func TestReadStateStaleVariants(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *fixture, rt *runtime.RuntimeFile)
		want   string
	}{
		{
			name: "missing-pid",
			mutate: func(t *testing.T, f *fixture, rt *runtime.RuntimeFile) {
				rt.PID = testPID + 1
			},
			want: "does not exist",
		},
		{
			name: "wrong-exe",
			mutate: func(t *testing.T, f *fixture, rt *runtime.RuntimeFile) {
				rt.Exe = "/usr/bin/other"
			},
			want: "exe",
		},
		{
			name: "wrong-starttime",
			mutate: func(t *testing.T, f *fixture, rt *runtime.RuntimeFile) {
				rt.StartTimeTicks = testStartTicks + 1
			},
			want: "start_time_ticks",
		},
		{
			name: "wrong-bootid",
			mutate: func(t *testing.T, f *fixture, rt *runtime.RuntimeFile) {
				rt.BootID = "ffffffff-0000-0000-0000-000000000000"
			},
			want: "boot_id",
		},
		{
			name: "wrong-status-uid",
			mutate: func(t *testing.T, f *fixture, rt *runtime.RuntimeFile) {
				other := f.euid + 1
				writeProc(t, f.procRoot, testPID, testBootID, testExe, testStartTicks, &other)
			},
			want: "uid",
		},
		{
			name: "invalid-pid",
			mutate: func(t *testing.T, f *fixture, rt *runtime.RuntimeFile) {
				rt.PID = 0
			},
			want: "invalid pid",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			rt := f.readRuntime(t)
			tc.mutate(t, f, &rt)
			f.writeRuntime(t, rt)
			st := ReadState(f.rtPath, f.euid, f.procRoot)
			if !st.Present || st.Verified || !st.Stale {
				t.Fatalf("state = %+v, want present+stale", st)
			}
			if !strings.Contains(st.Reason(), tc.want) {
				t.Errorf("Reason() = %q, want containing %q", st.Reason(), tc.want)
			}
		})
	}
}

func TestVerifyReloadTargetFailureRefusesSignal(t *testing.T) {
	cases := []struct {
		name     string
		prep     func(t *testing.T, f *fixture) ReloadOptions
		wantCode int
	}{
		{
			name: "missing-runtime",
			prep: func(t *testing.T, f *fixture) ReloadOptions {
				_ = os.Remove(f.rtPath)
				return f.opts(nil)
			},
			wantCode: configedit.ExitRuntime,
		},
		{
			name: "stale-pid",
			prep: func(t *testing.T, f *fixture) ReloadOptions {
				rt := f.readRuntime(t)
				rt.StartTimeTicks++
				f.writeRuntime(t, rt)
				return f.opts(nil)
			},
			wantCode: configedit.ExitRuntime,
		},
		{
			name: "wrong-boot",
			prep: func(t *testing.T, f *fixture) ReloadOptions {
				rt := f.readRuntime(t)
				rt.BootID = "bad"
				f.writeRuntime(t, rt)
				return f.opts(nil)
			},
			wantCode: configedit.ExitRuntime,
		},
		{
			name: "unsafe-mode",
			prep: func(t *testing.T, f *fixture) ReloadOptions {
				if err := os.Chmod(f.rtPath, 0o666); err != nil {
					t.Fatal(err)
				}
				return f.opts(nil)
			},
			wantCode: configedit.ExitRuntime,
		},
		{
			name: "config-mismatch",
			prep: func(t *testing.T, f *fixture) ReloadOptions {
				o := f.opts(nil)
				other := filepath.Join(f.dir, "cfg", "other.toml")
				if err := os.WriteFile(other, []byte("[server]\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				o.TargetConfigPath = other
				return o
			},
			wantCode: configedit.ExitConflict,
		},
		{
			name: "self-pid",
			prep: func(t *testing.T, f *fixture) ReloadOptions {
				o := f.opts(nil)
				o.SelfPID = testPID
				return o
			},
			wantCode: configedit.ExitRuntime,
		},
		{
			name: "empty-runtime-path",
			prep: func(t *testing.T, f *fixture) ReloadOptions {
				o := f.opts(nil)
				o.RuntimePath = ""
				return o
			},
			wantCode: configedit.ExitRuntime,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			sig := &recSignaler{}
			o := tc.prep(t, f)
			o.Signaler = sig
			res, err := Reload(context.Background(), o)
			if err == nil || res != nil {
				t.Fatalf("Reload = %+v, %v; want error", res, err)
			}
			if got := ExitCode(err); got != tc.wantCode {
				t.Errorf("ExitCode = %d, want %d (err=%v)", got, tc.wantCode, err)
			}
			if calls := sig.recorded(); len(calls) != 0 {
				t.Errorf("signaled %v despite failed verification", calls)
			}
			if _, verr := VerifyReloadTarget(o); verr == nil {
				t.Error("VerifyReloadTarget succeeded")
			}
		})
	}
}

func TestReloadNoWait(t *testing.T) {
	f := newFixture(t)
	sig := &recSignaler{}
	res, err := Reload(context.Background(), ReloadOptions{
		RuntimePath:      f.rtPath,
		TargetConfigPath: f.configPth,
		EUID:             f.euid,
		ProcRoot:         f.procRoot,
		Signaler:         sig,
		SelfPID:          1,
		NoWait:           true,
	})
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	calls := sig.recorded()
	if len(calls) != 1 || calls[0].pid != testPID || calls[0].sig != syscall.SIGHUP {
		t.Fatalf("signal calls = %+v, want one SIGHUP to %d", calls, testPID)
	}
	if res.Waited || res.Outcome != ReloadRequested || res.ExitCode() != 0 {
		t.Errorf("result = %+v, exit=%d", res, res.ExitCode())
	}
	if res.BaselineGen != 7 || res.BaselineDigest != "sha256:abc" || res.ConfigPath != f.configPth {
		t.Errorf("baseline fields = %+v", res)
	}
	if res.PID != testPID || res.Exe != testExe || res.RequestedAt.IsZero() {
		t.Errorf("identity fields = %+v", res)
	}
}

func TestReloadWaitOutcomes(t *testing.T) {
	for _, outcome := range []string{runtime.OutcomeAccepted, runtime.OutcomeAcceptedWithWarnings, runtime.OutcomeRejected} {
		t.Run(outcome, func(t *testing.T) {
			f := newFixture(t)
			var gen uint64
			sig := &recSignaler{
				hook: func(pid int, s syscall.Signal) {
					rt := f.readRuntime(t)
					gen = rt.Generation + 1
					now := time.Now().UTC()
					rt.Generation = gen
					rt.UpdatedAt = now
					rt.LastReload = &runtime.ReloadRecord{
						Generation:           gen,
						RequestedAt:          now,
						FinishedAt:           now,
						Outcome:              outcome,
						Changed:              []string{"defaults.rate"},
						Warnings:             []runtime.Diagnostic{{Path: f.configPth, Message: "warn"}},
						RestartRequired:      []string{"server.queue_size"},
						RestartRequiredFiles: []string{"mtls"},
						MTLS:                 runtime.MTLSReload{Outcome: runtime.MTLSOutcomeUnchanged},
					}
					f.writeRuntime(t, rt)
				},
			}
			o := f.opts(sig)
			o.Wait = 2 * time.Second
			res, err := Reload(context.Background(), o)
			if err != nil {
				t.Fatalf("Reload: %v", err)
			}
			if !res.Waited || res.Outcome != outcome {
				t.Errorf("result = %+v", res)
			}
			if res.Record == nil || res.Record.Generation != 8 || res.Record.Outcome != outcome {
				t.Errorf("record = %+v", res.Record)
			}
			if gen != 8 {
				t.Errorf("hook generation = %d, want 8", gen)
			}
			wantExit := 0
			if outcome == runtime.OutcomeRejected {
				wantExit = configedit.ExitValidation
			}
			if got := res.ExitCode(); got != wantExit {
				t.Errorf("ExitCode = %d, want %d", got, wantExit)
			}
		})
	}
}

func TestReloadWaitTimeoutAndCancel(t *testing.T) {
	f := newFixture(t)
	sig := &recSignaler{}
	o := f.opts(sig)
	o.Wait = 150 * time.Millisecond
	start := time.Now()
	_, err := Reload(context.Background(), o)
	if err == nil {
		t.Fatal("Reload succeeded without daemon update")
	}
	if got := ExitCode(err); got != configedit.ExitRuntime {
		t.Errorf("timeout ExitCode = %d, want %d (err=%v)", got, configedit.ExitRuntime, err)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("timeout took %s", elapsed)
	}
	if len(sig.recorded()) != 1 {
		t.Errorf("signals = %+v, want one", sig.recorded())
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	o.Wait = 5 * time.Second
	start = time.Now()
	_, err = Reload(ctx, o)
	if err == nil {
		t.Fatal("cancelled Reload succeeded")
	}
	if got := ExitCode(err); got != configedit.ExitOperational {
		t.Errorf("cancel ExitCode = %d, want %d (err=%v)", got, configedit.ExitOperational, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("cancel took %s", elapsed)
	}
}

func TestReloadSignalerFailure(t *testing.T) {
	f := newFixture(t)
	sig := &recSignaler{err: errors.New("permission denied")}
	_, err := Reload(context.Background(), f.opts(sig))
	if err == nil {
		t.Fatal("Reload succeeded with failing signaler")
	}
	if got := ExitCode(err); got != configedit.ExitRuntime {
		t.Errorf("ExitCode = %d, want %d", got, configedit.ExitRuntime)
	}
	if len(sig.recorded()) != 1 {
		t.Errorf("signal attempts = %d, want 1", len(sig.recorded()))
	}
	for _, c := range sig.recorded() {
		if c.sig != syscall.SIGHUP {
			t.Errorf("signal %v, want SIGHUP", c.sig)
		}
	}
}

func TestReloadIgnoresStaleReloadRecordAndOldGeneration(t *testing.T) {
	f := newFixture(t)
	rt := f.readRuntime(t)
	// A record from generation 7 (== baseline) must not satisfy a wait.
	rt.LastReload = &runtime.ReloadRecord{Generation: 7, Outcome: runtime.OutcomeAccepted}
	f.writeRuntime(t, rt)
	sig := &recSignaler{}
	o := f.opts(sig)
	o.Wait = 120 * time.Millisecond
	if _, err := Reload(context.Background(), o); err == nil {
		t.Fatal("Reload accepted stale baseline record")
	}
}

func TestSameConfigPath(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.toml")
	if err := os.WriteFile(a, []byte("[server]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(dir, "b.toml")
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	if !SameConfigPath(a, b) {
		t.Errorf("SameConfigPath(%q, %q) = false, want true", a, b)
	}
	if !SameConfigPath(filepath.Join(dir, ".", "a.toml"), a) {
		t.Error("SameConfigPath failed to clean path")
	}
	if SameConfigPath(a, "") || SameConfigPath("", "") || SameConfigPath(a, filepath.Join(dir, "c.toml")) {
		t.Error("SameConfigPath matched different paths")
	}
}

func TestExitCodeAndErrorFormat(t *testing.T) {
	if ExitCode(nil) != 0 {
		t.Error("ExitCode(nil) != 0")
	}
	if ExitCode(errors.New("plain")) != 1 {
		t.Error("ExitCode(plain) != 1")
	}
	if ExitCode(errf(configedit.ExitConflict, "op", "msg")) != configedit.ExitConflict {
		t.Error("ExitCode(conflict) wrong")
	}
	e := wrapErr(configedit.ExitRuntime, "reload", errors.New("boom"), "failed")
	if !strings.Contains(e.Error(), "boom") || !errors.Is(e, errors.New("boom")) && e.Unwrap() == nil {
		t.Errorf("error = %q", e.Error())
	}
	// ExitCode must not call any signaler.
	_ = configedit.ExitUsage
}
