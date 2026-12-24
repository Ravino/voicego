package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"voicego/internal/ctl"
	"voicego/internal/pluginmgr"
)

func TestFormatDownloadProgressLine(t *testing.T) {
	known := formatDownloadProgressLine(pluginmgr.DownloadProgress{
		Label: "model.tar.zst", Bytes: 42 * 1024 * 1024, Total: 100 * 1024 * 1024,
	}, 4*time.Second, 0)
	wantKnown := "downloading model.tar.zst: 42% (42.0/100.0 MiB, 10.5 MiB/s)"
	if known != wantKnown {
		t.Fatalf("known total line = %q, want %q", known, wantKnown)
	}

	unknown := formatDownloadProgressLine(pluginmgr.DownloadProgress{
		Label: "catalog.json", Bytes: 1536, Total: 0,
	}, 3*time.Second, 2)
	wantUnknown := "downloading catalog.json: 1.5 KiB [-] 3s, 512 B/s"
	if unknown != wantUnknown {
		t.Fatalf("unknown total line = %q, want %q", unknown, wantUnknown)
	}

	elapsed := formatDownloadProgressLine(pluginmgr.DownloadProgress{
		Label: "catalog.json", Bytes: 0, Total: 0,
	}, 65*time.Second, 1)
	if !strings.Contains(elapsed, "1m05s") || !strings.Contains(elapsed, "[/]") {
		t.Fatalf("elapsed line = %q", elapsed)
	}

	clamped := formatDownloadProgressLine(pluginmgr.DownloadProgress{
		Label: "big.bin", Bytes: 120 * 1024 * 1024, Total: 100 * 1024 * 1024,
	}, time.Second, 0)
	if !strings.Contains(clamped, ": 100% ") {
		t.Fatalf("clamped line = %q", clamped)
	}

	// Untrusted labels stay single-line, ASCII-safe and bounded.
	evil := formatDownloadProgressLine(pluginmgr.DownloadProgress{
		Label: strings.Repeat("a", 80) + "\n\x1b[2J", Bytes: 1, Total: 2,
	}, time.Second, 0)
	if strings.ContainsAny(evil, "\n\r\x1b") {
		t.Fatalf("line leaked raw control characters: %q", evil)
	}
	if strings.Contains(evil, strings.Repeat("a", 80)) || !strings.Contains(evil, "...") {
		t.Fatalf("long label not truncated: %q", evil)
	}

	for _, tc := range []struct {
		bytes int64
		want  string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{5 * 1024 * 1024, "5.0 MiB"},
	} {
		if got := formatDownloadBytes(tc.bytes); got != tc.want {
			t.Fatalf("formatDownloadBytes(%d) = %q, want %q", tc.bytes, got, tc.want)
		}
	}
}

func TestDownloadProgressRendererLines(t *testing.T) {
	now := time.Unix(1000, 0)
	var out bytes.Buffer
	r := newDownloadProgressRenderer(&out, func() time.Time { return now })

	label := "model.bin"
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseStart, Total: 1000})
	got := out.String()
	if !strings.HasPrefix(got, "\r") || strings.ContainsAny(got, "\n\x1b") {
		t.Fatalf("start output = %q", got)
	}
	if !strings.Contains(got, "downloading model.bin: 0% (0/1000 B, 0 B/s)") {
		t.Fatalf("start line = %q", got)
	}

	// Updates within the redraw interval are coalesced.
	out.Reset()
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseProgress, Bytes: 500, Total: 1000})
	if out.Len() != 0 {
		t.Fatalf("redrew before interval: %q", out.String())
	}
	now = now.Add(downloadProgressInterval)
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseProgress, Bytes: 500, Total: 1000})
	if got := out.String(); !strings.HasPrefix(got, "\r") || !strings.Contains(got, "50% (500/1000 B") {
		t.Fatalf("throttled redraw = %q", got)
	}

	out.Reset()
	now = now.Add(downloadProgressInterval)
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseComplete, Bytes: 1000, Total: 1000})
	got = out.String()
	if !strings.HasPrefix(got, "\r") || !strings.HasSuffix(got, "\n") || strings.Contains(got, "\x1b") {
		t.Fatalf("complete output = %q", got)
	}
	if !strings.Contains(got, "100% (1000/1000 B") {
		t.Fatalf("complete line = %q", got)
	}
	if r.active || r.drawn {
		t.Fatalf("renderer still active/drawn after completion: active=%v drawn=%v", r.active, r.drawn)
	}

	// Failure erases the progress line and terminates it with a newline.
	out.Reset()
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseStart, Total: 1000})
	out.Reset()
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseFailed, Bytes: 10, Total: 1000})
	got = out.String()
	if !strings.HasPrefix(got, "\r") || !strings.HasSuffix(got, "\n") || strings.Contains(got, "downloading") {
		t.Fatalf("failed output = %q", got)
	}
	if r.active || r.drawn {
		t.Fatalf("renderer still active/drawn after failure: active=%v drawn=%v", r.active, r.drawn)
	}

	// beforePrint clears an active line without a newline.
	out.Reset()
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseStart, Total: 1000})
	out.Reset()
	r.beforePrint()
	if got := out.String(); !strings.HasPrefix(got, "\r") || !strings.HasSuffix(got, "\r") || strings.Contains(got, "downloading") {
		t.Fatalf("beforePrint clear = %q", got)
	}
	r.Handle(pluginmgr.DownloadProgress{Label: label, Phase: pluginmgr.DownloadPhaseComplete, Bytes: 1000, Total: 1000})
}

func TestDownloadProgressCallbackTTYGate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stdoutTTY bool
		json      bool
		quiet     bool
		want      bool
	}{
		{name: "tty", stdoutTTY: true, want: true},
		{name: "non-tty", stdoutTTY: false, want: false},
		{name: "json", stdoutTTY: true, json: true, want: false},
		{name: "quiet", stdoutTTY: true, quiet: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			now := time.Unix(1000, 0)
			c := &pluginCLI{
				ctx: context.Background(),
				opts: ctl.Options{
					Out:       &out,
					StdoutTTY: tc.stdoutTTY,
					Now:       func() time.Time { return now },
					Global:    ctl.Global{JSON: tc.json, Quiet: tc.quiet},
				},
			}
			cb := c.downloadProgressCallback()
			if (cb != nil) != tc.want {
				t.Fatalf("callback enabled = %v, want %v", cb != nil, tc.want)
			}
			if !tc.want {
				if out.Len() != 0 {
					t.Fatalf("disabled callback wrote output: %q", out.String())
				}
				return
			}
			cb(pluginmgr.DownloadProgress{Label: "model.bin", Phase: pluginmgr.DownloadPhaseStart, Total: 100})
			cb(pluginmgr.DownloadProgress{Label: "model.bin", Phase: pluginmgr.DownloadPhaseComplete, Bytes: 100, Total: 100})
			got := out.String()
			if !strings.Contains(got, "downloading model.bin: 0%") || !strings.Contains(got, "100%") ||
				!strings.HasSuffix(got, "\n") || strings.Contains(got, "\x1b") {
				t.Fatalf("tty progress output = %q", got)
			}
		})
	}
}

func TestPluginCLIPrintfClearsProgressLine(t *testing.T) {
	var out bytes.Buffer
	now := time.Unix(1000, 0)
	c := &pluginCLI{opts: ctl.Options{
		Out:       &out,
		StdoutTTY: true,
		Now:       func() time.Time { return now },
	}}
	cb := c.downloadProgressCallback()
	cb(pluginmgr.DownloadProgress{Label: "model.bin", Phase: pluginmgr.DownloadPhaseStart, Total: 100})
	out.Reset()
	c.printf("installed alpha 1.0.0\n")
	got := out.String()
	if !strings.HasPrefix(got, "\r") || !strings.HasSuffix(got, "installed alpha 1.0.0\n") {
		t.Fatalf("printf output = %q", got)
	}
	if strings.Contains(got, "downloading") {
		t.Fatalf("printf interleaved with progress line: %q", got)
	}
}
