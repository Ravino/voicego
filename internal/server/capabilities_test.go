package server

import (
	"context"
	"path/filepath"
	"testing"

	"voicego/internal/ssip"
	"voicego/internal/transport"
	"voicego/internal/types"
)

// TestSnapshotCapabilities_PlainUnix asserts the capability snapshot computed in
// New from a single plain-UNIX transport reflects the real posture: version,
// the binary format version + the normalised default frame cap, one
// non-TLS unix transport, and mtls=false.
func TestSnapshotCapabilities_PlainUnix(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "voicego.sock")
	disp := mustNewDispatcher(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_ = disp.Shutdown(ctx)
	})

	tr := transport.NewUnix(sock)
	// maxFrameSize 0 → normalised to the 1 MiB default by New.
	srv, err := New(t.Context(), []Listener{NewListener(tr, Policy{})}, disp, types.NewAtomicIDSource(), nil, defaultSettings(), 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	caps := srv.caps
	if caps.Version != Version {
		t.Errorf("version = %q, want %q", caps.Version, Version)
	}
	if caps.BinaryFormatVersion != ssip.FormatVersion1 {
		t.Errorf("binary format version = %d, want %d", caps.BinaryFormatVersion, ssip.FormatVersion1)
	}
	if caps.MaxFrameSize != 1<<20 {
		t.Errorf("max frame size = %d, want %d", caps.MaxFrameSize, 1<<20)
	}
	if caps.MTLS {
		t.Errorf("mtls = true, want false on a plain unix transport")
	}
	if len(caps.Transports) != 1 {
		t.Fatalf("transports = %d, want 1", len(caps.Transports))
	}
	if got := caps.Transports[0]; got.Name != "unix" || got.TLS {
		t.Errorf("transport[0] = %+v, want {Name:unix TLS:false}", got)
	}
}
