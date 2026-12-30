package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/dispatch/dispatchtest"
	"voicego/internal/metrics"
	enginehost "voicego/internal/plugin"
	goruntime "voicego/internal/runtime"
	"voicego/internal/server"
	sinkfactory "voicego/internal/sink/factory"
	"voicego/internal/testutil"
	"voicego/internal/transport"
	"voicego/internal/types"
	apisink "voicego/pkg/api/sink"
)

type reloadConfigSpec struct {
	logLevel            string
	language            string
	voice               string
	outputModule        string
	engineOutputModule  string
	defaultEngine       string
	addAltEngine        bool
	recoveryCooldown    string
	recoveryCooldownMax string
	recoveryMaxAttempts int
}

type reloadHarness struct {
	t           *testing.T
	dir         string
	rootPath    string
	socketPath  string
	pluginDir   string
	runtimeBase string
	logger      *slog.Logger
	logs        *runtimeLogBuffer
	loaded      *config.Loaded
	metrics     *metrics.Registry
	supervisor  *enginehost.Supervisor
	dispatcher  *dispatch.Dispatcher
	server      *server.Server
	status      *runtimeStatus
	worker      *reloadWorker
	stop        func()
	serveErr    chan error
}

func (h *reloadHarness) renderConfig(spec reloadConfigSpec) string {
	h.t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "[server]\n")
	fmt.Fprintf(&b, "log_level = %q\n", spec.logLevel)
	fmt.Fprintf(&b, "queue_size = 4\n")
	fmt.Fprintf(&b, "metrics_interval = \"0s\"\n")
	fmt.Fprintf(&b, "sink_prewarm = false\n\n")
	fmt.Fprintf(&b, "[transports.unix]\n")
	fmt.Fprintf(&b, "enabled = true\n")
	fmt.Fprintf(&b, "path = %q\n\n", h.socketPath)
	defaultEngine := spec.defaultEngine
	if defaultEngine == "" {
		defaultEngine = "stub"
	}
	fmt.Fprintf(&b, "[defaults]\n")
	fmt.Fprintf(&b, "engine = %q\n", defaultEngine)
	fmt.Fprintf(&b, "language = %q\n", spec.language)
	fmt.Fprintf(&b, "voice = %q\n", spec.voice)
	outputModule := spec.outputModule
	if outputModule == "" {
		outputModule = "null"
	}
	fmt.Fprintf(&b, "output_module = %q\n\n", outputModule)
	fmt.Fprintf(&b, "[engines]\n")
	fmt.Fprintf(&b, "plugin_dir = %q\n", h.pluginDir)
	if spec.recoveryCooldown != "" {
		fmt.Fprintf(&b, "recovery_cooldown = %q\n", spec.recoveryCooldown)
	}
	if spec.recoveryCooldownMax != "" {
		fmt.Fprintf(&b, "recovery_cooldown_max = %q\n", spec.recoveryCooldownMax)
	}
	if spec.recoveryMaxAttempts != 0 {
		fmt.Fprintf(&b, "recovery_max_attempts = %d\n", spec.recoveryMaxAttempts)
	}
	fmt.Fprintf(&b, "\n")
	fmt.Fprintf(&b, "[[engines.engine]]\n")
	fmt.Fprintf(&b, "name = \"stub\"\n")
	fmt.Fprintf(&b, "enabled = true\n")
	fmt.Fprintf(&b, "load = \"eager\"\n")
	fmt.Fprintf(&b, "config = %q\n", filepath.Join(h.dir, "stub.toml"))
	if spec.engineOutputModule != "" {
		fmt.Fprintf(&b, "output_module = %q\n", spec.engineOutputModule)
	}
	if spec.addAltEngine {
		fmt.Fprintf(&b, "\n[[engines.engine]]\n")
		fmt.Fprintf(&b, "name = \"alt\"\n")
		fmt.Fprintf(&b, "enabled = true\n")
		fmt.Fprintf(&b, "load = \"eager\"\n")
		fmt.Fprintf(&b, "config = %q\n", filepath.Join(h.dir, "alt-engine.toml"))
	}
	fmt.Fprintf(&b, "\n[[include.output]]\npath = %q\n", filepath.Join(h.dir, "null.toml"))
	fmt.Fprintf(&b, "\n[[include.output]]\npath = %q\n", filepath.Join(h.dir, "alt.toml"))
	return b.String()
}

func (h *reloadHarness) writeConfig(spec reloadConfigSpec) {
	h.t.Helper()
	writeReloadAtomic(h.t, h.loaded.RootPath, []byte(h.renderConfig(spec)))
}

func writeReloadAtomic(t *testing.T, path string, data []byte) {
	t.Helper()
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".reload-config-*.tmp")
	if err != nil {
		t.Fatalf("create temp config: %v", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		t.Fatalf("write temp config: %v", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		t.Fatalf("chmod temp config: %v", err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatalf("close temp config: %v", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		t.Fatalf("rename temp config: %v", err)
	}
}

func newReloadHarness(t *testing.T) *reloadHarness {
	t.Helper()
	return newReloadHarnessWith(t, nil)
}

// newReloadHarnessWith is newReloadHarness with an optional hook to adjust the
// reload worker configuration (for example test seams or a fake mTLS reloader)
// before Start.
func newReloadHarnessWith(t *testing.T, mutate func(*reloadWorkerConfig)) *reloadHarness {
	t.Helper()
	return newReloadHarnessSpec(t, mutate, reloadConfigSpec{logLevel: "error", language: "en", voice: "default"})
}

func newReloadHarnessSpec(t *testing.T, mutate func(*reloadWorkerConfig), initialSpec reloadConfigSpec) *reloadHarness {
	t.Helper()
	_ = testutil.NewXDG(t)

	dir := shortActDir(t)
	socketPath := shortSocketPath(t, "reload")
	pluginDir := pluginDirFor(t, stubEngineSpec{name: "stub", load: enginehost.LoadEager})

	h := &reloadHarness{
		t:          t,
		dir:        dir,
		rootPath:   filepath.Join(dir, "voicegod.toml"),
		socketPath: socketPath,
		pluginDir:  pluginDir,
	}
	h.logs = &runtimeLogBuffer{}
	h.logger = slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	files := map[string]string{
		"stub.toml": "mode = \"silence\"\nmin_duration = \"10ms\"\n",
		"null.toml": "name = \"null\"\n",
		"alt.toml":  "name = \"alt\"\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(h.rootPath, []byte(h.renderConfig(initialSpec)), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	ctx := context.Background()
	loaded, err := config.Load(ctx, h.rootPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if err := config.Validate(ctx, loaded, nil, nil, h.logger); err != nil {
		t.Fatalf("config.Validate: %v", err)
	}
	h.loaded = loaded
	h.rootPath = loaded.RootPath

	specs, err := buildSupervisorSpecs(loaded, h.logger)
	if err != nil {
		t.Fatalf("buildSupervisorSpecs: %v", err)
	}
	runtimeBase := shortRuntimeBase(t)
	h.runtimeBase = runtimeBase
	h.metrics = metrics.New()
	baseCfg := enginehost.Config{
		Logger:           h.logger,
		Metrics:          h.metrics,
		RuntimeBase:      runtimeBase,
		HealthInterval:   20 * time.Millisecond,
		HandshakeTimeout: 10 * time.Second,
		DrainTimeout:     2 * time.Second,
		Backoff: []time.Duration{
			5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond,
			5 * time.Millisecond, 5 * time.Millisecond,
		},
	}
	sup, err := enginehost.New(applyEngineRecoveryConfig(baseCfg, loaded.Root.Engines), pluginDir, specs)
	if err != nil {
		t.Fatalf("supervisor New: %v", err)
	}
	registerSupervisorCleanup(t, sup)
	h.supervisor = sup
	bootCtx, bootCancel := context.WithTimeout(ctx, 15*time.Second)
	defer bootCancel()
	if err := sup.Boot(bootCtx); err != nil {
		t.Fatalf("supervisor Boot: %v", err)
	}

	configuredDefault := loaded.Root.Defaults.Engine
	resolver := newEffectiveDefaultResolver(configuredDefault, sup, h.logger)
	_ = resolver.Effective()

	nullPlugin, err := sinkfactory.New("null", h.logger)
	if err != nil {
		t.Fatalf("build null sink: %v", err)
	}
	altPlugin := &dispatchtest.CountingPlugin{NameVal: "alt", Sink: &dispatchtest.RecordingSink{}}
	sinks := map[string]apisink.Plugin{"null": nullPlugin, "alt": altPlugin}
	outputs := make(map[string]apisink.Config, len(loaded.Outputs))
	for _, oc := range loaded.Outputs {
		id := oc.EndpointID()
		outputs[id] = apisink.Config{Name: oc.Name, EndpointID: id, Extra: oc.Extra}
	}
	disp, err := dispatch.New(
		routerAdapter{sup: sup, log: h.logger},
		sinks,
		outputs,
		dispatcherDefaults(loaded.Root, loaded.Root.Defaults.Engine),
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second, SinkOpenTimeout: 500 * time.Millisecond},
		h.logger,
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	h.dispatcher = disp

	srv, err := server.New(ctx,
		[]server.Listener{server.NewListener(transport.NewUnix(socketPath), server.Policy{})},
		disp, types.NewAtomicIDSource(), h.logger, loaded.Root.Defaults, loaded.Root.SSIP.Limits.MaxFrameSize)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	srv.SetEngineDirectory(engineDirAdapter{sup: sup})
	srv.SetEffectiveDefaultEngine(resolver.Effective)
	srv.SetReplyCodeProfile(loaded.Root.SSIP.ReplyCodeProfile)
	h.server = srv
	h.serveErr = make(chan error, 1)
	go func() { h.serveErr <- srv.Serve(ctx) }()

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(cleanupCtx)
		_ = disp.Shutdown(cleanupCtx)
		select {
		case <-h.serveErr:
		case <-cleanupCtx.Done():
		}
	})

	runtimeTransport := goruntime.Transport{UnixSocket: runtimeUnixSocket(srv.Transports())}
	status := newRuntimeStatus(h.logger, loaded.RootPath, loaded, sup.EngineStatuses)
	if status == nil {
		t.Fatalf("newRuntimeStatus returned nil: %s", h.logs.String())
	}
	h.status = status
	status.SetTransport(runtimeTransport)
	status.SetActive(runtimeStateForLoaded(loaded, 0, runtimeTransport, nil))
	t.Cleanup(func() { status.Close() })

	workerCfg := reloadWorkerConfig{
		Logger:                  h.logger,
		ConfigPath:              loaded.RootPath,
		Supervisor:              sup,
		Server:                  srv,
		Dispatcher:              disp,
		Status:                  status,
		BaseEngineConfig:        baseCfg,
		Transport:               runtimeTransport,
		ActiveConfig:            loaded,
		ActiveConfiguredDefault: configuredDefault,
	}
	if mutate != nil {
		mutate(&workerCfg)
	}
	h.worker = newReloadWorker(workerCfg)
	h.stop = h.worker.Start(context.Background())
	t.Cleanup(func() { h.stop() })
	return h
}

func sendReloadSelfSIGHUP(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("kill self SIGHUP: %v", err)
	}
}

func waitReloadRecord(t *testing.T, rtPath string, baselineGen uint64) *goruntime.ReloadRecord {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec, err := goruntime.WaitReload(ctx, rtPath, baselineGen, time.Now())
	if err != nil {
		t.Fatalf("WaitReload(baseline=%d): %v", baselineGen, err)
	}
	return rec
}

func readReloadRuntime(t *testing.T, rtPath string) *goruntime.RuntimeFile {
	t.Helper()
	rt, err := goruntime.ReadVerified(rtPath, os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified(%s): %v", rtPath, err)
	}
	return rt
}

func waitReloadLogs(t *testing.T, logs *runtimeLogBuffer, substr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logs.String(), substr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("logs missing %q:\n%s", substr, logs.String())
}

func dialReloadSSIP(t *testing.T, socketPath string) *ssipClient {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.Dial("unix", socketPath)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial reload socket %s: %v", socketPath, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return dialUnixClient(t, socketPath)
}

func getReloadSetting(t *testing.T, client *ssipClient, verb string) string {
	t.Helper()
	client.send(t, "GET "+verb)
	fr, err := client.expectCode(t, 3*time.Second, 251)
	if err != nil {
		t.Fatalf("GET %s: %v", verb, err)
	}
	if len(fr.body) == 0 {
		t.Fatalf("GET %s returned empty body", verb)
	}
	return fr.body[0]
}

func TestReloadWorker_StartStopCleanShutdown(t *testing.T) {
	h := newReloadHarness(t)

	h.worker.StopWorker()
	select {
	case <-h.worker.done:
	default:
		t.Fatal("StopWorker returned but worker done channel is not closed")
	}
	// The returned stop is idempotent and also joins the relay goroutine.
	h.stop()
	h.stop()
	select {
	case <-h.worker.done:
	default:
		t.Fatal("worker done channel closed state lost after stop")
	}
}

func TestReloadWorker_SIGHUPAcceptedUpdatesEffectiveAndStatus(t *testing.T) {
	h := newReloadHarness(t)
	if h.socketPath == "" {
		t.Fatal("socket path missing")
	}
	initialDigest := h.loaded.Digest()
	initialRT := readReloadRuntime(t, h.status.Path())
	if initialRT.Generation != 0 || initialRT.LastReload != nil {
		t.Fatalf("initial runtime: generation=%d lastReload=%+v, want 0/nil", initialRT.Generation, initialRT.LastReload)
	}
	if initialRT.ConfigDigest != initialDigest {
		t.Fatalf("initial digest = %q, want %q", initialRT.ConfigDigest, initialDigest)
	}

	// log_level is restart-only; language/voice and the engine output route
	// are reloadable. The active snapshot must keep the old server section.
	h.writeConfig(reloadConfigSpec{
		logLevel:           "debug",
		language:           "fr",
		voice:              "fr-voice",
		engineOutputModule: "alt",
	})
	sendReloadSelfSIGHUP(t)
	rec := waitReloadRecord(t, h.status.Path(), 0)

	if rec.Generation != 1 {
		t.Fatalf("reload generation = %d, want 1", rec.Generation)
	}
	if rec.Outcome != goruntime.OutcomeAccepted || !rec.Accepted() {
		t.Fatalf("outcome = %q accepted=%v, want accepted", rec.Outcome, rec.Accepted())
	}
	if len(rec.Errors) != 0 || len(rec.Warnings) != 0 {
		t.Fatalf("errors=%v warnings=%v, want none", rec.Errors, rec.Warnings)
	}
	wantChanged := []string{"defaults.language", "defaults.voice", "engines.kept:stub"}
	if !reflect.DeepEqual(rec.Changed, wantChanged) {
		t.Errorf("changed = %v, want %v", rec.Changed, wantChanged)
	}
	if want := []string{"server.log_level"}; !reflect.DeepEqual(rec.RestartRequired, want) {
		t.Errorf("restart_required = %v, want %v", rec.RestartRequired, want)
	}
	if want := []string{h.loaded.RootPath}; !reflect.DeepEqual(rec.RestartRequiredFiles, want) {
		t.Errorf("restart_required_files = %v, want %v", rec.RestartRequiredFiles, want)
	}
	if rec.MTLS.Outcome != goruntime.MTLSOutcomeDisabled {
		t.Errorf("mtls outcome = %q, want disabled", rec.MTLS.Outcome)
	}

	candidate, err := config.Load(context.Background(), h.loaded.RootPath)
	if err != nil {
		t.Fatalf("load accepted candidate: %v", err)
	}
	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 1 {
		t.Errorf("runtime generation = %d, want 1", rt.Generation)
	}
	if rt.LastReload == nil || rt.LastReload.Generation != 1 {
		t.Errorf("runtime last_reload = %+v, want generation 1", rt.LastReload)
	}
	if rt.ConfigDigest != candidate.Digest() {
		t.Errorf("runtime digest = %q, want candidate digest %q", rt.ConfigDigest, candidate.Digest())
	}
	if rt.ConfigDigest == initialDigest {
		t.Error("runtime digest did not change after accepted reload")
	}
	if rt.ConfigPath != h.loaded.RootPath {
		t.Errorf("runtime config path = %q, want %q", rt.ConfigPath, h.loaded.RootPath)
	}
	if rt.Transport.UnixSocket != h.socketPath {
		t.Errorf("runtime socket = %q, want %q", rt.Transport.UnixSocket, h.socketPath)
	}

	cands, err := h.dispatcher.OutputCandidates("stub", "")
	if err != nil {
		t.Fatalf("OutputCandidates(stub, \"\"): %v", err)
	}
	if want := []string{"alt"}; !reflect.DeepEqual(cands, want) {
		t.Errorf("engine output candidates = %v, want %v", cands, want)
	}
	override, err := h.dispatcher.OutputCandidates("stub", "null")
	if err != nil {
		t.Fatalf("OutputCandidates(stub, null): %v", err)
	}
	if want := []string{"null"}; !reflect.DeepEqual(override, want) {
		t.Errorf("request override candidates = %v, want %v", override, want)
	}

	// The server snapshot swap is observable on a fresh SSIP session.
	client := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client, "LANGUAGE"); got != "fr" {
		t.Errorf("GET LANGUAGE = %q, want fr", got)
	}
	if got := getReloadSetting(t, client, "VOICE"); got != "fr-voice" {
		t.Errorf("GET VOICE = %q, want fr-voice", got)
	}
	if got := getReloadSetting(t, client, "OUTPUT_MODULE"); got != "stub" {
		t.Errorf("GET OUTPUT_MODULE = %q, want stub", got)
	}

	h.stop()
	select {
	case <-h.worker.done:
	default:
		t.Fatal("worker done channel not closed after stop")
	}
	if h.worker.generation != 1 {
		t.Errorf("worker generation = %d, want 1", h.worker.generation)
	}
	if got := h.worker.active.Root.Server.LogLevel; got != "error" {
		t.Errorf("effective server.log_level = %q, want pinned active error", got)
	}
	if got := h.worker.active.Root.Defaults.Language; got != "fr" {
		t.Errorf("effective language = %q, want fr", got)
	}
	if got := h.worker.active.Root.Defaults.Voice; got != "fr-voice" {
		t.Errorf("effective voice = %q, want fr-voice", got)
	}
	if got := h.worker.active.Root.Engines.Engine[0].OutputModule; got != "alt" {
		t.Errorf("effective engine output_module = %q, want alt", got)
	}
	if got := h.worker.active.Root.Transports.Unix.Path; got != h.socketPath {
		t.Errorf("effective unix path = %q, want %q", got, h.socketPath)
	}
	if len(h.worker.active.Outputs) != 2 {
		t.Errorf("effective outputs = %d, want pinned active 2", len(h.worker.active.Outputs))
	}
}

func TestReloadWorker_RejectedCandidateLeavesActiveAndStatusUnchanged(t *testing.T) {
	h := newReloadHarness(t)
	initialDigest := h.loaded.Digest()

	bad := []byte("[[server]\nthis is not valid toml\n")
	writeReloadAtomic(t, h.loaded.RootPath, bad)
	sendReloadSelfSIGHUP(t)
	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 {
		t.Fatalf("generation = %d, want 1", rec.Generation)
	}
	if rec.Outcome != goruntime.OutcomeRejected || rec.Accepted() {
		t.Fatalf("outcome = %q accepted=%v, want rejected", rec.Outcome, rec.Accepted())
	}
	if len(rec.Errors) == 0 {
		t.Fatal("rejected record has no errors")
	}
	if rec.Errors[0].Path == "" || rec.Errors[0].Message == "" {
		t.Fatalf("rejected diagnostic incomplete: %+v", rec.Errors[0])
	}
	if len(rec.Changed) != 0 {
		t.Errorf("changed = %v, want empty", rec.Changed)
	}
	if rec.MTLS.Outcome != goruntime.MTLSOutcomeDisabled {
		t.Errorf("mtls outcome = %q, want disabled", rec.MTLS.Outcome)
	}
	waitReloadLogs(t, h.logs, "voicegod: reload rejected")
	waitReloadLogs(t, h.logs, "first_error=")

	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 1 || rt.LastReload == nil || rt.LastReload.Generation != 1 {
		t.Fatalf("runtime generation=%d last=%+v, want generation 1", rt.Generation, rt.LastReload)
	}
	if rt.ConfigDigest != initialDigest {
		t.Errorf("runtime digest changed on rejection: %q, want %q", rt.ConfigDigest, initialDigest)
	}
	if rt.Transport.UnixSocket != h.socketPath {
		t.Errorf("runtime socket = %q, want %q", rt.Transport.UnixSocket, h.socketPath)
	}
	if rt.ConfigPath != h.loaded.RootPath {
		t.Errorf("runtime config path = %q, want %q", rt.ConfigPath, h.loaded.RootPath)
	}

	cands, err := h.dispatcher.OutputCandidates("stub", "")
	if err != nil {
		t.Fatalf("OutputCandidates after reject: %v", err)
	}
	if want := []string{"null"}; !reflect.DeepEqual(cands, want) {
		t.Errorf("output candidates after reject = %v, want %v", cands, want)
	}
	client := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client, "LANGUAGE"); got != "en" {
		t.Errorf("GET LANGUAGE after reject = %q, want en", got)
	}
	if got := getReloadSetting(t, client, "VOICE"); got != "default" {
		t.Errorf("GET VOICE after reject = %q, want default", got)
	}

	// A later valid candidate is still applied, proving the worker survives
	// rejection and builds on the original active snapshot.
	h.writeConfig(reloadConfigSpec{logLevel: "error", language: "fr", voice: "fr-2"})
	sendReloadSelfSIGHUP(t)
	rec2 := waitReloadRecord(t, h.status.Path(), 1)
	if rec2.Generation != 2 || !rec2.Accepted() {
		t.Fatalf("second reload generation=%d outcome=%q, want 2/accepted", rec2.Generation, rec2.Outcome)
	}
	if want := []string{"defaults.language", "defaults.voice", "engines.kept:stub"}; !reflect.DeepEqual(rec2.Changed, want) {
		t.Errorf("second reload changed = %v, want %v", rec2.Changed, want)
	}
	client2 := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client2, "LANGUAGE"); got != "fr" {
		t.Errorf("GET LANGUAGE after valid reload = %q, want fr", got)
	}

	h.stop()
	if got := h.worker.active.Root.Server.LogLevel; got != "error" {
		t.Errorf("active server.log_level = %q, want error", got)
	}
}

func TestReloadWorker_SerializedPassesAndCoalescedSIGHUP(t *testing.T) {
	h := newReloadHarness(t)
	fifo := h.loaded.RootPath
	if err := os.Remove(fifo); err != nil {
		t.Fatalf("remove root config for fifo: %v", err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	t.Cleanup(func() {
		fi, err := os.Stat(fifo)
		if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			return
		}
		// Best-effort unblock a worker stuck reading the fifo on test failure.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			fd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if err == nil {
				f := os.NewFile(uintptr(fd), fifo)
				_, _ = f.Write([]byte("not = [valid\n"))
				_ = f.Close()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	// First SIGHUP starts pass 1, which blocks in config.Load opening the fifo.
	sendReloadSelfSIGHUP(t)
	fd1 := waitReloadFIFOWriter(t, fifo)

	// While pass 1 is blocked, repeated SIGHUPs must collapse into one pending
	// notification (channel cap 1) rather than launching concurrent passes.
	deadline := time.Now().Add(3 * time.Second)
	for len(h.worker.notify) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("reload worker never queued a pending SIGHUP notification")
		}
		sendReloadSelfSIGHUP(t)
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < 3; i++ {
		sendReloadSelfSIGHUP(t)
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(h.worker.notify); got != 1 {
		t.Fatalf("pending notifications = %d, want coalesced 1", got)
	}

	cfg1 := h.renderConfig(reloadConfigSpec{logLevel: "error", language: "de", voice: "v1"})
	writeReloadFIFOWriter(t, fd1, cfg1)
	rec1 := waitReloadRecord(t, h.status.Path(), 0)
	if rec1.Generation != 1 || !rec1.Accepted() {
		t.Fatalf("pass1 generation=%d outcome=%q, want 1/accepted", rec1.Generation, rec1.Outcome)
	}
	if want := []string{"defaults.language", "defaults.voice", "engines.kept:stub"}; !reflect.DeepEqual(rec1.Changed, want) {
		t.Errorf("pass1 changed = %v, want %v", rec1.Changed, want)
	}

	// The coalesced notification starts pass 2, which blocks on the fifo again.
	fd2 := waitReloadFIFOWriter(t, fifo)
	cfg2 := h.renderConfig(reloadConfigSpec{logLevel: "error", language: "es", voice: "v2"})
	writeReloadFIFOWriter(t, fd2, cfg2)
	rec2 := waitReloadRecord(t, h.status.Path(), 1)
	if rec2.Generation != 2 || !rec2.Accepted() {
		t.Fatalf("pass2 generation=%d outcome=%q, want 2/accepted", rec2.Generation, rec2.Outcome)
	}
	if want := []string{"defaults.language", "defaults.voice", "engines.kept:stub"}; !reflect.DeepEqual(rec2.Changed, want) {
		t.Errorf("pass2 changed = %v, want %v", rec2.Changed, want)
	}

	// Restore a regular root file and verify no extra pass runs.
	if err := os.Remove(fifo); err != nil {
		t.Fatalf("remove fifo: %v", err)
	}
	writeReloadAtomic(t, fifo, []byte(cfg2))
	time.Sleep(150 * time.Millisecond)
	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 2 {
		t.Fatalf("runtime generation after idle wait = %d, want 2", rt.Generation)
	}

	h.stop()
	if h.worker.generation != 2 {
		t.Errorf("worker generation = %d, want 2", h.worker.generation)
	}
	if got := h.worker.active.Root.Defaults.Language; got != "es" {
		t.Errorf("final effective language = %q, want es", got)
	}
	if got := h.worker.active.Root.Defaults.Voice; got != "v2" {
		t.Errorf("final effective voice = %q, want v2", got)
	}
}

func waitReloadFIFOWriter(t *testing.T, fifo string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		fd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err == nil {
			return fd
		}
		if time.Now().After(deadline) {
			t.Fatalf("reload worker never blocked reading fifo %s: %v", fifo, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func writeReloadFIFOWriter(t *testing.T, fd int, content string) {
	t.Helper()
	f := os.NewFile(uintptr(fd), "reload-fifo-writer")
	if _, err := f.Write([]byte(content)); err != nil {
		_ = f.Close()
		t.Fatalf("write fifo: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close fifo writer: %v", err)
	}
}

// replaceRootWithReloadFIFO replaces path with a named pipe so the next
// config.Load blocks opening/reading it, and registers a best-effort cleanup
// that unblocks a stuck reader if the test fails early.
func replaceRootWithReloadFIFO(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove root config for fifo: %v", err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	t.Cleanup(func() {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			return
		}
		// Best-effort unblock a reader stuck on the fifo on test failure.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if err == nil {
				f := os.NewFile(uintptr(fd), path)
				_, _ = f.Write([]byte("not = [valid\n"))
				_ = f.Close()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// stagedGenerationDirs lists per-generation g-* directories under the
// supervisor's shared runtime plugin dir.
func stagedGenerationDirs(t *testing.T, runtimeBase string) []string {
	t.Helper()
	dir := filepath.Join(runtimeBase, "plugins")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read runtime plugin dir %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "g-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func waitForReloadSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestReloadWorker_StopContextUnblocksBlockedConfigRead(t *testing.T) {
	h := newReloadHarness(t)
	initialDigest := h.loaded.Digest()
	fifo := h.loaded.RootPath
	replaceRootWithReloadFIFO(t, fifo)

	sendReloadSelfSIGHUP(t)
	fd := waitReloadFIFOWriter(t, fifo)

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	start := time.Now()
	err := h.worker.StopWorkerContext(stopCtx)
	elapsed := time.Since(start)
	cancel()
	if err != nil {
		t.Fatalf("StopWorkerContext with blocked config read: %v", err)
	}
	if elapsed > time.Second {
		t.Errorf("StopWorkerContext took %s, want bounded join <= 1s", elapsed)
	}
	select {
	case <-h.worker.done:
	default:
		t.Fatal("worker done channel not closed after StopWorkerContext")
	}

	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeRejected {
		t.Fatalf("generation=%d outcome=%q, want 1/rejected", rec.Generation, rec.Outcome)
	}
	if rec.MTLS.Outcome != goruntime.MTLSOutcomeSkipped {
		t.Errorf("mtls outcome = %q, want skipped", rec.MTLS.Outcome)
	}
	if len(rec.Errors) != 1 || rec.Errors[0].Path != "reload" ||
		!strings.Contains(rec.Errors[0].Message, "reload canceled") ||
		!strings.Contains(rec.Errors[0].Message, "context canceled") {
		t.Fatalf("errors = %+v, want reload canceled diagnostic", rec.Errors)
	}
	if len(rec.Changed) != 0 {
		t.Errorf("changed = %v, want empty", rec.Changed)
	}
	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 1 {
		t.Errorf("runtime generation = %d, want 1", rt.Generation)
	}
	if rt.ConfigDigest != initialDigest {
		t.Errorf("runtime digest = %q, want unchanged %q", rt.ConfigDigest, initialDigest)
	}
	if rt.ConfigPath != h.loaded.RootPath {
		t.Errorf("runtime config path = %q, want %q", rt.ConfigPath, h.loaded.RootPath)
	}
	if rt.Transport.UnixSocket != h.socketPath {
		t.Errorf("runtime socket = %q, want %q", rt.Transport.UnixSocket, h.socketPath)
	}
	client := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client, "LANGUAGE"); got != "en" {
		t.Errorf("GET LANGUAGE after canceled reload = %q, want en", got)
	}
	if got := getReloadSetting(t, client, "VOICE"); got != "default" {
		t.Errorf("GET VOICE after canceled reload = %q, want default", got)
	}

	// Unblock the orphaned config loader and remove the fifo so cleanup sees a
	// regular path (or no path) and does not wait.
	writeReloadFIFOWriter(t, fd, "not = [valid\n")
	if err := os.Remove(fifo); err != nil {
		t.Fatalf("remove fifo: %v", err)
	}
	h.stop()
}

func TestReloadWorker_CancelBeforeCommitDiscardsPreparedAndPreservesSnapshots(t *testing.T) {
	commitReached := make(chan struct{})
	allowCommit := make(chan struct{})
	var allowOnce sync.Once
	releaseCommit := func() { allowOnce.Do(func() { close(allowCommit) }) }
	defer releaseCommit()

	h := newReloadHarnessWith(t, func(cfg *reloadWorkerConfig) {
		cfg.beforeCommit = func() {
			close(commitReached)
			<-allowCommit
		}
	})
	initialDigest := h.loaded.Digest()
	activeBefore := h.worker.active
	snapBefore := h.supervisor.DirectorySnapshot()
	if dirs := stagedGenerationDirs(t, h.runtimeBase); len(dirs) != 0 {
		t.Fatalf("unexpected staged generations before reload: %v", dirs)
	}

	// Changing the engine config content forces a Replace plan and stages a
	// new eager generation; the worker cancels at the commit boundary.
	writeReloadAtomic(t, filepath.Join(h.dir, "stub.toml"),
		[]byte("mode = \"silence\"\nmin_duration = \"10ms\"\n# changed\n"))
	h.writeConfig(reloadConfigSpec{logLevel: "error", language: "de", voice: "default"})
	sendReloadSelfSIGHUP(t)
	waitForReloadSignal(t, commitReached, "reload worker beforeCommit")

	if dirs := stagedGenerationDirs(t, h.runtimeBase); len(dirs) == 0 {
		t.Fatal("expected a staged g-* generation at the commit boundary")
	}
	if got := h.supervisor.DirectorySnapshot(); got != snapBefore {
		t.Fatal("prepared generation changed supervisor snapshot before commit")
	}

	h.worker.cancel()
	releaseCommit()

	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeRejected {
		t.Fatalf("generation=%d outcome=%q, want 1/rejected", rec.Generation, rec.Outcome)
	}
	if rec.MTLS.Outcome != goruntime.MTLSOutcomeSkipped {
		t.Errorf("mtls outcome = %q, want skipped", rec.MTLS.Outcome)
	}
	if len(rec.Errors) != 1 || rec.Errors[0].Path != "reload" ||
		!strings.Contains(rec.Errors[0].Message, "canceled") {
		t.Fatalf("errors = %+v, want canceled diagnostic", rec.Errors)
	}
	if len(rec.Changed) != 0 {
		t.Errorf("changed = %v, want empty", rec.Changed)
	}

	// Join the worker so the deferred Discard has completed before checking
	// staged resource cleanup.
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.worker.StopContext(stopCtx); err != nil {
		t.Fatalf("StopContext: %v", err)
	}
	if h.supervisor.DirectorySnapshot() != snapBefore {
		t.Error("supervisor directory snapshot swapped by canceled commit")
	}
	if h.worker.active != activeBefore {
		t.Error("worker active config replaced by canceled commit")
	}
	if got := h.worker.active.Root.Defaults.Language; got != "en" {
		t.Errorf("active language = %q, want en", got)
	}
	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 1 || rt.ConfigDigest != initialDigest {
		t.Errorf("runtime generation=%d digest=%q, want 1/%q", rt.Generation, rt.ConfigDigest, initialDigest)
	}
	if dirs := stagedGenerationDirs(t, h.runtimeBase); len(dirs) != 0 {
		t.Errorf("staged generations leaked after canceled commit: %v", dirs)
	}
	cands, err := h.dispatcher.OutputCandidates("stub", "")
	if err != nil {
		t.Fatalf("OutputCandidates: %v", err)
	}
	if want := []string{"null"}; !reflect.DeepEqual(cands, want) {
		t.Errorf("output candidates = %v, want %v", cands, want)
	}
	client := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client, "LANGUAGE"); got != "en" {
		t.Errorf("GET LANGUAGE after canceled commit = %q, want en", got)
	}
	if got := getReloadSetting(t, client, "VOICE"); got != "default" {
		t.Errorf("GET VOICE after canceled commit = %q, want default", got)
	}
}

func TestReloadWorker_ClosedSupervisorCommitRejectedLeavesSnapshots(t *testing.T) {
	commitReached := make(chan struct{})
	allowCommit := make(chan struct{})
	var allowOnce sync.Once
	releaseCommit := func() { allowOnce.Do(func() { close(allowCommit) }) }
	defer releaseCommit()

	h := newReloadHarnessWith(t, func(cfg *reloadWorkerConfig) {
		cfg.beforeCommit = func() {
			close(commitReached)
			<-allowCommit
		}
	})
	initialDigest := h.loaded.Digest()
	activeBefore := h.worker.active
	snapBefore := h.supervisor.DirectorySnapshot()

	writeReloadAtomic(t, filepath.Join(h.dir, "stub.toml"),
		[]byte("mode = \"silence\"\nmin_duration = \"10ms\"\n# changed\n"))
	h.writeConfig(reloadConfigSpec{logLevel: "error", language: "de", voice: "default"})
	sendReloadSelfSIGHUP(t)
	waitForReloadSignal(t, commitReached, "reload worker beforeCommit")
	if dirs := stagedGenerationDirs(t, h.runtimeBase); len(dirs) == 0 {
		t.Fatal("expected a staged g-* generation at the commit boundary")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := h.supervisor.Shutdown(shutdownCtx)
	shutdownCancel()
	if err != nil {
		t.Fatalf("supervisor Shutdown: %v", err)
	}
	releaseCommit()

	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeRejected {
		t.Fatalf("generation=%d outcome=%q, want 1/rejected", rec.Generation, rec.Outcome)
	}
	if len(rec.Errors) != 1 || rec.Errors[0].Path != "engines" ||
		!strings.Contains(rec.Errors[0].Message, enginehost.ErrSupervisorClosed.Error()) {
		t.Fatalf("errors = %+v, want supervisor closed diagnostic", rec.Errors)
	}
	if rec.MTLS.Outcome != goruntime.MTLSOutcomeDisabled {
		t.Errorf("mtls outcome = %q, want disabled", rec.MTLS.Outcome)
	}
	if len(rec.Changed) != 0 {
		t.Errorf("changed = %v, want empty", rec.Changed)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.worker.StopContext(stopCtx); err != nil {
		t.Fatalf("StopContext: %v", err)
	}
	if h.supervisor.DirectorySnapshot() != snapBefore {
		t.Error("closed-supervisor commit swapped directory snapshot")
	}
	if h.worker.active != activeBefore {
		t.Error("closed-supervisor commit replaced active config")
	}
	if got := h.worker.active.Root.Defaults.Language; got != "en" {
		t.Errorf("active language = %q, want en", got)
	}
	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 1 || rt.ConfigDigest != initialDigest {
		t.Errorf("runtime generation=%d digest=%q, want 1/%q", rt.Generation, rt.ConfigDigest, initialDigest)
	}
	if dirs := stagedGenerationDirs(t, h.runtimeBase); len(dirs) != 0 {
		t.Errorf("staged generations leaked after closed-supervisor commit: %v", dirs)
	}
	cands, err := h.dispatcher.OutputCandidates("stub", "")
	if err != nil {
		t.Fatalf("OutputCandidates: %v", err)
	}
	if want := []string{"null"}; !reflect.DeepEqual(cands, want) {
		t.Errorf("output candidates = %v, want %v", cands, want)
	}
	client := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client, "LANGUAGE"); got != "en" {
		t.Errorf("GET LANGUAGE after closed-supervisor commit = %q, want en", got)
	}
	if got := getReloadSetting(t, client, "VOICE"); got != "default" {
		t.Errorf("GET VOICE after closed-supervisor commit = %q, want default", got)
	}
}

func TestReloadWorker_RecoveryKeyChangesReportedInChanged(t *testing.T) {
	h := newReloadHarness(t)
	h.writeConfig(reloadConfigSpec{
		logLevel:            "error",
		language:            "en",
		voice:               "default",
		recoveryCooldown:    "15s",
		recoveryCooldownMax: "2m",
		recoveryMaxAttempts: 3,
	})
	sendReloadSelfSIGHUP(t)
	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeAccepted {
		t.Fatalf("generation=%d outcome=%q, want 1/accepted", rec.Generation, rec.Outcome)
	}
	want := []string{
		"engines.kept:stub",
		"engines.recovery_cooldown",
		"engines.recovery_cooldown_max",
		"engines.recovery_max_attempts",
	}
	if !reflect.DeepEqual(rec.Changed, want) {
		t.Errorf("changed = %v, want %v", rec.Changed, want)
	}
	h.stop()
	eng := h.worker.active.Root.Engines
	if eng.RecoveryCooldown != 15*time.Second {
		t.Errorf("effective recovery_cooldown = %s, want 15s", eng.RecoveryCooldown)
	}
	if eng.RecoveryCooldownMax != 2*time.Minute {
		t.Errorf("effective recovery_cooldown_max = %s, want 2m", eng.RecoveryCooldownMax)
	}
	if eng.RecoveryMaxAttempts != 3 {
		t.Errorf("effective recovery_max_attempts = %d, want 3", eng.RecoveryMaxAttempts)
	}
}

func TestComputeReloadChangedDropInTokens(t *testing.T) {
	const (
		addedPath    = "/etc/voicego/engines.d/10-added.toml"
		existingPath = "/etc/voicego/engines.d/20-existing.toml"
		removedPath  = "/etc/voicego/engines.d/30-removed.toml"
		missingPath  = "/etc/voicego/engines.d/40-missing.toml"
	)
	active := reloadBaseLoaded()
	active.Inputs = append(active.Inputs,
		config.InputFile{Path: existingPath, LogicalPath: "20-existing.toml", Kind: config.InputDropIn, SHA256: "1111"},
		config.InputFile{Path: removedPath, LogicalPath: "30-removed.toml", Kind: config.InputDropIn, SHA256: "2222"},
		config.InputFile{Path: missingPath, LogicalPath: "40-missing.toml", Kind: config.InputDropIn, SHA256: "3333"},
	)
	candidate := reloadBaseLoaded()
	candidate.Inputs = append(candidate.Inputs,
		config.InputFile{Path: addedPath, LogicalPath: "10-added.toml", Kind: config.InputDropIn, SHA256: "aaaa"},
		config.InputFile{Path: existingPath, LogicalPath: "20-existing.toml", Kind: config.InputDropIn, SHA256: "bbbb"},
		config.InputFile{Path: missingPath, LogicalPath: "40-missing.toml", Kind: config.InputDropIn, SHA256: "3333", Missing: true},
	)
	plan := &enginehost.Plan{Keep: []string{"stub"}}
	got := computeReloadChanged(active, "", candidate, plan, nil)
	want := []string{
		goruntime.TokenEnginesDropinAdded(addedPath),
		goruntime.TokenEnginesDropinRemoved(removedPath),
		goruntime.TokenEnginesDropinChanged(existingPath),
		goruntime.TokenEnginesDropinChanged(missingPath),
		goruntime.TokenEnginesKept("stub"),
	}
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("drop-in changed tokens = %v, want %v", got, want)
	}

	// Identical drop-in inputs produce no changed tokens.
	same := reloadBaseLoaded()
	same.Inputs = append(same.Inputs,
		config.InputFile{Path: existingPath, LogicalPath: "20-existing.toml", Kind: config.InputDropIn, SHA256: "1111"},
	)
	activeOnly := reloadBaseLoaded()
	activeOnly.Inputs = append(activeOnly.Inputs,
		config.InputFile{Path: existingPath, LogicalPath: "20-existing.toml", Kind: config.InputDropIn, SHA256: "1111"},
	)
	if changed := computeReloadChanged(activeOnly, "", same, &enginehost.Plan{Keep: []string{"stub"}}, nil); changed != nil {
		t.Errorf("identical drop-in inputs changed = %v, want nil", changed)
	}
}

type fakeReloadTLS struct {
	mu    sync.Mutex
	calls int
	res   transport.ReloadResult
}

func (f *fakeReloadTLS) ReloadWithResult() transport.ReloadResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.res
}

func (f *fakeReloadTLS) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestReloadWorker_MTLSPartialSuccessWarnsAndAcceptsConfig(t *testing.T) {
	fake := &fakeReloadTLS{res: transport.ReloadResult{
		CertChanged: true,
		RevokedErr:  errors.New("revoked boom"),
	}}
	h := newReloadHarnessWith(t, func(cfg *reloadWorkerConfig) {
		cfg.tlsReloader = fake
	})
	initialDigest := h.loaded.Digest()
	h.writeConfig(reloadConfigSpec{logLevel: "error", language: "de", voice: "default"})
	sendReloadSelfSIGHUP(t)
	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeAcceptedWithWarnings {
		t.Fatalf("generation=%d outcome=%q, want 1/accepted_with_warnings", rec.Generation, rec.Outcome)
	}
	if rec.MTLS.Outcome != goruntime.MTLSOutcomeFailed {
		t.Errorf("mtls outcome = %q, want failed", rec.MTLS.Outcome)
	}
	if rec.MTLS.Error != "revoked boom" {
		t.Errorf("mtls error = %q, want revoked boom", rec.MTLS.Error)
	}
	if len(rec.Errors) != 0 {
		t.Errorf("errors = %+v, want none", rec.Errors)
	}
	foundWarning := false
	for _, wr := range rec.Warnings {
		if wr.Path == "mtls" &&
			strings.Contains(wr.Message, "mTLS reload partially applied") &&
			strings.Contains(wr.Message, "server certificate/key") &&
			strings.Contains(wr.Message, "revoked boom") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Errorf("warnings = %+v, want partial mTLS warning naming server certificate/key", rec.Warnings)
	}
	wantChanged := []string{"defaults.language", "engines.kept:stub"}
	if !reflect.DeepEqual(rec.Changed, wantChanged) {
		t.Errorf("changed = %v, want %v", rec.Changed, wantChanged)
	}
	if fake.callCount() != 1 {
		t.Errorf("fake mTLS reloader calls = %d, want 1", fake.callCount())
	}
	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 1 || rt.ConfigDigest == initialDigest {
		t.Errorf("runtime generation=%d digest=%q, want 1/new digest", rt.Generation, rt.ConfigDigest)
	}
	client := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client, "LANGUAGE"); got != "de" {
		t.Errorf("GET LANGUAGE = %q, want de", got)
	}
	h.stop()
}

func TestReloadWorker_CanceledPassReportsMTLSSkippedAndPreservesWarning(t *testing.T) {
	fake := &fakeReloadTLS{res: transport.ReloadResult{CertChanged: true}}
	h := newReloadHarnessWith(t, func(cfg *reloadWorkerConfig) {
		cfg.tlsReloader = fake
	})
	initialDigest := h.loaded.Digest()
	fifo := h.loaded.RootPath
	replaceRootWithReloadFIFO(t, fifo)
	sendReloadSelfSIGHUP(t)
	fd := waitReloadFIFOWriter(t, fifo)
	if fake.callCount() != 1 {
		t.Fatalf("mTLS reloader calls before cancellation = %d, want 1", fake.callCount())
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := h.worker.StopWorkerContext(stopCtx)
	cancel()
	if err != nil {
		t.Fatalf("StopWorkerContext: %v", err)
	}
	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeRejected {
		t.Fatalf("generation=%d outcome=%q, want 1/rejected", rec.Generation, rec.Outcome)
	}
	if rec.MTLS.Outcome != goruntime.MTLSOutcomeSkipped {
		t.Errorf("mtls outcome = %q, want skipped", rec.MTLS.Outcome)
	}
	if rec.MTLS.Error != "" {
		t.Errorf("mtls error = %q, want empty", rec.MTLS.Error)
	}
	if len(rec.Errors) != 1 || rec.Errors[0].Path != "reload" ||
		!strings.Contains(rec.Errors[0].Message, "reload canceled") {
		t.Fatalf("errors = %+v, want reload canceled diagnostic", rec.Errors)
	}
	foundWarning := false
	for _, wr := range rec.Warnings {
		if wr.Path == "mtls" && strings.Contains(wr.Message, "mTLS reload completed before pass cancellation") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Errorf("warnings = %+v, want preserved mTLS completed warning", rec.Warnings)
	}
	if len(rec.Changed) != 0 {
		t.Errorf("changed = %v, want empty", rec.Changed)
	}
	rt := readReloadRuntime(t, h.status.Path())
	if rt.Generation != 1 || rt.ConfigDigest != initialDigest {
		t.Errorf("runtime generation=%d digest=%q, want 1/%q", rt.Generation, rt.ConfigDigest, initialDigest)
	}
	if rt.LastReload == nil || rt.LastReload.MTLS.Outcome != goruntime.MTLSOutcomeSkipped {
		t.Errorf("runtime last_reload mtls = %+v, want skipped", rt.LastReload)
	}
	client := dialReloadSSIP(t, h.socketPath)
	if got := getReloadSetting(t, client, "LANGUAGE"); got != "en" {
		t.Errorf("GET LANGUAGE after canceled pass = %q, want en", got)
	}

	writeReloadFIFOWriter(t, fd, "not = [valid\n")
	if err := os.Remove(fifo); err != nil {
		t.Fatalf("remove fifo: %v", err)
	}
	h.stop()
}

// ---- destructive unit tests for reload pure helpers ----

func reloadBaseLoaded() *config.Loaded {
	return &config.Loaded{
		Root: config.Root{
			Server: config.ServerSection{
				Socket:             "/run/voicego.sock",
				LogLevel:           "error",
				LogFormat:          "text",
				LogFile:            "",
				LogRotateMB:        10,
				LogRotateKeep:      5,
				PprofAddr:          "",
				MetricsAddr:        "",
				MetricsCacheMS:     1000,
				MetricsIntervalDur: time.Minute,
				QueueSize:          16,
				SinkOpenTimeoutMS:  1500,
				SinkPrewarm:        true,
				SinkPrewarmRateHz:  22050,
			},
			Transports: config.TransportsSection{
				Unix: config.UnixTransportSection{
					Enabled:        true,
					Path:           "/run/voicego.sock",
					IdleTimeoutSet: true,
					IdleTimeoutDur: 30 * time.Second,
					MTLSEnabled:    false,
				},
				TCP: config.TCPTransportSection{
					Enabled:             true,
					Host:                "127.0.0.1",
					Port:                6560,
					IdleTimeoutSet:      true,
					IdleTimeoutDur:      15 * time.Second,
					PlainAllowed:        "loopback_only",
					PlainAllowedSubnets: []string{"127.0.0.0/8", "::1/128"},
					MTLSEnabled:         false,
				},
			},
			SSIP: config.SSIPSection{
				ReplyCodeProfile: "upstream",
				Limits: config.SSIPLimitsSection{
					MaxConnections:          100,
					MaxConnectionsPerClient: 10,
					MaxFrameSize:            1 << 20,
					MaxDataBytes:            4 << 20,
				},
			},
			MTLS: config.MTLSSection{
				ServerCert:              "/etc/voicego/server.crt",
				ServerKey:               "/etc/voicego/server.key",
				CAPath:                  "/etc/voicego/ca.crt",
				RevokedSerialsPath:      "/etc/voicego/revoked.txt",
				RevokedCheckIntervalDur: 5 * time.Minute,
				MinTLSVersion:           "1.3",
				AutoReloadOnChange:      true,
			},
			Include: config.IncludeSection{
				Output: []config.IncludeEntry{{Path: "/etc/voicego/outputs/null.toml"}},
				Speech: []config.IncludeEntry{{Path: "/etc/voicego/speech/stub.toml"}},
			},
		},
		RootPath: "/etc/voicego/voicegod.toml",
		Inputs: []config.InputFile{
			{Path: "/etc/voicego/outputs/null.toml", LogicalPath: "null.toml", Kind: config.InputOutput, SHA256: strings.Repeat("a", 64)},
			{Path: "/etc/voicego/voicegod.toml", LogicalPath: "voicegod.toml", Kind: config.InputRoot, SHA256: strings.Repeat("b", 64)},
		},
	}
}

func TestClassifyRestartRequired(t *testing.T) {
	tests := []struct {
		name      string
		active    func() *config.Loaded
		candidate func(a *config.Loaded) *config.Loaded
		wantReq   []string
		wantFiles []string
	}{
		{
			name:      "nil active",
			active:    func() *config.Loaded { return nil },
			candidate: func(a *config.Loaded) *config.Loaded { return reloadBaseLoaded() },
		},
		{
			name:   "unchanged",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				return a
			},
		},
		{
			name:   "server log level",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Server.LogLevel = "debug"
				return a
			},
			wantReq:   []string{"server.log_level"},
			wantFiles: []string{"/etc/voicego/voicegod.toml"},
		},
		{
			name:   "server keys sorted",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Server.QueueSize = 32
				a.Root.Server.LogLevel = "debug"
				return a
			},
			wantReq:   []string{"server.log_level", "server.queue_size"},
			wantFiles: []string{"/etc/voicego/voicegod.toml"},
		},
		{
			name:   "unix path",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Transports.Unix.Path = "/run/other.sock"
				return a
			},
			wantReq:   []string{"transports.unix.path"},
			wantFiles: []string{"/etc/voicego/voicegod.toml"},
		},
		{
			name:   "unix idle timeout set/dur",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Transports.Unix.IdleTimeoutDur = 0
				a.Root.Transports.Unix.IdleTimeoutSet = false
				return a
			},
			wantReq:   []string{"transports.unix.idle_timeout"},
			wantFiles: []string{"/etc/voicego/voicegod.toml"},
		},
		{
			name:   "tcp plain allowed subnets order",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Transports.TCP.PlainAllowedSubnets = []string{"::1/128", "127.0.0.0/8"}
				return a
			},
			wantReq:   []string{"transports.tcp.plain_allowed_subnets"},
			wantFiles: []string{"/etc/voicego/voicegod.toml"},
		},
		{
			name:   "tcp plain allowed subnets same order unchanged",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Transports.TCP.PlainAllowedSubnets = []string{"127.0.0.0/8", "::1/128"}
				return a
			},
		},
		{
			name:   "ssip limits",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.SSIP.Limits.MaxFrameSize = 2 << 20
				return a
			},
			wantReq:   []string{"ssip.limits.max_frame_size"},
			wantFiles: []string{"/etc/voicego/voicegod.toml"},
		},
		{
			name:   "mtls cert and auto reload",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.MTLS.ServerCert = "/etc/voicego/new.crt"
				a.Root.MTLS.AutoReloadOnChange = false
				return a
			},
			wantReq:   []string{"mtls.auto_reload_on_change", "mtls.server_cert"},
			wantFiles: []string{"/etc/voicego/voicegod.toml"},
		},
		{
			name:   "include output path changes files",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Include.Output = []config.IncludeEntry{{Path: "/etc/voicego/outputs/alt.toml"}}
				return a
			},
			wantReq: []string{"include.output.path"},
			wantFiles: []string{
				"/etc/voicego/outputs/alt.toml",
				"/etc/voicego/outputs/null.toml",
				"/etc/voicego/voicegod.toml",
			},
		},
		{
			name:   "include speech path changes files",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Root.Include.Speech = []config.IncludeEntry{{Path: "/etc/voicego/speech/other.toml"}}
				return a
			},
			wantReq: []string{"include.speech.path"},
			wantFiles: []string{
				"/etc/voicego/speech/other.toml",
				"/etc/voicego/speech/stub.toml",
				"/etc/voicego/voicegod.toml",
			},
		},
		{
			name:   "output content change",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Inputs[0].SHA256 = strings.Repeat("c", 64)
				return a
			},
			wantFiles: []string{"/etc/voicego/outputs/null.toml"},
		},
		{
			name:   "output missing flag change",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Inputs[0].Missing = true
				return a
			},
			wantFiles: []string{"/etc/voicego/outputs/null.toml"},
		},
		{
			name:   "dropin input change is reloadable",
			active: func() *config.Loaded { return reloadBaseLoaded() },
			candidate: func(a *config.Loaded) *config.Loaded {
				a.Inputs = append(a.Inputs, config.InputFile{
					Path: "/etc/voicego/engines.d/10-stub.toml", Kind: config.InputDropIn,
					SHA256: strings.Repeat("d", 64),
				})
				return a
			},
		},
	}
	cloneLoaded := func(in *config.Loaded) *config.Loaded {
		if in == nil {
			return nil
		}
		out := *in
		out.Root.Transports.TCP.PlainAllowedSubnets = slices.Clone(in.Root.Transports.TCP.PlainAllowedSubnets)
		out.Root.Include.Output = slices.Clone(in.Root.Include.Output)
		out.Root.Include.Speech = slices.Clone(in.Root.Include.Speech)
		out.Root.Engines.Engine = slices.Clone(in.Root.Engines.Engine)
		out.Engines = slices.Clone(in.Engines)
		out.Outputs = slices.Clone(in.Outputs)
		out.Inputs = slices.Clone(in.Inputs)
		out.DropInDirs = slices.Clone(in.DropInDirs)
		out.ShadowedDropIns = slices.Clone(in.ShadowedDropIns)
		return &out
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			active := tc.active()
			cand := tc.candidate(cloneLoaded(active))
			gotReq, gotFiles := classifyRestartRequired(active, cand, "/etc/voicego/voicegod.toml")
			if !reflect.DeepEqual(gotReq, tc.wantReq) {
				t.Errorf("restart_required = %v, want %v", gotReq, tc.wantReq)
			}
			if !reflect.DeepEqual(gotFiles, tc.wantFiles) {
				t.Errorf("restart_required_files = %v, want %v", gotFiles, tc.wantFiles)
			}
		})
	}
}

func TestBuildEffectiveLoaded(t *testing.T) {
	if got := buildEffectiveLoaded(nil, nil); got != nil {
		t.Fatalf("buildEffectiveLoaded(nil,nil) = %v, want nil", got)
	}
	active := reloadBaseLoaded()
	if got := buildEffectiveLoaded(active, nil); got != active {
		t.Fatal("nil candidate must return active pointer")
	}
	candidate := reloadBaseLoaded()
	if got := buildEffectiveLoaded(nil, candidate); got != candidate {
		t.Fatal("nil active must return candidate pointer")
	}

	active = reloadBaseLoaded()
	active.Root.Server.LogLevel = "error"
	active.Root.SSIP.ReplyCodeProfile = "canonical"
	active.Root.Transports.Unix.Path = "/run/active.sock"
	active.Root.Include.Output = []config.IncludeEntry{{Path: "/z/active-null.toml"}}
	active.Root.Include.Speech = []config.IncludeEntry{{Path: "/etc/voicego/speech/active.toml"}}
	active.Root.Defaults.MaxDataBytes = 777
	active.Root.Engines.PluginDir = "/active/engines"
	active.Root.Engines.Engine = []config.EngineV2Spec{{Name: "active"}}
	active.Engines = []config.Engine{{Name: "active"}}
	active.EngineBytes = [][]byte{[]byte("active")}
	active.Outputs = []config.Output{{Name: "null", Endpoint: "null"}}
	active.OutputBytes = [][]byte{[]byte("active-out")}
	active.DropInDirs = []string{"/active/engines.d"}
	active.ShadowedDropIns = []config.ShadowedDropIn{{Name: "active", ShadowedPath: "/active/shadow.toml"}}
	active.EngineConfigBytes = map[string][]byte{"active": []byte("active-cfg")}
	active.EngineConfigPaths = map[string]string{"active": "/active/active.toml"}
	active.RootPath = "/active/voicegod.toml"
	active.Inputs = []config.InputFile{
		{Path: "/z/active-null.toml", LogicalPath: "active-null.toml", Kind: config.InputOutput, SHA256: "active-out"},
		{Path: "/active/ct.toml", LogicalPath: "ct.toml", Kind: config.InputRoot, SHA256: "active-root"},
	}
	activeOutputs := active.Outputs
	activeBytes := active.OutputBytes

	candidate = reloadBaseLoaded()
	candidate.Root.Server.LogLevel = "debug"
	candidate.Root.SSIP.ReplyCodeProfile = "upstream-changed"
	candidate.Root.MTLS.ServerCert = "/candidate/server.crt"
	candidate.Root.Transports.Unix.Path = "/candidate/candidate.sock"
	candidate.Root.Include.Output = []config.IncludeEntry{{Path: "/candidate/new-output.toml"}}
	candidate.Root.Include.Speech = []config.IncludeEntry{{Path: "/candidate/speech.toml"}}
	candidate.Root.Defaults.Language = "fr"
	candidate.Root.Defaults.Voice = "fr-voice"
	candidate.Root.Defaults.OutputModule = "alt"
	candidate.Root.Defaults.MaxDataBytes = 999
	candidate.Root.Engines.PluginDir = "/candidate/engines"
	candidate.Root.Engines.Engine = []config.EngineV2Spec{{Name: "stub", OutputModule: "alt"}}
	candidate.Engines = []config.Engine{{Name: "stub"}}
	candidate.EngineBytes = [][]byte{[]byte("candidate")}
	candidate.Outputs = []config.Output{{Name: "alt", Endpoint: "alt"}}
	candidate.OutputBytes = [][]byte{[]byte("candidate-out")}
	candidate.DropInDirs = []string{"/candidate/engines.d"}
	candidate.ShadowedDropIns = []config.ShadowedDropIn{{Name: "shadow", ShadowedPath: "/candidate/shadow.toml"}}
	candidate.EngineConfigBytes = map[string][]byte{"stub": []byte("stub-cfg")}
	candidate.EngineConfigPaths = map[string]string{"stub": "/candidate/stub.toml"}
	candidate.RootPath = "/candidate/voicegod.toml"
	candidate.Inputs = []config.InputFile{
		{Path: "/z/candidate-new-output.toml", LogicalPath: "cand-out.toml", Kind: config.InputOutput, SHA256: "cand-out"},
		{Path: "/b/dropin.toml", LogicalPath: "dropin.toml", Kind: config.InputDropIn, SHA256: "drop"},
		{Path: "/a/root.toml", LogicalPath: "root.toml", Kind: config.InputRoot, SHA256: "cand-root"},
	}

	eff := buildEffectiveLoaded(active, candidate)
	if eff == nil {
		t.Fatal("effective config is nil")
	}
	if eff.Root.Server.LogLevel != "error" {
		t.Errorf("server section not pinned: log_level=%q", eff.Root.Server.LogLevel)
	}
	if eff.Root.SSIP.ReplyCodeProfile != "canonical" {
		t.Errorf("ssip section not pinned: %q", eff.Root.SSIP.ReplyCodeProfile)
	}
	if eff.Root.MTLS.ServerCert != "/etc/voicego/server.crt" {
		t.Errorf("mtls section not pinned: %q", eff.Root.MTLS.ServerCert)
	}
	if eff.Root.Transports.Unix.Path != "/run/active.sock" {
		t.Errorf("transports not pinned: %q", eff.Root.Transports.Unix.Path)
	}
	if len(eff.Root.Include.Output) != 1 || eff.Root.Include.Output[0].Path != "/z/active-null.toml" {
		t.Errorf("include.output not pinned: %+v", eff.Root.Include.Output)
	}
	if len(eff.Root.Include.Speech) != 1 || eff.Root.Include.Speech[0].Path != "/etc/voicego/speech/active.toml" {
		t.Errorf("include.speech not pinned: %+v", eff.Root.Include.Speech)
	}
	if eff.Root.Defaults.Language != "fr" || eff.Root.Defaults.Voice != "fr-voice" || eff.Root.Defaults.OutputModule != "alt" {
		t.Errorf("reloadable defaults not applied: %+v", eff.Root.Defaults)
	}
	if eff.Root.Defaults.MaxDataBytes != 777 {
		t.Errorf("MaxDataBytes = %d, want pinned active 777", eff.Root.Defaults.MaxDataBytes)
	}
	if eff.Root.Engines.PluginDir != "/candidate/engines" {
		t.Errorf("engine section not from candidate: %q", eff.Root.Engines.PluginDir)
	}
	if len(eff.Root.Engines.Engine) != 1 || eff.Root.Engines.Engine[0].Name != "stub" {
		t.Errorf("candidate engines not applied: %+v", eff.Root.Engines.Engine)
	}
	if !reflect.DeepEqual(eff.Engines, active.Engines) || !reflect.DeepEqual(eff.EngineBytes, active.EngineBytes) {
		t.Error("typed engine maps must remain pinned to active")
	}
	if !reflect.DeepEqual(eff.Outputs, activeOutputs) || !reflect.DeepEqual(eff.OutputBytes, activeBytes) {
		t.Error("outputs must remain pinned to active")
	}
	if eff.DropInDirs[0] != "/candidate/engines.d" || eff.ShadowedDropIns[0].ShadowedPath != "/candidate/shadow.toml" {
		t.Errorf("drop-in state not from candidate: %v %v", eff.DropInDirs, eff.ShadowedDropIns)
	}
	if eff.EngineConfigPaths["stub"] != "/candidate/stub.toml" || string(eff.EngineConfigBytes["stub"]) != "stub-cfg" {
		t.Errorf("engine config data not from candidate: %v %v", eff.EngineConfigPaths, eff.EngineConfigBytes)
	}
	if eff.RootPath != "/candidate/voicegod.toml" {
		t.Errorf("RootPath = %q, want candidate", eff.RootPath)
	}
	wantInputs := []config.InputFile{
		candidate.Inputs[2],
		candidate.Inputs[1],
		active.Inputs[0],
	}
	if !reflect.DeepEqual(eff.Inputs, wantInputs) {
		t.Errorf("inputs = %+v, want %+v", eff.Inputs, wantInputs)
	}

	// Empty candidate RootPath falls back to the active path.
	candidate.RootPath = ""
	fallback := buildEffectiveLoaded(active, candidate)
	if fallback.RootPath != "/active/voicegod.toml" {
		t.Errorf("fallback RootPath = %q, want active path", fallback.RootPath)
	}
}

func newReloadDispatchTest(t *testing.T) *dispatch.Dispatcher {
	t.Helper()
	sinks := map[string]apisink.Plugin{
		"null": &dispatchtest.CountingPlugin{NameVal: "null", Sink: &dispatchtest.RecordingSink{}},
		"alt":  &dispatchtest.CountingPlugin{NameVal: "alt", Sink: &dispatchtest.RecordingSink{}},
	}
	outputs := map[string]apisink.Config{
		"null": {Name: "null", EndpointID: "null"},
		"alt":  {Name: "alt", EndpointID: "alt"},
	}
	d, err := dispatch.New(
		activationTestRouter{},
		sinks,
		outputs,
		dispatch.Defaults{Engine: "eng", Language: "en", Voice: "default", OutputModule: "null"},
		dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("dispatch.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = d.Shutdown(ctx)
	})
	return d
}

func TestDispatchValidateDefaultsAndUpdateDefaults(t *testing.T) {
	var nilDispatcher *dispatch.Dispatcher
	base := dispatch.Defaults{Engine: "eng", OutputModule: "null"}
	if err := nilDispatcher.ValidateDefaults(base); err == nil ||
		err.Error() != "dispatch: ValidateDefaults: nil dispatcher" {
		t.Fatalf("nil ValidateDefaults error = %v, want exact nil-dispatcher error", err)
	}

	d := newReloadDispatchTest(t)
	tests := []struct {
		name     string
		defaults dispatch.Defaults
		wantErr  string
	}{
		{
			name:     "valid base",
			defaults: base,
		},
		{
			name:     "unknown default output module",
			defaults: dispatch.Defaults{Engine: "eng", OutputModule: "missing"},
			wantErr:  `dispatch: ValidateDefaults: defaults.OutputModule="missing" not in sinks map`,
		},
		{
			name: "unknown engine override",
			defaults: dispatch.Defaults{
				Engine:              "eng",
				OutputModule:        "null",
				EngineOutputModules: map[string]string{"eng": "missing"},
			},
			wantErr: `dispatch: ValidateDefaults: engine "eng" output_module="missing" not in sinks map`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := d.ValidateDefaults(tc.defaults)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateDefaults = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("ValidateDefaults = %v, want %q", err, tc.wantErr)
			}
		})
	}

	// Invalid updates must leave the previous routing snapshot intact.
	bad := dispatch.Defaults{
		Engine:              "eng",
		OutputModule:        "missing",
		EngineOutputModules: map[string]string{"eng": "null"},
	}
	if err := d.UpdateDefaults(bad); err == nil ||
		!strings.Contains(err.Error(), `defaults.OutputModule="missing" not in sinks map`) {
		t.Fatalf("UpdateDefaults bad = %v, want validation error", err)
	}
	// A partial update with an invalid engine override also fails atomically.
	badOverride := dispatch.Defaults{
		Engine:              "eng",
		OutputModule:        "alt",
		EngineOutputModules: map[string]string{"eng": "missing"},
	}
	if err := d.UpdateDefaults(badOverride); err == nil ||
		!strings.Contains(err.Error(), `engine "eng" output_module="missing" not in sinks map`) {
		t.Fatalf("UpdateDefaults bad override = %v, want validation error", err)
	}
	cands, err := d.OutputCandidates("eng", "")
	if err != nil {
		t.Fatalf("OutputCandidates after bad update: %v", err)
	}
	if want := []string{"null"}; !reflect.DeepEqual(cands, want) {
		t.Errorf("routing after failed update = %v, want prior %v", cands, want)
	}

	// A valid update swaps routing: request override > engine override >
	// defaults.
	updated := dispatch.Defaults{
		Engine:              "eng",
		Language:            "fr",
		Voice:               "fr-voice",
		OutputModule:        "alt",
		EngineOutputModules: map[string]string{"eng": "null"},
	}
	if err := d.ValidateDefaults(updated); err != nil {
		t.Fatalf("ValidateDefaults(updated): %v", err)
	}
	if err := d.UpdateDefaults(updated); err != nil {
		t.Fatalf("UpdateDefaults(updated): %v", err)
	}
	checkCandidates := func(engine, request string, want []string) {
		t.Helper()
		got, err := d.OutputCandidates(engine, request)
		if err != nil {
			t.Fatalf("OutputCandidates(%q,%q): %v", engine, request, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("OutputCandidates(%q,%q) = %v, want %v", engine, request, got, want)
		}
	}
	checkCandidates("eng", "", []string{"null"})
	checkCandidates("other", "", []string{"alt"})
	checkCandidates("eng", "alt", []string{"alt"})
	checkCandidates("eng", "null", []string{"null"})
}

// TestReloadSession_ExcludedPinFallsBackAndReapplies drives a live SIGHUP reload
// that EXCLUDES the engine an existing session is pinned to (defaulting the
// daemon to a second engine "alt") and verifies the session keeps its pin but
// resolves effective-engine verbs and SPEAK through the new default; a second
// reload that re-lists "stub" makes the retained pin effective again.
func TestReloadSession_ExcludedPinFallsBackAndReapplies(t *testing.T) {
	h := newReloadHarness(t)
	installPluginBinary(t, h.pluginDir, buildStubBinary(t), "voicego-engine-alt")
	writeEngineConfig := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(h.dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	writeEngineConfig("alt-engine.toml", "mode = \"silence\"\nmin_duration = \"10ms\"\n")

	client := dialReloadSSIP(t, h.socketPath)
	client.send(t, "SET self OUTPUT_MODULE stub")
	if _, err := client.expectCode(t, 2*time.Second, 216); err != nil {
		t.Fatalf("pin SET OUTPUT_MODULE stub: %v", err)
	}

	expectFrameLines := func(code int, wantBody []string) ssipFrame {
		t.Helper()
		fr, err := client.expectCode(t, 3*time.Second, code)
		if err != nil {
			t.Fatalf("expect code %d: %v", code, err)
		}
		if !reflect.DeepEqual(fr.body, wantBody) {
			t.Fatalf("code %d body=%v, want %v", code, fr.body, wantBody)
		}
		return fr
	}

	spec := reloadConfigSpec{
		logLevel:      "error",
		language:      "en-US",
		voice:         "stub-en-us",
		defaultEngine: "alt",
		addAltEngine:  true,
	}

	// Reload 1: stub's plugin crashes on init (validate=warn -> EXCLUDED), alt
	// becomes the new default listed engine.
	writeEngineConfig("stub.toml", "mode = \"crash_on_init\"\n")
	writeReloadAtomic(t, h.loaded.RootPath, []byte(h.renderConfig(spec)))
	sendReloadSelfSIGHUP(t)
	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeAcceptedWithWarnings {
		t.Fatalf("reload 1: generation=%d outcome=%q, want 1/accepted_with_warnings (warnings=%v)",
			rec.Generation, rec.Outcome, rec.Warnings)
	}
	foundStubWarning := false
	for _, w := range rec.Warnings {
		if strings.Contains(w.Path, "stub") {
			foundStubWarning = true
		}
	}
	if !foundStubWarning {
		t.Fatalf("reload 1 warnings=%v, want a warning naming the excluded stub engine", rec.Warnings)
	}
	if st, ok := h.supervisor.State("stub"); !ok || st != enginehost.StateExcluded {
		t.Fatalf("supervisor state(stub) = %v (ok=%v), want EXCLUDED", st, ok)
	}
	if got := h.supervisor.Engines(); !reflect.DeepEqual(got, []string{"alt"}) {
		t.Fatalf("supervisor listed engines = %v, want [alt]", got)
	}

	// Effective-engine verbs fall back to alt without clearing the stub pin.
	if got := getReloadSetting(t, client, "OUTPUT_MODULE"); got != "alt" {
		t.Fatalf("GET OUTPUT_MODULE with EXCLUDED pin = %q, want alt", got)
	}
	client.send(t, "X-LANGUAGES")
	expectFrameLines(283, []string{"en-US English (US)", "en-GB English (UK)", "OK LANGUAGE LIST SENT"})
	client.send(t, "X-VOICES")
	expectFrameLines(284, []string{"stub-en-us female lazy", "stub-en-gb male lazy", "OK VOICE LIST SENT"})
	client.send(t, "LIST SYNTHESIS_VOICES")
	expectFrameLines(249, []string{"stub-en-us\ten-US\tnone", "stub-en-gb\ten-GB\tnone", "OK VOICE LIST SENT"})
	client.send(t, "LIST LANGUAGES")
	expectFrameLines(247, []string{"en-US English (US)", "en-GB English (UK)", "OK LANGUAGE LIST SENT"})

	// Explicit EXCLUDED name still returns 4xx with an updated known-engines hint.
	client.send(t, "X-LANGUAGES stub")
	fr, err := client.expectCode(t, 3*time.Second, 514)
	if err != nil {
		t.Fatalf("X-LANGUAGES stub excluded: %v", err)
	}
	if hint := strings.Join(fr.body, " "); !strings.Contains(hint, "known engines: alt") {
		t.Fatalf("X-LANGUAGES stub excluded hint=%q, want known engines: alt", hint)
	}

	// SPEAK falls back to alt and synthesizes normally (701/702, no 502/503).
	client.sendSpeak(t, "fallback")
	for _, code := range []int{225, 701, 702} {
		if _, err := client.expectCode(t, 3*time.Second, code); err != nil {
			t.Fatalf("SPEAK with EXCLUDED pin: expect %d: %v", code, err)
		}
	}

	// Reload 2: restore stub (same alt default/engine set). The retained pin
	// becomes effective again without a new SET.
	writeEngineConfig("stub.toml", "mode = \"silence\"\nmin_duration = \"10ms\"\n")
	writeReloadAtomic(t, h.loaded.RootPath, []byte(h.renderConfig(spec)))
	sendReloadSelfSIGHUP(t)
	rec2 := waitReloadRecord(t, h.status.Path(), 1)
	if rec2.Generation != 2 || rec2.Outcome != goruntime.OutcomeAccepted {
		t.Fatalf("reload 2: generation=%d outcome=%q, want 2/accepted (warnings=%v)",
			rec2.Generation, rec2.Outcome, rec2.Warnings)
	}
	if got := getReloadSetting(t, client, "OUTPUT_MODULE"); got != "stub" {
		t.Fatalf("GET OUTPUT_MODULE after relist = %q, want retained pin stub", got)
	}
	client.send(t, "X-LANGUAGES stub")
	expectFrameLines(283, []string{"en-US English (US)", "en-GB English (UK)", "OK LANGUAGE LIST SENT"})
	client.sendSpeak(t, "restored")
	for _, code := range []int{225, 701, 702} {
		if _, err := client.expectCode(t, 3*time.Second, code); err != nil {
			t.Fatalf("SPEAK after relist: expect %d: %v", code, err)
		}
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

// TestReloadSession_FallbackDefaultRevertsOnConfiguredRecovery pins the
// dynamic effective-default contract across reloads: the configured default
// "stub" becomes EXCLUDED after a reload while sibling "alt" is READY, so the
// effective default temporarily falls back to alt (X-ENGINES/GET OUTPUT_MODULE)
// without changing the configured default; a second reload restores "stub" to
// READY and the effective default reverts to "stub" automatically.
func TestReloadSession_FallbackDefaultRevertsOnConfiguredRecovery(t *testing.T) {
	initialSpec := reloadConfigSpec{
		logLevel:      "error",
		language:      "en-US",
		voice:         "stub-en-us",
		defaultEngine: "stub",
	}
	h := newReloadHarnessSpec(t, nil, initialSpec)
	installPluginBinary(t, h.pluginDir, buildStubBinary(t), "voicego-engine-alt")
	if err := os.WriteFile(filepath.Join(h.dir, "alt-engine.toml"),
		[]byte("mode = \"silence\"\nmin_duration = \"10ms\"\n"), 0o600); err != nil {
		t.Fatalf("write alt-engine.toml: %v", err)
	}
	spec := initialSpec
	spec.addAltEngine = true

	client := dialReloadSSIP(t, h.socketPath)
	expectXEnginesDefault := func(wantDefault string, mustNotDefault []string) {
		t.Helper()
		client.send(t, "X-ENGINES")
		fr, err := client.expectCode(t, 3*time.Second, 282)
		if err != nil {
			t.Fatalf("X-ENGINES: %v", err)
		}
		body := strings.Join(fr.body, "\n")
		if !strings.Contains(body, wantDefault+" enabled default") {
			t.Fatalf("X-ENGINES default marker missing %q:\n%s", wantDefault, body)
		}
		for _, name := range mustNotDefault {
			if strings.Contains(body, name+" enabled default") {
				t.Fatalf("X-ENGINES still marks %q default:\n%s", name, body)
			}
		}
	}

	// Initial config: stub is the configured AND effective default.
	expectXEnginesDefault("stub", []string{"alt"})
	if got := getReloadSetting(t, client, "OUTPUT_MODULE"); got != "stub" {
		t.Fatalf("initial GET OUTPUT_MODULE = %q, want stub", got)
	}

	// Reload 1: stub's plugin fails init (EXCLUDED); configured default stays
	// "stub" but effective default temporarily falls back to READY "alt".
	if err := os.WriteFile(filepath.Join(h.dir, "stub.toml"),
		[]byte("mode = \"crash_on_init\"\n"), 0o600); err != nil {
		t.Fatalf("write stub.toml: %v", err)
	}
	h.writeConfig(spec)
	sendReloadSelfSIGHUP(t)
	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Generation != 1 || rec.Outcome != goruntime.OutcomeAcceptedWithWarnings {
		t.Fatalf("reload 1: generation=%d outcome=%q, want 1/accepted_with_warnings (warnings=%v)",
			rec.Generation, rec.Outcome, rec.Warnings)
	}
	if st, ok := h.supervisor.State("stub"); !ok || st != enginehost.StateExcluded {
		t.Fatalf("supervisor state(stub) = %v (ok=%v), want EXCLUDED", st, ok)
	}
	expectXEnginesDefault("alt", []string{"stub"})
	if got := getReloadSetting(t, client, "OUTPUT_MODULE"); got != "alt" {
		t.Fatalf("GET OUTPUT_MODULE during fallback = %q, want alt", got)
	}
	client.sendSpeak(t, "fallback speaks")
	for _, code := range []int{225, 701, 702} {
		if _, err := client.expectCode(t, 3*time.Second, code); err != nil {
			t.Fatalf("SPEAK during fallback: expect %d: %v", code, err)
		}
	}

	// Reload 2: stub recovers (READY) under the same configured default; the
	// effective default must revert to stub with no extra SET/reload.
	if err := os.WriteFile(filepath.Join(h.dir, "stub.toml"),
		[]byte("mode = \"silence\"\nmin_duration = \"10ms\"\n"), 0o600); err != nil {
		t.Fatalf("restore stub.toml: %v", err)
	}
	h.writeConfig(spec)
	sendReloadSelfSIGHUP(t)
	rec2 := waitReloadRecord(t, h.status.Path(), 1)
	if rec2.Generation != 2 || rec2.Outcome != goruntime.OutcomeAccepted {
		t.Fatalf("reload 2: generation=%d outcome=%q, want 2/accepted (warnings=%v)",
			rec2.Generation, rec2.Outcome, rec2.Warnings)
	}
	if st, ok := h.supervisor.State("stub"); !ok || st != enginehost.StateReady {
		t.Fatalf("supervisor state(stub) = %v (ok=%v), want READY", st, ok)
	}
	expectXEnginesDefault("stub", []string{"alt"})
	if got := getReloadSetting(t, client, "OUTPUT_MODULE"); got != "stub" {
		t.Fatalf("GET OUTPUT_MODULE after recovery = %q, want stub", got)
	}
	client.sendSpeak(t, "configured speaks")
	for _, code := range []int{225, 701, 702} {
		if _, err := client.expectCode(t, 3*time.Second, code); err != nil {
			t.Fatalf("SPEAK after recovery: expect %d: %v", code, err)
		}
	}

	client.send(t, "QUIT")
	_, _ = client.expectCode(t, 2*time.Second, 231)
}

type reloadProbeSink struct {
	name   string
	avail  atomic.Bool
	probes atomic.Int32
}

func (s *reloadProbeSink) Info() apisink.Info {
	return apisink.Info{Name: s.name, Caps: apisink.Caps{StreamConfigurable: true}}
}
func (s *reloadProbeSink) SupportsStreamConfigurable() bool { return true }
func (s *reloadProbeSink) Open(context.Context, apisink.Config) error {
	return nil
}
func (s *reloadProbeSink) Write(context.Context, apisink.AudioChunk) error { return nil }
func (s *reloadProbeSink) Drain(context.Context) error                     { return nil }
func (s *reloadProbeSink) Cancel(context.Context) error                    { return nil }
func (s *reloadProbeSink) Close() error                                    { return nil }
func (s *reloadProbeSink) Probe(context.Context) error {
	s.probes.Add(1)
	if s.avail.Load() {
		return nil
	}
	return apisink.ErrUnavailable
}

// SIGHUP re-probes auto sinks, resets sticky selections to the new probe
// result, and still reports no config changes for a no-op reload.
func TestReloadWorker_SIGHUPReprobesAutoSinks(t *testing.T) {
	pw := &reloadProbeSink{name: "pipewire"}
	alsa := &reloadProbeSink{name: "alsa"}
	alsa.avail.Store(true)
	var custom *dispatch.Dispatcher
	h := newReloadHarnessSpec(t, func(cfg *reloadWorkerConfig) {
		sinks := map[string]apisink.Plugin{"pipewire": pw, "alsa": alsa}
		outputs := map[string]apisink.Config{
			"pipewire": {Name: "pipewire", EndpointID: "pipewire"},
			"alsa":     {Name: "alsa", EndpointID: "alsa"},
		}
		d, err := dispatch.New(
			routerAdapter{sup: cfg.Supervisor, log: cfg.Logger},
			sinks,
			outputs,
			dispatch.Defaults{Engine: "stub", OutputModule: dispatch.AutoOutputModule},
			dispatch.Config{QueueSize: 8, IdleTTL: 2 * time.Second},
			cfg.Logger,
		)
		if err != nil {
			t.Fatalf("custom dispatch.New: %v", err)
		}
		custom = d
		cfg.Dispatcher = d
	}, reloadConfigSpec{
		logLevel:     "error",
		language:     "en",
		voice:        "default",
		outputModule: dispatch.AutoOutputModule,
	})
	if custom == nil {
		t.Fatal("custom dispatcher not installed")
	}
	t.Cleanup(func() {
		h.stop()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = custom.Shutdown(ctx)
	})

	custom.ProbeAutoSinks(t.Context())
	if got, err := custom.OutputCandidates("stub", ""); err != nil || len(got) == 0 || got[0] != "alsa" {
		t.Fatalf("boot auto candidates = %v, %v; want alsa first", got, err)
	}
	if pw.probes.Load() != 1 || alsa.probes.Load() != 1 {
		t.Fatalf("boot probes pw=%d alsa=%d, want 1/1", pw.probes.Load(), alsa.probes.Load())
	}

	// pipewire becomes available; a no-op SIGHUP must still re-probe and move
	// sticky from alsa to pipewire without reporting config changes.
	pw.avail.Store(true)
	sendReloadSelfSIGHUP(t)
	rec := waitReloadRecord(t, h.status.Path(), 0)
	if rec.Outcome != goruntime.OutcomeAccepted || len(rec.Changed) != 0 {
		t.Fatalf("no-op reprobe reload outcome=%q changed=%v, want accepted/no changes", rec.Outcome, rec.Changed)
	}
	if pw.probes.Load() != 2 {
		t.Errorf("pipewire probes after SIGHUP = %d, want 2", pw.probes.Load())
	}
	if alsa.probes.Load() != 1 {
		t.Errorf("alsa probes after SIGHUP = %d, want 1", alsa.probes.Load())
	}
	if got, err := custom.OutputCandidates("stub", ""); err != nil || len(got) == 0 || got[0] != "pipewire" {
		t.Fatalf("candidates after SIGHUP = %v, %v; want pipewire first", got, err)
	}

	// pipewire goes away; the next SIGHUP moves sticky back to alsa.
	pw.avail.Store(false)
	sendReloadSelfSIGHUP(t)
	rec = waitReloadRecord(t, h.status.Path(), rec.Generation)
	if rec.Outcome != goruntime.OutcomeAccepted || len(rec.Changed) != 0 {
		t.Fatalf("second reload outcome=%q changed=%v, want accepted/no changes", rec.Outcome, rec.Changed)
	}
	if got, err := custom.OutputCandidates("stub", ""); err != nil || len(got) == 0 || got[0] != "alsa" {
		t.Fatalf("candidates after second SIGHUP = %v, %v; want alsa first", got, err)
	}
	if pw.probes.Load() != 3 || alsa.probes.Load() != 2 {
		t.Errorf("probes after second SIGHUP pw=%d alsa=%d, want 3/2", pw.probes.Load(), alsa.probes.Load())
	}
}

// TestReloadWorker_ReplaceRestoreKeepsEngineReadyMetrics reproduces the
// superseded-generation stale shutdown that marked a warmed, serving engine
// DEAD in engine_states after a config replacement (including restoring the
// prior engine config value). The current generation must stay READY with
// ready/no-dead gauges after the old generation is retired.
func TestReloadWorker_ReplaceRestoreKeepsEngineReadyMetrics(t *testing.T) {
	h := newReloadHarness(t)
	stubCfgPath := filepath.Join(h.dir, "stub.toml")

	assertReady := func(gen uint64) {
		t.Helper()
		found := false
		for _, st := range h.supervisor.EngineStatuses() {
			if st.Name != "stub" {
				continue
			}
			found = true
			if st.State != enginehost.StateReady.String() {
				t.Fatalf("generation %d engine status = %+v, want READY", gen, st)
			}
		}
		if !found {
			t.Fatalf("generation %d: stub missing from engine statuses", gen)
		}
		snap := h.metrics.Snapshot()
		var active []string
		for _, e := range snap.EngineStates {
			if e.Engine == "stub" && e.Active {
				active = append(active, e.State)
			}
		}
		if len(active) != 1 || active[0] != "ready" {
			t.Fatalf("generation %d engine_states for stub = %v, want [ready] (all: %s)",
				gen, active, snap.EngineStatesString())
		}
		for _, d := range snap.EngineDead {
			if d.Engine == "stub" && d.Dead {
				t.Fatalf("generation %d: engine_dead{engine=stub}=1, want 0", gen)
			}
		}
	}

	assertReady(0)

	// Replace the engine config (fingerprint change), then restore the exact
	// initial bytes (the generation-6-style restore path).
	for i, wantGen := range []uint64{1, 2} {
		body := "mode = \"silence\"\nmin_duration = \"10ms\"\n"
		if i == 0 {
			body = "mode = \"silence\"\nmin_duration = \"14ms\"\n"
		}
		writeReloadAtomic(t, stubCfgPath, []byte(body))
		sendReloadSelfSIGHUP(t)
		rec := waitReloadRecord(t, h.status.Path(), wantGen-1)
		if rec.Generation != wantGen || !rec.Accepted() {
			t.Fatalf("reload %d: generation=%d outcome=%q errors=%v, want accepted",
				wantGen, rec.Generation, rec.Outcome, rec.Errors)
		}
		if want := []string{goruntime.TokenEnginesReplaced("stub")}; !reflect.DeepEqual(rec.Changed, want) {
			t.Fatalf("reload %d changed = %v, want %v", wantGen, rec.Changed, want)
		}
		// Wait until only the current generation's g-* dir remains, proving the
		// superseded manager finished teardown before checking gauges.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if dirs := stagedGenerationDirs(t, h.runtimeBase); len(dirs) == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("reload %d: retired generation not released; g-* dirs = %v",
					wantGen, stagedGenerationDirs(t, h.runtimeBase))
			}
			time.Sleep(5 * time.Millisecond)
		}
		assertReady(wantGen)
	}

	for _, line := range strings.Split(h.logs.String(), "\n") {
		if strings.Contains(line, "state transition") &&
			strings.Contains(line, "engine=stub") &&
			strings.Contains(line, "to=DEAD") {
			t.Fatalf("superseded engine emitted misleading DEAD transition: %s", line)
		}
	}
}
