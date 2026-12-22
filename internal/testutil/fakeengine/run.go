package fakeengine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	enginesdk "voicego/pkg/sdk/engine"
)

// EchoReport is the JSON written to echo_path / $VOICEGO_FAKE_ECHO_PATH at
// process start. It proves which VOICEGO_PLUGIN_CONFIG path and exact config
// bytes the host handed this spawn.
type EchoReport struct {
	PID            int           `json:"pid"`
	Exe            string        `json:"exe"`
	Argv0          string        `json:"argv0"`
	ConfigEnv      string        `json:"config_env"`
	ConfigPath     string        `json:"config_path"`
	ConfigPresent  bool          `json:"config_present"`
	ConfigSHA256   string        `json:"config_sha256"`
	ConfigSize     int           `json:"config_size"`
	Mode           string        `json:"mode"`
	Name           string        `json:"name"`
	Voices         []VoiceConfig `json:"voices"`
	HandshakeHang  bool          `json:"handshake_hang,omitempty"`
	HandshakeDelay string        `json:"handshake_delay,omitempty"`
}

// Run is the binary entrypoint body: read config from VOICEGO_PLUGIN_CONFIG,
// write spawn marker and echo report, apply handshake delay/hang, then serve
// the engine SDK until shutdown. It returns an error only for pre-serve
// failures (config parse, marker write); a hanging handshake never returns.
func Run(logger *slog.Logger, opts ...enginesdk.Option) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	configPath, err := enginesdk.ConfigPath()
	if err != nil && !errors.Is(err, enginesdk.ErrNoConfig) {
		return err
	}
	if errors.Is(err, enginesdk.ErrNoConfig) {
		configPath = ""
	}
	var raw []byte
	if configPath != "" {
		raw, err = os.ReadFile(configPath) //nolint:gosec // test-owned config path from VOICEGO_PLUGIN_CONFIG
		if err != nil {
			return fmt.Errorf("fake: read config %q: %w", configPath, err)
		}
	}
	cfg, err := ParseConfig(raw)
	if err != nil {
		return err
	}
	eff, err := parseConfig(cfg)
	if err != nil {
		return err
	}
	if eff.spawnMarker != "" {
		if err := writeAtomic(eff.spawnMarker, []byte(strconv.Itoa(os.Getpid())+"\n")); err != nil {
			return fmt.Errorf("fake: write spawn_marker: %w", err)
		}
	}
	if eff.echoPath != "" {
		report := EchoReport{
			PID:            os.Getpid(),
			Argv0:          os.Args[0],
			ConfigEnv:      os.Getenv("VOICEGO_PLUGIN_CONFIG"),
			ConfigPath:     configPath,
			ConfigPresent:  configPath != "",
			ConfigSize:     len(raw),
			Mode:           eff.mode,
			Name:           eff.name,
			Voices:         eff.voices,
			HandshakeHang:  eff.handshakeHang,
			HandshakeDelay: "",
		}
		if report.ConfigPresent {
			sum := sha256.Sum256(raw)
			report.ConfigSHA256 = hex.EncodeToString(sum[:])
		}
		if eff.handshakeDelay > 0 {
			report.HandshakeDelay = eff.handshakeDelay.String()
		}
		if exe, xerr := os.Executable(); xerr == nil {
			report.Exe = exe
		}
		data, jerr := json.MarshalIndent(report, "", "  ")
		if jerr != nil {
			return fmt.Errorf("fake: encode echo report: %w", jerr)
		}
		data = append(data, '\n')
		if werr := writeAtomic(eff.echoPath, data); werr != nil {
			return fmt.Errorf("fake: write echo report: %w", werr)
		}
	}

	// Slow/hanging handshake happens before Serve so the go-plugin client cannot
	// complete the magic-cookie/gRPC handshake until the supervisor's timeout.
	if eff.handshakeHang {
		// Sleep loop instead of select{} so the Go runtime deadlock detector does
		// not treat the single-goroutine process as deadlocked; the supervisor's
		// bounded KillTimeout/SIGKILL ends this process.
		for {
			time.Sleep(time.Hour)
		}
	}
	if eff.handshakeDelay > 0 {
		time.Sleep(eff.handshakeDelay)
	}

	engine := &Engine{
		cfg:    eff,
		logger: logger,
		active: make(map[string]*activeUtterance),
	}
	logger.Debug("fake engine starting", "name", eff.name, "mode", eff.mode, "pid", os.Getpid())
	allOpts := make([]enginesdk.Option, 0, len(opts)+1)
	allOpts = append(allOpts, enginesdk.WithLogger(logger))
	allOpts = append(allOpts, opts...)
	enginesdk.Serve(enginesdk.Adapt(engine), allOpts...)
	return nil
}

// writeAtomic writes data to path via a temp file in the same directory and
// rename, mode 0600, creating parent directories 0700 when needed.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".fake-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
