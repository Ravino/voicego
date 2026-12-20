package server

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"voicego/internal/loglimit"
)

func TestRedactCommandForLogNeverLeaksArguments(t *testing.T) {
	cases := []struct {
		line    string
		verb    string
		setting string
		secret  string
	}{
		{"CHAR super secret text", "CHAR", "", "super secret text"},
		{"SPEAK", "SPEAK", "", ""},
		{"KEY xyz", "KEY", "", "xyz"},
		{"SET CLIENT_NAME Alice Smith", "SET", "CLIENT_NAME", "Alice Smith"},
		{"SET OUTPUT_MODULE rhvoice", "SET", "OUTPUT_MODULE", "rhvoice"},
		{"SET MYSTERY secret", "SET", "OTHER", "secret"},
		{"WEIRD private payload", "OTHER", "", "private payload"},
		{"X-PING", "X-PING", "", ""},
		{"X-UNKNOWN secret", "OTHER", "", "secret"},
	}
	for _, tc := range cases {
		verb, setting, n := redactCommandForLog(tc.line)
		if verb != tc.verb || setting != tc.setting {
			t.Errorf("redactCommandForLog(%q) = (%q,%q), want (%q,%q)",
				tc.line, verb, setting, tc.verb, tc.setting)
		}
		if n != len(tc.line) {
			t.Errorf("redactCommandForLog(%q) lineLen = %d, want %d", tc.line, n, len(tc.line))
		}
		if tc.secret != "" && (strings.Contains(verb, tc.secret) || strings.Contains(setting, tc.secret)) {
			t.Errorf("redactCommandForLog(%q) leaked %q in (%q,%q)", tc.line, tc.secret, verb, setting)
		}
	}
}

func TestLogDebugCommandRedactsAndDeduplicates(t *testing.T) {
	capH := newCaptureLogHandler()
	logger := slog.New(capH)
	srv := &Server{logLimiter: loglimit.New(time.Minute)}
	s := &session{srv: srv, logger: logger}

	secret := "private speech utterance 12345"
	s.logDebugCommand("CHAR " + secret)
	s.logDebugCommand("SPEAK")
	s.logDebugCommand("SPEAK") // suppressed within interval
	s.logDebugCommand("SET CLIENT_NAME AliceExample")
	s.logDebugCommand("GET RATE")

	var cmdRecords []captureRecord
	for _, rec := range capH.snapshot() {
		if rec.msg != "session: cmd" {
			continue
		}
		cmdRecords = append(cmdRecords, rec)
		for k, v := range rec.attrs {
			if str, ok := v.(string); ok && (strings.Contains(str, secret) || strings.Contains(str, "AliceExample")) {
				t.Errorf("debug log attr %s leaked sensitive text %q", k, str)
			}
		}
	}
	if len(cmdRecords) != 4 {
		t.Fatalf("session: cmd records = %d, want 4 (CHAR, one SPEAK, SET, GET): %+v", len(cmdRecords), cmdRecords)
	}
	seen := map[string]captureRecord{}
	for _, r := range cmdRecords {
		verb, _ := r.attrs["verb"].(string)
		seen[verb] = r
	}
	if _, ok := seen["CHAR"]; !ok {
		t.Error("missing redacted CHAR record")
	}
	if r, ok := seen["SET"]; !ok || r.attrs["setting"] != "CLIENT_NAME" {
		t.Errorf("SET record = %+v, want setting=CLIENT_NAME", r)
	}
}
