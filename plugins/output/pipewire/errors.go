package pipewire

import (
	"context"
	"errors"
	"fmt"

	apisink "voicego/pkg/api/sink"
)

// Sentinel errors returned by the PipeWire sink. Callers MUST use errors.Is
// for matching; values may be wrapped via fmt.Errorf("...: %w", ...).
var (
	// ErrFormatMismatch is returned by Open (and Write) when the requested
	// PCM format is not mono S16LE/F32LE with a positive rate, or when a
	// chunk violates the mono PCM contract.
	ErrFormatMismatch = errors.New("pipewire: sample format not supported")

	// ErrLibraryUnavailable wraps a dlopen/dlsym failure for
	// libpipewire-0.3.so.0 (or a missing required symbol). Probe and Open
	// wrap both this sentinel and pkg/api/sink.ErrUnavailable so callers can
	// match either. The default build's stub returns pkg/api/sink.ErrUnavailable
	// directly.
	ErrLibraryUnavailable = errors.New("pipewire: library unavailable")

	// ErrSRCInitFailed wraps a libsamplerate src_new failure.
	ErrSRCInitFailed = errors.New("pipewire: libsamplerate src_new failed")

	// ErrSRCProcessFailed wraps a libsamplerate src_process failure.
	ErrSRCProcessFailed = errors.New("pipewire: libsamplerate src_process failed")

	// ErrWriterPanic reports a panic contained inside the writer goroutine.
	// The client state is unknown afterwards, so callers should reopen.
	ErrWriterPanic = errors.New("pipewire: writer panicked")

	// ErrSinkClosed is returned by Write/Drain/Cancel/Pause/Resume after
	// Close has been called.
	ErrSinkClosed = errors.New("pipewire: sink closed")

	// ErrDrainTimeout is returned (wrapped) by Drain when the RT stream has
	// not consumed all enqueued audio within the bounded playout deadline.
	ErrDrainTimeout = errors.New("pipewire: drain timed out waiting for playout")

	// ErrOpenFailed wraps any backend-level open failure (context connect,
	// stream connect, library unavailable, open timeout).
	ErrOpenFailed = errors.New("pipewire: open failed")

	// ErrDeviceLost is returned (wrapped) by Write/Drain/Cancel when the
	// PipeWire stream/device was lost or its negotiated rate/format changed
	// out from under the open handle. The handle is unusable and the owner
	// must close it and open a fresh instance.
	ErrDeviceLost = errors.New("pipewire: device lost")
)

// errLibraryUnavailable builds an error matching both the package sentinel
// and the shared pkg/api/sink sentinel.
func errLibraryUnavailable(detail string) error {
	if detail == "" {
		return fmt.Errorf("%w: %w", ErrLibraryUnavailable, apisink.ErrUnavailable)
	}
	return fmt.Errorf("%w: %w: %s", ErrLibraryUnavailable, apisink.ErrUnavailable, detail)
}

// errUnavailable builds a Probe/Open error matching pkg/api/sink.ErrUnavailable.
func errUnavailable(detail string) error {
	if detail == "" {
		return fmt.Errorf("%w", apisink.ErrUnavailable)
	}
	return fmt.Errorf("%w: %s", apisink.ErrUnavailable, detail)
}

// errOpenUnavailable builds an Open failure that satisfies both the package
// ErrOpenFailed sentinel and the shared pkg/api/sink.ErrUnavailable sentinel
// (daemon unreachable, target not found, stream error, open timeout).
func errOpenUnavailable(detail string) error {
	if detail == "" {
		return fmt.Errorf("%w: %w", ErrOpenFailed, apisink.ErrUnavailable)
	}
	return fmt.Errorf("%w: %w: %s", ErrOpenFailed, apisink.ErrUnavailable, detail)
}

// errOpenLibraryUnavailable builds an Open failure matching ErrOpenFailed,
// ErrLibraryUnavailable and pkg/api/sink.ErrUnavailable.
func errOpenLibraryUnavailable(detail string) error {
	return fmt.Errorf("%w: %w", ErrOpenFailed, errLibraryUnavailable(detail))
}

// errOpenWait classifies an Open wait-loop cancellation. A deadline expiry is
// an unavailable backend (ADR-0011); a caller cancellation preserves
// context.Canceled while still wrapping ErrOpenFailed.
func errOpenWait(ctxErr error) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w: waiting for pipewire stream: %w",
			ErrOpenFailed, apisink.ErrUnavailable, ctxErr)
	}
	return fmt.Errorf("%w: waiting for pipewire stream: %w", ErrOpenFailed, ctxErr)
}

// openErrorFromRC maps the C voicego_pw_open return code plus its error buffer
// to the public error contract: rc=-1001 is library unavailable; all other
// failures (daemon connect, target, stream connect/error) are Open failures
// wrapping sink.ErrUnavailable per ADR-0011.
func openErrorFromRC(rc int, msg string) error {
	if rc == -1001 {
		return errOpenLibraryUnavailable(msg)
	}
	if msg == "" {
		msg = "pipewire open failed"
	}
	return errOpenUnavailable(msg)
}
