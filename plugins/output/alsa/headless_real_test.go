//go:build alsa_real

package alsa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"voicego/internal/engine"
	"voicego/internal/sink"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

// Headless real-tag tests: every test here uses ALSA's software "null" PCM
// (or opens nothing at all). They never touch "default", hw:* or any live
// audio stack — the null plugin accepts writes immediately and drains
// synchronously, so it exercises the real libasound C shim and the
// libsamplerate front-stage deterministically in CI.

func realTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func nullFormat(rate, channels int) sink.PCMFormat {
	return sink.PCMFormat{
		SampleRate:   rate,
		Channels:     channels,
		SampleFormat: engine.FormatS16LE,
	}
}

func openNullBackend(t *testing.T, rate, channels int) *realBackend {
	t.Helper()
	h, err := defaultOpenBackend(t.Context(), extraConfig{
		Device:   "null",
		PeriodUS: 10000,
		BufferUS: 30000,
	}, nullFormat(rate, channels), realTestLogger())
	if err != nil {
		t.Fatalf("defaultOpenBackend(null, %d/%d): %v", rate, channels, err)
	}
	b, ok := h.(*realBackend)
	if !ok {
		_ = h.close()
		t.Fatalf("backend is %T, want *realBackend", h)
	}
	t.Cleanup(func() { _ = b.close() })
	return b
}

func realAPICfg(device string, rate, channels int) apisink.Config {
	return apisink.Config{
		Name:   "alsa",
		Format: types.PCMFormat{SampleRate: rate, Channels: channels, SampleFormat: types.FormatS16LE},
		Extra: map[string]any{
			"device":           device,
			"period_us":        10000,
			"buffer_us":        30000,
			"headroom_db":      0,
			"max_chunk_frames": 65536,
		},
	}
}

func realAPIChunk(nFrames, rate int) apisink.AudioChunk {
	return apisink.AudioChunk{
		PCM:    make([]byte, nFrames*2),
		Format: types.PCMFormat{SampleRate: rate, Channels: 1, SampleFormat: types.FormatS16LE},
	}
}

// TestRealPluginOpenValidationNoDevice exercises every Open-time validation
// error path. None of these reach snd_pcm_open, so they cannot touch a device.
func TestRealPluginOpenValidationNoDevice(t *testing.T) {
	p := NewPlugin(realTestLogger())

	validFmt := sink.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: engine.FormatS16LE}
	validCfg := sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": "null"}}

	cases := []struct {
		name    string
		cfg     sink.OutputConfig
		pcm     sink.PCMFormat
		wantErr error
	}{
		{"nil-extra", sink.OutputConfig{Name: "alsa"}, validFmt, ErrDeviceMissing},
		{"missing-device", sink.OutputConfig{Name: "alsa", Extra: map[string]any{}}, validFmt, ErrDeviceMissing},
		{"empty-device", sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": ""}}, validFmt, ErrDeviceMissing},
		{"f32le", validCfg, sink.PCMFormat{SampleRate: 22050, Channels: 1, SampleFormat: engine.FormatF32LE}, ErrFormatMismatch},
		{"zero-channels", validCfg, sink.PCMFormat{SampleRate: 22050, Channels: 0, SampleFormat: engine.FormatS16LE}, ErrFormatMismatch},
		{"three-channels", validCfg, sink.PCMFormat{SampleRate: 22050, Channels: 3, SampleFormat: engine.FormatS16LE}, ErrFormatMismatch},
		{"zero-rate", validCfg, sink.PCMFormat{SampleRate: 0, Channels: 1, SampleFormat: engine.FormatS16LE}, ErrFormatMismatch},
		{"negative-rate", validCfg, sink.PCMFormat{SampleRate: -1, Channels: 1, SampleFormat: engine.FormatS16LE}, ErrFormatMismatch},
		{"zero-period", sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": "null", "period_us": 0}}, validFmt, nil},
		{"negative-buffer", sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": "null", "buffer_us": -1}}, validFmt, nil},
		{"zero-max-chunk", sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": "null", "max_chunk_frames": 0}}, validFmt, nil},
		{"negative-headroom", sink.OutputConfig{Name: "alsa", Extra: map[string]any{"device": "null", "headroom_db": -1.0}}, validFmt, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := p.Open(t.Context(), tc.cfg, tc.pcm)
			if err == nil {
				t.Fatal("Open returned nil error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v does not wrap %v", err, tc.wantErr)
			}
		})
	}
}

// TestRealBackendOpenInvalidDeviceFailsLoud verifies a bad device name fails
// fast with ErrOpenFailed (no retry loop) rather than silently degrading.
func TestRealBackendOpenInvalidDeviceFailsLoud(t *testing.T) {
	start := time.Now()
	_, err := defaultOpenBackend(t.Context(), extraConfig{
		Device:   "voicego_nonexistent_pcm_device_xyz",
		PeriodUS: 10000,
		BufferUS: 30000,
	}, nullFormat(22050, 1), realTestLogger())
	if err == nil {
		t.Fatal("open of nonexistent device succeeded")
	}
	if !errors.Is(err, ErrOpenFailed) {
		t.Fatalf("err=%v does not wrap ErrOpenFailed", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("invalid-device open took %s; expected fast failure without retries", elapsed)
	}
	if !strings.Contains(err.Error(), "snd_pcm_open") {
		t.Fatalf("err=%v does not name snd_pcm_open", err)
	}
}

// TestRealBackendNullGeometryStateAndErrorMapping covers the real libasound
// handle at several requested geometries, its state/prepare/drop helpers, and
// the pure-Go error-classification paths.
func TestRealBackendNullGeometryStateAndErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		rate     int
		channels int
		bpf      int
	}{
		{22050, 1, 2},
		{16000, 1, 2},
		{48000, 1, 2},
		{48000, 2, 4},
	} {
		t.Run(fmt.Sprintf("%dx%d", tc.rate, tc.channels), func(t *testing.T) {
			b := openNullBackend(t, tc.rate, tc.channels)
			ach := b.achieved()
			if ach.SampleRate != tc.rate {
				t.Errorf("SampleRate=%d want %d", ach.SampleRate, tc.rate)
			}
			if ach.Channels != tc.channels {
				t.Errorf("Channels=%d want %d", ach.Channels, tc.channels)
			}
			if ach.PeriodFrames <= 0 || ach.BufferFrames < ach.PeriodFrames {
				t.Errorf("period=%d buffer=%d", ach.PeriodFrames, ach.BufferFrames)
			}
			if got := bytesPerFrame(ach.Channels); got != tc.bpf {
				t.Errorf("bytesPerFrame=%d want %d", got, tc.bpf)
			}
			if got := b.state(); got != pcmStateWritable {
				t.Errorf("state after open=%v want writable", got)
			}
			if got := b.underrunCount(); got != 0 {
				t.Errorf("underrunCount after open=%d want 0", got)
			}
			if n, err := b.avail(); err != nil || n < 0 {
				t.Errorf("avail=%d err=%v, want >=0/nil", n, err)
			}
			if n, err := b.writeFrames(nil, 0); n != 0 || err != nil {
				t.Errorf("writeFrames(nil,0)=(%d,%v), want (0,nil)", n, err)
			}
			if err := b.prepare(); err != nil {
				t.Errorf("prepare: %v", err)
			}
			if err := b.drop(); err != nil {
				t.Errorf("drop: %v", err)
			}
			if got := b.state(); got != pcmStateSetupLike {
				t.Errorf("state after drop=%v want setup-like", got)
			}
		})
	}

	// Error-classification mapping (pure Go; no device).
	if !errors.Is(classifyAvailErr(-int(syscall.EPIPE)), errStubLikeEPIPE) {
		t.Error("classifyAvailErr(EPIPE) did not map to errStubLikeEPIPE")
	}
	if !errors.Is(classifyAvailErr(-int(syscall.ESTRPIPE)), errStubLikeESTRPIPE) {
		t.Error("classifyAvailErr(ESTRPIPE) did not map to errStubLikeESTRPIPE")
	}
	if !errors.Is(classifyAvailErr(-int(syscall.EBADFD)), errStubLikeEBADFD) {
		t.Error("classifyAvailErr(EBADFD) did not map to errStubLikeEBADFD")
	}
	if !errors.Is(classifyAvailErr(-int(syscall.ENODEV)), errStubLikeENODEV) {
		t.Error("classifyAvailErr(ENODEV) did not map to errStubLikeENODEV")
	}
	if err := classifyAvailErr(-12345); err == nil {
		t.Error("classifyAvailErr(unknown) returned nil")
	}
	if !isRetryableOpenError(errors.New("snd_pcm_open: Device or resource busy")) {
		t.Error("EBUSY string not retryable")
	}
	if !isRetryableOpenError(errors.New("snd_pcm_open: File descriptor in bad state")) {
		t.Error("EBADFD string not retryable")
	}
	if isRetryableOpenError(errors.New("No such file or directory")) {
		t.Error("ENOENT string classified retryable")
	}
	if isRetryableOpenError(nil) {
		t.Error("nil error classified retryable")
	}

	b := openNullBackend(t, 22050, 1)
	if err := b.recover(errStubLikeENODEV); !errors.Is(err, ErrDeviceGone) {
		t.Errorf("recover(ENODEV)=%v want ErrDeviceGone", err)
	}
	if err := b.recover(errors.New("boom")); err == nil {
		t.Error("recover(unknown) returned nil")
	}
}

// TestRealWriterNullUtteranceLifecycle drives the full writer state machine
// against a real libasound null handle opened on the writer's pinned OS thread
// (the production bootstrap path): write/drain, reuse, per-utterance rate
// change, cancel, and a cancelled drain (abortStream).
func TestRealWriterNullUtteranceLifecycle(t *testing.T) {
	logger := realTestLogger()
	const devRate = 48000
	pcmFmt := nullFormat(devRate, 1)
	cfg := extraConfig{Device: "null", PeriodUS: 10000, BufferUS: 30000}

	openFn := func() (pcmHandle, error) {
		return defaultOpenBackend(context.Background(), cfg, pcmFmt, logger)
	}
	factory := func(ach sink.AchievedParams) (alsaResampler, error) {
		return newResampler(devRate, ach.SampleRate, ach.Channels, 65536)
	}
	mul, bypass := headroomScale(0)
	w := newWriter(openFn, factory, devRate, logger, mul, bypass)
	if _, err := w.start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = w.stop() }()

	submit := func(kind cmdKind, pcm []byte, rate int) error {
		t.Helper()
		cmd := &writeCmd{kind: kind, pcm: pcm, rate: rate, done: make(chan error, 1)}
		return w.submit(context.Background(), cmd)
	}
	writeAndDrain := func(rate, frames int) {
		t.Helper()
		if rate <= 0 {
			rate = devRate
		}
		if rate != w.armedRate {
			if err := submit(cmdKindSetRate, nil, rate); err != nil {
				t.Fatalf("SetRate(%d): %v", rate, err)
			}
		}
		if err := submit(cmdKindWrite, make([]byte, frames*2), 0); err != nil {
			t.Fatalf("Write(%d Hz, %d frames): %v", rate, frames, err)
		}
		if err := submit(cmdKindDrain, nil, 0); err != nil {
			t.Fatalf("Drain(%d Hz): %v", rate, err)
		}
		if w.streamArmed {
			t.Fatal("streamArmed=true after Drain")
		}
		if !w.needsPrepare {
			t.Fatal("needsPrepare=false after Drain")
		}
		rb, ok := w.handle.(*realBackend)
		if !ok {
			t.Fatalf("writer handle is %T", w.handle)
		}
		if got := rb.state(); got != pcmStateSetupLike {
			t.Fatalf("PCM state after Drain = %v, want setup-like", got)
		}
		if got := rb.underrunCount(); got != 0 {
			t.Fatalf("underrunCount after clean Drain = %d, want 0", got)
		}
	}

	// Initial utterance, same-rate reuse, then a per-utterance rate change.
	writeAndDrain(devRate, 4800)
	writeAndDrain(devRate, 2400)
	writeAndDrain(8000, 800)

	// Cancel discards the in-flight utterance and re-arms cleanly.
	if err := submit(cmdKindWrite, make([]byte, 1600*2), 0); err != nil {
		t.Fatalf("Write before Cancel: %v", err)
	}
	if err := submit(cmdKindCancel, nil, 0); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if w.streamArmed || !w.needsPrepare {
		t.Fatalf("after Cancel streamArmed=%v needsPrepare=%v, want false/true", w.streamArmed, w.needsPrepare)
	}
	if rb, ok := w.handle.(*realBackend); !ok || rb.underrunCount() != 0 {
		t.Fatal("Cancel charged a write-path underrun")
	}
	writeAndDrain(devRate, 1200)

	// A pending cancel makes serveDrain abort via abortStream (drop + reset),
	// and the next utterance still succeeds.
	if err := submit(cmdKindWrite, make([]byte, 2400*2), 0); err != nil {
		t.Fatalf("Write before cancelled Drain: %v", err)
	}
	w.handle.signalCancel()
	cmd := &writeCmd{kind: cmdKindDrain, done: make(chan error, 1)}
	if err := w.submit(context.Background(), cmd); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Drain err=%v, want context.Canceled", err)
	}
	if w.streamArmed {
		t.Fatal("streamArmed=true after cancelled Drain")
	}
	if !w.needsPrepare {
		t.Fatal("needsPrepare=false after cancelled Drain")
	}
	if rb, ok := w.handle.(*realBackend); !ok || rb.underrunCount() != 0 {
		t.Fatal("cancelled Drain charged a write-path underrun")
	}
	writeAndDrain(16000, 1600)

	// After stop, submits fail fast and stop is idempotent.
	if err := w.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := w.stop(); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	if err := submit(cmdKindWrite, make([]byte, 64), 0); !errors.Is(err, ErrSinkClosed) {
		t.Fatalf("Write after stop err=%v, want ErrSinkClosed", err)
	}
}

// TestRealAPIPluginNullLifecycleAndDiagnostics exercises APIPlugin end-to-end
// against the null PCM: lifecycle validation, replay/drain, per-chunk input
// rates at the edge rates, cancel, Diagnostics, and Close semantics.
func TestRealAPIPluginNullLifecycleAndDiagnostics(t *testing.T) {
	logger := realTestLogger()
	p := NewAPIPlugin(logger)

	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns before Open = %d, want 0", got)
	}
	if p.Info().Name != "alsa" {
		t.Fatalf("Info.Name=%q want alsa", p.Info().Name)
	}
	if err := p.Write(t.Context(), realAPIChunk(10, 48000)); err == nil {
		t.Fatal("Write before Open returned nil")
	}
	if err := p.Drain(t.Context()); err == nil {
		t.Fatal("Drain before Open returned nil")
	}
	if err := p.Cancel(t.Context()); err == nil {
		t.Fatal("Cancel before Open returned nil")
	}

	cfg := realAPICfg("null", 48000, 1)
	if err := p.Open(t.Context(), cfg); err != nil {
		t.Fatalf("Open(null): %v", err)
	}
	if !p.SupportsStreamConfigurable() {
		t.Fatal("SupportsStreamConfigurable=false want true")
	}
	ach := p.Info().Achieved
	if ach.SampleRate != 48000 || ach.Channels != 1 || ach.PeriodFrames <= 0 || ach.BufferFrames < ach.PeriodFrames {
		t.Fatalf("unexpected achieved %+v", ach)
	}

	// One clean utterance, then a second reuse.
	if err := p.Write(t.Context(), realAPIChunk(4800, 48000)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if err := p.Write(t.Context(), realAPIChunk(2400, 48000)); err != nil {
		t.Fatalf("reuse Write: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("reuse Drain: %v", err)
	}

	// Per-chunk input rates across the supported edge rates (the real
	// libsamplerate front-stage), all on the one open handle.
	for _, rate := range []int{8000, 16000, 22050, 48000} {
		frames := rate / 20 // 50 ms of audio at the input rate
		if err := p.Write(t.Context(), realAPIChunk(frames, rate)); err != nil {
			t.Fatalf("Write(%d Hz): %v", rate, err)
		}
		if err := p.Drain(t.Context()); err != nil {
			t.Fatalf("Drain(%d Hz): %v", rate, err)
		}
	}

	// Cancel mid-utterance, then reuse.
	if err := p.Write(t.Context(), realAPIChunk(2400, 48000)); err != nil {
		t.Fatalf("Write before Cancel: %v", err)
	}
	if err := p.Cancel(t.Context()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if err := p.Write(t.Context(), realAPIChunk(1200, 16000)); err != nil {
		t.Fatalf("Write after Cancel: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Fatalf("Drain after Cancel: %v", err)
	}

	// Diagnostics: clean null playback reports zero underruns; the accessor
	// reads the real backend's atomic counter and is race-safe concurrently.
	if got := p.Underruns(); got != 0 {
		t.Fatalf("Underruns after clean playback = %d, want 0", got)
	}
	s := p.sink
	if s == nil {
		t.Fatal("APIPlugin sink is nil while open")
	}
	rb, ok := s.w.handle.(*realBackend)
	if !ok {
		t.Fatalf("handle is %T, want *realBackend", s.w.handle)
	}
	rb.underruns.Add(9)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if r := p.Underruns(); r < 9 {
						t.Errorf("Underruns read %d, want >=9", r)
						return
					}
				}
			}
		}()
	}
	if err := p.Write(t.Context(), realAPIChunk(480, 48000)); err != nil {
		t.Errorf("concurrent Write: %v", err)
	}
	if err := p.Drain(t.Context()); err != nil {
		t.Errorf("concurrent Drain: %v", err)
	}
	close(stop)
	wg.Wait()
	if got := p.Underruns(); got != 9 {
		t.Fatalf("Underruns = %d, want 9", got)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := p.Underruns(); got != 9 {
		t.Fatalf("Underruns after Close = %d, want 9 (retained)", got)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := p.Write(t.Context(), realAPIChunk(10, 48000)); !errors.Is(err, ErrSinkClosed) {
		t.Fatalf("Write after Close err=%v want ErrSinkClosed", err)
	}
	if err := p.Drain(t.Context()); !errors.Is(err, ErrSinkClosed) {
		t.Fatalf("Drain after Close err=%v want ErrSinkClosed", err)
	}
	if err := p.Cancel(t.Context()); !errors.Is(err, ErrSinkClosed) {
		t.Fatalf("Cancel after Close err=%v want ErrSinkClosed", err)
	}
	if err := p.Open(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "Open after Close") {
		t.Fatalf("Open after Close err=%v want Open after Close", err)
	}
}
