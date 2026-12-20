// Package alsa binds voicego's sink contract to libasound (ALSA-lib).
//
// CGO justification: ALSA is the kernel-level Linux audio API. libasound
// is the only stable userspace gateway; no pure-Go reimplementation
// exists (and one would have to wrap the same kernel ioctls). See
// PHASE2_AUDIO_NOTES.md §3.1 and project CLAUDE.md.
//
// Build modes:
//
//   - Default build (no tags): the package links a small in-process
//     stub PCM device, so the wider voicego tree builds and tests on
//     hosts without libasound-dev. The stub is selected automatically
//     via Go build tags (see backend_stub.go vs backend_alsa.go).
//   - Real hardware (`-tags alsa_real`): the package binds to libasound
//     via cgo. Requires libasound2-dev (`pkg-config --exists alsa`).
//
// Phase 2A scope per DESIGN_PHASE2.md §3.
package alsa

import "errors"

// Sentinel errors returned by the ALSA sink. Callers MUST use errors.Is
// for matching; values may be wrapped via fmt.Errorf("...: %w", ...).
var (
	// ErrDeviceMissing is returned by Plugin.Open when the cfg.Extra
	// "device" key is absent or empty. The plugin refuses to guess a
	// device per DESIGN_PHASE2.md §3.7.
	ErrDeviceMissing = errors.New("alsa: device missing from OutputConfig.Extra")

	// ErrFormatMismatch is returned when a format is outside the contract:
	// Plugin.Open accepts only mono S16LE for the internal Phase 2 writer,
	// while the pkg/api/sink adapter accepts mono S16LE or F32LE and rejects
	// unknown encodings/channels/rates or a misaligned chunk on Write.
	ErrFormatMismatch = errors.New("alsa: sample format not supported")

	// ErrUnderrun reports a snd_pcm_writei -EPIPE that recovery could
	// not satisfy. Wrapped, never returned bare.
	ErrUnderrun = errors.New("alsa: pcm underrun (unrecoverable)")

	// ErrDeviceGone reports a -ENODEV (device disappeared, e.g. USB
	// unplug). Fatal to the Sink; dispatcher will reopen.
	ErrDeviceGone = errors.New("alsa: device gone (ENODEV)")

	// ErrBadState reports a -EBADFD (handle in wrong state). Fatal.
	ErrBadState = errors.New("alsa: pcm handle in bad state (EBADFD)")

	// ErrWriterPanic reports a panic contained inside the writer goroutine.
	// The handle state is unknown afterwards, so callers should reopen.
	ErrWriterPanic = errors.New("alsa: writer panicked")

	// ErrSinkClosed is returned by Write/Drain after Close has been
	// called.
	ErrSinkClosed = errors.New("alsa: sink closed")

	// ErrOpenFailed wraps a backend-level open failure. See DESIGN_PHASE2.md
	// §3.4 for the open sequence.
	ErrOpenFailed = errors.New("alsa: open failed")

	// ErrSRCInitFailed wraps a libsamplerate src_new / buffer-alloc failure in
	// the Variant C resample front-stage (src_real.go).
	ErrSRCInitFailed = errors.New("alsa: libsamplerate src_new failed")

	// ErrSRCProcessFailed wraps a libsamplerate src_process failure in the
	// Variant C resample front-stage.
	ErrSRCProcessFailed = errors.New("alsa: libsamplerate src_process failed")
)
