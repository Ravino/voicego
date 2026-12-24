package main

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"voicego/internal/pluginmgr"
)

const (
	// downloadProgressInterval throttles redraws to five per second.
	downloadProgressInterval = 200 * time.Millisecond
	downloadProgressSpinStep = 200 * time.Millisecond
	downloadProgressMaxLabel = 64
)

var downloadProgressSpinner = [...]byte{'|', '/', '-', '\\'}

// downloadProgressRenderer draws a single-line ASCII download progress display
// on a terminal. It is only constructed for TTY output; non-TTY callers leave
// the progress callback nil and receive no progress output at all.
type downloadProgressRenderer struct {
	out      io.Writer
	now      func() time.Time
	interval time.Duration

	mu       sync.Mutex
	active   bool
	drawn    bool
	lastDraw time.Time
	start    time.Time
	width    int
}

func newDownloadProgressRenderer(out io.Writer, now func() time.Time) *downloadProgressRenderer {
	if out == nil {
		out = io.Discard
	}
	if now == nil {
		now = time.Now
	}
	return &downloadProgressRenderer{out: out, now: now, interval: downloadProgressInterval}
}

// downloadProgressCallback returns a progress callback for the plugin manager
// when stdout is an interactive terminal and progress output is wanted.
// JSON, quiet and non-TTY invocations return nil so stdout stays clean.
func (c *pluginCLI) downloadProgressCallback() pluginmgr.DownloadProgressFunc {
	if !c.opts.StdoutTTY || c.opts.Global.JSON || c.opts.Global.Quiet {
		return nil
	}
	if c.progress == nil {
		c.progress = newDownloadProgressRenderer(c.out(), c.opts.Now)
	}
	return c.progress.Handle
}

// Handle processes one downloader progress event.
func (r *downloadProgressRenderer) Handle(p pluginmgr.DownloadProgress) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	switch p.Phase {
	case pluginmgr.DownloadPhaseStart:
		r.active = true
		r.start = now
		r.lastDraw = time.Time{}
		r.drawLocked(now, p)
	case pluginmgr.DownloadPhaseProgress:
		if !r.active {
			r.active = true
			r.start = now
			r.lastDraw = time.Time{}
		}
		if r.lastDraw.IsZero() || now.Sub(r.lastDraw) >= r.interval {
			r.drawLocked(now, p)
		}
	case pluginmgr.DownloadPhaseComplete:
		if r.active {
			r.drawLocked(now, p)
			r.terminateLocked()
		}
		r.active = false
	case pluginmgr.DownloadPhaseFailed:
		if r.active && r.drawn {
			r.clearLocked()
			_, _ = io.WriteString(r.out, "\n")
		}
		r.active = false
	}
}

// beforePrint clears an active progress line so a regular output line does not
// interleave with it.
func (r *downloadProgressRenderer) beforePrint() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drawn {
		r.clearLocked()
	}
}

func (r *downloadProgressRenderer) drawLocked(now time.Time, p pluginmgr.DownloadProgress) {
	elapsed := time.Duration(0)
	if now.After(r.start) {
		elapsed = now.Sub(r.start)
	}
	frame := 0
	if elapsed >= downloadProgressSpinStep {
		frame = int(elapsed / downloadProgressSpinStep)
	}
	line := formatDownloadProgressLine(p, elapsed, frame)
	width := utf8.RuneCountInString(line)
	if r.width > width {
		line += strings.Repeat(" ", r.width-width)
	}
	_, _ = io.WriteString(r.out, "\r"+line)
	r.width = width
	r.drawn = true
	r.lastDraw = now
}

func (r *downloadProgressRenderer) clearLocked() {
	if !r.drawn {
		return
	}
	if r.width > 0 {
		_, _ = io.WriteString(r.out, "\r"+strings.Repeat(" ", r.width)+"\r")
	}
	r.drawn = false
	r.width = 0
}

func (r *downloadProgressRenderer) terminateLocked() {
	_, _ = io.WriteString(r.out, "\n")
	r.drawn = false
	r.width = 0
}

// sanitizeDownloadLabel keeps the progress line single-line and bounded.
func sanitizeDownloadLabel(label string) string {
	label = strings.TrimSpace(sanitizeTerminalText(label))
	if label == "" {
		return "download"
	}
	runes := []rune(label)
	if len(runes) > downloadProgressMaxLabel {
		label = string(runes[:downloadProgressMaxLabel-3]) + "..."
	}
	return label
}

// formatDownloadProgressLine renders one compact ASCII progress line.
func formatDownloadProgressLine(p pluginmgr.DownloadProgress, elapsed time.Duration, frame int) string {
	label := sanitizeDownloadLabel(p.Label)
	if p.Bytes < 0 {
		p.Bytes = 0
	}
	if p.Total > 0 {
		pct := p.Bytes * 100 / p.Total
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		return fmt.Sprintf("downloading %s: %d%% (%s, %s)", label, pct,
			formatDownloadPair(p.Bytes, p.Total), formatDownloadRate(p.Bytes, elapsed))
	}
	if frame < 0 {
		frame = 0
	}
	spinner := downloadProgressSpinner[frame%len(downloadProgressSpinner)]
	return fmt.Sprintf("downloading %s: %s [%c] %s, %s", label,
		formatDownloadBytes(p.Bytes), spinner, formatDownloadElapsed(elapsed), formatDownloadRate(p.Bytes, elapsed))
}

func formatDownloadBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	div, unit := downloadByteUnit(n)
	if unit == "B" {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", float64(n)/div, unit)
}

func downloadByteUnit(n int64) (float64, string) {
	if n < 1024 {
		return 1, "B"
	}
	units := [...]string{"KiB", "MiB", "GiB", "TiB"}
	div := float64(1024)
	idx := 0
	for idx < len(units)-1 && float64(n) >= div*1024 {
		div *= 1024
		idx++
	}
	return div, units[idx]
}

func formatDownloadPair(done, total int64) string {
	if done < 0 {
		done = 0
	}
	if total <= 0 {
		return formatDownloadBytes(done)
	}
	if total < 1024 {
		return fmt.Sprintf("%d/%d B", done, total)
	}
	div, unit := downloadByteUnit(total)
	return fmt.Sprintf("%.1f/%.1f %s", float64(done)/div, float64(total)/div, unit)
}

func formatDownloadRate(bytes int64, elapsed time.Duration) string {
	if bytes <= 0 || elapsed <= 0 {
		return "0 B/s"
	}
	rate := int64(float64(bytes) / elapsed.Seconds())
	return formatDownloadBytes(rate) + "/s"
}

func formatDownloadElapsed(elapsed time.Duration) string {
	if elapsed < 0 {
		elapsed = 0
	}
	secs := int64(elapsed / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
}
