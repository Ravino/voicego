package server

// W6 release-blocker tests:
//
//   - TestSessionReader_AcceptsLargeSPEAKLine reproduces the gorca select-all
//     trigger (one >>4 KiB single-line SPEAK body) and proves the session no
//     longer rejects it with bufio: buffer full. Before the fix the session's
//     bufio.NewReader used the 4096-byte default and Reader.ReadData's
//     ReadSlice('\n') returned bufio.ErrBufferFull, closing the connection
//     without an SSIP reply.
//
//   - TestSession_EnqueueWriteNeverBlocks proves enqueueWrite drops on a full
//     writeCh instead of blocking, so a stalled SSIP reader on the client side
//     cannot wedge the triple-worker dispatch.EventSink callbacks
//     (DESIGN_PHASE1 §2.3 "MUST NOT block"). The drop counter is bumped and
//     the helper returns within the test's hard timeout.

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/ssip"
)

// TestSessionReader_AcceptsLargeSPEAKLine sends a SPEAK whose single-line data
// body is 100 KiB and expects 225 OK MESSAGE QUEUED. This is the gorca daily
// select-all trigger that wedged production before W6. The maxFrameSize
// defaults to 1 MiB (config.DefaultMaxFrameSize), well above 100 KiB.
func TestSessionReader_AcceptsLargeSPEAKLine(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// 100 KiB single-line body. No internal newlines — exactly the shape
	// gorca emits for select-all on a long buffer.
	const bodyLen = 100 * 1024
	body := strings.Repeat("a", bodyLen)
	if _, err := io.WriteString(f.client, "SPEAK\r\n"+body+"\r\n.\r\n"); err != nil {
		t.Fatalf("write large SPEAK: %v", err)
	}

	// 225 OK MESSAGE QUEUED is the canonical accept reply.
	expectCode(t, frames, 3*time.Second, ssip.CodeOKMessageQueued)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, ssip.CodeOKBye)
	waitClosed(t, done, time.Second)
}

// TestSessionReader_AcceptsLargeSPEAK_BoundaryStraddling lands an 8 KiB body
// (double the historical default bufio buffer) to guard the boundary directly.
func TestSessionReader_AcceptsLargeSPEAK_BoundaryStraddling(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	body := strings.Repeat("b", 8*1024)
	if _, err := io.WriteString(f.client, "SPEAK\r\n"+body+"\r\n.\r\n"); err != nil {
		t.Fatalf("write SPEAK: %v", err)
	}
	expectCode(t, frames, 3*time.Second, ssip.CodeOKMessageQueued)

	f.sendLine("QUIT")
	expectCode(t, frames, time.Second, ssip.CodeOKBye)
	waitClosed(t, done, time.Second)
}

// TestSession_ReaderBufferSize_AtLeastMaxFrame is a regression guard: the
// per-session bufio reader must be sized to at least minReaderBufferSize
// (and grown to srv.maxFrameSize when that is larger). Defends against a
// silent revert of the W6 fix.
func TestSession_ReaderBufferSize_AtLeastMaxFrame(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	defaultSize := bufio.NewReader(nil).Size()
	if got := f.sess.br.Size(); got <= defaultSize {
		t.Fatalf("session reader buffer size = %d, want > default %d", got, defaultSize)
	}
	if got := f.sess.br.Size(); got < minReaderBufferSize {
		t.Fatalf("session reader buffer size = %d, want >= %d", got, minReaderBufferSize)
	}
}

// TestSession_EnqueueWriteNeverBlocks fires many writeOps at a session whose
// writer goroutine is wedged on a write to an unread net.Pipe. Each call must
// return well within the per-call budget without blocking, and the drop
// counter must rise to roughly burst-cap.
func TestSession_EnqueueWriteNeverBlocks(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())

	frames := f.readFrames(t.Context())
	done := f.startSessionLoop()

	// Prime selectEncoding with one HELLO — the pipe needs a byte before
	// DetectBinary returns, and the writer goroutine only launches after
	// selectEncoding succeeds. Consume the 200 OK so the writer side's
	// flush has cleared.
	f.sendLine("HELLO")
	expectCode(t, frames, 2*time.Second, ssip.CodeOK)
	select {
	case <-f.sess.writerStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("writer goroutine did not start")
	}

	// From here on we DO NOT consume `frames`. The fixture's readFrames
	// channel has cap 64; once it fills, the readFrames goroutine blocks
	// on its send, which means it stops draining the net.Pipe. The writer
	// goroutine's next bw.Flush past the bufio.Writer buffer then blocks
	// on the unread pipe, the writer goroutine stops draining writeCh,
	// writeCh (cap writeChCap = 512) fills, and enqueueWrite must take the
	// drop path on every subsequent call. We send a burst much larger than
	// (frames_cap + bufio_writer_cap + writeCh_cap) so the drop path is
	// exercised on the bulk of the burst.

	const burst = 8192

	// Run the burst on a goroutine so the test goroutine can enforce a
	// wallclock budget without depending on enqueueWrite's internal
	// guarantees — we want to OBSERVE the non-block, not assume it.
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for i := 0; i < burst; i++ {
			f.sess.event(ssip.CodeEventBegin, uint64(i), uint64(f.sess.id), "")
		}
	}()

	// Budget: burst should complete in well under a second since each call
	// is select-default. Be very generous (5 s) — even a single blocking
	// call would consume the entire budget on net.Pipe.
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatalf("enqueueWrite burst wedged: writer queue full + blocking caller (regression)")
	}

	// With the consumer wedged (frames channel cap 64 + writeCh cap 512 +
	// a small bufio writer buffer) the vast majority of the 8192-event
	// burst must have been dropped. Conservative lower bound: burst -
	// (frames_cap + writeCh_cap + bufio_writer_slack + scheduler_slop).
	// Cap+slack = 512+64+128 = 704; use 1024 for scheduler-timing margin.
	dropped := f.sess.WritesDropped()
	const drainSlack = 1024
	minWant := uint64(burst - drainSlack)
	if dropped < minWant {
		t.Fatalf("WritesDropped=%d, want >= %d (burst=%d, queue cap=%d)",
			dropped, minWant, burst, cap(f.sess.writeCh))
	}

	// Drain the pipe so the writer can flush and the session can exit
	// cleanly.
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, f.client)
	}()
	_ = f.client.Close()
	waitClosed(t, done, 3*time.Second)
	<-drainDone
}

// TestSession_CleanupDoesNotHangOnUnreadWriter guards the bounded writer join
// in cleanup: a client that queues a response-worthy event, sends QUIT, and
// stops reading leaves the session writer blocked in its net.Pipe write.
// Cleanup must still complete promptly instead of pinning the session
// goroutine (and conn) indefinitely.
func TestSession_CleanupDoesNotHangOnUnreadWriter(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())
	done := f.startSessionLoop()

	br := bufio.NewReader(f.client)
	f.sendLine("HELLO")
	_ = f.client.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "200") {
		t.Fatalf("HELLO reply = %q err=%v, want 200", line, err)
	}
	_ = f.client.SetReadDeadline(time.Time{})

	// Queue an event, then stop reading. The writer must dispatch the queued
	// event before exiting, which blocks on the unread net.Pipe.
	f.sess.event(ssip.CodeEventBegin, 1, uint64(f.sess.id), "")
	f.sendLine("QUIT")
	waitClosed(t, done, 2*time.Second)
}

// TestSession_EnqueueWrite_DropLogRateLimited proves the rate-limited warn-log
// fires at most ~1×/second under a sustained drop storm. We swap the session's
// logger for one that counts WARN records and run two short bursts ~50 ms
// apart. The first burst MUST emit exactly one warn (the rate-limit gate
// admits the first drop) and the second burst MUST emit zero (still within
// the same 1-second window).
func TestSession_EnqueueWrite_DropLogRateLimited(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())

	counter := &warnCountHandler{}
	f.sess.logger = slog.New(counter)

	frames := f.readFrames(t.Context())
	done := f.startSessionLoop()

	f.sendLine("HELLO")
	expectCode(t, frames, 2*time.Second, ssip.CodeOK)
	select {
	case <-f.sess.writerStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("writer goroutine did not start")
	}

	// From here on we do not read from `frames` — see
	// TestSession_EnqueueWriteNeverBlocks for the backpressure chain that
	// drives the writer into the drop path.

	// Burst 1: many events, no reader → most drop, first drop emits a warn.
	// Burst size must exceed writeChCap (512) so the drop path fires.
	for i := 0; i < 2048; i++ {
		f.sess.event(ssip.CodeEventBegin, uint64(i), uint64(f.sess.id), "")
	}
	// Brief pause to let recordWriteDrop's CAS settle.
	time.Sleep(20 * time.Millisecond)
	first := counter.warns()
	if first != 1 {
		t.Fatalf("after burst 1: warn count=%d, want 1", first)
	}

	// Burst 2: another 2048 events ~50 ms later — still inside the 1 s
	// gate, so no new warn must fire.
	time.Sleep(50 * time.Millisecond)
	for i := 0; i < 2048; i++ {
		f.sess.event(ssip.CodeEventBegin, uint64(i), uint64(f.sess.id), "")
	}
	time.Sleep(20 * time.Millisecond)
	second := counter.warns()
	if second != 1 {
		t.Fatalf("after burst 2: warn count=%d, want 1 (rate-limit broken)", second)
	}

	// Cleanup: drain the pipe, close the client, join the session.
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, f.client)
	}()
	_ = f.client.Close()
	waitClosed(t, done, 3*time.Second)
	<-drainDone
}

// TestSession_CriticalWriteDropsAccountedSeparately proves two things:
// (1) a saturated writer distinguishes terminal-frame drops (critical) from
// advisory drops, and (2) C-7: the first dropped critical frame (reply /
// 225 / END / CANCELED / 5xx) poisons the session and closes the connection
// after a bounded drain so the peer observes EOF instead of hanging on a
// missing terminal frame.
func TestSession_CriticalWriteDropsAccountedSeparately(t *testing.T) {
	f := newSessionFixture(t, defaultSettings())

	// Start run but send no bytes: selectEncoding blocks in DetectBinary and
	// never spawns the writer goroutine, so writeCh has no consumer. This
	// makes saturation deterministic — no polling, no writer-pop race —
	// while still exercising the real session teardown path below.
	done := f.startSessionLoop()

	// First saturate with advisory BEGINs only. Advisory drops are counted
	// but must NOT close the session (ordinary events may be dropped under
	// pressure).
	const advisoryBurst = 4096
	for i := 0; i < advisoryBurst; i++ {
		f.sess.event(ssip.CodeEventBegin, uint64(i), uint64(f.sess.id), "")
	}
	advisoryDropped := f.sess.WritesDropped()
	const wantAdvisoryDropped = advisoryBurst - writeChCap
	if advisoryDropped != wantAdvisoryDropped {
		t.Fatalf("advisory WritesDropped=%d, want %d (burst=%d, cap=%d)",
			advisoryDropped, wantAdvisoryDropped, advisoryBurst, writeChCap)
	}
	if got := f.sess.CriticalWritesDropped(); got != 0 {
		t.Fatalf("CriticalWritesDropped=%d after advisory-only burst, want 0", got)
	}
	select {
	case <-f.sess.writeClose:
		t.Fatal("advisory-only writer drops must not close the session")
	default:
	}

	// Now emit one critical END against the saturated queue: it drops, bumping
	// the critical counter, and triggers the poisoned-session close.
	f.sess.markActive(1)
	f.sess.OnEnd(1)

	if got := f.sess.CriticalWritesDropped(); got != 1 {
		t.Fatalf("CriticalWritesDropped=%d, want 1 (the first critical drop poisons the writer)", got)
	}
	if got := f.sess.WritesDropped(); got != advisoryDropped+1 {
		t.Fatalf("WritesDropped=%d, want advisory %d + 1 critical drop", got, advisoryDropped)
	}
	// The session's auto-close must close the write gate and tear down the
	// connection; run's deferred cleanup then exits.
	select {
	case <-f.sess.writeClose:
	case <-time.After(2 * time.Second):
		t.Fatal("critical drop did not close writeClose")
	}
	waitClosed(t, done, 3*time.Second)
}

// warnCountHandler is a minimal slog.Handler that counts records at WARN+ for
// the rate-limit test. Concurrency-safe (recordWriteDrop may race with the
// session's own logging from other goroutines).
type warnCountHandler struct {
	mu       sync.Mutex
	warnSeen int
}

func (h *warnCountHandler) warns() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.warnSeen
}

func (*warnCountHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= slog.LevelWarn
}

func (h *warnCountHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.mu.Lock()
		h.warnSeen++
		h.mu.Unlock()
	}
	return nil
}

func (h *warnCountHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *warnCountHandler) WithGroup(_ string) slog.Handler      { return h }
