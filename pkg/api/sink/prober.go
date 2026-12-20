package sink

import (
	"context"
	"errors"
)

// ErrUnavailable marks a sink backend that cannot run on this build/host.
// It is used by Prober implementations (and may wrap Open failures) so the
// dispatcher can distinguish a compiled-out/stub backend or a missing runtime
// library from a transient device error and skip it in an "auto" chain.
//
// Existing implementations need not return it; it is an additive contract.
var ErrUnavailable = errors.New("sink unavailable")

// Prober is an optional, additive extension implemented by sinks that can
// cheaply report whether Open has a reasonable chance of succeeding. It does
// not change the required Plugin method set, so existing and test
// implementations stay valid; a sink that does not implement Prober is
// treated as available.
//
// Probe MUST be:
//   - cheap (design target <= 250 ms);
//   - side-effect-free (no stream/device open, no audio output);
//   - context-cancellable (return ctx.Err() promptly when ctx is done);
//   - non-committal: a nil error only means Open has a reasonable chance of
//     succeeding, not that Open will succeed.
//
// A sink whose backend is missing from this build or host (for example the
// default-build pipewire stub, or a real backend whose shared library cannot
// be loaded) returns an error wrapping ErrUnavailable. Any other non-nil
// error also means "not available right now".
type Prober interface {
	Probe(ctx context.Context) error
}
