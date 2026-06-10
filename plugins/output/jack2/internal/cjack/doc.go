// Package cjack is reserved for vendored JACK + libsamplerate C glue
// (process callback, ringbuffer helpers, SRC wrappers) that would need
// its own cgo compilation unit. Phase 2B inlines the cgo preamble in
// backend_jack.go because the helper surface is small (process callback,
// context alloc/free, two atomic-counter readers, one wrapper around
// jack_set_process_callback).
//
// If the surface grows — e.g. Phase 3 adds an XRUN callback, sample-rate
// callback, or buffer-size callback — move them here.
//
// On default (!jack_real) builds this package exposes nothing — the
// stub backend lives in pure Go alongside the plugin package.
package cjack
