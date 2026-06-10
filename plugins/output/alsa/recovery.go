package alsa

import (
	"errors"
	"fmt"
)

// errRecovered is a non-sentinel marker the backend's recover() returns
// when XRUN recovery succeeded and the writer should retry the failed
// snd_pcm_writei call. It is intentionally unexported and matched by
// pointer-equality via errors.Is — the writer should not surface it
// outside the package.
var errRecovered = errors.New("alsa: recovered from XRUN (retry)")

// errAgain reports a backend-side -EAGAIN: no space available right now,
// caller should waitWritable and retry. Maps to the standard non-blocking
// I/O semantic; never surfaces outside the writer loop.
var errAgain = errors.New("alsa: temporary unavailable (EAGAIN)")

// errDrainTimeout reports that snd_pcm_drain did not empty the buffer
// within the writer-computed deadline (utteranceDur*2 + 2s). The backend
// drops the buffer best-effort before returning this. It surfaces from
// Sink.Drain so a stuck device cannot wedge the session forever.
var errDrainTimeout = errors.New("alsa: snd_pcm_drain timed out")

// classifyWriteResult inspects an error returned from a stub or libasound
// snd_pcm_writei and returns one of:
//   - nil          → frames accepted, caller advances
//   - errAgain     → backend full, waitWritable then retry
//   - errRecovered → XRUN recovered (callers retry the writei)
//   - other err    → fatal: surface to Sink.Write caller
//
// The recover() method on pcmHandle does the EPIPE/ESTRPIPE handling
// internally; this function only filters the return value so the
// writer goroutine has one switch statement.
func classifyWriteResult(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errAgain):
		return errAgain
	case errors.Is(err, errRecovered):
		return errRecovered
	case errors.Is(err, ErrSinkClosed):
		return err
	default:
		return fmt.Errorf("alsa: writei: %w", err)
	}
}
