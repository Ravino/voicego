//go:build alsa_real

// Package alsa backend selected by the alsa_real build tag. Requires
// libasound2-dev (pkg-config --exists alsa).
//
// CGO justification: ALSA is the kernel-level Linux audio API; libasound
// is the only stable userspace gateway. No pure-Go reimplementation
// exists and one would have to wrap the same kernel ioctls. See
// PHASE2_AUDIO_NOTES.md §3.1.
//
// This backend is the deliberately SIMPLE "ordinary Linux app" path: it
// writes to the configured ALSA device (default "default", a plug-
// equivalent on normal setups) and lets the ALSA stack (plug/dmix/
// PulseAudio/JACK/PipeWire plugins) do SRC, channel conversion, poll and
// drain. It does NOT open a raw hardware device and reimplement those —
// that was the source of the chipmunk / alignment / poll-EINTR / drain
// over-wait / POLLOUT-not-detected cascade. Concretely:
//   - device opened AS-GIVEN (no forced "plug:" wrap), with a single
//     verify-and-retry-with-plug fallback if a raw device snaps geometry;
//   - blocking-readiness via snd_pcm_wait (the ALSA-aware wrapper), NOT a
//     hand-rolled poll + snd_pcm_poll_descriptors_revents;
//   - drain via snd_pcm_drain (bounded), NOT a byte-counted snd_pcm_delay
//     residual wait.
package alsa

// #cgo pkg-config: alsa
// #include <alsa/asoundlib.h>
// #include <errno.h>
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"voicego/internal/sink"
)

// Ensure realBackend satisfies pcmHandle (compile-time check).
var _ pcmHandle = (*realBackend)(nil)

// waitTimeoutMS bounds a single snd_pcm_wait call (ms). It is SHORT so the
// writer returns promptly to re-check the cancel signal and ctx/Close; a
// missed wakeup costs at most this much latency. snd_pcm_wait internally
// does poll + snd_pcm_poll_descriptors_revents correctly for plugin PCM
// chains, so we no longer hand-roll that.
const waitTimeoutMS = 100

// realBackend is the libasound-backed pcmHandle. All snd_pcm_* calls
// happen here; the writer goroutine in writer.go is the sole caller of
// the per-handle methods. The cancel signal is a buffered channel that
// signalCancel pokes from another goroutine; waitWritable consumes it on
// each ≤waitTimeoutMS loop iteration and drain selects on it.
type realBackend struct {
	pcm    *C.snd_pcm_t
	ach    sink.AchievedParams
	logger *slog.Logger

	// cancelCh is poked (non-blocking send, cap 1) by signalCancel and
	// consumed by waitWritable / drain. It carries no value beyond "cancel
	// was requested"; coalescing multiple signals into one is fine because
	// the consumer reacts the same way to any pending cancel.
	cancelCh chan struct{}

	closeOnce sync.Once
	// underruns counts write-path -EPIPE xruns (writeFrames and
	// waitWritable, plus EPIPE reported via avail). -ESTRPIPE is a device
	// suspend/resume event, not a buffer underrun, and a drain-tail EPIPE
	// is not counted (the utterance finished playing); neither is added
	// here. Atomic: read by Diagnostics from another goroutine.
	underruns atomic.Uint64
}

// defaultOpenBackend opens a libasound PCM handle on the configured device
// AS-GIVEN (no forced "plug:" wrap). It requests the engine's native
// geometry (22050/1/S16_LE) and verifies the device actually accepted it;
// if a raw device snapped to e.g. 48000/2, it closes and retries ONCE with
// a "plug:" prefix so alsa-lib converts under the hood. This single
// fallback keeps correctness on systems where "default" is raw, without
// forcing plug everywhere.
//
// Restart hardening (Fix #2): if snd_pcm_open returns -EBUSY or -EBADFD —
// the kernel-side "device still being released by previous instance"
// errors — we retry with bounded backoff (openRetryBackoffs). After the
// last attempt fails we surface a LOUD ErrOpenFailed wrapping the
// underlying C error string; we MUST NOT silently return a degraded
// handle, because the dispatcher's sink cache would accept it and the
// session would go silent.
func defaultOpenBackend(ctx context.Context, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (pcmHandle, error) {
	_ = ctx

	handle, ach, usedPlug, err := openWithRetry(cfg.Device, cfg, pcm, logger)
	if err != nil {
		return nil, err
	}

	logger.Info("alsa backend opened",
		"device", cfg.Device,
		"used_plug_fallback", usedPlug,
		"requested_rate", pcm.SampleRate,
		"requested_channels", pcm.Channels,
		"achieved_rate", ach.SampleRate,
		"achieved_channels", ach.Channels,
		"period_frames", ach.PeriodFrames,
		"buffer_frames", ach.BufferFrames,
		"backend_resample", ach.BackendResample,
	)

	if rc := C.snd_pcm_prepare(handle); rc < 0 {
		C.snd_pcm_close(handle)
		return nil, fmt.Errorf("snd_pcm_prepare: %s", C.GoString(C.snd_strerror(rc)))
	}

	return &realBackend{
		pcm:      handle,
		ach:      ach,
		logger:   logger,
		cancelCh: make(chan struct{}, 1),
	}, nil
}

// openRetryBackoffs is the bounded backoff schedule for snd_pcm_open
// EBUSY/EBADFD retries (Fix #2). 100/250/500 ms between attempts — at
// most ~850 ms of total wait before we give up and surface a loud error.
// Sized to cover the kernel-side ALSA release window (snd-aloop /dmix
// can take a fraction of a second to release a substream after a
// previous instance closed dirty); 4 attempts is enough to ride out
// that transient without making cold-start latency painful in the
// happy path (first attempt succeeds → zero added latency).
var openRetryBackoffs = []time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
}

// openWithRetry wraps openVerified with retry-on-EBUSY/-EBADFD per Fix #2.
// EBUSY means the device is currently held (often by a snd-aloop
// substream the previous voicegod instance left in a partial state on
// dirty close); EBADFD means the kernel-side substream is in a
// transitional state that clears once release completes. Both flavours
// resolve within a few hundred ms on the owner's stack; the backoff lets
// us ride out that window without false-failing the sink open.
//
// On exhaustion we wrap ErrOpenFailed with the LAST attempt's underlying
// error so the caller (and operator logs) can see the actual libasound
// errno. We never return a usable-looking handle on persistent failure —
// the alternative (silent degraded mode) is exactly the symptom we are
// fixing.
func openWithRetry(device string, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (*C.snd_pcm_t, sink.AchievedParams, bool, error) {
	var (
		handle   *C.snd_pcm_t
		ach      sink.AchievedParams
		usedPlug bool
		lastErr  error
	)
	for attempt := 0; ; attempt++ {
		handle, ach, usedPlug, lastErr = openVerified(device, cfg, pcm)
		if lastErr == nil {
			if attempt > 0 {
				logger.Info("alsa: snd_pcm_open succeeded after retry",
					"device", device, "attempt", attempt+1)
			}
			return handle, ach, usedPlug, nil
		}
		if !isRetryableOpenError(lastErr) || attempt >= len(openRetryBackoffs) {
			break
		}
		backoff := openRetryBackoffs[attempt]
		logger.Warn("alsa: snd_pcm_open transient failure; retrying",
			"device", device, "attempt", attempt+1, "backoff", backoff, "err", lastErr)
		time.Sleep(backoff)
	}
	// Loud failure: wrap ErrOpenFailed with the underlying C error string
	// so the operator sees the actual errno path (-EBUSY vs -EBADFD vs
	// other). NEVER return a degraded handle.
	logger.Error("alsa: snd_pcm_open failed after retries",
		"device", device, "attempts", len(openRetryBackoffs)+1, "err", lastErr)
	return nil, sink.AchievedParams{}, false, fmt.Errorf("%w: snd_pcm_open exhausted retries: %w", ErrOpenFailed, lastErr)
}

// isRetryableOpenError reports whether a snd_pcm_open failure is one of
// the kernel-side transient classes (EBUSY = device currently held;
// EBADFD = substream in transitional state). We string-match against the
// libasound error message because openVerified surfaces the C error via
// fmt.Errorf("snd_pcm_open(%s): %s", ...) and the underlying snd_strerror
// for these errnos is stable (-16 / -77). String-matching is fragile in
// general but the snd_strerror outputs for these specific errnos are part
// of the libasound public surface and have been stable for decades.
func isRetryableOpenError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// snd_strerror(-EBUSY)  → "Device or resource busy"
	// snd_strerror(-EBADFD) → "File descriptor in bad state"
	// errno(3) on Linux returns the same strings via strerror(3).
	return strings.Contains(msg, "Device or resource busy") ||
		strings.Contains(msg, "File descriptor in bad state")
}

// openVerified opens device, negotiates hw params, and verifies the device
// accepted the requested rate/channels exactly. On a geometry mismatch it
// closes the handle and retries ONCE with a "plug:" prefix (unless the
// device already names plug). It returns the open handle, the achieved
// geometry, whether the plug fallback was used, or an error.
func openVerified(device string, cfg extraConfig, pcm sink.PCMFormat) (*C.snd_pcm_t, sink.AchievedParams, bool, error) {
	handle, ach, ok, err := tryOpen(device, cfg, pcm)
	if err != nil {
		return nil, sink.AchievedParams{}, false, err
	}
	if ok {
		return handle, ach, false, nil
	}

	// The device snapped geometry. If it is already a plug device we cannot
	// do better — surface the mismatch rather than layer another workaround.
	if strings.HasPrefix(device, "plug:") {
		C.snd_pcm_close(handle)
		return nil, sink.AchievedParams{}, false, fmt.Errorf(
			"%w: plug device %q snapped geometry to rate=%d channels=%d (requested %d/%d)",
			ErrOpenFailed, device, ach.SampleRate, ach.Channels, pcm.SampleRate, pcm.Channels)
	}

	// Close the raw handle and retry once with an explicit plug wrap so
	// alsa-lib converts 22050/1 → whatever the hardware demands.
	C.snd_pcm_close(handle)
	plugDevice := "plug:" + device
	handle, ach, ok, err = tryOpen(plugDevice, cfg, pcm)
	if err != nil {
		return nil, sink.AchievedParams{}, false, err
	}
	if !ok {
		C.snd_pcm_close(handle)
		return nil, sink.AchievedParams{}, false, fmt.Errorf(
			"%w: %q snapped geometry to rate=%d channels=%d (requested %d/%d) even via plug",
			ErrOpenFailed, plugDevice, ach.SampleRate, ach.Channels, pcm.SampleRate, pcm.Channels)
	}
	return handle, ach, true, nil
}

// tryOpen opens device and runs the hw-params sequence once. It returns the
// open handle, the achieved geometry, and whether the device accepted the
// requested rate/channels exactly (geometryOK). On any libasound error it
// closes the handle (if opened) and returns the error. Note: even when
// geometryOK is false the handle is returned OPEN so the caller can decide
// to retry-with-plug or surface the mismatch (the caller always closes it).
func tryOpen(device string, cfg extraConfig, pcm sink.PCMFormat) (h *C.snd_pcm_t, ach sink.AchievedParams, geometryOK bool, err error) {
	cDevice := C.CString(device)
	defer C.free(unsafe.Pointer(cDevice))

	var handle *C.snd_pcm_t
	if rc := C.snd_pcm_open(&handle, cDevice, C.SND_PCM_STREAM_PLAYBACK, C.SND_PCM_NONBLOCK); rc < 0 {
		return nil, sink.AchievedParams{}, false, fmt.Errorf("snd_pcm_open(%s): %s", device, C.GoString(C.snd_strerror(rc)))
	}

	ach, geometryOK, err = configureHW(handle, cfg, pcm)
	if err != nil {
		C.snd_pcm_close(handle)
		return nil, sink.AchievedParams{}, false, err
	}
	return handle, ach, geometryOK, nil
}

// configureHW runs the hw-params open sequence and verifies the achieved
// rate/channels via snd_pcm_hw_params_get_rate / get_channels. It requests
// the engine's native rate (22050) and channels (1) with set_rate_near /
// set_channels_near and S16_LE; geometryOK reports whether the device
// honoured the request exactly. The returned AchievedParams reports what we
// actually write (the verified geometry), so the writer's
// bytesPerFrame(Channels) keeps mono → bpf=2 and mono chunks align.
func configureHW(handle *C.snd_pcm_t, cfg extraConfig, pcm sink.PCMFormat) (sink.AchievedParams, bool, error) {
	var hw *C.snd_pcm_hw_params_t
	if rc := C.snd_pcm_hw_params_malloc(&hw); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("snd_pcm_hw_params_malloc: %s", C.GoString(C.snd_strerror(rc)))
	}
	defer C.snd_pcm_hw_params_free(hw)

	if rc := C.snd_pcm_hw_params_any(handle, hw); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("snd_pcm_hw_params_any: %s", C.GoString(C.snd_strerror(rc)))
	}
	if rc := C.snd_pcm_hw_params_set_access(handle, hw, C.SND_PCM_ACCESS_RW_INTERLEAVED); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("set_access: %s", C.GoString(C.snd_strerror(rc)))
	}
	if rc := C.snd_pcm_hw_params_set_format(handle, hw, C.SND_PCM_FORMAT_S16_LE); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("set_format: %s", C.GoString(C.snd_strerror(rc)))
	}
	rate := C.uint(pcm.SampleRate)
	if rc := C.snd_pcm_hw_params_set_rate_near(handle, hw, &rate, nil); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("set_rate_near: %s", C.GoString(C.snd_strerror(rc)))
	}
	channels := C.uint(pcm.Channels)
	if rc := C.snd_pcm_hw_params_set_channels_near(handle, hw, &channels); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("set_channels_near: %s", C.GoString(C.snd_strerror(rc)))
	}

	periodFrames := C.snd_pcm_uframes_t(int(rate) * cfg.PeriodUS / 1_000_000)
	if periodFrames == 0 {
		periodFrames = 1
	}
	if rc := C.snd_pcm_hw_params_set_period_size_near(handle, hw, &periodFrames, nil); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("set_period_size_near: %s", C.GoString(C.snd_strerror(rc)))
	}
	bufferFrames := C.snd_pcm_uframes_t(int(rate) * cfg.BufferUS / 1_000_000)
	if bufferFrames < periodFrames {
		bufferFrames = periodFrames
	}
	if rc := C.snd_pcm_hw_params_set_buffer_size_near(handle, hw, &bufferFrames); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("set_buffer_size_near: %s", C.GoString(C.snd_strerror(rc)))
	}
	if rc := C.snd_pcm_hw_params(handle, hw); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("snd_pcm_hw_params: %s", C.GoString(C.snd_strerror(rc)))
	}

	// Verify the device actually got what we requested. Read back the
	// committed rate/channels — set_*_near may have snapped a raw device.
	var gotRate C.uint
	if rc := C.snd_pcm_hw_params_get_rate(hw, &gotRate, nil); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("get_rate: %s", C.GoString(C.snd_strerror(rc)))
	}
	var gotChannels C.uint
	if rc := C.snd_pcm_hw_params_get_channels(hw, &gotChannels); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("get_channels: %s", C.GoString(C.snd_strerror(rc)))
	}
	geometryOK := int(gotRate) == pcm.SampleRate && int(gotChannels) == pcm.Channels

	var pSize, bSize C.snd_pcm_uframes_t
	if rc := C.snd_pcm_hw_params_get_period_size(hw, &pSize, nil); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("get_period_size: %s", C.GoString(C.snd_strerror(rc)))
	}
	if rc := C.snd_pcm_hw_params_get_buffer_size(hw, &bSize); rc < 0 {
		return sink.AchievedParams{}, false, fmt.Errorf("get_buffer_size: %s", C.GoString(C.snd_strerror(rc)))
	}

	ach := sink.AchievedParams{
		PeriodFrames: int(pSize),
		BufferFrames: int(bSize),
		SampleRate:   int(gotRate),
		Channels:     int(gotChannels),
		// We always write the verified engine geometry; when geometryOK the
		// achieved equals the engine's native rate. BackendResample reports
		// whether conversion happens beneath what we write — true whenever
		// the device's hardware rate differs from ours, which on the plug
		// chain is the normal case but cannot be observed at the client API
		// (we only see the client-side geometry). Report false when the
		// client geometry matches the request (the writer needs no SRC); the
		// ALSA stack handles any hardware conversion transparently.
		BackendResample: !geometryOK,
	}
	return ach, geometryOK, nil
}

func (b *realBackend) writeFrames(data []byte, nFrames int) (int, error) {
	if len(data) == 0 || nFrames == 0 {
		return 0, nil
	}
	rc := C.snd_pcm_writei(b.pcm, unsafe.Pointer(&data[0]), C.snd_pcm_uframes_t(nFrames))
	if rc >= 0 {
		if rc == 0 {
			// Writing >0 frames must make progress; a zero return with a
			// positive request would make the writer's loop spin at 100% CPU.
			// Treat it like EAGAIN so the writer waits for writability.
			return 0, errAgain
		}
		return int(rc), nil
	}
	switch -int(rc) {
	case int(syscall.EAGAIN):
		return 0, errAgain
	case int(syscall.EPIPE):
		b.underruns.Add(1)
		return 0, errStubLikeEPIPE // routed through recover()
	case int(syscall.ESTRPIPE):
		return 0, errStubLikeESTRPIPE
	case int(syscall.EBADFD):
		return 0, errStubLikeEBADFD
	case int(syscall.ENODEV):
		return 0, errStubLikeENODEV
	default:
		return 0, fmt.Errorf("snd_pcm_writei: %s", C.GoString(C.snd_strerror(C.int(rc))))
	}
}

// waitWritable blocks (snd_pcm_wait, 100 ms timeout) until the PCM can
// accept at least one period OR cancellation is signalled.
//
// snd_pcm_wait is the ALSA-aware readiness wrapper: it internally polls the
// PCM's descriptors and feeds them through snd_pcm_poll_descriptors_revents,
// which is mandatory for plugin (plug/dmix/…) PCM chains and is precisely
// what the old hand-rolled poll helper had to reimplement. Return decoding:
//
//	1   → ready (writable): return (true, nil).
//	0   → timeout (no data ready within 100 ms): re-check cancel, re-wait.
//	-EINTR → Go SIGURG async-preemption interrupted the underlying poll:
//	         retry (the signal is spurious from our POV).
//	-EPIPE / -ESTRPIPE → XRUN/suspend pending: recover() and return writable
//	         so the writer attempts the next writei (which re-confirms state).
//	<0  (other) → real error: surface it.
//
// Cancellation: snd_pcm_wait cannot multiplex a Go channel, so the 100 ms
// timeout bounds responsiveness — after each wait (timeout OR ready) we
// consume any pending cancel signal and return (false, nil), so Close /
// ctx-cancel are observed within ~100 ms.
func (b *realBackend) waitWritable() (bool, error) {
	for {
		// Consume a pending cancel before blocking so a signal that arrived
		// between iterations wins immediately.
		if b.cancelObserved() {
			return false, nil
		}
		rc := C.snd_pcm_wait(b.pcm, C.int(waitTimeoutMS))
		switch {
		case rc == 1:
			return true, nil
		case rc == 0:
			// Timeout: re-check cancel and re-wait.
			if b.cancelObserved() {
				return false, nil
			}
			continue
		case -int(rc) == int(syscall.EINTR):
			// Go async-preemption (SIGURG) interrupted poll(); retry.
			continue
		case -int(rc) == int(syscall.EPIPE):
			b.underruns.Add(1)
			if rerr := b.recover(errStubLikeEPIPE); rerr != nil && !errors.Is(rerr, errRecovered) {
				return false, rerr
			}
			return true, nil
		case -int(rc) == int(syscall.ESTRPIPE):
			if rerr := b.recover(errStubLikeESTRPIPE); rerr != nil && !errors.Is(rerr, errRecovered) {
				return false, rerr
			}
			return true, nil
		default:
			return false, fmt.Errorf("snd_pcm_wait: %s", C.GoString(C.snd_strerror(rc)))
		}
	}
}

// cancelObserved consumes a pending cancel signal (non-blocking) and reports
// whether one was present.
func (b *realBackend) cancelObserved() bool {
	select {
	case <-b.cancelCh:
		return true
	default:
		return false
	}
}

func (b *realBackend) avail() (int, error) {
	n := C.snd_pcm_avail(b.pcm)
	if n < 0 {
		// Recover from XRUN reported via avail.
		if -int(n) == int(syscall.EPIPE) {
			b.underruns.Add(1)
		}
		if rerr := b.recover(classifyAvailErr(int(n))); rerr != nil && !errors.Is(rerr, errRecovered) {
			return 0, rerr
		}
		return 0, nil
	}
	return int(n), nil
}

// drain blocks until the backend buffer empties via snd_pcm_drain, bounded
// by deadline. snd_pcm_drain is the canonical ALSA primitive that drains the
// buffer; on the "default" device (a proper plug chain) it works correctly
// (unlike the old raw-aduplex path that made it lie).
//
// Thread affinity: EVERY libasound call MUST stay on the writer goroutine's
// pinned OS thread (alsa-lib's per-handle thread-affinity rule). We therefore
// never call snd_pcm_drain from a helper goroutine and never race it with
// snd_pcm_drop from another thread. The handle stays in NONBLOCK mode:
//
//  1. Check for a pending cancel (drop + context.Canceled if set).
//  2. Call snd_pcm_drain once. In NONBLOCK mode it starts the drain and
//     returns immediately (or returns EAGAIN if already draining); some
//     plugins (null/plug on simple paths) complete synchronously and leave
//     the PCM in SND_PCM_STATE_SETUP.
//  3. Poll snd_pcm_state() with short snd_pcm_wait() slices on THIS thread
//     until the PCM reaches SETUP, the deadline expires, or cancel arrives.
//     On deadline → snd_pcm_drop + errDrainTimeout; on cancel →
//     snd_pcm_drop + context.Canceled. Both calls run on the same pinned
//     thread as the drain, so the handle is never mutated concurrently.
//
// A drain-tail XRUN/EPIPE is recovered as end-of-drain and is NOT charged to
// the underrun counter (the utterance finished playing; only write-path
// underruns are real glitches).
func (b *realBackend) drain(deadline time.Duration) error {
	// A cancel that arrived before drain starts aborts immediately; drop the
	// buffered tail on this same (writer) thread.
	if b.cancelObserved() {
		_ = C.snd_pcm_drop(b.pcm)
		return context.Canceled
	}

	rc := C.snd_pcm_drain(b.pcm)
	if rc < 0 && -int(rc) != int(syscall.EAGAIN) {
		st := C.snd_pcm_state(b.pcm)
		if st == C.SND_PCM_STATE_SETUP ||
			st == C.SND_PCM_STATE_PREPARED ||
			st == C.SND_PCM_STATE_PAUSED {
			return nil
		}
		return fmt.Errorf("snd_pcm_drain: %s", C.GoString(C.snd_strerror(rc)))
	}

	end := time.Now().Add(deadline)
	for {
		st := C.snd_pcm_state(b.pcm)
		switch st {
		case C.SND_PCM_STATE_SETUP:
			return nil
		case C.SND_PCM_STATE_PREPARED, C.SND_PCM_STATE_PAUSED:
			// Nothing is playing; nothing left to drain.
			return nil
		case C.SND_PCM_STATE_DRAINING, C.SND_PCM_STATE_RUNNING:
			// Keep waiting below.
		default:
			// XRUN/SUSPENDED/DISCONNECTED/OPEN: drop best-effort and surface.
			_ = C.snd_pcm_drop(b.pcm)
			return fmt.Errorf("snd_pcm_drain: unexpected PCM state %s",
				C.GoString(C.snd_pcm_state_name(st)))
		}

		if b.cancelObserved() {
			_ = C.snd_pcm_drop(b.pcm)
			return context.Canceled
		}
		remaining := time.Until(end)
		if remaining <= 0 {
			_ = C.snd_pcm_drop(b.pcm)
			return errDrainTimeout
		}
		waitMS := int(remaining / time.Millisecond)
		if waitMS > waitTimeoutMS {
			waitMS = waitTimeoutMS
		}
		if waitMS < 1 {
			waitMS = 1
		}

		waitStart := time.Now()
		wrc := C.snd_pcm_wait(b.pcm, C.int(waitMS))
		if wrc < 0 {
			code := -int(wrc)
			if code == int(syscall.EINTR) {
				continue
			}
			st = C.snd_pcm_state(b.pcm)
			switch st {
			case C.SND_PCM_STATE_SETUP, C.SND_PCM_STATE_PREPARED, C.SND_PCM_STATE_PAUSED:
				return nil
			case C.SND_PCM_STATE_DRAINING, C.SND_PCM_STATE_RUNNING:
				// Wait returned an error while the PCM is still draining.
				// Sleep out this slice instead of spinning; the deadline
				// still bounds the wait.
				time.Sleep(time.Duration(waitMS) * time.Millisecond)
				continue
			case C.SND_PCM_STATE_XRUN:
				// Drain-tail XRUN: recover and treat as drained. Do not
				// increment b.underruns (not a write-path underrun).
				if rerr := b.recover(errStubLikeEPIPE); rerr != nil && !errors.Is(rerr, errRecovered) {
					return rerr
				}
				return nil
			}
			if code == int(syscall.EPIPE) || code == int(syscall.ESTRPIPE) {
				want := errStubLikeEPIPE
				if code == int(syscall.ESTRPIPE) {
					want = errStubLikeESTRPIPE
				}
				if rerr := b.recover(want); rerr != nil && !errors.Is(rerr, errRecovered) {
					return rerr
				}
				return nil
			}
			_ = C.snd_pcm_drop(b.pcm)
			return fmt.Errorf("snd_pcm_drain wait: %s", C.GoString(C.snd_strerror(wrc)))
		}
		// wrc >= 0 (ready or timeout): re-read state at the loop top. Some
		// plugin PCMs report writable-ready while still DRAINING; pace those
		// immediate returns so the state poll cannot spin at 100% CPU.
		if wrc > 0 && time.Since(waitStart) < time.Millisecond {
			time.Sleep(time.Millisecond)
		}
	}
}

func (b *realBackend) prepare() error {
	if rc := C.snd_pcm_prepare(b.pcm); rc < 0 {
		return fmt.Errorf("snd_pcm_prepare: %s", C.GoString(C.snd_strerror(rc)))
	}
	return nil
}

// pause implements pcmHandle.pause via snd_pcm_pause(pcm, 1). On drivers that
// do not support hardware pause this returns a negative libasound error; the
// writer then uses its snd_pcm_drop fallback. No underrun is counted.
func (b *realBackend) pause() error {
	if rc := C.snd_pcm_pause(b.pcm, 1); rc < 0 {
		return fmt.Errorf("snd_pcm_pause(1): %s", C.GoString(C.snd_strerror(rc)))
	}
	return nil
}

// resume implements pcmHandle.resume via snd_pcm_pause(pcm, 0), preserving
// the paused buffer position. On error the writer drops/re-arms.
func (b *realBackend) resume() error {
	if rc := C.snd_pcm_pause(b.pcm, 0); rc < 0 {
		return fmt.Errorf("snd_pcm_pause(0): %s", C.GoString(C.snd_strerror(rc)))
	}
	return nil
}

// drop implements pcmHandle.drop — snd_pcm_drop discards any
// hardware-buffered PCM and leaves the PCM in SND_PCM_STATE_SETUP.
// Used by the writer's serveCancel path (BUG 1 fix). Best-effort:
// a non-zero return from snd_pcm_drop on an idle/setup PCM is not an
// error from the caller's perspective — the cancel-teardown order
// continues regardless. We surface a snd_strerror to the caller so
// the writer can log, but the writer treats it as advisory.
func (b *realBackend) drop() error {
	if rc := C.snd_pcm_drop(b.pcm); rc < 0 {
		return fmt.Errorf("snd_pcm_drop: %s", C.GoString(C.snd_strerror(rc)))
	}
	return nil
}

// state maps snd_pcm_state(handle) onto the writer's backend-agnostic
// pcmState. snd_pcm_drain leaves the PCM in SND_PCM_STATE_SETUP; an XRUN
// leaves SND_PCM_STATE_XRUN; a fresh handle is SND_PCM_STATE_OPEN. All
// three reject snd_pcm_writei until snd_pcm_prepare is called, so they map
// to pcmStateSetupLike. PREPARED and RUNNING are directly writable and map
// to pcmStateWritable. Any other state (DRAINING/PAUSED/SUSPENDED/
// DISCONNECTED) is conservatively treated as writable-as-is: the writer's
// existing writei + recover() path handles those, and re-preparing a
// DRAINING/RUNNING PCM out from under in-flight playback would be wrong.
func (b *realBackend) state() pcmState {
	switch C.snd_pcm_state(b.pcm) {
	case C.SND_PCM_STATE_SETUP, C.SND_PCM_STATE_XRUN, C.SND_PCM_STATE_OPEN:
		return pcmStateSetupLike
	default:
		return pcmStateWritable
	}
}

// recover implements the snd_pcm_recover wrapper for the XRUN/suspend paths.
func (b *realBackend) recover(writeErr error) error {
	switch {
	case errors.Is(writeErr, errStubLikeEPIPE):
		if rc := C.snd_pcm_recover(b.pcm, -C.int(syscall.EPIPE), 1); rc < 0 {
			return fmt.Errorf("%w: snd_pcm_recover(EPIPE): %s", ErrUnderrun, C.GoString(C.snd_strerror(rc)))
		}
		return errRecovered
	case errors.Is(writeErr, errStubLikeESTRPIPE):
		if rc := C.snd_pcm_recover(b.pcm, -C.int(syscall.ESTRPIPE), 1); rc < 0 {
			return fmt.Errorf("alsa: snd_pcm_recover(ESTRPIPE): %s", C.GoString(C.snd_strerror(rc)))
		}
		return errRecovered
	case errors.Is(writeErr, errStubLikeEBADFD):
		// Owner's stack (dmix → snd-aloop → alsa_in → jackd) can
		// transiently put the PCM into a state that returns -EBADFD
		// from snd_pcm_writei but clears with a fresh snd_pcm_prepare.
		// Mirror the EPIPE/ESTRPIPE recovery pattern above: re-arm,
		// signal errRecovered so the writer retries the writei. Fall
		// back to ErrBadState only if prepare also fails — handle is
		// genuinely fatally bad, not just stuck-by-stack-quirk.
		if rc := C.snd_pcm_prepare(b.pcm); rc < 0 {
			return ErrBadState
		}
		return errRecovered
	case errors.Is(writeErr, errStubLikeENODEV):
		return ErrDeviceGone
	default:
		return fmt.Errorf("alsa: unrecognised backend error: %w", writeErr)
	}
}

// signalCancel pokes the cancel channel (non-blocking, coalesced). Called
// from a goroutine OTHER than the writer (Sink.Write/Drain on ctx cancel,
// Sink.Close). The writer consumes it on its next waitWritable iteration
// (≤100 ms) or drain's select reacts immediately.
func (b *realBackend) signalCancel() {
	select {
	case b.cancelCh <- struct{}{}:
	default:
	}
}

// clearCancel non-blockingly drains any pending cancel signal. See the
// pcmHandle interface docstring for the S6 wedge it prevents.
func (b *realBackend) clearCancel() {
	select {
	case <-b.cancelCh:
	default:
	}
}

// close releases the libasound handle. BEFORE snd_pcm_close, we run
// snd_pcm_drain to flush any frames still sitting in the snd-aloop (or
// dmix/plug) ring buffer. Without that drain, snd_pcm_close on a dirty
// PCM leaves the downstream kernel substream in a partial state; across
// rapid voicegod restarts the un-flushed state accumulates until the
// snd-aloop cable cannot be reopened cleanly (the silent-voicegod symptom
// after several restarts).
//
// The drain is BOUNDED so a wedged downstream device cannot block close
// forever. We use closeDrainTimeout (500 ms) — long enough for a normal
// 1-2 buffer-fulls to clock out (the negotiated buffer at 22050 Hz is on
// the order of 30-100 ms, plus snd-aloop's ring; 500 ms covers it with
// margin) but short enough that a restart isn't gated on a stuck cable.
// On drain error/timeout we log WARN and proceed to snd_pcm_close anyway:
// a stuck drain must NEVER make close fail, because that would leak the
// libasound handle and make the dirty-cable problem worse.
//
// Threading: this method MUST run on the same OS thread that opened the
// device (libasound's per-handle thread affinity rule). The writer
// goroutine's stop path enforces that; close() is reached only through
// runShutdown on the pinned thread (Fix #3). The defaultOpenBackend
// live_real_test path runs on the test goroutine; that path is not used
// by voicegod's hot path.
func (b *realBackend) close() error {
	var err error
	b.closeOnce.Do(func() {
		// Close is going to release the handle: discard any stale cancel
		// signal left by writer stop() so the bounded graceful drain below
		// actually runs instead of short-circuiting as cancelled.
		b.clearCancel()
		// Graceful drain BEFORE close. Reuse the existing drain primitive so
		// the timeout, the non-blocking state-machine poll, and the
		// snd_pcm_drop-on-deadline behaviour are identical to the per-utterance
		// drain path. Errors here are non-fatal: we log and proceed to close.
		if derr := b.drain(closeDrainTimeout); derr != nil {
			b.logger.Warn("alsa: snd_pcm_drain before close failed; proceeding to close",
				"err", derr)
		}
		if rc := C.snd_pcm_close(b.pcm); rc < 0 {
			err = fmt.Errorf("snd_pcm_close: %s", C.GoString(C.snd_strerror(rc)))
		}
	})
	return err
}

// closeDrainTimeout bounds the snd_pcm_drain we run before snd_pcm_close.
// Sized to comfortably cover one downstream ring (snd-aloop plus the
// negotiated PCM buffer at the engine's 22050 Hz / 30-100 ms scale) while
// staying short enough that a wedged downstream device cannot stall a
// voicegod restart for more than half a second.
const closeDrainTimeout = 500 * time.Millisecond

func (b *realBackend) achieved() sink.AchievedParams { return b.ach }

// underrunCount returns the cumulative write-path -EPIPE underrun count.
// Atomic load; safe from any goroutine.
func (b *realBackend) underrunCount() uint64 { return b.underruns.Load() }

// classifyAvailErr converts an snd_pcm_avail negative return into one of
// the stub-like sentinel errors so recover() dispatches uniformly.
func classifyAvailErr(rc int) error {
	switch -rc {
	case int(syscall.EPIPE):
		return errStubLikeEPIPE
	case int(syscall.ESTRPIPE):
		return errStubLikeESTRPIPE
	case int(syscall.EBADFD):
		return errStubLikeEBADFD
	case int(syscall.ENODEV):
		return errStubLikeENODEV
	}
	return fmt.Errorf("alsa: snd_pcm_avail: %s", C.GoString(C.snd_strerror(C.int(rc))))
}

// errStubLike* mirror the stub backend's sentinel-error shape so the
// writer's classify/recover plumbing is identical across backends.
var (
	errStubLikeEPIPE    = errors.New("alsa: -EPIPE underrun")
	errStubLikeESTRPIPE = errors.New("alsa: -ESTRPIPE suspended")
	errStubLikeEBADFD   = errors.New("alsa: -EBADFD bad state")
	errStubLikeENODEV   = errors.New("alsa: -ENODEV device gone")
)
