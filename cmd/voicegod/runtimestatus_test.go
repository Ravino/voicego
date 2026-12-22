package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
	goruntime "voicego/internal/runtime"
	"voicego/internal/server"
	"voicego/internal/testutil"
)

func TestParseProcStartTicks(t *testing.T) {
	t.Parallel()

	fields := make([]string, 20)
	fields[0] = "S"
	for i := 1; i < 19; i++ {
		fields[i] = "0"
	}
	fields[19] = "42424242"
	base := strings.Join(fields, " ")

	tests := []struct {
		name    string
		input   string
		want    uint64
		wantErr bool
	}{
		{
			name:  "plain",
			input: "1234 (voicegod) " + base,
			want:  42424242,
		},
		{
			name:  "comm with spaces and parens",
			input: "1234 (my (odd) comm) " + base,
			want:  42424242,
		},
		{
			name:  "comm with trailing paren only",
			input: "1234 (main) " + base,
			want:  42424242,
		},
		{
			name:    "missing closing paren",
			input:   "1234 (voicegod " + base,
			wantErr: true,
		},
		{
			name:    "paren at end",
			input:   "1234 (voicegod)",
			wantErr: true,
		},
		{
			name:    "too few fields",
			input:   "1234 (voicegod) S 0 0 0",
			wantErr: true,
		},
		{
			name:    "non-numeric starttime",
			input:   "1234 (voicegod) " + strings.Replace(base, "42424242", "not-a-number", 1),
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseProcStartTicks([]byte(tc.input))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseProcStartTicks(%q) = %d, want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseProcStartTicks(%q): %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("parseProcStartTicks(%q) = %d, want %d", tc.input, got, tc.want)
			}
		})
	}
}

func TestRuntimeUnixSocket(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		infos []server.TransportInfo
		want  string
	}{
		{
			name:  "nil",
			infos: nil,
			want:  "",
		},
		{
			name: "unix abs",
			infos: []server.TransportInfo{
				{Name: "unix", Addr: "/run/user/1000/voicego.sock"},
			},
			want: "/run/user/1000/voicego.sock",
		},
		{
			name: "unix+tls when no plain unix",
			infos: []server.TransportInfo{
				{Name: "tcp", Addr: "127.0.0.1:6561"},
				{Name: "unix+tls", Addr: "/run/user/1000/voicego-tls.sock"},
			},
			want: "/run/user/1000/voicego-tls.sock",
		},
		{
			name: "unix preferred over unix+tls",
			infos: []server.TransportInfo{
				{Name: "unix+tls", Addr: "/run/user/1000/voicego-tls.sock"},
				{Name: "unix", Addr: "/run/user/1000/voicego.sock"},
			},
			want: "/run/user/1000/voicego.sock",
		},
		{
			name: "relative unix ignored, falls back to unix+tls",
			infos: []server.TransportInfo{
				{Name: "unix", Addr: "relative.sock"},
				{Name: "unix+tls", Addr: "/run/user/1000/voicego-tls.sock"},
			},
			want: "/run/user/1000/voicego-tls.sock",
		},
		{
			name: "tcp only",
			infos: []server.TransportInfo{
				{Name: "tcp", Addr: "127.0.0.1:6561"},
			},
			want: "",
		},
		{
			name: "relative unix+tls ignored",
			infos: []server.TransportInfo{
				{Name: "unix+tls", Addr: "tls.sock"},
			},
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := runtimeUnixSocket(tc.infos); got != tc.want {
				t.Fatalf("runtimeUnixSocket(%+v) = %q, want %q", tc.infos, got, tc.want)
			}
		})
	}
}

// runtimeLogBuffer is a concurrency-safe sink for slog text output.
type runtimeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *runtimeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *runtimeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testRuntimeLoaded(pluginDir, configPath string) *config.Loaded {
	return &config.Loaded{
		Root: config.Root{
			Engines: config.EnginesSection{PluginDir: pluginDir},
		},
		RootPath: configPath,
		Inputs: []config.InputFile{
			{
				Path:        configPath,
				LogicalPath: "voicegod.toml",
				Kind:        config.InputRoot,
				SHA256:      strings.Repeat("a", 64),
			},
			{
				Path:        filepath.Join(pluginDir, "null.toml"),
				LogicalPath: "null.toml",
				Kind:        config.InputOutput,
				SHA256:      strings.Repeat("b", 64),
			},
		},
		DropInDirs: []string{filepath.Join(pluginDir, "engines.d")},
	}
}

func TestRuntimeStatusStartupWrite(t *testing.T) {
	xdg := testutil.NewXDG(t)
	pluginDir := filepath.Join(t.TempDir(), "engines")
	configPath := filepath.Join(t.TempDir(), "voicegod.toml")
	loaded := testRuntimeLoaded(pluginDir, configPath)
	sock := filepath.Join(t.TempDir(), "voicegod.sock")

	var logs runtimeLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	statuses := []enginehost.EngineStatus{
		{
			Name:         "stub",
			State:        "READY",
			PID:          4321,
			ResolvedPath: filepath.Join(pluginDir, "voicego-engine-stub"),
			Load:         "eager",
			OutputModule: "null",
			Fingerprint:  "fingerprint-stub",
		},
	}
	st := newRuntimeStatus(logger, configPath, loaded, func() []enginehost.EngineStatus {
		return statuses
	})
	if st == nil {
		t.Fatalf("newRuntimeStatus returned nil: %s", logs.String())
	}
	wantPath := filepath.Join(xdg.RuntimeDir, "voicego", "runtime.json")
	if st.Path() != wantPath {
		t.Fatalf("Path() = %q, want %q", st.Path(), wantPath)
	}

	transport := goruntime.Transport{UnixSocket: sock}
	st.SetTransport(transport)
	st.SetActive(runtimeStateForLoaded(loaded, 0, transport, nil))

	rt, err := goruntime.ReadVerified(st.Path(), os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified: %v", err)
	}
	if rt.SchemaVersion != goruntime.SchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", rt.SchemaVersion, goruntime.SchemaVersion)
	}
	if rt.PID != os.Getpid() {
		t.Errorf("PID = %d, want %d", rt.PID, os.Getpid())
	}
	wantExe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		t.Fatalf("Readlink /proc/self/exe: %v", err)
	}
	if rt.Exe != wantExe {
		t.Errorf("Exe = %q, want %q", rt.Exe, wantExe)
	}
	statData, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Fatalf("read /proc/self/stat: %v", err)
	}
	wantTicks, err := parseProcStartTicks(statData)
	if err != nil {
		t.Fatalf("parseProcStartTicks: %v", err)
	}
	if rt.StartTimeTicks != wantTicks {
		t.Errorf("StartTimeTicks = %d, want %d", rt.StartTimeTicks, wantTicks)
	}
	bootRaw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatalf("read boot_id: %v", err)
	}
	if wantBoot := strings.TrimSpace(string(bootRaw)); rt.BootID != wantBoot {
		t.Errorf("BootID = %q, want %q", rt.BootID, wantBoot)
	}
	if rt.UID != os.Geteuid() {
		t.Errorf("UID = %d, want %d", rt.UID, os.Geteuid())
	}
	if rt.ConfigPath != configPath {
		t.Errorf("ConfigPath = %q, want %q", rt.ConfigPath, configPath)
	}
	if rt.ConfigDigest != loaded.Digest() || rt.ConfigDigest == "" {
		t.Errorf("ConfigDigest = %q, want %q", rt.ConfigDigest, loaded.Digest())
	}
	if !reflect.DeepEqual(rt.LoadedDropinDirs, loaded.DropInDirs) {
		t.Errorf("LoadedDropinDirs = %v, want %v", rt.LoadedDropinDirs, loaded.DropInDirs)
	}
	wantSearch := enginehost.SearchDirs(pluginDir)
	if !reflect.DeepEqual(rt.SearchDirs, wantSearch) {
		t.Errorf("SearchDirs = %v, want %v", rt.SearchDirs, wantSearch)
	}
	if rt.Generation != 0 {
		t.Errorf("Generation = %d, want 0", rt.Generation)
	}
	if rt.Transport.UnixSocket != sock {
		t.Errorf("Transport.UnixSocket = %q, want %q", rt.Transport.UnixSocket, sock)
	}
	if rt.StartedAt.IsZero() || rt.UpdatedAt.IsZero() {
		t.Errorf("StartedAt=%v UpdatedAt=%v, want non-zero", rt.StartedAt, rt.UpdatedAt)
	}
	if rt.LastReload != nil {
		t.Errorf("LastReload = %+v, want nil", rt.LastReload)
	}
	wantEngines := []goruntime.EngineRuntime{{
		Name:         "stub",
		State:        "READY",
		PID:          4321,
		ResolvedPath: filepath.Join(pluginDir, "voicego-engine-stub"),
		Load:         "eager",
		OutputModule: "null",
		Fingerprint:  "fingerprint-stub",
	}}
	if !reflect.DeepEqual(rt.Engines, wantEngines) {
		t.Errorf("Engines = %+v, want %+v", rt.Engines, wantEngines)
	}
	if msg := logs.String(); strings.Contains(msg, "runtime status") {
		t.Errorf("unexpected runtime status warning: %s", msg)
	}
}

func TestRuntimeStatusSetActivePreservesTransport(t *testing.T) {
	testutil.NewXDG(t)
	pluginDir := filepath.Join(t.TempDir(), "engines")
	configPath := filepath.Join(t.TempDir(), "voicegod.toml")
	loaded := testRuntimeLoaded(pluginDir, configPath)
	sock := "/run/user/1000/voicego.sock"

	st := newRuntimeStatus(nil, configPath, loaded, nil)
	if st == nil {
		t.Fatal("newRuntimeStatus returned nil")
	}
	st.SetTransport(goruntime.Transport{UnixSocket: sock})

	// SetActive with an omitted transport must preserve the socket bound by
	// SetTransport.
	empty := runtimeState{
		digest:     "digest-one",
		generation: 3,
		lastReload: &goruntime.ReloadRecord{
			Generation: 3,
			Outcome:    goruntime.OutcomeAccepted,
			Changed:    []string{},
			Errors:     []goruntime.Diagnostic{},
			Warnings:   []goruntime.Diagnostic{},
		},
	}
	st.SetActive(empty)
	rt, err := goruntime.ReadVerified(st.Path(), os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified after SetActive: %v", err)
	}
	if rt.Transport.UnixSocket != sock {
		t.Fatalf("Transport.UnixSocket = %q, want preserved %q", rt.Transport.UnixSocket, sock)
	}
	if rt.Generation != 3 || rt.ConfigDigest != "digest-one" {
		t.Fatalf("Generation=%d ConfigDigest=%q, want 3/digest-one", rt.Generation, rt.ConfigDigest)
	}
	if rt.LastReload == nil || rt.LastReload.Outcome != goruntime.OutcomeAccepted {
		t.Fatalf("LastReload = %+v, want accepted record", rt.LastReload)
	}

	// An explicit transport in the incoming state overrides the stored one.
	override := "/run/user/1000/voicego-tls.sock"
	st.SetActive(runtimeState{
		digest:     "digest-two",
		generation: 4,
		transport:  goruntime.Transport{UnixSocket: override},
	})
	rt, err = goruntime.ReadVerified(st.Path(), os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified after override: %v", err)
	}
	if rt.Transport.UnixSocket != override {
		t.Fatalf("Transport.UnixSocket = %q, want override %q", rt.Transport.UnixSocket, override)
	}
	if rt.Generation != 4 || rt.ConfigDigest != "digest-two" {
		t.Fatalf("Generation=%d ConfigDigest=%q, want 4/digest-two", rt.Generation, rt.ConfigDigest)
	}

	// The status clones incoming slices; mutating the caller's slice after
	// SetActive must not leak into a later Write.
	changed := []string{"engines.added:x"}
	serials := []string{"-"}
	rec := &goruntime.ReloadRecord{
		Generation:      5,
		Outcome:         goruntime.OutcomeAccepted,
		Changed:         changed,
		Errors:          []goruntime.Diagnostic{},
		Warnings:        []goruntime.Diagnostic{},
		RestartRequired: serials,
	}
	st.SetActive(runtimeState{digest: "digest-three", generation: 5, lastReload: rec})
	changed[0] = "mutated"
	serials[0] = "mutated"
	st.Write()
	rt, err = goruntime.ReadVerified(st.Path(), os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified after mutation: %v", err)
	}
	if rt.LastReload == nil || len(rt.LastReload.Changed) != 1 || rt.LastReload.Changed[0] != "engines.added:x" {
		t.Fatalf("LastReload.Changed = %+v, want cloned [engines.added:x]", rt.LastReload)
	}
	if len(rt.LastReload.RestartRequired) != 1 || rt.LastReload.RestartRequired[0] != "-" {
		t.Fatalf("LastReload.RestartRequired = %+v, want cloned [-]", rt.LastReload.RestartRequired)
	}
}

func TestRuntimeStatusHoldDefersPublicationUntilPublish(t *testing.T) {
	testutil.NewXDG(t)
	configPath := filepath.Join(t.TempDir(), "voicegod.toml")
	pluginDir := filepath.Join(t.TempDir(), "engines")
	loaded := testRuntimeLoaded(pluginDir, configPath)
	st := newRuntimeStatus(nil, configPath, loaded, nil)
	if st == nil {
		t.Fatal("newRuntimeStatus returned nil")
	}
	t.Cleanup(st.Close)

	sock := filepath.Join(t.TempDir(), "voicegod.sock")
	st.Hold()
	st.SetTransport(goruntime.Transport{UnixSocket: sock})
	st.SetActive(runtimeStateForLoaded(loaded, 2, goruntime.Transport{}, nil))
	st.Write()
	if _, err := os.Stat(st.Path()); !os.IsNotExist(err) {
		t.Fatalf("runtime.json written while held: stat err=%v", err)
	}

	st.Publish()
	rt, err := goruntime.ReadVerified(st.Path(), os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified after Publish: %v", err)
	}
	if rt.Generation != 2 {
		t.Fatalf("generation after Publish = %d, want 2", rt.Generation)
	}
	if rt.Transport.UnixSocket != sock {
		t.Fatalf("transport socket after Publish = %q, want %q", rt.Transport.UnixSocket, sock)
	}

	// Re-holding suppresses further writes until the next Publish.
	st.Hold()
	st.SetActive(runtimeStateForLoaded(loaded, 3, goruntime.Transport{}, nil))
	if rt, err = goruntime.ReadVerified(st.Path(), os.Geteuid()); err != nil {
		t.Fatalf("ReadVerified while re-held: %v", err)
	}
	if rt.Generation != 2 {
		t.Fatalf("generation while re-held = %d, want 2 (no write until Publish)", rt.Generation)
	}
	st.Publish()
	if rt, err = goruntime.ReadVerified(st.Path(), os.Geteuid()); err != nil {
		t.Fatalf("ReadVerified after second Publish: %v", err)
	}
	if rt.Generation != 3 {
		t.Fatalf("generation after second Publish = %d, want 3", rt.Generation)
	}

	// Publish on a closed status must not recreate runtime.json.
	st.Close()
	st.Publish()
	if _, err := os.Stat(st.Path()); !os.IsNotExist(err) {
		t.Fatalf("closed status Publish recreated runtime.json: stat err=%v", err)
	}
}

func TestRuntimeStatusCloseIdentity(t *testing.T) {
	t.Run("own file removed and writes ignored after close", func(t *testing.T) {
		testutil.NewXDG(t)
		configPath := filepath.Join(t.TempDir(), "voicegod.toml")
		loaded := testRuntimeLoaded(filepath.Join(t.TempDir(), "engines"), configPath)

		st := newRuntimeStatus(nil, configPath, loaded, nil)
		if st == nil {
			t.Fatal("newRuntimeStatus returned nil")
		}
		st.SetActive(runtimeStateForLoaded(loaded, 1, goruntime.Transport{}, nil))
		if _, err := os.Stat(st.Path()); err != nil {
			t.Fatalf("runtime.json not written: %v", err)
		}

		st.Close()
		if _, err := os.Stat(st.Path()); !os.IsNotExist(err) {
			t.Fatalf("runtime.json still present after Close: %v", err)
		}
		// Second Close is a no-op.
		st.Close()
		// Closed status ignores SetActive and Write.
		st.SetActive(runtimeStateForLoaded(loaded, 9, goruntime.Transport{}, nil))
		st.Write()
		if _, err := os.Stat(st.Path()); !os.IsNotExist(err) {
			t.Fatalf("closed status recreated runtime.json: %v", err)
		}
	})

	t.Run("absent file close does not warn", func(t *testing.T) {
		testutil.NewXDG(t)
		configPath := filepath.Join(t.TempDir(), "voicegod.toml")
		loaded := testRuntimeLoaded(filepath.Join(t.TempDir(), "engines"), configPath)
		var logs runtimeLogBuffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))

		st := newRuntimeStatus(logger, configPath, loaded, nil)
		if st == nil {
			t.Fatalf("newRuntimeStatus returned nil: %s", logs.String())
		}
		st.Close()
		if msg := logs.String(); strings.Contains(msg, "remove runtime status") || strings.Contains(msg, "write runtime status") {
			t.Fatalf("unexpected warn on absent runtime.json: %s", msg)
		}
	})

	t.Run("foreign pid file preserved", func(t *testing.T) {
		xdg := testutil.NewXDG(t)
		configPath := filepath.Join(t.TempDir(), "voicegod.toml")
		loaded := testRuntimeLoaded(filepath.Join(t.TempDir(), "engines"), configPath)

		st := newRuntimeStatus(nil, configPath, loaded, nil)
		if st == nil {
			t.Fatal("newRuntimeStatus returned nil")
		}
		path := st.Path()
		foreign := &goruntime.RuntimeFile{
			SchemaVersion:  goruntime.SchemaVersion,
			PID:            os.Getpid() + 1,
			Exe:            "/foreign/voicegod",
			StartTimeTicks: 999999,
			BootID:         "foreign-boot",
			UID:            os.Geteuid(),
			ConfigPath:     configPath,
			ConfigDigest:   "foreign",
			StartedAt:      time.Now().UTC(),
			UpdatedAt:      time.Now().UTC(),
		}
		if err := goruntime.WriteRuntimeFile(path, foreign); err != nil {
			t.Fatalf("WriteRuntimeFile: %v", err)
		}
		if filepath.Dir(path) != filepath.Join(xdg.RuntimeDir, "voicego") {
			t.Fatalf("runtime path %q outside isolated XDG runtime dir %q", path, xdg.RuntimeDir)
		}
		st.Close()
		rt, err := goruntime.ReadVerified(path, os.Geteuid())
		if err != nil {
			t.Fatalf("foreign runtime.json removed or unreadable after Close: %v", err)
		}
		if rt.PID != foreign.PID || rt.ConfigDigest != "foreign" {
			t.Fatalf("foreign runtime.json modified: %+v", rt)
		}
	})

	t.Run("same pid different start ticks preserved", func(t *testing.T) {
		testutil.NewXDG(t)
		configPath := filepath.Join(t.TempDir(), "voicegod.toml")
		loaded := testRuntimeLoaded(filepath.Join(t.TempDir(), "engines"), configPath)

		st := newRuntimeStatus(nil, configPath, loaded, nil)
		if st == nil {
			t.Fatal("newRuntimeStatus returned nil")
		}
		foreign := &goruntime.RuntimeFile{
			SchemaVersion:  goruntime.SchemaVersion,
			PID:            os.Getpid(),
			Exe:            "/old/voicegod",
			StartTimeTicks: st.startTicks + 1,
			BootID:         "old-boot",
			UID:            os.Geteuid(),
			ConfigPath:     configPath,
			ConfigDigest:   "previous-instance",
			StartedAt:      time.Now().UTC(),
			UpdatedAt:      time.Now().UTC(),
		}
		if err := goruntime.WriteRuntimeFile(st.Path(), foreign); err != nil {
			t.Fatalf("WriteRuntimeFile: %v", err)
		}
		st.Close()
		rt, err := goruntime.ReadVerified(st.Path(), os.Geteuid())
		if err != nil {
			t.Fatalf("runtime.json with previous instance identity removed after Close: %v", err)
		}
		if rt.ConfigDigest != "previous-instance" {
			t.Fatalf("runtime.json modified: %+v", rt)
		}
	})
}

func TestRuntimeStatusNilReceiverSafe(t *testing.T) {
	var st *runtimeStatus
	st.SetTransport(goruntime.Transport{UnixSocket: "/x"})
	st.SetActive(runtimeState{generation: 1})
	st.Write()
	st.Close()
	if got := st.Path(); got != "" {
		t.Fatalf("nil Path() = %q, want empty", got)
	}
}
