package ctl

import (
	"context"
)

// ResolveSaySocket returns the live SSIP UNIX socket for `voicego say` using
// the same target config and runtime.json resolution as ctl status/voices.
// Unavailability (unix transport disabled or unconfigured) is reported as a
// runtime error (exit 4). Callers that pass --socket bypass this resolution.
func ResolveSaySocket(ctx context.Context, opts Options) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r := newRunner(opts)
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return "", err
	}
	state := r.runtimeState(v.t)
	socket, reason := v.liveSocket(loaded, state)
	if socket == "" {
		return "", runtimef("%s", reason)
	}
	return socket, nil
}
