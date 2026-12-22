package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	"voicego/internal/server"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
	apitypes "voicego/pkg/api/types"
)

type blockingSink struct {
	closeStarted chan struct{}
	closeRelease chan struct{}
	closeOnce    sync.Once
	startOnce    sync.Once
}

func (s *blockingSink) Info() apisink.Info {
	return apisink.Info{
		Name: "block",
		Caps: apisink.Caps{StreamConfigurable: true},
	}
}
func (s *blockingSink) Open(context.Context, apisink.Config) error      { return nil }
func (s *blockingSink) SupportsStreamConfigurable() bool                { return true }
func (s *blockingSink) Write(context.Context, apisink.AudioChunk) error { return nil }
func (s *blockingSink) Drain(context.Context) error                     { return nil }
func (s *blockingSink) Cancel(context.Context) error                    { return nil }
func (s *blockingSink) Close() error {
	s.startOnce.Do(func() { close(s.closeStarted) })
	s.closeOnce.Do(func() { <-s.closeRelease })
	return nil
}

func waitPIDGoneMain(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still alive after %s", pid, within)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestShutdownAllIntegratedBoundedAndOrdered is the S-3 harness: real server +
// dispatcher + supervisor over the stub engine (hang_on_shutdown) plus a
// blocking fake sink. It asserts the phased shutdown stays within grace+250ms,
// attempts every phase, kills the engine process group, closes sessions, and
// closes the sink.
func TestShutdownAllIntegratedBoundedAndOrdered(t *testing.T) {
	dir := shortActDir(t)
	stubSrc := buildStubBinary(t)
	realDir := shortActDir(t)
	copyFile(t, stubSrc, filepath.Join(realDir, "voicego-engine-stub"))
	pluginDir := shortActDir(t)
	pidFile := filepath.Join(dir, "stub.pid")
	wrapper := fmt.Sprintf("#!/bin/sh\necho $$ > %q\nexec %q\n",
		pidFile, filepath.Join(realDir, "voicego-engine-stub"))
	if err := os.WriteFile(filepath.Join(pluginDir, "voicego-engine-stub"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeStubTOML(t, `mode = "silence"
hang_on_shutdown = true
min_duration = "10ms"`)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	sup, err := enginehost.New(enginehost.Config{
		Logger:             logger,
		RuntimeBase:        filepath.Join(dir, "rt"),
		HealthInterval:     50 * time.Millisecond,
		HealthPingTimeout:  100 * time.Millisecond,
		HandshakeTimeout:   10 * time.Second,
		DrainTimeout:       2 * time.Second,
		ShutdownRPCTimeout: 80 * time.Millisecond,
		KillTimeout:        80 * time.Millisecond,
		Backoff:            []time.Duration{10 * time.Millisecond},
	}, pluginDir, []enginehost.EngineSpec{{
		Name: "stub", Load: enginehost.LoadEager, ConfigPath: cfgPath,
	}})
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sup.Shutdown(c)
	})
	rawPid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read stub pid: %v", err)
	}
	stubPID, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
	if err != nil {
		t.Fatalf("parse stub pid: %v", err)
	}

	sink := &blockingSink{
		closeStarted: make(chan struct{}),
		closeRelease: make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseSink := func() { releaseOnce.Do(func() { close(sink.closeRelease) }) }
	t.Cleanup(releaseSink)

	disp, err := dispatch.New(routerAdapter{sup: sup, log: logger},
		map[string]apisink.Plugin{"block": sink},
		map[string]apisink.Config{"block": {Name: "block"}},
		dispatch.Defaults{Engine: "stub", OutputModule: "block"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second}, logger)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	preCtx, preCancel := context.WithTimeout(context.Background(), 2*time.Second)
	if err := disp.PrewarmSink(preCtx, "block", apitypes.PCMFormat{
		SampleRate: 22050, Channels: 1, SampleFormat: apitypes.FormatS16LE,
	}); err != nil {
		preCancel()
		t.Fatalf("PrewarmSink: %v", err)
	}
	preCancel()

	sockPath := filepath.Join(dir, "v.sock")
	srv, err := server.New(context.Background(),
		[]server.Listener{server.NewListener(transport.NewUnix(sockPath), server.Policy{})},
		disp, types.NewAtomicIDSource(), logger,
		config.DefaultsSection{Language: "en", Voice: "default", OutputModule: "block"}, 0)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(context.Background()) }()
	select {
	case <-srv.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("server did not start")
	}

	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, "HELLO\r\n"); err != nil {
		t.Fatalf("HELLO write: %v", err)
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("HELLO read: %v", err)
	}
	if got := strings.TrimSpace(string(buf[:n])); got != "200 OK HELLO" {
		t.Fatalf("HELLO reply = %q", got)
	}

	actions := shutdownActions{
		stopAccepting: func(context.Context) error {
			srv.StopAccepting()
			return nil
		},
		drainSessions:    srv.DrainSessions,
		shutdownSessions: srv.Shutdown,
		drainDispatcher:  disp.Drain,
		shutdownDispatcher: func(c context.Context) error {
			return disp.Shutdown(c)
		},
		shutdownEngines: func(c context.Context) error {
			return sup.Shutdown(c)
		},
		closeSinks: disp.CloseSinks,
		stopAux: func(c context.Context) error {
			select {
			case err := <-serveErr:
				return err
			case <-c.Done():
				return c.Err()
			}
		},
	}
	const grace = 300 * time.Millisecond
	start := time.Now()
	ok := shutdownAll(context.Background(), grace, logger, actions)
	elapsed := time.Since(start)
	if elapsed > grace+250*time.Millisecond {
		t.Errorf("integrated shutdown took %s, want <= grace+250ms", elapsed)
	}
	// Engine shutdown and sink close are expected to run out of grace here
	// (hang_on_shutdown + blocking sink Close); grace expiry is not a teardown
	// failure, so phases_ok stays true while every phase still did its bounded
	// teardown.
	if !ok {
		t.Error("shutdownAll reported phases_ok=false for grace-budget expiry")
	}

	logs := logBuf.String()
	for _, phase := range []string{
		"0_stop_accepting", "1_session_drain", "2_dispatcher_drain",
		"3_engine_shutdown", "4_sink_close", "5_auxiliary",
	} {
		if !strings.Contains(logs, "phase="+phase) {
			t.Errorf("phase %s not logged:\n%s", phase, logs)
		}
	}
	waitPIDGoneMain(t, stubPID, time.Second)
	if err := syscall.Kill(-stubPID, 0); err != syscall.ESRCH {
		t.Errorf("engine process group %d still alive: %v", stubPID, err)
	}
	// Session connection must be closed by Shutdown.
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := conn.Read(buf); err == nil {
		t.Error("client session connection still open after shutdown")
	}
	// Sink Close must be initiated (it may still be blocked in its fake Close).
	select {
	case <-sink.closeStarted:
	case <-time.After(2 * time.Second):
		t.Error("blocking sink Close was never called")
	}
	releaseSink()
	_ = disp.Shutdown(context.Background())
	_ = srv.Shutdown(context.Background())
}
