package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	runtimepprof "runtime/pprof"
	"strconv"
	"syscall"
	"time"

	enginesdk "voicego/pkg/sdk/engine"
)

// dumpStacksOnSIGUSR1 — owner-instructed diagnostic for the espeak
// CGo-wedge investigation (2026-06-06). hashicorp go-plugin's hclog
// stderr capture mangles Go's SIGQUIT runtime stack dump (NUL-padding
// from line buffering of the giant multi-line write), so we wire a
// dedicated SIGUSR1 handler that writes runtime.Stack(buf, true) to
// /tmp/voicego-engine-espeak-<pid>.stack — bypasses the go-plugin
// stdio mux entirely. SIGUSR1 is preferred over SIGUSR2 because Go's
// runtime forwards SIGUSR2 to applications differently in some build
// configurations; SIGUSR1 is reserved for application use.
func dumpStacksOnSIGUSR1() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR1)
	go func() {
		for range c {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			// Diagnostic dump path. Use O_EXCL+0600 so a symlink planted at the
			// predictable /tmp/<plugin>-<pid> path cannot redirect the write to a
			// file the attacker chose, and so the dump is owner-readable only.
			// Remove first to support repeat SIGUSR1 sends in the same process
			// (best-effort; the open is the load-bearing safety check).
			path := fmt.Sprintf("/tmp/voicego-engine-espeak-%d.stack", os.Getpid())
			_ = os.Remove(path)
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				continue
			}
			_, _ = f.Write(buf[:n])
			_ = f.Close()
		}
	}()
}

// dumpPprofOnSIGUSR2 — owner-instructed file-based pprof for the engine plugin.
// On each SIGUSR2 delivery writes cpu/heap/mutex/block pprof files (binary
// format) under /tmp with the plugin-specific prefix. CPU profile duration
// honours VOICEGO_PPROF_SECONDS (default 30s). Multiple SIGUSR2 deliveries
// produce distinct timestamped bundles; a delivery while a capture is in
// flight is dropped (a 30s CPU profile must not stack up if the operator
// spams the signal). Files use O_EXCL+0600 to defeat /tmp symlink attacks.
func dumpPprofOnSIGUSR2() {
	const prefix = "voicego-engine-espeak"
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR2)
	gate := make(chan struct{}, 1)
	go func() {
		for range c {
			select {
			case gate <- struct{}{}:
			default:
				continue // capture already in flight; drop
			}
			go func() {
				defer func() { <-gate }()
				capturePluginPprof(prefix)
			}()
		}
	}()
}

// capturePluginPprof writes the four pprof files for one SIGUSR2 delivery.
// Errors on any single file are best-effort (no central logger here: the
// plugin's stderr is captured by go-plugin and may mangle multi-line writes;
// the files themselves are the diagnostic artefact).
func capturePluginPprof(prefix string) {
	pid := os.Getpid()
	ts := time.Now().Unix()
	base := fmt.Sprintf("/tmp/%s-%d-%d", prefix, pid, ts)

	// CPU profile.
	if f, err := os.OpenFile(base+"-cpu.pprof", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		if runtimepprof.StartCPUProfile(f) == nil {
			time.Sleep(pluginPprofSeconds())
			runtimepprof.StopCPUProfile()
		}
		_ = f.Close()
	}

	// Heap profile.
	if f, err := os.OpenFile(base+"-heap.pprof", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		_ = runtimepprof.WriteHeapProfile(f)
		_ = f.Close()
	}

	// Mutex profile. Enable for the capture if previously disabled; restore.
	prevMutex := runtime.SetMutexProfileFraction(-1)
	if prevMutex <= 0 {
		runtime.SetMutexProfileFraction(1)
	}
	if f, err := os.OpenFile(base+"-mutex.pprof", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		if p := runtimepprof.Lookup("mutex"); p != nil {
			_ = p.WriteTo(f, 0)
		}
		_ = f.Close()
	}
	if prevMutex <= 0 {
		runtime.SetMutexProfileFraction(prevMutex)
	}

	// Block profile. SetBlockProfileRate has no read-without-change form; we
	// only enable if the existing profile has no data, then restore to off.
	bp := runtimepprof.Lookup("block")
	prevBlockHadData := bp != nil && bp.Count() > 0
	if !prevBlockHadData {
		runtime.SetBlockProfileRate(1)
	}
	if f, err := os.OpenFile(base+"-block.pprof", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		if bp != nil {
			_ = bp.WriteTo(f, 0)
		}
		_ = f.Close()
	}
	if !prevBlockHadData {
		runtime.SetBlockProfileRate(0)
	}
}

// pluginPprofSeconds returns the CPU-profile duration, honouring
// VOICEGO_PPROF_SECONDS (positive integer seconds). Defaults to 30s.
func pluginPprofSeconds() time.Duration {
	const def = 30 * time.Second
	raw := os.Getenv("VOICEGO_PPROF_SECONDS")
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return time.Duration(n) * time.Second
}

func main() {
	standalone := flag.Bool("standalone", false,
		"dev-only: serve on a local TCP port without the magic-cookie gate (SPEC_V2 §9.2)")
	flag.Parse()

	dumpStacksOnSIGUSR1()
	dumpPprofOnSIGUSR2()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Read + parse OUR OWN config from VOICEGO_PLUGIN_CONFIG (§4.6) and init the
	// backend BEFORE Serve, so any init failure exits non-zero and the host's
	// handshake fails (→ EXCLUDED, §4.6 step 4) rather than serving a broken
	// engine. An unset config env is tolerated (defaults → classic espeak's
	// built-in data location).
	configPath, _ := enginesdk.ConfigPath() // "" if unset; loadConfig handles it
	cfg, err := loadConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-espeak: config error: %v\n", err)
		os.Exit(1)
	}

	eng := newEngine(cfg, logger)
	if err := eng.init(); err != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-espeak: init error: %v\n", err)
		os.Exit(1)
	}

	opts := []enginesdk.Option{enginesdk.WithLogger(logger)}
	if *standalone {
		opts = append(opts, enginesdk.WithStandalone(""))
	}
	enginesdk.Serve(enginesdk.Adapt(eng), opts...)
}
