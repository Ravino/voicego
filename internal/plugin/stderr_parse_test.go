package enginehost

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

func TestParseStderrLineSlogText(t *testing.T) {
	tests := []struct {
		name      string
		line      string
		wantLevel slog.Level
		wantMsg   string
		wantAttrs []any
	}{
		{
			name:      "engine debug breadcrumb",
			line:      `time=2026-01-01T00:00:00.000Z level=DEBUG msg="engine synthesize start" component=espeak-ng utterance_id=u1 text_len=42`,
			wantLevel: slog.LevelDebug,
			wantMsg:   "engine synthesize start",
			wantAttrs: []any{"component", "espeak-ng", "utterance_id", "u1", "text_len", int64(42)},
		},
		{
			name:      "quoted spaces escapes and typed bare values",
			line:      `time=2026-01-01T00:00:00.000Z level=DEBUG msg="engine synthesize start" component=espeak-ng utterance_id="u 1" voice="en \"quoted\"" err="line1\nline2\t=ok" ratio=1.5 ok=true`,
			wantLevel: slog.LevelDebug,
			wantMsg:   "engine synthesize start",
			wantAttrs: []any{
				"component", "espeak-ng",
				"utterance_id", "u 1",
				"voice", `en "quoted"`,
				"err", "line1\nline2\t=ok",
				"ratio", 1.5,
				"ok", true,
			},
		},
		{
			name:      "nested keys and grouped map value",
			line:      `level=WARN msg="nested" detail.voice=ru detail.rate=22050 cfg="map[a:1 b:2]"`,
			wantLevel: slog.LevelWarn,
			wantMsg:   "nested",
			wantAttrs: []any{"detail.voice", "ru", "detail.rate", int64(22050), "cfg", "map[a:1 b:2]"},
		},
		{
			name:      "quoted key and unsigned large value",
			line:      `level=INFO msg="keys" "odd key"="value" count=18446744073709551615`,
			wantLevel: slog.LevelInfo,
			wantMsg:   "keys",
			wantAttrs: []any{"odd key", "value", "count", uint64(18446744073709551615)},
		},
		{
			name:      "unquoted msg and warnings",
			line:      `level=WARNING msg=plainmsg attempts=3`,
			wantLevel: slog.LevelWarn,
			wantMsg:   "plainmsg",
			wantAttrs: []any{"attempts", int64(3)},
		},
		{
			name:      "malformed trailing token skipped",
			line:      `level=WARN msg="partial message" junk`,
			wantLevel: slog.LevelWarn,
			wantMsg:   "partial message",
			wantAttrs: nil,
		},
		{
			name:      "unterminated quote after msg ends parsing",
			line:      `level=ERROR msg="before" broken="unterminated`,
			wantLevel: slog.LevelError,
			wantMsg:   "before",
			wantAttrs: nil,
		},
		{
			name:      "missing value and empty key skipped",
			line:      `level=INFO msg="ok" bad= =noval value=1`,
			wantLevel: slog.LevelInfo,
			wantMsg:   "ok",
			wantAttrs: []any{"value", int64(1)},
		},
		{
			name:      "bad escape in attr skipped",
			line:      `level=INFO msg="ok" bad="\q" good=x`,
			wantLevel: slog.LevelInfo,
			wantMsg:   "ok",
			wantAttrs: []any{"good", "x"},
		},
		{
			name:      "invalid level falls back to raw line",
			line:      `level=BOGUS msg="x"`,
			wantLevel: slog.LevelInfo,
			wantMsg:   `level=BOGUS msg="x"`,
			wantAttrs: nil,
		},
		{
			name:      "unterminated msg falls back to raw line",
			line:      `level=WARN msg="cut off`,
			wantLevel: slog.LevelWarn,
			wantMsg:   `level=WARN msg="cut off`,
			wantAttrs: nil,
		},
		{
			name:      "free-form prefix is not slog text",
			line:      `prefix level=DEBUG msg="x"`,
			wantLevel: slog.LevelDebug,
			wantMsg:   `prefix level=DEBUG msg="x"`,
			wantAttrs: nil,
		},
		{
			name:      "hclog text regression",
			line:      `2026-01-01T00:00:00Z [WARN] hclog-warn`,
			wantLevel: slog.LevelWarn,
			wantMsg:   `2026-01-01T00:00:00Z [WARN] hclog-warn`,
			wantAttrs: nil,
		},
		{
			name:      "json regression",
			line:      `{"level":"ERROR","msg":"json-err","utterance_id":"u1"}`,
			wantLevel: slog.LevelError,
			wantMsg:   "json-err",
			wantAttrs: []any{"utterance_id", "u1"},
		},
		{
			name:      "free-form error regression",
			line:      `something error happened`,
			wantLevel: slog.LevelError,
			wantMsg:   `something error happened`,
			wantAttrs: nil,
		},
		{
			name:      "free-form info regression",
			line:      `plain lifecycle line`,
			wantLevel: slog.LevelInfo,
			wantMsg:   `plain lifecycle line`,
			wantAttrs: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			level, msg, attrs := parseStderrLine(tc.line)
			if level != tc.wantLevel {
				t.Errorf("level = %v, want %v", level, tc.wantLevel)
			}
			if msg != tc.wantMsg {
				t.Errorf("msg = %q, want %q", msg, tc.wantMsg)
			}
			if !reflect.DeepEqual(attrs, tc.wantAttrs) {
				t.Errorf("attrs = %#v, want %#v", attrs, tc.wantAttrs)
			}
		})
	}
}

func TestRelayStderrBoundsLongSlogTextLine(t *testing.T) {
	logger, h := newRecordingLogger(slog.LevelDebug)
	line := `time=2026-01-01T00:00:00.000Z level=INFO msg="long slog" payload="` +
		strings.Repeat("x", 20000) + `"`
	relayStderr(strings.NewReader(line+"\n"), logger.With("engine", "fake"))
	records := h.snapshot()
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1: %v", len(records), msgList(records))
	}
	r := records[0]
	if r.level != slog.LevelInfo || r.msg != "long slog" {
		t.Errorf("record = %+v, want level INFO msg %q", r, "long slog")
	}
	if len(r.msg) > maxStderrLineBytes {
		t.Errorf("msg length = %d, want <= %d", len(r.msg), maxStderrLineBytes)
	}
	// The oversized attr is dropped at truncation; no raw line nesting.
	if got, ok := r.attrs["payload"]; ok {
		t.Errorf("truncated payload attr = %v, want dropped", got)
	}
}
