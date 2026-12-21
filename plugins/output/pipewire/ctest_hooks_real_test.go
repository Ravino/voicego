//go:build pipewire_real && voicego_ctest

package pipewire

import (
	"bytes"
	"testing"
)

func TestC_RingSPSCWrapAndRender(t *testing.T) {
	c := ctNewPwCtx()
	defer c.free()
	if !c.initRing(64, 4) { // 16 s16le stereo frames
		t.Fatal("initRing failed")
	}
	if c.writeSpace() != 64 || c.readSpace() != 0 {
		t.Fatalf("initial spaces write=%d read=%d", c.writeSpace(), c.readSpace())
	}
	pattern := make([]byte, 64)
	for i := range pattern {
		pattern[i] = byte(i + 1)
	}
	if n := c.write(pattern[:48]); n != 48 {
		t.Fatalf("write 48 accepted %d", n)
	}
	if n := c.write(pattern[48:64]); n != 16 {
		t.Fatalf("write 16 accepted %d", n)
	}
	if n := c.write(pattern[:4]); n != 0 {
		t.Fatalf("write into full ring accepted %d", n)
	}
	if c.readSpace() != 64 || c.writeSpace() != 0 {
		t.Fatalf("full spaces write=%d read=%d", c.writeSpace(), c.readSpace())
	}

	c.setActive(true)
	out := c.render(8) // 32 bytes
	if !bytes.Equal(out, pattern[:32]) {
		t.Fatalf("render 1 mismatch:\n got %v\nwant %v", out, pattern[:32])
	}
	if c.readSpace() != 32 || c.writeSpace() != 32 {
		t.Fatalf("after render spaces write=%d read=%d", c.writeSpace(), c.readSpace())
	}
	// Write again so the ring wraps: 32 bytes at head offset 0 (wrapped past 64).
	c.write(pattern[32:64])
	if c.readSpace() != 64 || c.writeSpace() != 0 {
		t.Fatalf("after wrap spaces write=%d read=%d", c.writeSpace(), c.readSpace())
	}
	out = c.render(16)
	want := append(append([]byte{}, pattern[32:64]...), pattern[32:64]...)
	if !bytes.Equal(out, want) {
		t.Fatalf("render after wrap mismatch:\n got %v\nwant %v", out, want)
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("underruns=%d want 0", u)
	}
}

func TestC_PausedFreezesRingNoUnderrun(t *testing.T) {
	c := ctNewPwCtx()
	defer c.free()
	if !c.initRing(64, 4) {
		t.Fatal("initRing failed")
	}
	c.setActive(true)
	data := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	c.write(data)
	c.setPaused(true)
	for i := 0; i < 3; i++ {
		out := c.render(4)
		if !bytes.Equal(out, make([]byte, 16)) {
			t.Fatalf("paused render %d not silent: %v", i, out)
		}
	}
	if c.readSpace() != len(data) {
		t.Fatalf("readSpace=%d want %d (paused advanced ring)", c.readSpace(), len(data))
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("paused underruns=%d want 0", u)
	}
	c.setPaused(false)
	out := c.render(2)
	if !bytes.Equal(out, data) {
		t.Fatalf("resume output=%v want %v (not sample-exact)", out, data)
	}
	if c.readSpace() != 0 {
		t.Fatalf("readSpace=%d after resume drain", c.readSpace())
	}
}

func TestC_LibraryRefcountLifecycle(t *testing.T) {
	const path = "libpipewire-0.3.so.0"
	a := ctLibAcquire(path)
	if a == nil {
		t.Skipf("dlopen(%s) unavailable in this build environment", path)
	}
	if got := ctLibRefs(path); got != 1 {
		ctLibRelease(a)
		t.Fatalf("refs after first acquire=%d want 1", got)
	}
	b := ctLibAcquire(path)
	if b == nil {
		ctLibRelease(a)
		t.Fatal("second acquire of same path failed")
	}
	if got := ctLibRefs(path); got != 2 {
		ctLibRelease(a)
		ctLibRelease(b)
		t.Fatalf("refs after second acquire=%d want 2", got)
	}
	ctLibRelease(a)
	if got := ctLibRefs(path); got != 1 || !ctLibLoaded(path) {
		ctLibRelease(b)
		t.Fatalf("after first release refs=%d loaded=%v want 1/true", got, ctLibLoaded(path))
	}
	ctLibRelease(b)
	if got := ctLibRefs(path); got != 0 || ctLibLoaded(path) {
		t.Fatalf("after last release refs=%d loaded=%v want 0/false", got, ctLibLoaded(path))
	}
	// Re-acquire after full teardown must re-dlopen + pw_init safely.
	c := ctLibAcquire(path)
	if c == nil {
		t.Fatal("re-acquire after last release failed")
	}
	if got := ctLibRefs(path); got != 1 {
		ctLibRelease(c)
		t.Fatalf("refs after re-acquire=%d want 1", got)
	}
	ctLibRelease(c)
}

func TestC_StartStreamPrefillsAndActivatesDeterministically(t *testing.T) {
	c := ctNewPwCtx()
	defer c.free()
	if !c.initRing(64, 4) { // 16 s16le stereo frames
		t.Fatal("initRing failed")
	}
	if n := c.startStream(2); n != 2 {
		t.Fatalf("startStream(2)=%d want 2", n)
	}
	if c.readSpace() != 8 {
		t.Fatalf("readSpace=%d after startStream, want 8 prefilled bytes", c.readSpace())
	}
	// The prefilled period is immediately playable with no underrun.
	out := c.render(2)
	if !bytes.Equal(out, make([]byte, 8)) {
		t.Fatalf("prefill render=%v want silence", out)
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("startStream prefill underruns=%d want 0", u)
	}
	c.write([]byte{1, 2, 3, 4})
	out = c.render(1)
	if !bytes.Equal(out, []byte{1, 2, 3, 4}) {
		t.Fatalf("data render=%v want [1 2 3 4]", out)
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("data render underruns=%d want 0", u)
	}
}

func TestC_IdleDiscardsResidualNoUnderrun(t *testing.T) {
	c := ctNewPwCtx()
	defer c.free()
	if !c.initRing(64, 4) {
		t.Fatal("initRing failed")
	}
	c.write(make([]byte, 12))
	c.setActive(false)
	out := c.render(4)
	if !bytes.Equal(out, make([]byte, 16)) {
		t.Fatalf("idle render not silent: %v", out)
	}
	if c.readSpace() != 0 {
		t.Fatalf("readSpace=%d after idle discard, want 0", c.readSpace())
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("idle discard underruns=%d want 0", u)
	}
}

func TestC_ShortReadPadsSilenceAndCountsUnderrun(t *testing.T) {
	c := ctNewPwCtx()
	defer c.free()
	if !c.initRing(64, 4) {
		t.Fatal("initRing failed")
	}
	c.setActive(true)
	c.write([]byte{9, 8, 7, 6})
	out := c.render(4) // 16 bytes requested, 4 available
	if !bytes.Equal(out[:4], []byte{9, 8, 7, 6}) {
		t.Fatalf("short read data=%v", out[:4])
	}
	if !bytes.Equal(out[4:], make([]byte, 12)) {
		t.Fatalf("short read pad not zero: %v", out[4:])
	}
	if u := c.takeUnderruns(); u != 1 {
		t.Fatalf("underruns=%d want 1", u)
	}
	// Pure underrun with empty ring.
	out = c.render(2)
	if !bytes.Equal(out, make([]byte, 8)) {
		t.Fatalf("empty read not silent: %v", out)
	}
	if u := c.takeUnderruns(); u != 1 {
		t.Fatalf("empty read underruns=%d want 1", u)
	}
}

func TestC_RtProgressTracksConsumedAudioAndDrainSuppressesTailUnderrun(t *testing.T) {
	c := ctNewPwCtx()
	defer c.free()
	if !c.initRing(64, 4) { // 16 s16le stereo frames
		t.Fatal("initRing failed")
	}
	if got := c.rtProgress(); got != 0 {
		t.Fatalf("initial rtProgress=%d want 0", got)
	}
	// Gate 0 (inactive) discards queued bytes without counting progress or
	// underrun.
	c.write([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	c.render(2)
	if got := c.rtProgress(); got != 0 {
		t.Fatalf("idle discard rtProgress=%d want 0", got)
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("idle discard underruns=%d want 0", u)
	}

	// Active consumption of prefilled audio advances progress once.
	if n := c.startStream(2); n != 2 {
		t.Fatalf("startStream(2)=%d want 2", n)
	}
	c.render(2)
	if got := c.rtProgress(); got != 1 {
		t.Fatalf("active prefilled render rtProgress=%d want 1", got)
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("active prefilled render underruns=%d want 0", u)
	}

	// Paused callbacks do not consume or advance progress.
	c.write([]byte{9, 8, 7, 6, 5, 4, 3, 2})
	c.setPaused(true)
	c.render(2)
	if got := c.rtProgress(); got != 1 {
		t.Fatalf("paused render advanced rtProgress to %d", got)
	}
	if got := c.readSpace(); got != 8 {
		t.Fatalf("paused render changed readSpace=%d want 8", got)
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("paused render underruns=%d want 0", u)
	}
	c.setPaused(false)
	c.render(2)
	if got := c.rtProgress(); got != 2 {
		t.Fatalf("resumed render rtProgress=%d want 2", got)
	}

	// An empty active callback is an underrun but consumed no queued audio:
	// it must not advance rtProgress.
	c.render(2)
	if got := c.rtProgress(); got != 2 {
		t.Fatalf("empty active render advanced rtProgress to %d", got)
	}
	if u := c.takeUnderruns(); u != 1 {
		t.Fatalf("empty active render underruns=%d want 1", u)
	}

	// During Drain a short read is the intentional tail pad: progress advances
	// from the consumed bytes, but no underrun is counted.
	c.setDraining(true)
	c.write([]byte{1, 2, 3, 4})
	c.render(4) // wants 16 bytes, has 4
	if got := c.rtProgress(); got != 3 {
		t.Fatalf("draining partial render rtProgress=%d want 3", got)
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("draining partial render underruns=%d want 0", u)
	}
	// Clearing draining restores normal short-read underrun accounting.
	c.setDraining(false)
	c.write([]byte{1, 2, 3, 4})
	c.render(4)
	if got := c.rtProgress(); got != 4 {
		t.Fatalf("post-drain partial render rtProgress=%d want 4", got)
	}
	if u := c.takeUnderruns(); u != 1 {
		t.Fatalf("post-drain partial render underruns=%d want 1", u)
	}
}

func TestC_ClosingGatesOutput(t *testing.T) {
	c := ctNewPwCtx()
	defer c.free()
	if !c.initRing(64, 4) {
		t.Fatal("initRing failed")
	}
	c.setActive(true)
	c.write([]byte{1, 2, 3, 4})
	c.setClosing(true)
	out := c.render(2)
	if !bytes.Equal(out, make([]byte, 8)) {
		t.Fatalf("closing render not silent: %v", out)
	}
	if c.readSpace() != 4 {
		t.Fatalf("closing render changed ring: readSpace=%d", c.readSpace())
	}
	if u := c.takeUnderruns(); u != 0 {
		t.Fatalf("closing underruns=%d want 0", u)
	}
}
