package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	enginev1 "voicego/pkg/api/engine/v1"
)

const (
	serveHelperEnv = "VOICEGO_SDK_TEST_SERVE_HELPER"
	serveAddrEnv   = "VOICEGO_SDK_TEST_SERVE_ADDR"
)

// TestServeHelperProcess is the re-exec entry point used by the Serve tests:
// the compiled test binary is launched as a child process with serveHelperEnv
// set, and calls the real Serve implementation. Without the env var it is a
// no-op so normal `go test` runs skip it.
func TestServeHelperProcess(t *testing.T) {
	mode := os.Getenv(serveHelperEnv)
	if mode == "" {
		return
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	switch mode {
	case "standalone":
		addr := os.Getenv(serveAddrEnv)
		Serve(Adapt(newFakeEngine()), WithStandalone(addr), WithLogger(logger))
	case "bad-addr":
		Serve(Adapt(newFakeEngine()), WithStandalone("127.0.0.1:-1"), WithLogger(logger))
	case "goplugin":
		Serve(Adapt(newFakeEngine()), WithLogger(logger))
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := lis.Addr().String()
	if err := lis.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	return addr
}

func TestOptions(t *testing.T) {
	def := defaultLogger()
	o := &options{logger: def, standaloneAddr: defaultStandaloneAddr}

	WithLogger(nil)(o)
	if o.logger != def {
		t.Error("WithLogger(nil) replaced the default logger")
	}
	custom := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	WithLogger(custom)(o)
	if o.logger != custom {
		t.Error("WithLogger did not set the logger")
	}

	WithStandalone("")(o)
	if !o.standalone {
		t.Error("WithStandalone(\"\") did not enable standalone mode")
	}
	if o.standaloneAddr != defaultStandaloneAddr {
		t.Errorf("WithStandalone(\"\") addr = %q, want default %q", o.standaloneAddr, defaultStandaloneAddr)
	}
	o2 := &options{}
	WithStandalone("127.0.0.1:12345")(o2)
	if !o2.standalone || o2.standaloneAddr != "127.0.0.1:12345" {
		t.Errorf("WithStandalone(addr) = standalone %v addr %q", o2.standalone, o2.standaloneAddr)
	}
}

func TestHCLogLevel(t *testing.T) {
	if got := hclogLevel(nil); got != hclog.Info {
		t.Errorf("hclogLevel(nil) = %v, want %v", got, hclog.Info)
	}
	cases := []struct {
		name  string
		level slog.Level
		want  hclog.Level
	}{
		{"debug", slog.LevelDebug, hclog.Debug},
		{"info", slog.LevelInfo, hclog.Info},
		{"warn", slog.LevelWarn, hclog.Warn},
		{"error", slog.LevelError, hclog.Error},
		{"off", slog.Level(100), hclog.Error},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: tc.level}))
			if got := hclogLevel(l); got != tc.want {
				t.Errorf("hclogLevel(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestListenStandalone(t *testing.T) {
	lis, err := listenStandalone("127.0.0.1:0")
	if err != nil {
		t.Fatalf("listenStandalone(127.0.0.1:0): %v", err)
	}
	if addr := lis.Addr().String(); !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Errorf("listener addr = %q, want loopback TCP", addr)
	}
	_ = lis.Close()

	if _, err := listenStandalone("127.0.0.1:-1"); err == nil {
		t.Fatal("listenStandalone on an invalid port should fail")
	} else if !strings.Contains(err.Error(), "enginesdk: standalone listen") {
		t.Errorf("listenStandalone error = %v, want wrapped enginesdk context", err)
	}
}

func TestServe_Standalone_GRPCAndCleanShutdown(t *testing.T) {
	addr := freeTCPAddr(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestServeHelperProcess$")
	cmd.Env = append(os.Environ(),
		serveHelperEnv+"=standalone",
		serveAddrEnv+"="+addr,
		// Also exercise the env-driven standalone branch in Serve.
		StandaloneEnv+"=1",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()
	client := enginev1.NewEngineServiceClient(conn)

	deadline := time.Now().Add(10 * time.Second)
	var info *enginev1.EngineInfo
	for {
		cctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		info, err = client.GetInfo(cctx, &enginev1.Empty{})
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("standalone server never answered GetInfo: %v\nstderr:\n%s", err, stderr.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	if info.GetName() != "fake" {
		t.Errorf("GetInfo name = %q, want fake", info.GetName())
	}
	if info.GetProtocolVersion() != enginev1.ProtocolVersion ||
		info.GetProtocolMinor() != enginev1.ProtocolMinor ||
		info.GetSdkVersion() != Version {
		t.Errorf("GetInfo adapter defaults missing: %+v", info)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	langs, err := client.ListLanguages(ctx, &enginev1.Empty{})
	if err != nil || len(langs.GetLanguages()) != 1 || langs.GetLanguages()[0].GetCode() != "en" {
		t.Fatalf("ListLanguages = (%v, %v)", langs, err)
	}
	voices, err := client.ListVoices(ctx, &enginev1.ListVoicesRequest{Language: "en"})
	if err != nil || len(voices.GetVoices()) != 1 || voices.GetVoices()[0].GetName() != "default" {
		t.Fatalf("ListVoices = (%v, %v)", voices, err)
	}

	// Synthesize over real gRPC: newFakeEngine writes 60 bytes at 1000 Hz mono
	// S16LE (40-byte target) then Progress(50) then Mark("mark-a").
	stream, err := client.Synthesize(ctx, &enginev1.SynthRequest{Text: "hello", UtteranceId: "u-1"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	var chunks []*enginev1.AudioChunk
	for {
		ch, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Synthesize Recv: %v", err)
		}
		chunks = append(chunks, ch)
	}
	if len(chunks) != 4 {
		t.Fatalf("Synthesize returned %d chunks, want 4 (40B, 20B, progress, mark)", len(chunks))
	}
	if got := chunks[0].GetPcm(); len(got) != 40 {
		t.Fatalf("chunk[0] pcm len = %d, want 40", len(got))
	}
	if got := chunks[1].GetPcm(); len(got) != 20 {
		t.Fatalf("chunk[1] pcm len = %d, want 20", len(got))
	}
	if chunks[2].GetProgress() == nil || chunks[2].GetProgress().GetPercent() != 50 {
		t.Fatalf("chunk[2] = %v, want progress 50", chunks[2])
	}
	if chunks[3].GetMark() == nil || chunks[3].GetMark().GetName() != "mark-a" {
		t.Fatalf("chunk[3] = %v, want mark-a", chunks[3])
	}

	cres, err := client.Cancel(ctx, &enginev1.CancelRequest{UtteranceId: "u-1"})
	if err != nil || !cres.GetAccepted() {
		t.Fatalf("Cancel = (%v, %v)", cres, err)
	}
	if _, err := client.Shutdown(ctx, &enginev1.Empty{}); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal helper: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case err := <-waitCh:
		waited = true
		if err != nil {
			t.Fatalf("helper exited with %v after SIGTERM\nstderr:\n%s", err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("helper did not exit after SIGTERM\nstderr:\n%s", stderr.String())
	}
}

func TestServe_Standalone_ListenFailureExitsNonZero(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestServeHelperProcess$")
	cmd.Env = append(os.Environ(), serveHelperEnv+"=bad-addr")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected non-zero exit, got %v\noutput:\n%s", err, out)
	}
	if exitErr.ExitCode() != 1 {
		t.Errorf("exit code = %d, want 1\noutput:\n%s", exitErr.ExitCode(), out)
	}
	if !strings.Contains(string(out), "standalone listen failed") {
		t.Errorf("output missing listen-failure log:\n%s", out)
	}
}

func TestServe_GoPlugin_HandshakeAndControlPlane(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestServeHelperProcess$")
	cmd.Env = append(os.Environ(), serveHelperEnv+"=goplugin")

	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  enginev1.Handshake(),
		Plugins:          plugin.PluginSet{enginev1.PluginName: &enginev1.GRPCPlugin{}},
		Cmd:              cmd,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           hclog.NewNullLogger(),
		StartTimeout:     10 * time.Second,
	})
	defer client.Kill()

	rpcClient, err := client.Client()
	if err != nil {
		t.Fatalf("go-plugin Client(): %v", err)
	}
	raw, err := rpcClient.Dispense(enginev1.PluginName)
	if err != nil {
		t.Fatalf("Dispense(%q): %v", enginev1.PluginName, err)
	}
	svc, ok := raw.(enginev1.EngineServiceClient)
	if !ok {
		t.Fatalf("dispensed %T, want EngineServiceClient", raw)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := svc.GetInfo(ctx, &enginev1.Empty{})
	if err != nil {
		t.Fatalf("GetInfo over go-plugin: %v", err)
	}
	if info.GetName() != "fake" {
		t.Errorf("GetInfo name = %q, want fake", info.GetName())
	}
	if info.GetSdkVersion() != Version {
		t.Errorf("GetInfo sdk_version = %q, want %q", info.GetSdkVersion(), Version)
	}
	if _, err := svc.ListVoices(ctx, &enginev1.ListVoicesRequest{}); err != nil {
		t.Fatalf("ListVoices over go-plugin: %v", err)
	}
	stream, err := svc.Synthesize(ctx, &enginev1.SynthRequest{Text: "hello"})
	if err != nil {
		t.Fatalf("Synthesize over go-plugin: %v", err)
	}
	count := 0
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv over go-plugin: %v", err)
		}
		count++
	}
	if count != 4 {
		t.Errorf("Synthesize over go-plugin returned %d chunks, want 4", count)
	}
}
