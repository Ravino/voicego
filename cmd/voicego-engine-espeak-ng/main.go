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


// dumpStacksOnSIGUSR1 — diagnostic for plugin-side wedge investigations
// (mirror of the espeak plugin's same-named function). hashicorp go-plugin's
// hclog stderr capture mangles Go's SIGQUIT runtime stack dump (NUL-padding
// from line buffering of the multi-line write), so we wire a dedicated
// SIGUSR1 handler that writes runtime.Stack(buf, true) to
// /tmp/voicego-engine-espeak-ng-<pid>.stack — bypasses the go-plugin stdio mux entirely.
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
			path := fmt.Sprintf("/tmp/voicego-engine-espeak-ng-%d.stack", os.Getpid())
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
// On each SIGUSR2 delivery writes cpu/heap/mutex/block pprof files under /tmp
// with the plugin-specific prefix. CPU profile duration honours
// VOICEGO_PPROF_SECONDS (default 30s). Concurrent SIGUSR2 deliveries during a
// capture are dropped. Files use O_EXCL+0600 to defeat /tmp symlink attacks.
func dumpPprofOnSIGUSR2() {
	const prefix = "voicego-engine-espeak-ng"
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR2)
	gate := make(chan struct{}, 1)
	go func() {
		for range c {
			select {
			case gate <- struct{}{}:
			default:
				continue
			}
			go func() {
				defer func() { <-gate }()
				capturePluginPprof(prefix)
			}()
		}
	}()
}

func capturePluginPprof(prefix string) {
	pid := os.Getpid()
	ts := time.Now().Unix()
	base := fmt.Sprintf("/tmp/%s-%d-%d", prefix, pid, ts)

	if f, err := os.OpenFile(base+"-cpu.pprof", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		if runtimepprof.StartCPUProfile(f) == nil {
			time.Sleep(pluginPprofSeconds())
			runtimepprof.StopCPUProfile()
		}
		_ = f.Close()
	}

	if f, err := os.OpenFile(base+"-heap.pprof", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		_ = runtimepprof.WriteHeapProfile(f)
		_ = f.Close()
	}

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
	// engine. An unset config env is tolerated (defaults → espeak-ng's built-in
	// data location).
	configPath, _ := enginesdk.ConfigPath() // "" if unset; loadConfig handles it
	cfg, err := loadConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-espeak-ng: config error: %v\n", err)
		os.Exit(1)
	}

	eng := newEngine(cfg, logger)
	if err := eng.init(); err != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-espeak-ng: init error: %v\n", err)
		os.Exit(1)
	}

	opts := []enginesdk.Option{enginesdk.WithLogger(logger)}
	if *standalone {
		opts = append(opts, enginesdk.WithStandalone(""))
	}
	enginesdk.Serve(enginesdk.Adapt(eng), opts...)
}
