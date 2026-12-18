package dispatch

import (
	"errors"

	"voicego/internal/metrics"
)

// ErrEngineExcluded is returned by Router.EnsureReady (via the cmd/voicegod
// adapter that translates enginehost.ErrEngineExcluded) when a SPEAK targets
// an engine the supervisor EXCLUDED at boot or first spawn. It is classified
// for metrics and keeps the 502 wire mapping (only ErrEngineDead maps to 503).
var ErrEngineExcluded = errors.New("engine is excluded (failed handshake/validate)")

// classedError attaches a metrics.ErrorClass to an error emitted via
// EventSink.OnError without changing its message or wrapping semantics.
type classedError struct {
	class metrics.ErrorClass
	err   error
}

func (e *classedError) Error() string { return e.err.Error() }
func (e *classedError) Unwrap() error { return e.err }

// withErrorClass wraps err with class. Nil errors are returned unchanged.
func withErrorClass(err error, class metrics.ErrorClass) error {
	if err == nil {
		return nil
	}
	return &classedError{class: class, err: err}
}

// ErrorClassOf reports the metrics error class attached to err, defaulting to
// metrics.ErrorInternal when no explicit class is present.
func ErrorClassOf(err error) metrics.ErrorClass {
	var ce *classedError
	if errors.As(err, &ce) {
		return ce.class
	}
	return metrics.ErrorInternal
}
