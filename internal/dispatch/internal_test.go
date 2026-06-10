package dispatch

import (
	"context"
	"testing"
	"time"
)

// contextWithTimeout returns context.WithTimeout but typed to make
// dispatch_test.go's helper signatures cleaner. Lives here so the
// white-box test file can reach the package's internals if needed.
func contextWithTimeout(t *testing.T, d time.Duration) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(t.Context(), d)
}

// contextWithTimeoutB is the *testing.B variant for bench teardown.
func contextWithTimeoutB(b *testing.B, d time.Duration) (context.Context, context.CancelFunc) {
	b.Helper()
	return context.WithTimeout(b.Context(), d)
}
