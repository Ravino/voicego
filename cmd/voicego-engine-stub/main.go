// Command voicego-engine-stub is the integration-test + manual-debug workhorse
// engine plugin (SPEC_V2 §9.4, §11). It is a real hashicorp/go-plugin gRPC
// EngineService server built on pkg/sdk/engine, links NO TTS library, and emits
// silence PCM. Its behaviour is driven entirely by its own config file (read
// via VOICEGO_PLUGIN_CONFIG, §4.6) so a test — or a developer — can dial in any
// lifecycle / streaming / error / version scenario deterministically and in CI
// (no real hardware, no CGO).
//
// CONFIG KNOBS (the stub's own TOML schema, SPEC_V2 §11; see config.go for the
// full set with defaults):
//
//	mode = "silence"          # default: stream silence sized from len(text)
//	mode = "crash_on_synth"   # os.Exit on the Nth Synthesize (crash_on_synth_n)
//	mode = "crash_on_init"    # panic before serving → handshake fails (EXCLUDED)
//	mode = "slow_synth"       # delay first chunk by first_chunk_delay
//	mode = "error_synth"      # return error_code gRPC status mid-stream (→ 502)
//	mode = "validate_fail"    # Validate returns valid=false → cascade exclude
//	sample_rate = 24000       # emitted PCM rate (16000/22050/24000)
//	format = "f32le"          # s16le (default) | f32le
//	emit_marks = true; marks = ["m1@100ms","m2@300ms"]   # IndexMark events (700)
//	ignore_cancel = true      # only stream-context cancel stops synth (§2.3)
//	protocol_major / protocol_minor = N   # advertise a version (§4.4)
//	punctuation = "most"      # default_punctuation none|some|most|all (default none)
//	reentrant = false; supports_cancel = false; supports_index_marks = false
//	supports_ssml = true; supports_progress = false; supports_spelling = true
//	supports_voice_type = true; supports_punctuation = true
//	supports_cap_let_recogn = true; supports_pitch_range = true  # advertised caps
//	name = "stub"             # advertised EngineInfo.name (mismatch → EXCLUDED)
//
// The "force DEAD" scenario from the §11 table (dead_after_restarts) is realised
// with mode = "crash_on_synth" + crash_on_synth_n = 1: the stub crashes on every
// Synthesize, so the supervisor restarts 5× (1/2/4/8/16s) then marks it DEAD
// (§6), exercising 503 ERR ENGINE_DEAD on a subsequent SPEAK.
//
// MANUAL INVOCATION (SPEC_V2 §9.2, dev-only standalone mode):
//
//	# build it
//	go build -o /tmp/voicego-engine-stub ./cmd/voicego-engine-stub
//	# run it standalone on 127.0.0.1:7700 (skips the magic-cookie gate)
//	VOICEGO_PLUGIN_CONFIG=/tmp/stub.toml /tmp/voicego-engine-stub --standalone
//	# with a debug build (build tag debug_grpc) gRPC reflection is on, so:
//	grpcurl -plaintext localhost:7700 voicego.engine.v1.EngineService/GetInfo
//	grpcurl -plaintext -d '{"text":"hello","voice":"stub-en-us","utterance_id":"d1"}' \
//	  localhost:7700 voicego.engine.v1.EngineService/Synthesize
//
// Running it WITHOUT --standalone and without the magic cookie just prints the
// go-plugin "this is a plugin, not meant to be run directly" notice — it is
// designed to be spawned by the voicegod supervisor.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	enginesdk "voicego/pkg/sdk/engine"
)

// Mode constants (SPEC_V2 §11). Lower-cased at parse time.
const (
	modeSilence      = "silence"
	modeCrashOnSynth = "crash_on_synth"
	modeCrashOnInit  = "crash_on_init"
	modeSlowSynth    = "slow_synth"
	modeErrorSynth   = "error_synth"
	modeValidateFail = "validate_fail"
)

func main() {
	standalone := flag.Bool("standalone", false,
		"dev-only: serve on a local TCP port without the magic-cookie gate (SPEC_V2 §9.2)")
	flag.Parse()

	logger := enginesdk.LoggerFromEnv("stub")

	// Read + parse OUR OWN config from VOICEGO_PLUGIN_CONFIG before serving
	// (§4.6). An unset env var is tolerated (defaults → silence) so the stub is
	// trivially runnable; a present-but-broken file is an init failure that
	// must prevent the handshake (so the supervisor sees a failed spawn).
	configPath, _ := enginesdk.ConfigPath() // "" if unset; loadConfig handles it
	cfg, err := loadConfig(configPath)
	if err != nil {
		// Init failure → exit before serving → the supervisor's handshake fails
		// → EXCLUDED/CRASHED (§4.6 step 4).
		fmt.Fprintf(os.Stderr, "stub: config error: %v\n", err)
		os.Exit(1)
	}

	// mode=crash_on_init: fail during init (before the handshake completes) so
	// the spawn never reaches READY (§11 → HANDSHAKING fail → EXCLUDED).
	if cfg.mode == modeCrashOnInit {
		fmt.Fprintln(os.Stderr, "stub: crash_on_init aborting before serve")
		os.Exit(3)
	}

	// crash_marker realises the §11 "dead_after_restarts" → DEAD scenario: if
	// the marker already exists this is a RESPAWN, so fail the handshake; else
	// create it, come up READY, and schedule a crash after crash_after.
	if cfg.crashMarker != "" {
		if _, statErr := os.Stat(cfg.crashMarker); statErr == nil {
			fmt.Fprintln(os.Stderr, "stub: crash_marker present (respawn) -> failing handshake")
			os.Exit(4)
		}
		if werr := os.WriteFile(cfg.crashMarker, []byte("x"), 0o600); werr != nil {
			fmt.Fprintf(os.Stderr, "stub: cannot write crash_marker: %v\n", werr)
			os.Exit(5)
		}
		// Goroutine: one-shot self-crash timer (dev/test stub only). Owner:
		// main. Stop: fires once after crash_after then exits the process — the
		// supervisor observes the exit as a crash (§6). No clean shutdown needed
		// (this is the crash being simulated).
		go func() {
			time.Sleep(cfg.crashAfter)
			logger.Error("stub: crash_after elapsed -> aborting (first crash)")
			os.Exit(6)
		}()
	}

	impl := enginesdk.Adapt(newStubEngine(cfg, logger))

	opts := []enginesdk.Option{enginesdk.WithLogger(logger)}
	if *standalone {
		opts = append(opts, enginesdk.WithStandalone(""))
	}
	enginesdk.Serve(impl, opts...)
}
