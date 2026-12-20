package enginehost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestMergeEnvAddOverridesBase(t *testing.T) {
	t.Parallel()
	base := []string{
		"PATH=/usr/bin",
		"PLUGIN_UNIX_SOCKET_DIR=/host/evil",
		"PLUGIN_MIN_PORT=1",
		"NAME=old",
	}
	add := []string{
		"PLUGIN_UNIX_SOCKET_DIR=/host/owned",
		"PLUGIN_MIN_PORT=20000",
		"PLUGIN_PROTOCOL_VERSIONS=1",
		"NAME=new",
	}
	got := mergeEnv(base, add)
	want := map[string]string{
		"PATH":                     "/usr/bin",
		"PLUGIN_UNIX_SOCKET_DIR":   "/host/owned",
		"PLUGIN_MIN_PORT":          "20000",
		"PLUGIN_PROTOCOL_VERSIONS": "1",
		"NAME":                     "new",
	}
	if len(got) != len(want) {
		t.Fatalf("mergeEnv = %v, want %d entries", got, len(want))
	}
	for _, kv := range got {
		for k, v := range want {
			if kv == k+"="+v {
				delete(want, k)
			}
		}
	}
	if len(want) != 0 {
		t.Fatalf("mergeEnv missing/incorrect keys: %v (got %v)", want, got)
	}
}

func TestProcLauncherRunWaitsForSubmittedTask(t *testing.T) {
	l := newProcLauncher()
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.run(context.Background(), func() {
			close(started)
			<-release
			close(finished)
		})
	}()
	<-started
	l.requestStop()
	select {
	case err := <-runDone:
		t.Fatalf("run returned %v while submitted task still executing", err)
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run submitted task err = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("run did not return after submitted task completed")
	}
	<-finished
	// A new submission after stop is rejected and must not execute.
	ran := false
	if err := l.run(context.Background(), func() { ran = true }); !errors.Is(err, errLauncherClosed) {
		t.Fatalf("post-stop run err = %v, want errLauncherClosed", err)
	}
	if ran {
		t.Fatal("post-stop task executed")
	}
	_ = l.closeContext(context.Background())
}

func TestProcLauncherCloseBounded(t *testing.T) {
	l := newProcLauncher()
	started := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = l.run(context.Background(), func() {
			close(started)
			<-release
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := l.closeContext(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("closeContext err = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("closeContext took %s, want bounded", elapsed)
	}
	close(release)
	if err := l.closeContext(context.Background()); err != nil {
		t.Fatalf("closeContext after release = %v, want nil", err)
	}
}

func TestRunnerStartFailureClosesPipes(t *testing.T) {
	cmd := exec.Command("/bin/true")
	r, err := newLauncherRunner(cmd, nil, nil, func(*exec.Cmd) error {
		return errors.New("injected start failure")
	}, nil)
	if err != nil {
		t.Fatalf("newLauncherRunner: %v", err)
	}
	if err := r.Start(context.Background()); err == nil {
		t.Fatal("Start succeeded with injected failure")
	}
	buf := make([]byte, 1)
	if _, err := r.Stdout().Read(buf); err == nil {
		t.Fatal("stdout pipe still open after failed Start")
	}
	if _, err := r.Stderr().Read(buf); err == nil {
		t.Fatal("stderr pipe still open after failed Start")
	}
	for name, f := range map[string]*os.File{"stdoutW": r.stdoutW, "stderrW": r.stderrW} {
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("%s not closed after failed Start: %v", name, err)
		}
	}
}
