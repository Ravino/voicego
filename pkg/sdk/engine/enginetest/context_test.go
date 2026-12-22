package enginetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExecutableScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write script %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod script %s: %v", path, err)
	}
	return path
}

func TestCheckBinaryContextSuccessAndPreflight(t *testing.T) {
	root := repoRoot(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "voicego-engine-skeleton")
	runGo(t, root, "build", "-o", out, "./examples/skeleton")

	var c ErrorCollector
	opts := CheckOptions{
		BinaryPath:     out,
		ExpectedEngine: "skeleton",
		Timeout:        30 * time.Second,
	}
	if err := CheckBinaryContext(context.Background(), opts, &c); err != nil {
		t.Fatalf("CheckBinaryContext(skeleton) = %v; diagnostics: %v", err, c.Errors())
	}
	if err := c.Err(); err != nil {
		t.Fatalf("collector recorded diagnostics on success: %v", err)
	}

	// A nil Reporter still returns diagnostics as an error.
	if err := CheckBinaryContext(context.Background(), CheckOptions{
		BinaryPath:    out,
		SkipExecution: true,
	}, nil); err != nil {
		t.Fatalf("CheckBinaryContext with nil reporter and SkipExecution = %v", err)
	}

	for _, tc := range []struct {
		name string
		opts CheckOptions
		want string
	}{
		{
			name: "expected engine mismatch",
			opts: CheckOptions{BinaryPath: out, ExpectedEngine: "other"},
			want: `want ExpectedEngine "other"`,
		},
		{
			name: "invalid expected engine",
			opts: CheckOptions{BinaryPath: out, ExpectedEngine: "Bad_Name"},
			want: "ExpectedEngine",
		},
		{
			name: "bad binary name",
			opts: CheckOptions{BinaryPath: filepath.Join(dir, "plugin")},
			want: "must be named voicego-engine-",
		},
		{
			name: "missing config",
			opts: CheckOptions{BinaryPath: out, ConfigPath: filepath.Join(dir, "missing.toml")},
			want: "stat config",
		},
		{
			name: "config is directory",
			opts: CheckOptions{BinaryPath: out, ConfigPath: dir},
			want: "config",
		},
		{
			name: "binary is directory",
			opts: CheckOptions{BinaryPath: filepath.Join(dir, "voicego-engine-dir")},
			want: "is not a regular file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "binary is directory" {
				if err := os.Mkdir(tc.opts.BinaryPath, 0o755); err != nil {
					t.Fatalf("mkdir binary fixture: %v", err)
				}
			}
			tc.opts.SkipExecution = true
			var got ErrorCollector
			err := CheckBinaryContext(context.Background(), tc.opts, &got)
			if err == nil {
				t.Fatalf("CheckBinaryContext = nil, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckBinaryContext error = %v, want substring %q", err, tc.want)
			}
			if len(got.Errors()) == 0 {
				t.Fatal("collector recorded no diagnostics")
			}
		})
	}

	t.Run("non-executable binary", func(t *testing.T) {
		noexec := filepath.Join(dir, "voicego-engine-noexec")
		if err := os.WriteFile(noexec, []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatalf("write non-executable fixture: %v", err)
		}
		if err := os.Chmod(noexec, 0o644); err != nil {
			t.Fatalf("chmod fixture: %v", err)
		}
		var got ErrorCollector
		err := CheckBinaryContext(context.Background(), CheckOptions{
			BinaryPath:    noexec,
			SkipExecution: true,
		}, &got)
		if err == nil || !strings.Contains(err.Error(), "is not executable") {
			t.Fatalf("CheckBinaryContext(non-executable) = %v, want not executable", err)
		}
	})

	t.Run("canceled context before start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var got ErrorCollector
		err := CheckBinaryContext(ctx, CheckOptions{BinaryPath: out}, &got)
		if err == nil {
			t.Fatal("CheckBinaryContext(canceled) = nil, want error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckBinaryContext(canceled) error = %v, want context.Canceled", err)
		}
		if !strings.Contains(err.Error(), "before plugin start") {
			t.Fatalf("CheckBinaryContext(canceled) error = %v, want pre-start diagnostic", err)
		}
	})
}

func TestCheckBinaryContextSkipExecutionDoesNotSpawn(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "spawned")
	script := writeExecutableScript(t, dir, "voicego-engine-skip", "#!/bin/sh\necho spawned > \"$ENGINETEST_MARKER\"\n")
	var c ErrorCollector
	err := CheckBinaryContext(context.Background(), CheckOptions{
		BinaryPath:    script,
		SkipExecution: true,
		Env:           []string{"ENGINETEST_MARKER=" + marker},
	}, &c)
	if err != nil {
		t.Fatalf("SkipExecution = %v; diagnostics: %v", err, c.Errors())
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("SkipExecution spawned the plugin (marker stat err = %v)", statErr)
	}
}

func TestCheckBinaryContextFailureCollector(t *testing.T) {
	dir := t.TempDir()
	script := writeExecutableScript(t, dir, "voicego-engine-fail", "#!/bin/sh\necho \"fake plugin stderr marker\" >&2\nexit 7\n")
	var c ErrorCollector
	err := CheckBinaryContext(context.Background(), CheckOptions{
		BinaryPath: script,
		Timeout:    5 * time.Second,
	}, &c)
	if err == nil {
		t.Fatal("CheckBinaryContext(failing plugin) = nil, want error")
	}
	for _, want := range []string{"start/handshake", "fake plugin stderr marker"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("returned error = %v, want %q", err, want)
		}
		if !strings.Contains(c.Err().Error(), want) {
			t.Fatalf("collector error = %v, want %q", c.Err(), want)
		}
	}
	if len(c.Errors()) == 0 {
		t.Fatal("collector recorded no diagnostics")
	}
}

// TestCheckBinaryContextStartFailureStderrDrain is the deterministic
// regression for fast-exiting plugins: go-plugin reports the handshake failure
// as soon as stdout closes, racing its asynchronous stderr relay. Every
// iteration (including stderr without a trailing newline) must report the
// plugin's own diagnostic in both the returned error and the collector.
func TestCheckBinaryContextStartFailureStderrDrain(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 20; i++ {
		marker := fmt.Sprintf("fast-exit stderr marker %d", i)
		script := writeExecutableScript(t, dir, "voicego-engine-fastfail",
			"#!/bin/sh\nprintf '%s' '"+marker+"' >&2\nexit 7\n")
		var c ErrorCollector
		err := CheckBinaryContext(context.Background(), CheckOptions{
			BinaryPath: script,
			Timeout:    5 * time.Second,
		}, &c)
		if err == nil {
			t.Fatalf("iteration %d: CheckBinaryContext(fast-failing plugin) = nil, want error", i)
		}
		for name, got := range map[string]string{
			"returned error": err.Error(),
			"collector":      c.Err().Error(),
		} {
			if !strings.Contains(got, "start/handshake") {
				t.Fatalf("iteration %d: %s = %v, want start/handshake diagnostic", i, name, got)
			}
			if !strings.Contains(got, marker) {
				t.Fatalf("iteration %d: %s = %v, want stderr marker %q", i, name, got, marker)
			}
		}
	}
}

func TestCheckBinaryContextEnvAndConfig(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env.txt")
	cfgPath := filepath.Join(dir, "probe.toml")
	if err := os.WriteFile(cfgPath, []byte("engine = \"probe\"\n"), 0o600); err != nil {
		t.Fatalf("write config fixture: %v", err)
	}
	script := writeExecutableScript(t, dir, "voicego-engine-envprobe", "#!/bin/sh\nenv > \"$ENGINETEST_ENVFILE\"\nexit 1\n")

	t.Setenv("ENGINETEST_KEEP", "kept")
	t.Setenv("ENGINETEST_OVERRIDE", "inherited")
	t.Setenv("VOICEGO_ENGINE_STANDALONE", "1")
	t.Setenv("VOICEGO_PLUGIN_CONFIG", "/inherited/plugin.toml")
	t.Setenv("PLUGIN_DEBUG", "1")

	var c ErrorCollector
	err := CheckBinaryContext(context.Background(), CheckOptions{
		BinaryPath: script,
		ConfigPath: cfgPath,
		Timeout:    5 * time.Second,
		Env: []string{
			"ENGINETEST_ENVFILE=" + envFile,
			"ENGINETEST_OVERRIDE=from-options",
			"ENGINETEST_EXTRA=1",
			"VOICEGO_PLUGIN_CONFIG=/ignored/from-options",
		},
	}, &c)
	if err == nil {
		t.Fatal("CheckBinaryContext(env probe) = nil, want handshake error")
	}
	raw, readErr := os.ReadFile(envFile)
	if readErr != nil {
		t.Fatalf("read captured child env: %v (check diagnostics: %v)", readErr, c.Errors())
	}
	env := make(map[string]string)
	for _, line := range strings.Split(string(raw), "\n") {
		if key, val, ok := strings.Cut(line, "="); ok {
			env[key] = val
		}
	}
	for key, want := range map[string]string{
		"ENGINETEST_ENVFILE":    envFile,
		"ENGINETEST_KEEP":       "kept",
		"ENGINETEST_OVERRIDE":   "from-options",
		"ENGINETEST_EXTRA":      "1",
		"VOICEGO_PLUGIN_CONFIG": cfgPath,
	} {
		if got := env[key]; got != want {
			t.Errorf("child env %s = %q, want %q", key, got, want)
		}
	}
	for _, key := range []string{"VOICEGO_ENGINE_STANDALONE", "PLUGIN_DEBUG"} {
		if _, ok := env[key]; ok {
			t.Errorf("child env still contains sanitized variable %s", key)
		}
	}
}
