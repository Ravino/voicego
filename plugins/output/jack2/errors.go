package jack2

import "errors"

// Sentinel errors returned by the JACK sink. Callers MUST use errors.Is
// for matching; values may be wrapped via fmt.Errorf("...: %w", ...).
var (
	// ErrFormatMismatch is returned by Plugin.Open when the requested
	// PCMFormat.SampleFormat is not S16LE — espeak (the only Phase 2
	// engine) emits S16LE mono and this sink fans it to stereo float32.
	ErrFormatMismatch = errors.New("jack2: sample format not supported")

	// ErrClientOpenFailed wraps a jack_client_open failure (server not
	// reachable, name conflict, etc.).
	ErrClientOpenFailed = errors.New("jack2: jack_client_open failed")

	// ErrPortRegisterFailed wraps a jack_port_register failure.
	ErrPortRegisterFailed = errors.New("jack2: jack_port_register failed")

	// ErrSRCInitFailed wraps a libsamplerate src_new failure.
	ErrSRCInitFailed = errors.New("jack2: libsamplerate src_new failed")

	// ErrSRCProcessFailed wraps a libsamplerate src_process failure.
	ErrSRCProcessFailed = errors.New("jack2: libsamplerate src_process failed")

	// ErrActivateFailed wraps a jack_activate failure.
	ErrActivateFailed = errors.New("jack2: jack_activate failed")

	// ErrRingbufferAllocFailed wraps a jack_ringbuffer_create failure.
	ErrRingbufferAllocFailed = errors.New("jack2: jack_ringbuffer_create failed")

	// ErrWriterPanic reports a panic contained inside the writer goroutine.
	// The client state is unknown afterwards, so callers should reopen.
	ErrWriterPanic = errors.New("jack2: writer panicked")

	// ErrSinkClosed is returned by Write/Drain after Close has been called.
	ErrSinkClosed = errors.New("jack2: sink closed")

	// ErrDrainTimeout is returned (wrapped) by Drain when the RT thread has
	// not consumed all enqueued audio within the bounded playout deadline.
	// This guards against a stalled / dead RT thread hanging Drain for the
	// full utterance duration (the 23-80 s outliers in JACK_RT_BUG.md):
	// instead of spinning unbounded we give up at expected-playout-time +
	// margin and surface a wrapped timeout so the triple worker can emit
	// SSIP ERR rather than blocking the session.
	ErrDrainTimeout = errors.New("jack2: drain timed out waiting for RT playout")

	// ErrOpenFailed wraps any other backend-level open failure. See
	// DESIGN_PHASE2.md §4 for the open sequence.
	ErrOpenFailed = errors.New("jack2: open failed")

	// ErrDeviceLost is returned (wrapped) by Write/Drain/Cancel when the
	// JACK server has shut down or the device was reset (sample-rate change)
	// out from under the open handle. The handle is unusable and the owner
	// must close it and open a fresh instance (supervision contract §3.2).
	ErrDeviceLost = errors.New("jack2: device lost")
)
