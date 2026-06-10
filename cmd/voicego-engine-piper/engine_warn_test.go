//go:build !piper_real

package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"runtime"
	"strings"
	"testing"
)

// warnRecord is a parsed slog JSON line — just the bits the test asserts on.
type warnRecord struct {
	Level  string `json:"level"`
	Msg    string `json:"msg"`
	LRUCap *int   `json:"voice_lru_cap,omitempty"`
	NumThd *int   `json:"num_threads,omitempty"`
	NumCPU *int   `json:"num_cpu,omitempty"`
	Rec    *int   `json:"recommended,omitempty"`
}

// captureWarns runs warnSuboptimalConfig against an engine whose logger
// is a JSON handler bound to a buffer, then returns only WARN-level
// records. Anything below WARN is discarded.
func captureWarns(t *testing.T, cfg *parsedConfig) []warnRecord {
	t.Helper()
	var buf bytes.Buffer
	h := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})
	logger := slog.New(h)

	// Construct piperEngine directly — warnSuboptimalConfig only reads
	// e.cfg.voiceLRUCap and e.cfg.numThreads and writes to e.logger.
	// No backend / catalog / serializer needed.
	e := &piperEngine{logger: logger, cfg: cfg}
	e.warnSuboptimalConfig()

	var out []warnRecord
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec warnRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("bad slog JSON line %q: %v", line, err)
		}
		if rec.Level != "WARN" {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// TestWarnSuboptimalConfig pins the audit-mandated WARN-on-stale-config
// path (R3). Three scenarios:
//
//   - voice_lru_cap below defaultVoiceLRUCap → one WARN naming
//     voice_lru_cap and the recommended value.
//   - num_threads below numCPU/2 → one WARN naming num_threads, num_cpu
//     and the recommended value.
//   - both at/above the recommended thresholds → no WARN.
func TestWarnSuboptimalConfig(t *testing.T) {
	t.Parallel()
	numCPU := runtime.NumCPU()

	t.Run("warns_when_voice_lru_cap_below_default", func(t *testing.T) {
		// Hold num_threads above numCPU/2 so it does NOT contribute a
		// WARN — we isolate the LRU-cap path.
		safeNT := numCPU // numCPU >= numCPU/2 trivially
		cfg := &parsedConfig{
			voiceLRUCap: 1, // < defaultVoiceLRUCap (=4)
			numThreads:  safeNT,
		}
		recs := captureWarns(t, cfg)
		if len(recs) != 1 {
			t.Fatalf("got %d WARN records, want 1; records=%v", len(recs), recs)
		}
		got := recs[0]
		if got.LRUCap == nil || *got.LRUCap != 1 {
			t.Errorf("WARN voice_lru_cap field = %v, want 1", got.LRUCap)
		}
		if got.Rec == nil || *got.Rec != defaultVoiceLRUCap {
			t.Errorf("WARN recommended field = %v, want %d", got.Rec, defaultVoiceLRUCap)
		}
		if !strings.Contains(got.Msg, "voice_lru_cap") {
			t.Errorf("WARN msg = %q, want it to mention voice_lru_cap", got.Msg)
		}
		if !strings.Contains(got.Msg, "lang-switch") {
			t.Errorf("WARN msg = %q, want it to mention the lang-switch failure mode "+
				"(operator-visibility regression)", got.Msg)
		}
	})

	t.Run("warns_when_num_threads_below_numcpu_half", func(t *testing.T) {
		// We need num_threads < numCPU/2 to trigger this WARN. On a
		// host with numCPU < 4 there is no positive value strictly
		// less than numCPU/2 (e.g. numCPU=2 → numCPU/2=1 → need 0,
		// which the engine would not store anyway), so the threshold
		// is unreachable — skip rather than ship a false pass.
		ntBelow := numCPU/2 - 1
		if ntBelow < 1 {
			t.Skipf("numCPU=%d leaves no positive num_threads strictly below numCPU/2", numCPU)
		}
		// Hold voice_lru_cap at/above default so it does NOT contribute.
		cfg := &parsedConfig{
			voiceLRUCap: defaultVoiceLRUCap,
			numThreads:  ntBelow,
		}
		recs := captureWarns(t, cfg)
		if len(recs) != 1 {
			t.Fatalf("got %d WARN records, want 1; records=%v", len(recs), recs)
		}
		got := recs[0]
		if got.NumThd == nil || *got.NumThd != ntBelow {
			t.Errorf("WARN num_threads field = %v, want %d", got.NumThd, ntBelow)
		}
		if got.NumCPU == nil || *got.NumCPU != numCPU {
			t.Errorf("WARN num_cpu field = %v, want %d", got.NumCPU, numCPU)
		}
		if got.Rec == nil || *got.Rec != defaultNumThreads {
			t.Errorf("WARN recommended field = %v, want %d", got.Rec, defaultNumThreads)
		}
		if !strings.Contains(got.Msg, "num_threads") {
			t.Errorf("WARN msg = %q, want it to mention num_threads", got.Msg)
		}
		if !strings.Contains(got.Msg, "underutilises") {
			t.Errorf("WARN msg = %q, want it to mention the underutilisation failure mode", got.Msg)
		}
	})

	t.Run("no_warn_when_both_at_or_above_defaults", func(t *testing.T) {
		cfg := &parsedConfig{
			voiceLRUCap: defaultVoiceLRUCap,
			numThreads:  numCPU, // trivially ≥ numCPU/2
		}
		recs := captureWarns(t, cfg)
		if len(recs) != 0 {
			t.Fatalf("got %d WARN records, want 0 — defaults must not warn; records=%v",
				len(recs), recs)
		}
	})

	t.Run("both_misconfigured_yields_two_warns", func(t *testing.T) {
		// Defence-in-depth: both guards independently fire when both
		// conditions hold. This pins that the function does not
		// short-circuit after the first WARN.
		ntBelow := numCPU/2 - 1
		if ntBelow < 1 {
			t.Skipf("numCPU=%d leaves no positive num_threads strictly below numCPU/2", numCPU)
		}
		cfg := &parsedConfig{
			voiceLRUCap: 1,
			numThreads:  ntBelow,
		}
		recs := captureWarns(t, cfg)
		if len(recs) != 2 {
			t.Fatalf("got %d WARN records, want 2 (one per condition); records=%v",
				len(recs), recs)
		}
		// One must be the LRU-cap WARN, the other the num-threads WARN
		// — order is whatever warnSuboptimalConfig emits, but each
		// field is unique to one record.
		var sawLRU, sawNT bool
		for _, r := range recs {
			if r.LRUCap != nil && r.NumThd == nil {
				sawLRU = true
			}
			if r.NumThd != nil && r.LRUCap == nil {
				sawNT = true
			}
		}
		if !sawLRU {
			t.Errorf("missing voice_lru_cap WARN among records=%v", recs)
		}
		if !sawNT {
			t.Errorf("missing num_threads WARN among records=%v", recs)
		}
	})
}
