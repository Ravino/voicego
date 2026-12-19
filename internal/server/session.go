package server

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/metrics"
	"voicego/internal/safego"
	"voicego/internal/ssip"
	"voicego/internal/types"
	apitransport "voicego/pkg/api/transport"
)

// minReaderBufferSize is the floor for the per-session bufio.Reader buffer. We
// always grow to at least srv.maxFrameSize so a text-mode SPEAK line up to the
// configured cap fits without bufio.ErrBufferFull (the W6 release-blocker:
// gorca's select-all generates >4 KiB single-line SPEAK bodies the default
// 4 KiB bufio buffer rejected). The floor keeps the very-small-cap case (e.g.
// tests that pass maxFrameSize=0 → normalised to the 1 MiB default in
// server.New, but the constant is here for defence-in-depth) sane.
const minReaderBufferSize = 64 << 10 // 64 KiB

// session holds per-connection state and owns the connection's read loop.
// One session corresponds to one connected SSIP client.
//
// The session struct itself is owned by exactly one goroutine — run — but
// implements dispatch.EventSink methods that fire from triple worker
// goroutines. Those callbacks MUST NOT block (DESIGN_PHASE1 §2.3); they
// enqueue serialised SSIP frames onto writeCh and return.
type session struct {
	id     types.ClientID
	srv    *Server
	logger *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc

	// conn is the transport-layer connection (read/write/close + PeerInfo). The
	// session reads/writes through the buffered br/bw over it and closes it on
	// teardown. It is transport-agnostic — a UNIX, TCP, or mTLS Connection is
	// driven identically.
	conn apitransport.Connection
	// nc is the underlying net.Conn behind conn, used ONLY for the deadline +
	// address surface the narrow Connection interface omits: SetReadDeadline
	// (the idle timeout) and RemoteAddr (logs). It is the same connection as
	// conn, exposed via the transport adapter's net.Conn; on a transport whose
	// Connection is not net.Conn-backed it is nil and the idle timeout degrades
	// to infinite (the documented net.Pipe behaviour), exactly as before.
	nc net.Conn

	// br/bw are the buffered reader/writer over conn. They are retained so
	// the session can decide the wire encoding (text vs binary) ONCE at
	// session start (run) and construct the matching reader/writer pair
	// before the writer goroutine starts. See run for the ordering proof.
	br *bufio.Reader
	bw *bufio.Writer

	// r/w are the encoding-agnostic reader/writer. They are assigned ONCE in
	// run (before startWriter) to either the text *ssip.Reader/*ssip.Writer
	// pair or the binary framed pair, and are immutable thereafter. Because
	// the assignment happens-before the writer goroutine is spawned, the
	// writer always observes the correct encoding for the first reply — there
	// is no shared-mutable mode flag racing the writer.
	r ssip.CommandReader
	w ssip.ResponseWriter

	// maxFrameSize is the binary-framing max-frame cap (bytes), > 0. Only
	// consulted on a binary connection. Inherited from the server.
	maxFrameSize int

	// idleTimeout is the per-read idle deadline. Before each ReadCommand
	// (and each ReadData line inside a SPEAK block) the session arms
	// conn.SetReadDeadline(now+idleTimeout); a successful read resets it on
	// the next call, so the deadline measures idle-since-last-activity. 0
	// means infinite (no deadline is ever set), preserving the historical
	// behaviour for UNIX-unset and explicit idle_timeout=0.
	idleTimeout time.Duration

	// writeCh feeds the per-session writer goroutine. Buffered generously
	// (writeChCap, default 512) so transient slow-reader stalls do not
	// silently drop SSIP events — including the terminal END / CANCELED
	// and binary 5xx ERR frames that client-side say_all loops wait on. A single
	// strict-FIFO channel is required to preserve SSIP per-msgID ordering
	// (BEGIN before END) — splitting into critical / advisory lanes
	// scrambles the per-msgID sequence at the writer's select. When this
	// channel does fill (severe slow-client), drop is the only safe
	// non-blocking response; the drop counters classify the lost frame
	// type so operators can distinguish advisory loss (BEGIN /
	// INDEX_MARK / mid-reply) from terminal loss (END / CANCELED / binary 5xx
	// reply — say_all-killer).
	writeCh chan writeOp
	// writeClose is closed by closeWriter to signal both producers and
	// the writer that no further writes will be accepted.
	writeClose     chan struct{}
	writeCloseOnce sync.Once
	// writerDone is closed by the writer goroutine when it exits.
	writerDone chan struct{}
	// writerStarted is closed once the writer goroutine has started.
	writerStarted chan struct{}
	// writerLaunched records whether startWriter actually spawned the writer
	// goroutine. It is set true (in run, single-goroutine) before startWriter
	// returns. cleanup consults it so that an early return from run — before
	// the writer is ever launched (e.g. a binary-version detection failure) —
	// does not block forever on <-writerStarted. Written and read only by the
	// run goroutine (cleanup runs as run's deferred call), so no sync needed.
	writerLaunched bool

	// writerPoisoned is set after a panic in the writer; see dispatchWriteOp.
	writerPoisoned atomic.Bool

	// binaryMode records the wire framing chosen in selectEncoding, before the
	// writer starts; it is read by the event callbacks afterwards.
	binaryMode bool

	// writesDropped counts ALL writeOps dropped by enqueueWrite when writeCh
	// was full (W6: triple-worker dispatch.EventSink callbacks MUST NOT
	// block — a stalled SSIP reader on the client side would otherwise wedge
	// the dispatcher). The counter is exported via WritesDropped() so tests
	// and metrics scrapers can observe it; the value is per-session and is
	// reset only by session teardown. Touched only via sync/atomic.
	writesDropped atomic.Uint64
	// criticalDropped counts the subset of dropped writeOps that carried a
	// TERMINAL notification — 702 END, 703 CANCELED (including the text-session
	// OnError terminal), or a binary-session 5xx ERR reply emitted by OnError.
	// Non-zero here is a say_all-killer signal: a client waiting for a terminal
	// event per active msg id will hang on those msg ids. Distinct counter so
	// operators can distinguish
	// transient advisory loss (BEGIN / INDEX_MARK / mid-reply) from
	// completion-notification loss. Exported via CriticalWritesDropped().
	criticalDropped atomic.Uint64
	// nextDropLogAt is the unix-nano timestamp after which the next "writes
	// dropped" warn-log is allowed. Rate-limits enqueueWrite's drop log so a
	// sustained-overflow burst does not flood the slog handler. CAS-updated.
	nextDropLogAt atomic.Int64
	// nextCriticalDropLogAt is the same rate-limit gate for terminal-frame
	// drops; logged at ERROR (vs WARN for advisory drops).
	nextCriticalDropLogAt atomic.Int64

	// mTLS cert-bound identity (Phase 3.3.5). When the connection is an mTLS
	// connection these three fields are derived ONCE at session construction
	// from the verified leaf certificate and are immutable thereafter:
	//
	//   - certID is the stable SECURITY identity (hex(sha256(cert.Raw)[:16])).
	//     It is the real client identity SSIP SET CLIENT_NAME must NOT change,
	//     so a peer with a valid cert cannot impersonate another client's id.
	//   - auditSerial is the canonical serial-hex, for audit logs.
	//
	// mtls is false for the plain UNIX socket and plain TCP, where CLIENT_NAME
	// keeps its LEGACY (self-asserted) behaviour byte-for-byte. displayName
	// (the cosmetic label) lives under settingsMu because SET CLIENT_NAME
	// updates it.
	mtls        bool
	certID      string
	auditSerial string

	// settings holds the wire-shape per-session SET state.
	settingsMu sync.Mutex
	settings   types.WireSettings
	// displayName is the cosmetic client label. On an mTLS session it starts as
	// the leaf CN and SET CLIENT_NAME updates ONLY this (never certID). On a
	// non-mTLS session it is the self-asserted CLIENT_NAME (legacy behaviour).
	displayName string
	priority    types.Priority
	// engineName is the dispatcher.Request.Engine selector. SSIP does
	// not expose a SET ENGINE verb; SET OUTPUT_MODULE updates both this
	// and settings.OutputModule in lockstep, matching speech-dispatcher
	// semantics (output_module == engine in the SSIP wire model).
	engineName string

	// activeMu guards activeMsgs which tracks in-flight message IDs so
	// we suppress duplicate event delivery and recognise CANCEL targets.
	activeMu   sync.Mutex
	activeMsgs map[types.MessageID]struct{}
}

// writeOp is one unit of serialised work the writer goroutine performs.
// Exactly one of the alternatives is set per op.
type writeOp struct {
	// reply: simple single-line reply.
	reply *replyOp
	// multi: multi-line reply (CCC- continuation lines + CCC final).
	multi *multiOp
	// event: asynchronous SSIP event frame.
	event *eventOp
}

type replyOp struct {
	code int
	msg  string
}

type multiOp struct {
	code  int
	lines []string
	final string
}

type eventOp struct {
	code      int
	msgID     uint64
	clientID  uint64
	indexMark string
}

func newSession(ctx context.Context, cancel context.CancelFunc, conn apitransport.Connection, srv *Server, idleTimeout time.Duration) *session {
	id := srv.ids.NextClientID()
	// Size the read buffer to the configured max-frame cap (floor
	// minReaderBufferSize) so a text-mode SPEAK line up to the cap fits in a
	// single bufio.ReadSlice('\n') without ErrBufferFull. The default
	// bufio.NewReader buffer is 4 KiB which the daily gorca select-all flow
	// exceeded (W6 release-blocker). srv.maxFrameSize is normalised to
	// config.DefaultMaxFrameSize (1 MiB) by server.New for callers that pass
	// 0, so this is always > 0.
	readBufSize := srv.maxFrameSize
	if readBufSize < minReaderBufferSize {
		readBufSize = minReaderBufferSize
	}
	br := bufio.NewReaderSize(conn, readBufSize)
	bw := bufio.NewWriter(conn)

	s := &session{
		id:           id,
		srv:          srv,
		logger:       srv.logger.With(slog.Uint64("client_id", uint64(id))),
		ctx:          ctx,
		cancel:       cancel,
		conn:         conn,
		nc:           netConnOf(conn),
		idleTimeout:  idleTimeout,
		br:           br,
		bw:           bw,
		maxFrameSize: srv.maxFrameSize,
		// r/w are assigned ONCE in run after the encoding is decided (see
		// selectEncoding), before the writer goroutine starts. Leaving them
		// nil here is intentional: run is the first and only writer.
		writeCh:       make(chan writeOp, writeChCap),
		writeClose:    make(chan struct{}),
		writerDone:    make(chan struct{}),
		writerStarted: make(chan struct{}),
		settings:      defaultsToWire(srv.defaults),
		priority:      types.PriorityText,
		engineName:    srv.defaults.Engine,
		activeMsgs:    make(map[types.MessageID]struct{}),
	}

	// Phase 3.3.5: bind the cert-derived identity for an mTLS connection. A
	// non-mTLS conn's PeerInfo has TLS=false, leaving mtls=false so CLIENT_NAME
	// keeps its legacy self-asserted behaviour (byte-for-byte unchanged). The
	// PeerInfo was computed once at accept time from the verified leaf; certID
	// is then immutable for the session.
	if pi := conn.PeerInfo(); pi.TLS {
		s.mtls = true
		s.certID = pi.CertID
		s.auditSerial = pi.AuditSerial
		s.displayName = pi.DisplayName
		s.logger = s.logger.With(
			slog.String("cert_id", pi.CertID),
			slog.String("display_name", pi.DisplayName),
			slog.String("audit_serial", pi.AuditSerial))
		s.logger.Info("session: mTLS client bound to certificate identity")
	}

	return s
}

// netConnOf extracts the underlying net.Conn from a transport.Connection for
// the deadline/address surface (SetReadDeadline, RemoteAddr). The in-process
// adapters in internal/transport expose it via a netConn() method; a test
// Connection that IS a net.Conn is used directly; otherwise nil (idle timeout
// degrades to infinite, exactly the net.Pipe behaviour the session already
// tolerated).
func netConnOf(conn apitransport.Connection) net.Conn {
	if nc, ok := conn.(interface{ netConn() net.Conn }); ok {
		return nc.netConn()
	}
	if nc, ok := conn.(net.Conn); ok {
		return nc
	}
	return nil
}

// defaultsToWire converts the TOML [defaults] block into the wire-shape
// settings every new session starts from.
func defaultsToWire(d config.DefaultsSection) types.WireSettings {
	return types.WireSettings{
		OutputModule: d.OutputModule,
		Language:     d.Language,
		Voice:        d.Voice,
		Rate:         d.Params.Rate,
		Pitch:        d.Params.Pitch,
		Volume:       d.Params.Volume,
	}
}

// run is the session's read loop. It FIRST decides the wire encoding (text
// vs binary) and constructs the matching reader/writer pair, THEN spawns the
// writer goroutine, parses SSIP commands, dispatches each via handle, and
// cleans up on exit.
//
// Concurrency-ordering proof (writer observes the encoding before the first
// reply): selectEncoding assigns s.r and s.w synchronously, in this same run
// goroutine, BEFORE startWriter spawns the writer goroutine. The `go` statement
// in startWriter is a happens-before edge (Go memory model: the goroutine
// creation happens-after everything sequenced before the go statement), so the
// writer goroutine is guaranteed to observe the fully-assigned s.w. No reply is
// ever enqueued before startWriter either, so the first reply cannot precede
// the assignment. There is no shared-mutable mode flag — s.r/s.w are written
// once here and only read thereafter.
func (s *session) run() {
	defer s.cleanup()

	if !s.selectEncoding() {
		// Encoding selection failed (unsupported/invalid binary version, or a
		// detection I/O error). The reader/writer were not constructed and no
		// goroutine was started; cleanup (deferred) closes the connection.
		return
	}
	s.startWriter()

	for {
		// Arm the idle deadline before each command read. A successful read
		// is followed by the next iteration re-arming it, so the deadline
		// measures idleness since the last activity. With idleTimeout == 0
		// no deadline is set (infinite).
		s.armReadDeadline()
		line, err := s.r.ReadCommand()
		if err != nil {
			// An idle-timeout expiry is a clean close, not an error: log it
			// at INFO and return through the normal teardown (cleanup runs
			// the writer drain + conn close; the WaitGroup join still fires).
			if isIdleTimeout(err) {
				s.logger.Info("session: idle timeout, closing",
					slog.String("peer", s.peerAddr()))
				return
			}
			if isFramingViolation(err) {
				// A binary-framing desync (oversize/mismatched frame, count
				// disagreement) is unrecoverable — log and close, never resync.
				s.logger.Warn("session: binary framing violation, closing",
					"err", err)
				return
			}
			if !errors.Is(err, ssip.ErrConnClosed) {
				// Treat a cancel/closed-by-peer error path as
				// informational. Anything else (genuinely broken I/O)
				// gets a warn.
				if !isExpectedReadErr(err) {
					s.logger.Warn("session: read", "err", err)
				} else {
					s.logger.Debug("session: read", "err", err)
				}
			}
			return
		}
		if line == "" {
			// Text protocol: an empty line is ignored (historical behaviour).
			// Binary framing: a zero-length command frame has no other reply,
			// so a client waiting on it would hang; answer 411 ERR NO COMMAND
			// (matches BINARY_SSIP.md).
			if s.binaryMode {
				s.reply(ssip.CodeErrInvalidCommand, "ERR NO COMMAND")
			}
			continue
		}
		s.logger.Debug("session: cmd", "line", line)
		if s.handleProtected(line) {
			return
		}
	}
}

// handleProtected runs one command handler and contains a panic to that
// command: the client gets "502 ERR INTERNAL" and the session keeps serving.
func (s *session) handleProtected(line string) (quit bool) {
	defer safego.Recover(s.logger, "session.handle", func(any) {
		s.reply(ssip.CodeErrInternal, "ERR INTERNAL")
	})
	return s.handle(line)
}

// selectEncoding decides the wire encoding ONCE at session start and assigns
// the matching reader/writer pair to s.r/s.w. It returns true when the session
// may proceed (text mode, or a supported binary version) and false when the
// connection must be closed without serving (an unsupported/reserved binary
// version, or a detection I/O error on a stream that already proved itself
// binary by leading with the magic byte).
//
// The idle read deadline is armed before the detection peek (same semantics as
// arming before each frame/line read) so a peer that connects and then stalls
// cannot pin this goroutine. ssip.DetectBinary only peeks; on the text path it
// leaves the buffer byte-for-byte untouched so the text *Reader sees the
// original stream and text-mode behaviour is completely unchanged.
func (s *session) selectEncoding() bool {
	s.armReadDeadline()
	binaryMode, version, err := ssip.DetectBinary(s.br)
	if err != nil {
		// The stream led with the binary magic but carried an
		// unsupported/reserved version (or detection hit an I/O error). Do not
		// misparse — log and close.
		s.logger.Warn("session: binary SSIP framing rejected",
			slog.Bool("binary", binaryMode),
			slog.Int("version", int(version)),
			slog.String("err", err.Error()))
		return false
	}
	if binaryMode {
		s.binaryMode = true
		s.r = ssip.NewFramedReader(s.br, s.maxFrameSize)
		s.w = ssip.NewFramedWriter(s.bw)
		s.logger.Debug("session: binary SSIP framing selected",
			slog.Int("version", int(version)),
			slog.Int("max_frame_size", s.maxFrameSize))
		return true
	}
	// Text mode: byte-for-byte the historical behaviour.
	s.r = ssip.NewReader(s.br)
	s.w = ssip.NewWriter(s.bw)
	return true
}

// armReadDeadline sets the connection's read deadline to now+idleTimeout, or
// clears it when idleTimeout == 0 (infinite). Called before every read so
// the deadline reflects idleness since the last successful activity. A
// SetReadDeadline error (e.g. on a net.Pipe that does not support deadlines)
// is non-fatal: the read simply proceeds without a deadline, and the
// idle-timeout feature degrades to "infinite" on that conn.
func (s *session) armReadDeadline() {
	if s.idleTimeout <= 0 || s.nc == nil {
		return
	}
	_ = s.nc.SetReadDeadline(time.Now().Add(s.idleTimeout))
}

// peerAddr returns the connection's remote address string for logs. It prefers
// the underlying net.Conn's RemoteAddr (unchanged from Phase 3) and falls back
// to the PeerInfo network address when no net.Conn is available.
func (s *session) peerAddr() string {
	if s.nc != nil {
		return s.nc.RemoteAddr().String()
	}
	return s.conn.PeerInfo().NetworkAddr
}

// isIdleTimeout reports whether err is an idle-read-deadline expiry. The
// runtime surfaces a deadline expiry as os.ErrDeadlineExceeded, which also
// satisfies the net.Error.Timeout() contract; we accept either form so this
// is robust across the os-error and net.Error paths.
func isIdleTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// isExpectedReadErr returns true for the I/O errors that simply mean
// the connection is going away (use-of-closed-network, ctx cancel).
//
// NOTE: a deadline expiry (os.ErrDeadlineExceeded / context.DeadlineExceeded)
// is handled BEFORE this predicate in run via isIdleTimeout, which routes it
// to the clean INFO idle-close path. This predicate still treats
// DeadlineExceeded as expected so any deadline error reaching the fallback
// (e.g. a non-idle-timeout deadline) is logged at debug, not warn.
func isExpectedReadErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return false
}

// isFramingViolation reports whether err is an unrecoverable binary-framing
// desync: an oversize/over-cap frame, or a SPEAK count↔data-frame-length
// disagreement. These are protocol violations on a binary connection; the
// session logs them at WARN and closes (a framing desync cannot be resynced).
// Truncated frames surface as io.ErrUnexpectedEOF and are handled by the
// generic read-error path (they mean the peer went away), so they are not
// included here.
func isFramingViolation(err error) bool {
	return errors.Is(err, ssip.ErrFrameTooLarge) || errors.Is(err, ssip.ErrSpeakCountMismatch)
}

// startWriter launches the per-session writer goroutine. Owner: session.run.
// Stop: closeWriter closes writeClose (called from cleanup); the writer
// drains the channel and exits. Observation point: writer's select loop.
//
// startWriter is called by run AFTER selectEncoding has assigned s.w, so the
// writer goroutine spawned here observes the final encoding (the go statement
// is the happens-before edge). writerLaunched is set so cleanup knows a writer
// exists to join.
func (s *session) startWriter() {
	s.writerLaunched = true
	go func() {
		defer close(s.writerDone)
		close(s.writerStarted)
		for {
			select {
			case op := <-s.writeCh:
				s.dispatchWriteOp(op)
			case <-s.writeClose:
				// Drain anything still queued so callers blocked
				// before the close observed get their last reply
				// flushed onto the wire, then exit.
				for {
					select {
					case op := <-s.writeCh:
						s.dispatchWriteOp(op)
					default:
						return
					}
				}
			}
		}
	}()
}

// closeWriter signals the writer goroutine to drain and exit.
// Idempotent.
func (s *session) closeWriter() {
	s.writeCloseOnce.Do(func() {
		close(s.writeClose)
	})
}

// dispatchWriteOp emits one op onto the wire. Errors are logged at debug
// level — the connection is presumably dying, and the read goroutine will
// notice on its next ReadCommand attempt.
func (s *session) dispatchWriteOp(op writeOp) {
	if s.writerPoisoned.Load() {
		return
	}
	// A panic while encoding an op may have left a half-written frame on the
	// wire, so the stream can no longer be trusted. Poison the writer (later
	// ops are dropped) and close the connection: the read loop then ends the
	// session through the normal cleanup. Only this session is affected.
	defer safego.Recover(s.logger, "session.writer", func(any) {
		s.writerPoisoned.Store(true)
		s.cancel()
		_ = s.conn.Close()
	})
	switch {
	case op.reply != nil:
		if err := s.w.Reply(op.reply.code, op.reply.msg); err != nil {
			s.logger.Debug("session: write reply", "err", err)
		}
	case op.multi != nil:
		if err := s.w.ReplyMulti(op.multi.code, op.multi.lines, op.multi.final); err != nil {
			s.logger.Debug("session: write multi", "err", err)
		}
	case op.event != nil:
		if err := s.w.Event(op.event.code, op.event.msgID, op.event.clientID, op.event.indexMark); err != nil {
			s.logger.Debug("session: write event", "err", err)
		}
	}
}

// errSessionClosed is returned by enqueueWrite when the writer has begun
// draining (writeClose observed). It is a sentinel for the rare-but-legitimate
// race where a triple-worker callback fires after cleanup has started; the
// caller's correct response is to drop the op silently.
var errSessionClosed = errors.New("session: writer closed")

// errWriteBacklog is returned by enqueueWrite when the writer channel is full.
// Callers — every reply/event helper — drop the op rather than block, because
// the dispatch.EventSink contract is MUST-NOT-BLOCK (§2.3). The error is
// returned so direct test callers can observe the drop without scraping the
// atomic counter.
var errWriteBacklog = errors.New("session: writer queue full")

// dropLogRateLimit is the minimum gap between successive "writer queue full"
// warn logs from one session. enqueueWrite uses a CAS on nextDropLogAt to
// admit one log per gap, so a sustained-overflow burst surfaces once-per-gap
// instead of flooding the slog handler. The atomic counter (writesDropped)
// captures the full magnitude in the meantime.
const dropLogRateLimit = time.Second

// writeChCap is the per-session writer-channel capacity. Default 32 was sized
// for "modest backlog smoothing", which was easily exhausted (32-event burst)
// when a single SSIP client paused its read side for ~6 s under sustained
// dispatcher traffic — terminal END / CANCELED / binary 5xx ERR frames were
// silently dropped, wedging say_all-style client loops on those msg ids.
// Cap 512 buys headroom for a multi-second slow-client stall on a 64-deep
// dispatcher queue without losing terminal frames: each in-flight msg id
// produces at most ~4 events (queued reply, BEGIN, optional INDEX_MARK,
// END), so 64 active × 4 = 256 events worst case; 512 doubles that. The
// non-blocking drop semantics on full are preserved — capacity inflation
// just shifts the drop threshold from "trivial" to "pathological".
const writeChCap = 512

// writePriority labels a writeOp as either advisory (droppable on backlog;
// loss is visible but not fatal — BEGIN, INDEX_MARK, intermediate replies)
// or critical (completion notifications; loss wedges client-side say_all
// loops — END, CANCELED, and binary-session ERR replies emitted from OnError).
// Critical ops stay on the same strict-FIFO channel; the tag only routes drop
// accounting and ERROR-level logging.
//
// Hot path: branch is a single comparison, no allocs.
type writePriority uint8

const (
	priorityAdvisory writePriority = iota
	priorityCritical
)

// enqueueWrite schedules op onto the writer's channel. NEVER blocks
// (DESIGN_PHASE1 §2.3, restated at OnBegin/OnEnd/OnCancel/OnIndexMark/OnError):
// a triple-worker callback that wedges here would back-pressure the entire
// dispatcher when a single SSIP client stalls its read side. The behaviour
// matrix is:
//
//   - writeClose observed   → errSessionClosed (op dropped)
//   - writeCh accepts       → nil (op queued)
//   - writeCh full          → errWriteBacklog (op dropped, drop counter
//     bumped, warn-log rate-limited to one per dropLogRateLimit; if pri ==
//     priorityCritical the critical-drop counter is bumped too and a
//     dedicated ERROR is logged — terminal-frame loss is the say_all-killer
//     signal)
//
// The callers (reply/replyMulti/replyQueued/event) discard the returned
// error — they are fire-and-forget helpers used from both the read loop and
// the EventSink callbacks. The pri argument controls drop accounting only;
// op ordering on the wire follows strict FIFO regardless of priority, so a
// per-msg-id BEGIN-before-END contract is preserved (splitting into two
// channels would scramble that ordering at the writer's select).
func (s *session) enqueueWrite(op writeOp, pri writePriority) error {
	// Check the close gate first so producers stop sending once cleanup
	// has begun. The channel is still open here — only the gate flips —
	// so no panic-on-send risk.
	select {
	case <-s.writeClose:
		return errSessionClosed
	default:
	}
	select {
	case <-s.writeClose:
		return errSessionClosed
	case s.writeCh <- op:
		return nil
	default:
		s.recordWriteDrop(pri)
		return errWriteBacklog
	}
}

// recordWriteDrop bumps the per-session drop counter (always) and the
// critical-drop subcounter (only when pri==priorityCritical), and emits one
// rate-limited log per dropLogRateLimit window. Advisory drops surface at
// WARN; terminal-frame drops surface at ERROR with a dedicated message and
// an independent rate-limit gate so a terminal drop is not masked by a
// preceding advisory drop in the same window.
func (s *session) recordWriteDrop(pri writePriority) {
	total := s.writesDropped.Add(1)
	if pri == priorityCritical {
		critTotal := s.criticalDropped.Add(1)
		now := time.Now().UnixNano()
		next := s.nextCriticalDropLogAt.Load()
		if now >= next && s.nextCriticalDropLogAt.CompareAndSwap(next, now+dropLogRateLimit.Nanoseconds()) {
			s.logger.Error("session: writer queue full; dropping terminal SSIP frame (END/CANCELLED/ERR) — client may hang on this msg id",
				slog.Uint64("critical_dropped_total", critTotal),
				slog.Uint64("total_dropped", total),
				slog.Int("queue_cap", cap(s.writeCh)))
			return
		}
		// Fall through to advisory log gate so the operator still sees
		// SOMETHING when both gates collide (terminal already logged
		// this window; advisory log might still fire and that's fine).
	}
	now := time.Now().UnixNano()
	next := s.nextDropLogAt.Load()
	if now < next {
		return
	}
	if !s.nextDropLogAt.CompareAndSwap(next, now+dropLogRateLimit.Nanoseconds()) {
		// Another goroutine just emitted the rate-limited log; we are
		// already counted in writesDropped, so just return.
		return
	}
	s.logger.Warn("session: writer queue full; dropping op",
		slog.Uint64("dropped_total", total),
		slog.Int("queue_cap", cap(s.writeCh)))
}

// WritesDropped reports the cumulative number of writeOps this session has
// dropped because writeCh was full (any priority). Safe to call from any
// goroutine. Intended for metrics exporters and integration tests.
func (s *session) WritesDropped() uint64 {
	return s.writesDropped.Load()
}

// CriticalWritesDropped reports the subset of dropped writeOps that carried
// a TERMINAL notification (702 END, 703 CANCELED, or a binary-session 5xx ERR
// reply emitted by OnError). Should be zero in healthy operation; non-zero is
// the say_all-wedge indicator — a client waiting for a terminal event per
// active msg id will hang on those msg ids. Safe to call from any goroutine.
func (s *session) CriticalWritesDropped() uint64 {
	return s.criticalDropped.Load()
}

// reply queues a single-line SSIP response. Drops on backlog/closed writer
// (the SSIP read loop's correctness does not depend on this reply landing
// before the next read; a wedged client will be torn down by idle timeout).
// Use replyCritical for completion / error responses that the client treats
// as a terminal signal for a msg id.
func (s *session) reply(code int, msg string) {
	_ = s.enqueueWrite(writeOp{reply: &replyOp{code: code, msg: msg}}, priorityAdvisory)
}

// replyCritical is reply for completion-notifying responses, such as an
// id-carrying 5xx ERR reply on a binary session (a say_all client waits for a
// terminal event per msg id). Tags the writeOp as critical so a drop is
// accounted against CriticalWritesDropped() and logged at ERROR — FIFO
// ordering on the wire is preserved (no separate channel; a single strict-FIFO
// queue keeps the per-msg-id BEGIN-before-END contract intact).
func (s *session) replyCritical(code int, msg string) {
	_ = s.enqueueWrite(writeOp{reply: &replyOp{code: code, msg: msg}}, priorityCritical)
}

// replyMulti queues a multi-line SSIP response.
func (s *session) replyMulti(code int, lines []string, final string) {
	_ = s.enqueueWrite(writeOp{multi: &multiOp{code: code, lines: lines, final: final}}, priorityAdvisory)
}

// replyQueued queues the canonical SPEAK reply with the message id on a
// continuation line.
func (s *session) replyQueued(msgID uint64) {
	s.replyMulti(ssip.CodeOKMessageQueued, []string{itoa64(msgID)}, "OK MESSAGE QUEUED")
}

// event queues an asynchronous 7xx SSIP event frame as ADVISORY. Per
// dispatch.EventSink contract this MUST NOT block; enqueueWrite enforces
// non-blocking semantics and drops + counts on backlog. Use eventCritical
// for terminal events (702 END, 703 CANCELED) whose loss wedges the client.
func (s *session) event(code int, msgID, clientID uint64, indexMark string) {
	_ = s.enqueueWrite(writeOp{event: &eventOp{
		code:      code,
		msgID:     msgID,
		clientID:  clientID,
		indexMark: indexMark,
	}}, priorityAdvisory)
}

// eventCritical queues a terminal 7xx SSIP event frame (702 END, 703
// CANCELED). Tags the writeOp as critical so a drop is accounted against
// CriticalWritesDropped() and logged at ERROR — FIFO ordering on the wire
// is preserved.  MUST NOT block.
func (s *session) eventCritical(code int, msgID, clientID uint64, indexMark string) {
	_ = s.enqueueWrite(writeOp{event: &eventOp{
		code:      code,
		msgID:     msgID,
		clientID:  clientID,
		indexMark: indexMark,
	}}, priorityCritical)
}

// cleanup tears down the session: cancel ctx (so any in-flight enqueue
// returns), tell the dispatcher to drop everything from this client,
// close the writer, close the connection. Idempotent.
func (s *session) cleanup() {
	s.cancel()
	// Dispatcher.CancelClient is non-blocking and idempotent.
	s.srv.dispatcher.CancelClient(s.id)
	// Drop active messages so late-arriving dispatcher callbacks are
	// recognised as unowned and silently dropped by event delivery. Requests
	// still active at teardown are cancelled by CancelClient above; count them
	// as cancelled so accepted == completed + cancelled + failed.
	s.activeMu.Lock()
	for range s.activeMsgs {
		s.srv.metrics.RequestCancelled()
	}
	s.activeMsgs = nil
	s.activeMu.Unlock()
	// Tell the writer to drain its queue and exit, then wait for the
	// drain so a half-flushed reply doesn't end up in the kernel buffer
	// after we close the conn. If the writer was never launched (an early
	// return from run before startWriter — e.g. a binary-version detection
	// failure), skip the join: there is no goroutine to drain, and waiting on
	// writerStarted would block forever.
	if s.writerLaunched {
		<-s.writerStarted
		s.closeWriter()
		<-s.writerDone
	}
	_ = s.conn.Close()
}

// ---- SSIP verb dispatch ----

// handle parses one SSIP command line. Returns true if the session should
// terminate (QUIT/BYE). Errors emitted to the client are best-effort
// queued onto the writer; we never block on a slow client here.
func (s *session) handle(line string) bool {
	verb, args := ssip.SplitCommand(line)
	// voicego-native extension verbs live under the reserved X- namespace
	// (Phase 3.7). They are dispatched BEFORE the standard SSIP switch so they
	// never collide with the speech-dispatcher verb space, and any unknown
	// X-... verb gets the standard 420 ERR UNKNOWN COMMAND from the default
	// case of cmdExtension (never a crash). A stock SSIP client that issues no
	// X- verb is wholly unaffected — execution falls straight through to the
	// standard switch below.
	if strings.HasPrefix(verb, "X-") {
		s.cmdExtension(verb, args)
		return false
	}
	switch verb {
	case "":
		s.reply(ssip.CodeErrInvalidCommand, "ERR NO COMMAND")
	case "HELLO":
		s.reply(ssip.CodeOK, "OK HELLO")
	case "SET":
		s.cmdSet(args)
	case "GET":
		s.cmdGet(args)
	case "SPEAK":
		return s.cmdSpeak()
	case "CHAR", "KEY", "SOUND_ICON":
		// Phase 1D doesn't expose distinct backend handling for these
		// short verbs; treat as a SPEAK of the single argument string.
		//
		// SSML opt-out (2026-06-09 — owner live bug: rhvoice per-char
		// silence). SPEAK respects the session-level SSML_MODE because
		// the client is expected to ship a well-formed SSML envelope in
		// SSML mode. CHAR/KEY/SOUND_ICON ship a SINGLE RAW token
		// (letter, key name like "Up", or sound-icon name) and SSIP §3
		// has no SSML semantics for them — voicego-orca, libspeechd,
		// and Orca all send the raw payload regardless of data_mode.
		// Engines that strictly parse SSML (RHVoice's
		// RHVoice_new_message with message_type=ssml) reject the raw
		// payload as malformed and return NULL → silent BEGIN/END to
		// the client. Force plain-text dispatch for these verbs so the
		// engine always sees a synthesizable token; the wire SSIP
		// SSML_MODE stays in effect for genuine SPEAK requests.
		if len(args) == 0 {
			s.reply(ssip.CodeErrInvalidCommand, "ERR BAD SYNTAX")
			return false
		}
		verbKind := metrics.VerbChar
		switch verb {
		case "KEY":
			verbKind = metrics.VerbKey
		case "SOUND_ICON":
			verbKind = metrics.VerbSoundIcon
		}
		id, err := s.enqueueSpeakOpts(strings.Join(args, " "), enqueueOpts{forcePlainText: true, verb: verbKind})
		if err != nil {
			s.replyEnqueueError(id, err)
			return false
		}
	case "STOP":
		kind, uid, code, msg := parseCancelScope(args, s.id)
		if code != 0 {
			s.reply(code, msg)
			break
		}
		if dispatch.OrderingOn() {
			dispatch.TraceOrdering(s.logger, "session.stop_received", 0, "",
				"client_id", uint64(s.id), "target", uint64(uid), "scope", int(kind))
		}
		s.cancelScope(kind, uid)
		s.reply(ssip.CodeOKStopped, "OK STOPPED")
	case "CANCEL":
		kind, uid, code, msg := parseCancelScope(args, s.id)
		if code != 0 {
			s.reply(code, msg)
			break
		}
		if dispatch.OrderingOn() {
			dispatch.TraceOrdering(s.logger, "session.cancel_received", 0, "",
				"client_id", uint64(s.id), "target", uint64(uid), "scope", int(kind))
		}
		s.cancelScope(kind, uid)
		s.reply(ssip.CodeOKCancelled, "OK CANCELED")
	case "PAUSE", "RESUME":
		// Phase 1D treats PAUSE/RESUME as no-ops at the dispatcher
		// level. The wire-protocol surface stays so libspeechd doesn't
		// trip on the verb during compat testing; behavioural pause is
		// Phase 4 work alongside the SSIP LIST extensions.
		_ = scopeArg(args)
		if verb == "PAUSE" {
			s.reply(ssip.CodeOKPaused, "OK PAUSED")
		} else {
			s.reply(ssip.CodeOKResumed, "OK RESUMED")
		}
	case "BLOCK":
		s.cmdBlock(args)
	case "HISTORY":
		s.cmdHistory(args)
	case "LIST":
		s.cmdList(args)
	case "HELP":
		s.replyMulti(ssip.CodeOKHelpSent, []string{
			"HELLO, SET, GET, SPEAK, CHAR, KEY, SOUND_ICON",
			"STOP, CANCEL, PAUSE, RESUME, BLOCK",
			"HISTORY, LIST, HELP, QUIT, BYE",
		}, "OK HELP SENT")
	case "QUIT", "BYE":
		s.reply(ssip.CodeOKBye, "HAPPY HACKING")
		return true
	default:
		s.reply(ssip.CodeErrUnknownCommand, "ERR UNKNOWN COMMAND")
	}
	return false
}

type cancelScopeKind int

const (
	cancelScopeSelf cancelScopeKind = iota
	cancelScopeAll
	cancelScopeClient
)

// parseCancelScope parses the SSIP STOP/CANCEL scope token: self (default),
// all, or a numeric CLIENT UID (> 0; not a message id). Invalid tokens return
// 410 ERR INVALID PARAM; numeric <= 0 returns 406 ERR ID DOESNT EXIST.
func parseCancelScope(args []string, self types.ClientID) (cancelScopeKind, types.ClientID, int, string) {
	token := "self"
	if len(args) > 0 {
		token = strings.ToLower(args[0])
	}
	switch token {
	case "self":
		return cancelScopeSelf, self, 0, ""
	case "all":
		return cancelScopeAll, 0, 0, ""
	}
	uid, err := strconv.ParseInt(token, 10, 64)
	if err != nil {
		return cancelScopeSelf, 0, ssip.CodeErrInvalidParameter, "ERR INVALID PARAM"
	}
	if uid <= 0 {
		return cancelScopeSelf, 0, ssip.CodeErrIDNotExist, "ERR ID DOESNT EXIST"
	}
	return cancelScopeClient, types.ClientID(uid), 0, ""
}

func (s *session) cancelScope(kind cancelScopeKind, uid types.ClientID) {
	switch kind {
	case cancelScopeAll:
		s.srv.dispatcher.CancelAll()
	case cancelScopeClient:
		s.srv.dispatcher.CancelClient(uid)
	default:
		s.srv.dispatcher.CancelClient(s.id)
	}
}

// cmdSet processes SET. SPEC §7.5 requires clamping, not rejecting, so
// out-of-range numeric parameters silently clamp to their bound.
func (s *session) cmdSet(args []string) {
	if len(args) < 3 {
		s.reply(ssip.CodeErrInvalidCommand, "ERR BAD SYNTAX")
		return
	}
	// scope (args[0]) is honoured as SELF-only; Phase 4 wires ALL.
	_ = strings.ToUpper(args[0])
	param := strings.ToUpper(args[1])
	value := unquote(strings.Join(args[2:], " "))

	switch param {
	case "CLIENT_NAME":
		// SET CLIENT_NAME updates the COSMETIC display name only (3.3.5). On an
		// mTLS session the real client identity is certID (immutable, derived
		// from the cert) — CLIENT_NAME must NOT change it, so a peer with a
		// valid cert cannot impersonate another client. On a non-mTLS session
		// this is the legacy self-asserted name: the dispatcher key is the
		// numeric ClientID and the per-client limit keys on IP/@unix, neither
		// of which CLIENT_NAME ever touched — so behaviour is byte-for-byte
		// unchanged for the plain UNIX/TCP path.
		s.settingsMu.Lock()
		s.displayName = value
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKClientNameSet, "OK CLIENT NAME SET")
	case "PRIORITY":
		p, ok := types.ParsePriority(strings.ToLower(value))
		if !ok {
			s.reply(ssip.CodeErrCouldntSetPriority, "ERR COULDNT SET PRIORITY")
			return
		}
		s.settingsMu.Lock()
		s.priority = p
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKPrioritySet, "OK PRIORITY SET")
	case "OUTPUT_MODULE":
		v := strings.ToLower(value)
		// v2.0.2 BREAKING: an UNKNOWN engine name is refused at SET time with
		// 422 ERR COULDN'T SET OUTPUT MODULE (the canonical speech-dispatcher
		// 4xx for an unsettable output module, msg.h ERR_COULDNT_SET_OUTPUT_MODULE).
		// Prior to v2.0.2 voicegod replied 216 OK to ANY engine name and let the
		// failure surface at SPEAK time (text 703 CANCELED / binary 502) — owner-friendly for "lazy
		// engine warming up", catastrophic for "client typed an obsolete name
		// (e.g. legacy 'espeakng')" because the misconfiguration was hidden
		// from a blind operator until the very moment speech was needed. The
		// renamed espeakng→espeak-ng cut leaves a real risk of stale Orca
		// configs in the wild; surfacing the bad name at SET makes the failure
		// loud and immediate. An empty name (deferred lookup) and a name that
		// matches a managed engine (including DEAD ones; §7.6) still succeed.
		//
		// Empty value is a deferred lookup — clears any prior selection and
		// falls through to defaults.Engine at SPEAK time. This matches the
		// handler comment above ("An empty name (deferred lookup) … still
		// succeed") and matches speech-dispatcher upstream semantics
		// (refs/speech-dispatcher/src/server/parse.c:608-617 — empty arg is
		// accepted at SET; failure surfaces later if at all). Non-empty
		// names are validated against the known-engine catalogue; unknown
		// names get 422 per the deliberate v2.0.2 narrowing (see CHANGELOG).
		if v != "" && !s.isKnownEngineName(v) {
			s.reply(ssip.CodeErrCouldntSetOutputModule, "ERR COULDN'T SET OUTPUT MODULE: unknown module "+strconv.Quote(v)+"; known modules: "+s.knownEnginesHint())
			return
		}
		s.settingsMu.Lock()
		// SSIP has no separate SET ENGINE verb; the OUTPUT_MODULE name IS the
		// engine selector (speech-dispatcher "module" == synthesizer == engine
		// plugin in v2, D1). Per the D1 fix, OUTPUT_MODULE selects the ENGINE
		// ONLY — the audio sink is a global config concern
		// ([defaults].output_module), NOT runtime-selectable. We must NOT write
		// settings.OutputModule here (the old voicego-v2 bug): doing so makes
		// enqueueSpeak resolve the sink to an engine name and 502 dispatch. The
		// sink continues to fall back to defaults.OutputModule in enqueueSpeak.
		s.engineName = v
		s.settingsMu.Unlock()
		// 216 OK is accepted at SET time for a KNOWN engine regardless of its
		// spawn state (§1.6) — a SPEAK to a DEAD engine still fails later (703
		// CANCELED on text, id-carrying 503 ERR ENGINE_DEAD on binary). Reply
		// 216 IMMEDIATELY, then kick a background spawn for a
		// lazy/REGISTERED engine so the cold start overlaps the gap before the
		// first SPEAK (§3.1). KickSpawn is non-blocking and a no-op for an
		// already-spawned/terminal/unknown engine — SET never blocks (Orca-safe).
		s.reply(ssip.CodeOKOutputModuleSet, "OK OUTPUT MODULE SET")
		if err := s.srv.engines.KickSpawn(v); err != nil {
			s.logger.Debug("session: SET OUTPUT_MODULE kick-spawn", "engine", v, "err", err)
		}
	case "LANGUAGE":
		s.settingsMu.Lock()
		s.settings.Language = value
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKLanguageSet, "OK LANGUAGE SET")
	case "VOICE", "SYNTHESIS_VOICE":
		s.settingsMu.Lock()
		s.settings.Voice = value
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKVoiceSet, "OK VOICE SET")
	case "VOICE_TYPE":
		s.settingsMu.Lock()
		s.settings.VoiceType = strings.ToLower(value)
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKVoiceSet, "OK VOICE TYPE SET")
	case "RATE":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.reply(ssip.CodeErrCouldntSetRate, "ERR COULDNT SET RATE")
			return
		}
		s.settingsMu.Lock()
		s.settings.Rate = n
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKRateSet, "OK RATE SET")
	case "PITCH":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.reply(ssip.CodeErrCouldntSetPitch, "ERR COULDNT SET PITCH")
			return
		}
		s.settingsMu.Lock()
		s.settings.Pitch = n
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKPitchSet, "OK PITCH SET")
	case "PITCH_RANGE":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.reply(ssip.CodeErrCouldntSetPitchRange, "ERR COULDNT SET PITCH RANGE")
			return
		}
		s.settingsMu.Lock()
		s.settings.PitchRange = n
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKPitchRangeSet, "OK PITCH RANGE SET")
	case "VOLUME":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.reply(ssip.CodeErrCouldntSetVolume, "ERR COULDNT SET VOLUME")
			return
		}
		s.settingsMu.Lock()
		s.settings.Volume = n
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKVolumeSet, "OK VOLUME SET")
	case "PUNCTUATION":
		p, ok := types.ParsePunctuation(strings.ToLower(value))
		if !ok {
			s.reply(ssip.CodeErrCouldntSetPunctuation, "ERR COULDNT SET PUNCTUATION")
			return
		}
		s.settingsMu.Lock()
		s.settings.Punctuation = p
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKPunctuationSet, "OK PUNCTUATION SET")
	case "SPELLING":
		on := strings.EqualFold(value, "on")
		s.settingsMu.Lock()
		s.settings.SpellingMode = on
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKSpellingSet, "OK SPELLING SET")
	case "CAP_LET_RECOGN":
		s.settingsMu.Lock()
		s.settings.CapLetRecog = strings.ToLower(value)
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKCapLetSet, "OK CAP LET RECOGNITION SET")
	case "SSML_MODE":
		on := strings.EqualFold(value, "on")
		s.settingsMu.Lock()
		s.settings.SsmlMode = on
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKSsmlModeSet, "OK SSML MODE SET")
	case "NOTIFICATION":
		s.reply(ssip.CodeOKNotificationSet, "OK NOTIFICATION SET")
	case "DEBUG":
		s.reply(ssip.CodeOKDebugging, "OK DEBUGGING SET")
	case "PAUSE_CONTEXT":
		s.reply(ssip.CodeOKPauseContextSet, "OK PAUSE CONTEXT SET")
	case "HISTORY":
		s.reply(ssip.CodeOKNotImplemented, "OK BUT NOT IMPLEMENTED -- DOES NOTHING")
	default:
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM")
	}
}

// cmdGet emits one continuation line with the requested setting value.
func (s *session) cmdGet(args []string) {
	if len(args) == 0 {
		s.reply(ssip.CodeErrMissingParameter, "ERR MISSING PARAMETER")
		return
	}
	s.settingsMu.Lock()
	settings := s.settings
	prio := s.priority
	engineName := s.engineName
	s.settingsMu.Unlock()
	var value string
	switch strings.ToUpper(args[0]) {
	case "OUTPUT_MODULE":
		// D1: OUTPUT_MODULE == the engine selector (engineName), not the global
		// sink. GET returns what SET OUTPUT_MODULE set.
		value = engineName
	case "LANGUAGE":
		value = settings.Language
	case "VOICE", "SYNTHESIS_VOICE":
		value = settings.Voice
	case "VOICE_TYPE":
		value = settings.VoiceType
	case "RATE":
		value = itoa(settings.Rate)
	case "PITCH":
		value = itoa(settings.Pitch)
	case "PITCH_RANGE":
		value = itoa(settings.PitchRange)
	case "VOLUME":
		value = itoa(settings.Volume)
	case "PUNCTUATION":
		value = settings.Punctuation.String()
	case "SPELLING":
		if settings.SpellingMode {
			value = "on"
		} else {
			value = "off"
		}
	case "CAP_LET_RECOGN":
		value = settings.CapLetRecog
	case "SSML_MODE":
		if settings.SsmlMode {
			value = "on"
		} else {
			value = "off"
		}
	case "PRIORITY":
		value = prio.String()
	default:
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM")
		return
	}
	s.replyMulti(ssip.CodeOKGet, []string{value}, "OK GET RETURNED")
}

// cmdSpeak reads the SPEAK data block and enqueues a dispatch.Request. The
// idle deadline is re-armed before the data-block read so a client that
// opens SPEAK and then stalls mid-data cannot pin the session forever; a
// client that finishes the block within idleTimeout is unaffected (the read
// loop re-arms the deadline before its next command read). The deadline
// covers the whole block read as one logical read call, per the design's
// "deadline per read call" rule.
// Returns true when the session should terminate — namely when the data-
// block read fails (idle-timeout, EOF, or broken I/O): there is no command
// boundary to recover to, so the session ends rather than looping back to
// ReadCommand (which on an idle-timeout would otherwise grant the stalled
// client a fresh full idle window).
func (s *session) cmdSpeak() bool {
	s.reply(ssip.CodeOKReceivingData, "OK RECEIVING DATA")
	s.armReadDeadline()
	text, err := s.r.ReadData()
	if err != nil {
		if isIdleTimeout(err) {
			s.logger.Info("session: idle timeout during SPEAK data, closing",
				slog.String("peer", s.peerAddr()))
		} else if isFramingViolation(err) {
			// SPEAK count↔data-frame mismatch or an over-cap data frame on a
			// binary connection: unrecoverable framing desync, close.
			s.logger.Warn("session: binary framing violation during SPEAK data, closing",
				"err", err)
		} else if !errors.Is(err, ssip.ErrConnClosed) && !isExpectedReadErr(err) {
			s.logger.Warn("session: SPEAK data read", "err", err)
		}
		return true
	}
	id, err := s.enqueueSpeak(text)
	if err != nil {
		s.replyEnqueueError(id, err)
		return false
	}
	return false
}

// replyEnqueueError reports a dispatcher.Enqueue failure. Enqueue refused the
// request before admission, so no 225 OK MESSAGE QUEUED was queued for it and
// the dispatcher will emit no 7xx events. The failure is therefore delivered as
// the normal synchronous non-2xx reply to the SPEAK/CHAR/KEY/SOUND_ICON command
// (the pre-Sprint-0 contract, which stock clients and voicego-orca's bounded
// retry on 502 ERR QUEUE FULL rely on).
func (s *session) replyEnqueueError(msgID types.MessageID, err error) {
	code := ssip.CodeErrInternal
	msg := "ERR INTERNAL"
	switch {
	case errors.Is(err, dispatch.ErrQueueFull):
		// Observability for owner-facing back-pressure (P3, 2026-06-09). Fast
		// lang/voice nav fans out into many per-(client,engine,voice) triples;
		// any one of them can saturate its bounded queue. Operators need a live
		// log line to correlate "owner felt a stutter" with "which triple is
		// hot".
		s.settingsMu.Lock()
		engine := s.engineName
		voice := s.settings.Voice
		lang := s.settings.Language
		s.settingsMu.Unlock()
		s.logger.Warn("session: triple queue full; refusing SPEAK",
			slog.String("engine", engine),
			slog.String("voice", voice),
			slog.String("lang", lang))
		msg = "ERR QUEUE FULL"
	case errors.Is(err, dispatch.ErrShutdown):
		msg = "ERR SERVER SHUTTING DOWN"
	default:
		s.logger.Warn("session: enqueue SPEAK failed",
			slog.Uint64("msg_id", uint64(msgID)),
			slog.String("err", err.Error()))
	}
	s.reply(code, msg)
}

// enqueueOpts toggles per-verb knobs on the otherwise-shared SPEAK enqueue path
// (see enqueueSpeakOpts). forcePlainText is set by CHAR/KEY/SOUND_ICON so that
// strict-SSML engines (RHVoice) do not reject single-token payloads even when
// the session-level SSML_MODE is on — those SSIP verbs ship raw tokens, not
// SSML markup. See the per-char silence fix dated 2026-06-09 in cmdRun.
type enqueueOpts struct {
	forcePlainText bool
	// verb is the accepted-by-verb metrics label. Zero value is VerbSpeak.
	verb metrics.Verb
}

// enqueueSpeak is the SPEAK-path entry point. CHAR/KEY/SOUND_ICON route through
// enqueueSpeakOpts directly so they can carry forcePlainText without polluting
// the SPEAK call sites.
func (s *session) enqueueSpeak(text string) (types.MessageID, error) {
	return s.enqueueSpeakOpts(text, enqueueOpts{})
}

// enqueueSpeakOpts builds a dispatch.Request from session state and hands it
// off. Returns the new message ID on success.
func (s *session) enqueueSpeakOpts(text string, opts enqueueOpts) (types.MessageID, error) {
	s.settingsMu.Lock()
	settings := s.settings
	prio := s.priority
	engineName := s.engineName
	s.settingsMu.Unlock()

	// Capture the client-requested triple BEFORE any fallback / catalog
	// substitution. These three feed the PART 0 breadcrumb just before
	// dispatcher.Enqueue (see "voicegod: SPEAK resolved" below) so the journal
	// shows BOTH sides of every voice/lang/engine resolution.
	requestedEngine := engineName
	requestedVoice := settings.Voice
	requestedLang := settings.Language

	if engineName == "" {
		engineName = s.srv.defaults.Engine
	}
	outputMod := settings.OutputModule
	if outputMod == "" {
		outputMod = s.srv.defaults.OutputModule
	}
	lang := settings.Language
	if lang == "" {
		lang = s.srv.defaults.Language
	}
	voice := settings.Voice
	if voice == "" {
		voice = s.srv.defaults.Voice
	}

	// v2.0.3 (Bug #5/#6): catalog-aware validation. The dispatcher forwards SSIP
	// params verbatim to the engine plugin (SPEC_V2 §1.7), but a request that
	// names a voice the plugin can't synthesise lands as 502 (or worse, a silent
	// NULL from a C library wrapper — the RHVoice "Russian" case from real-Orca
	// testing 2026-05-31, where Orca's cross-engine voice routing sent
	// espeak-ng's catalog name "Russian" to rhvoice whose voices are person
	// names like "Irina"). Fall back to the plugin's reported defaults before
	// dispatch so the blind owner hears speech even on cross-engine misroutes.
	//
	// This is a deliberate amendment to §1.7: voicegod does not clamp/scale
	// params (still true), but DOES substitute voice/language at SPEAK time when
	// the catalog says the client's pick would 502. Engine selection is left
	// alone — the engine resolution chain above is the ONLY source of truth for
	// which plugin handles this SPEAK.
	if eng := s.srv.engines; eng != nil {
		if cat, ok := eng.Catalog(engineName); ok {
			// LANGUAGE STAGE (capture the client's requested lang BEFORE any
			// substitution — used as the per-language hint for the voice stage).
			requestedLangPreSub := lang

			// Language: if the engine doesn't advertise it, prefer the plugin's
			// default; if that's empty, keep the client's value (the plugin may
			// still handle it — don't lie about availability).
			if lang != "" && !cat.hasLanguage(lang) && cat.DefaultLanguage != "" {
				s.logger.Debug("voicegod: lang not in engine catalog; falling back to plugin default",
					"engine", engineName,
					"requested", lang,
					"fallback", cat.DefaultLanguage)
				lang = cat.DefaultLanguage
			}

			// VOICE STAGE. The substitution tree changed 2026-06-03 (Fix #2 for
			// the piper params-matrix bug). Original v2.0.3 logic substituted
			// voice → cat.DefaultVoice the moment hasVoice(voice, lang) missed,
			// which silently swapped piper's ru_RU-denis-medium for the SINGLE
			// configured en_US-amy-low when the lang-stage already rewrote "ru"
			// to "en-US" — even though the catalog DID have denis (just under
			// "ru-RU"). The new tree:
			//
			//   1. Voice exists in catalog under THIS lang → use as-is.
			//   2. Voice exists in catalog under ANY lang  → keep the requested
			//      voice and align lang to the catalog (the client picked a
			//      specific voice; honour it).
			//   3. Voice unknown but catalog has a per-language default for the
			//      ORIGINALLY requested lang → use that (fixes "client SETs
			//      LANGUAGE=ru with no voice; catalog has no 'ru' but has
			//      'ru-RU' default denis" — see defaultVoiceForLanguage).
			//   4. Else → fall back to the catalog's global DefaultVoice
			//      (preserves the original v2.0.3 RHVoice "Russian" fix).
			//
			// All four branches log the decision so the journal shows the chain.
			if voice != "" {
				switch {
				case cat.hasVoice(voice, lang):
					// Fast path: voice is valid for the (possibly-substituted)
					// lang. No log — the common case shouldn't be noisy.
				case cat.hasVoice(voice, ""):
					// The client specifically named a voice the catalog has,
					// but under a different language than the post-substitution
					// lang. Honour the named voice and ADOPT its catalog
					// language (we already lost the client's lang to the
					// global default above; restoring it here is strictly an
					// improvement).
					adoptedLang := cat.voiceLanguage(voice)
					s.logger.Debug("voicegod: voice valid under different lang; aligning lang to catalog",
						"engine", engineName,
						"voice", voice,
						"prev_lang", lang,
						"adopted_lang", adoptedLang)
					if adoptedLang != "" {
						lang = adoptedLang
					}
				case requestedLangPreSub != "" && cat.defaultVoiceForLanguage(requestedLangPreSub) != "":
					perLangDefault := cat.defaultVoiceForLanguage(requestedLangPreSub)
					s.logger.Debug("voicegod: voice not in engine catalog; using per-language default",
						"engine", engineName,
						"requested", voice,
						"requested_lang", requestedLangPreSub,
						"fallback", perLangDefault)
					voice = perLangDefault
					// The per-lang default IS for requestedLangPreSub by
					// construction — restore lang to match so we don't ship a
					// mismatched (voice, lang) pair downstream.
					if newLang := cat.voiceLanguage(perLangDefault); newLang != "" {
						lang = newLang
					}
				case cat.DefaultVoice != "":
					s.logger.Debug("voicegod: voice not in engine catalog; falling back to plugin default",
						"engine", engineName,
						"requested", voice,
						"fallback", cat.DefaultVoice)
					voice = cat.DefaultVoice
				}
			} else if requestedLangPreSub != "" {
				// No voice requested but a language WAS — the v2.0.3 fast path
				// left voice="" and relied on the engine's per-lang routing,
				// which the piper bug demonstrated does NOT survive a plugin
				// whose single defaultVoice is in the wrong language. If the
				// catalog has a per-lang default for the requested lang, use
				// it — falls back to the existing global default chain when it
				// doesn't.
				if perLangDefault := cat.defaultVoiceForLanguage(requestedLangPreSub); perLangDefault != "" {
					s.logger.Debug("voicegod: empty voice + requested lang; using per-language default",
						"engine", engineName,
						"requested_lang", requestedLangPreSub,
						"fallback", perLangDefault)
					voice = perLangDefault
					if newLang := cat.voiceLanguage(perLangDefault); newLang != "" {
						lang = newLang
					}
				}
			}
		}
	}

	msgID := s.srv.ids.NextMessageID()
	s.markActive(msgID)

	// PART 0 breadcrumb (Layer 1): ONE Debug line per SPEAK that captures both
	// the client-requested triple (engine/voice/lang BEFORE the catalog fallback
	// chain) AND the post-fallback triple actually handed to the dispatcher.
	// Pairs with the per-plugin "<plugin>: received SynthRequest" (Layer 2) and
	// "<plugin>: setVoice → C library" (Layer 3) so a single grep across the
	// journal shows the full requested → resolved → plugin-received → C-passed
	// chain for any given SPEAK.
	s.logger.Debug("voicegod: SPEAK resolved",
		"client_id", uint64(s.id),
		"msg_id", uint64(msgID),
		"requested_engine", requestedEngine,
		"requested_voice", requestedVoice,
		"requested_lang", requestedLang,
		"resolved_engine", engineName,
		"resolved_voice", voice,
		"resolved_lang", lang,
		"text_len", len(text),
	)

	// v2: the dispatcher forwards Text + the SSIP WIRE-scale params VERBATIM to
	// the engine plugin (SPEC_V2 §1.7 — the plugin owns all clamping/native
	// mapping; voicegod does NOT clamp or scale here). OutputMod resolves to the
	// GLOBAL sink (the D1 fix keeps the sink out of SET OUTPUT_MODULE).
	// SSML lane resolution. SPEAK honours the session SSML_MODE; CHAR/KEY/
	// SOUND_ICON force plain text (see enqueueOpts.forcePlainText and the
	// rationale at the cmdRun CHAR/KEY/SOUND_ICON case for the live silence bug
	// this avoids).
	ssml := settings.SsmlMode
	if opts.forcePlainText {
		ssml = false
	}
	req := dispatch.Request{
		ClientID:    s.id,
		Priority:    prio,
		Engine:      engineName,
		Voice:       voice,
		Language:    lang,
		OutputMod:   outputMod,
		MessageID:   msgID,
		Events:      s,
		Text:        text,
		SSML:        ssml,
		Spelling:    settings.SpellingMode,
		Punctuation: settings.Punctuation.String(),
		Params: dispatch.WireParams{
			Rate:   settings.Rate,
			Pitch:  settings.Pitch,
			Volume: settings.Volume,
		},
	}
	// The admission callback runs under the worker's queue lock after the
	// request is admitted and before the worker is woken, so the 225 reply
	// is on the writer channel before any 701/702/703/error event for this
	// message can be queued. On Enqueue failure the callback is not called
	// and the caller sends the synchronous error reply.
	if dispatch.OrderingOn() {
		dispatch.TraceOrdering(s.logger, "session.speak_enqueue", msgID, engineName,
			"client_id", uint64(s.id),
			"voice", voice,
			"lang", lang,
			"text_len", len(text))
	}
	if err := s.srv.dispatcher.Enqueue(s.ctx, req, func() {
		s.srv.metrics.RequestAccepted(opts.verb)
		s.replyQueued(uint64(msgID))
	}); err != nil {
		s.clearActive(msgID)
		return msgID, err
	}
	return msgID, nil
}

// cmdHistory dispatches the HISTORY verb space. Only HISTORY GET CLIENT_ID is
// implemented (v2.0.1) — it is the one HISTORY sub-form required by the
// speech-dispatcher Python client library: SSIPClient._initialize_connection
// (refs/speech-dispatcher equivalent: history_get_client_id in src/server/
// history.c) issues it during the SET CLIENT_NAME → HISTORY GET CLIENT_ID →
// SET NOTIFICATION handshake and reads data[0] as the int client id. Without
// this verb the python-side `int(data[0])` raises IndexError and EVERY
// speechd-based client (Orca plugin, speechd-up, custom SSIPClient users)
// fails to construct an SSIPClient against voicegod. The other HISTORY
// sub-forms (CLIENT_LIST, CLIENT_MESSAGES, LAST, MESSAGE, SORT, cursors,
// SET …) keep the historical 299 "OK BUT NOT IMPLEMENTED" stub so
// libspeechd's enumeration paths still survive.
//
// Wire format reproduces speech-dispatcher byte-for-byte (msg.h
// C_OK_CLIENT_ID = "245", OK_CLIENT_ID_SENT = "245 OK CLIENT ID SENT"):
//
//	HISTORY GET CLIENT_ID
//	245-<client_id>
//	245 OK CLIENT ID SENT
//
// client_id source: the session's own s.id (types.ClientID = uint64),
// already minted at session construction by srv.ids.NextClientID() (an
// atomic counter, see internal/types/idsource.go). Reusing the existing
// per-session id keeps the value (a) unique per session, (b) stable across
// repeated GETs on the same connection, (c) consistent with the same
// numeric id used in 7xx event frames (event.clientID), (d) byte-equivalent
// to upstream's "uid = get_client_uid_by_fd" semantics. NO new counter or
// state field is needed.
func (s *session) cmdHistory(args []string) {
	if len(args) >= 2 &&
		strings.EqualFold(args[0], "GET") &&
		strings.EqualFold(args[1], "CLIENT_ID") {
		s.replyMulti(ssip.CodeOKClientIDSent,
			[]string{itoa64(uint64(s.id))},
			"OK CLIENT ID SENT")
		return
	}
	// Every other HISTORY sub-form keeps the pre-v2.0.1 catch-all 299 stub
	// so libspeechd enumeration paths (HISTORY GET CLIENT_LIST, GET LAST,
	// SORT, etc.) do not error-out the connection. Full HISTORY remains a
	// post-v2 watchlist item.
	s.reply(ssip.CodeOKNotImplemented, "OK BUT NOT IMPLEMENTED")
}

// cmdBlock acknowledges BLOCK BEGIN/END. Phase 1D ignores the boundary;
// per-block grouping is a Phase 4 dispatcher feature.
func (s *session) cmdBlock(args []string) {
	if len(args) == 0 {
		s.reply(ssip.CodeErrMissingParameter, "ERR MISSING PARAMETER")
		return
	}
	switch strings.ToUpper(args[0]) {
	case "BEGIN":
		s.reply(ssip.CodeOKInsideBlock, "OK INSIDE BLOCK")
	case "END":
		s.reply(ssip.CodeOKOutsideBlock, "OK OUTSIDE BLOCK")
	default:
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM")
	}
}

// cmdList handles the LIST verbs (Phase 4.4 / D-V2-6), aggregating the engine
// plugins via the supervisor directory (cached snapshots, §7.6 — no gRPC on the
// SSIP path). OUTPUT_MODULES (and its MODULES alias) emits the enabled engine
// names in the FROZEN speech-dispatcher "250-<name>" / "250 OK MODULE LIST SENT"
// format (engines ARE modules under D1, §7.4). SYNTHESIS_VOICES / LANGUAGES
// report the session's CURRENT engine's voices / languages (§7.5). VOICES (the
// sd symbolic voice-type list) stays a stub — voicego has no symbolic-voice
// mapping, so a made-up list would be a lie. The wire formats reproduce the
// pre-pivot-snapshot exactly; replies go through the encoding-agnostic
// ResponseWriter so they are correct over both text and binary framing.
func (s *session) cmdList(args []string) {
	if len(args) == 0 {
		s.reply(ssip.CodeErrInvalidCommand, "ERR BAD SYNTAX")
		return
	}
	switch strings.ToUpper(args[0]) {
	case "OUTPUT_MODULES", "MODULES":
		// One continuation line per enabled, non-EXCLUDED engine (sorted), then
		// the terminator — wire-identical to sd's "250-<name>" / "250 OK MODULE
		// LIST SENT". DEAD + lazy engines are listed (§7.2, §7.7); EXCLUDED are
		// absent.
		lines := s.engineNames()
		s.replyMulti(ssip.CodeOKModulesListSent, lines, "OK MODULE LIST SENT")
	case "SYNTHESIS_VOICES":
		s.cmdListSynthesisVoices()
	case "LANGUAGES":
		s.cmdListLanguages()
	case "VOICES":
		// LIST VOICES returns the FIXED set of SYMBOLIC voice types defined
		// by upstream speech-dispatcher (MALE1..FEMALE3, CHILD_MALE,
		// CHILD_FEMALE — 8 entries total, verified 2026-06-05 against the
		// host spd installation). Orca's Preferences → Voice → "Voice type"
		// dropdown is populated from this list; previously voicego returned
		// 500 ERR NOT IMPLEMENTED, and Orca surfaced a hard-coded "male"
		// placeholder, hiding the per-engine voice family selector from the
		// owner. The 8 symbolic types are wire-compatible with upstream spd
		// so any client (Orca, spd-say, generic SSIP) sees the same list.
		//
		// SET self VOICE handling is unchanged: voicego stores the value as
		// settings.Voice verbatim, and the synth-time catalog substitution
		// chain (Fix #2 v2.0.3) maps it onto a concrete engine voice. A
		// symbolic value the engine catalogue doesn't know is therefore
		// quietly substituted to the catalog default — no 4xx surfaces and
		// the blind user still hears speech.
		s.cmdListSymbolicVoices()
	default:
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM")
	}
}

// engineNames returns the enabled, non-EXCLUDED engine names sorted — the shared
// source for LIST OUTPUT_MODULES, X-ENGINES, and the unknown-engine hints (so
// the order matches across verbs). A DEAD or never-spawned-lazy engine IS listed
// (§7.2, §7.7); an EXCLUDED engine is filtered out (§7.7).
func (s *session) engineNames() []string {
	all := sortedEngines(s.srv.engines)
	out := make([]string, 0, len(all))
	for _, n := range all {
		if s.srv.engines.IsExcluded(n) {
			continue
		}
		out = append(out, n)
	}
	return out
}

// symbolicVoiceTypes is the FIXED 8-entry list of symbolic voice types
// defined by upstream speech-dispatcher and surfaced as LIST VOICES. The
// list is wire-compatible with the host spd installation (verified by raw
// SSIP probe 2026-06-05: MALE1..FEMALE3, CHILD_MALE, CHILD_FEMALE).
//
// Orca's "Preferences → Voice → Voice type" dropdown is populated from
// this list. Previously voicego returned 500 ERR NOT IMPLEMENTED here,
// and Orca surfaced a single hard-coded "male" placeholder — hiding the
// per-engine voice family selector from the owner (2026-06-05 live test).
var symbolicVoiceTypes = []string{
	"MALE1", "MALE2", "MALE3",
	"FEMALE1", "FEMALE2", "FEMALE3",
	"CHILD_MALE", "CHILD_FEMALE",
}

// cmdListSymbolicVoices implements LIST VOICES: the FIXED set of upstream
// speech-dispatcher symbolic voice types. Single multi-line reply with
// "249-NAME" continuation lines and the canonical "249 OK VOICE LIST SENT"
// terminator — wire-identical to upstream spd (verified 2026-06-05).
//
// The list is independent of the current output module: it is a CLIENT-
// side family selector that Orca maps to a per-engine concrete voice via
// the catalog substitution chain (Fix #2 v2.0.3) at synth time.
func (s *session) cmdListSymbolicVoices() {
	lines := make([]string, 0, len(symbolicVoiceTypes))
	for _, t := range symbolicVoiceTypes {
		lines = append(lines, t)
	}
	s.replyMulti(ssip.CodeOKVoiceListSent, lines, "OK VOICE LIST SENT")
}

// cmdListSynthesisVoices implements LIST SYNTHESIS_VOICES: ALL synthesis voices
// of the session's CURRENT output module (= current engine), one continuation
// line "249-NAME\tLANGUAGE\tVARIANT" (TAB-separated), terminated by "249 OK
// VOICE LIST SENT" — wire-identical to speech-dispatcher (refs/.../parse.c
// parse_list synthesis_voices) and the pre-pivot-snapshot. libspeechd's
// spd_list_synthesis_voices2 strsep's each line on TAB into {name,language,
// variant}, so the TAB separator + field order are load-bearing for Orca.
//
// Empty-field convention (matching upstream module_process.c): a missing
// language or variant emits the literal token "none"; a nameless voice is
// skipped. Source is the CURRENT engine's cached voice list (§7.6), in
// catalogue order.
func (s *session) cmdListSynthesisVoices() {
	cat, ok := s.resolveCurrentCatalog()
	if !ok {
		s.reply(ssip.CodeErrInvalidParameter,
			"ERR INVALID PARAM: no current output module; known modules: "+s.knownEnginesHint())
		return
	}
	lines := make([]string, 0, len(cat.Voices))
	for _, v := range cat.Voices {
		name := v.GetName()
		if name == "" {
			continue // upstream skips a nameless voice
		}
		lang := v.GetLanguage()
		if lang == "" {
			lang = "none"
		}
		variant := v.GetVariant()
		if variant == "" {
			variant = "none"
		}
		lines = append(lines, name+"\t"+lang+"\t"+variant)
	}
	s.replyMulti(ssip.CodeOKVoiceListSent, lines, "OK VOICE LIST SENT")
}

// cmdListLanguages implements LIST LANGUAGES: the CURRENT output module's
// languages, one continuation line "WIRE-CODE HUMAN-NAME" (human name defaults
// to the code when the engine reports none), terminated by "247 OK LANGUAGE LIST
// SENT" (reply code 247 — the lone free slot in upstream's 240–250 LIST family).
// Reproduces the pre-pivot-snapshot format exactly.
func (s *session) cmdListLanguages() {
	cat, ok := s.resolveCurrentCatalog()
	if !ok {
		s.reply(ssip.CodeErrInvalidParameter,
			"ERR INVALID PARAM: no current output module; known modules: "+s.knownEnginesHint())
		return
	}
	lines := make([]string, 0, len(cat.Languages))
	for _, l := range cat.Languages {
		name := l.GetName()
		if name == "" {
			name = l.GetCode()
		}
		lines = append(lines, l.GetCode()+" "+name)
	}
	s.replyMulti(ssip.CodeOKLanguageListSent, lines, "OK LANGUAGE LIST SENT")
}

// resolveCurrentCatalog returns the cached catalog for the session's CURRENT
// output module (= current engine, §7.6). Resolution: the session's engineName
// (SET OUTPUT_MODULE; defaults to the server default engine at construction); if
// that is absent from the directory, fall back to the server default engine.
// ok=false → the caller emits an actionable 4xx. engineName is read under
// settingsMu (SET OUTPUT_MODULE writes it under the same lock).
func (s *session) resolveCurrentCatalog() (EngineCatalogSnapshot, bool) {
	s.settingsMu.Lock()
	current := s.engineName
	s.settingsMu.Unlock()

	if current != "" {
		if cat, ok := s.srv.engines.Catalog(current); ok {
			return cat, true
		}
	}
	if def := s.srv.defaults.Engine; def != "" && def != current {
		if cat, ok := s.srv.engines.Catalog(def); ok {
			return cat, true
		}
	}
	return EngineCatalogSnapshot{}, false
}

// ---- voicego X- extension verbs (Phase 3.7) ----

// cmdExtension dispatches the reserved X- namespace. verb is the upper-cased
// verb (already known to start with "X-"). Only the two implemented verbs are
// recognised; any other X-... verb falls through to the standard
// 420 ERR UNKNOWN COMMAND path — identical to an unknown standard verb, so a
// client probing extensions gets a clean error, never a crash, in either
// framing. The handlers emit replies via the encoding-agnostic ResponseWriter,
// so each verb is written ONCE and is automatically correct over both text and
// binary framing (framing is orthogonal to dispatch, per Phase 3.4).
func (s *session) cmdExtension(verb string, args []string) {
	switch verb {
	case "X-PING":
		s.cmdXPing(args)
	case "X-CAPABILITIES":
		s.cmdXCapabilities()
	case "X-ENGINES":
		s.cmdXEngines()
	case "X-LANGUAGES":
		s.cmdXLanguages(args)
	case "X-VOICES":
		s.cmdXVoices(args)
	default:
		s.reply(ssip.CodeErrUnknownCommand, "ERR UNKNOWN COMMAND")
	}
}

// cmdXPing answers an X-PING liveness probe with a single-line success reply.
//
//	X-PING          → "280 PONG"
//	X-PING <token>  → "280 PONG <token>"   (token echoed for client correlation)
//
// The token is treated as ONE opaque arg (args[0]); any extra args are ignored
// (parse-safe), so a sloppy client never trips an error. The token is echoed
// verbatim as the trailing word of the reply message; SSIP reply messages are
// single-line and CRLF is impossible here because SplitCommand tokenised the
// command line (no embedded CRLF survives in a token).
//
// State gating: X-PING is allowed at any point in the session, including
// PRE-HELLO. This is deliberate and safe — voicego's HELLO is a stateless ack
// that gates nothing (the audit: "No handshake state; just acks"), so every
// existing verb already works pre-HELLO; a liveness check on a fresh connection
// is exactly the intended use, touches no session state, and enqueues no work.
func (s *session) cmdXPing(args []string) {
	if len(args) == 0 {
		s.reply(ssip.CodeOKPong, "PONG")
		return
	}
	s.reply(ssip.CodeOKPong, "PONG "+args[0])
}

// cmdXCapabilities emits the X-CAPABILITIES multi-line reply: one capability
// per continuation line in a stable "key: value" shape, then the
// "281 OK CAPABILITIES" terminator (HELP/LIST-style continuation framing).
//
// The content reflects ACTUAL runtime state from the immutable capability
// snapshot the server computed at construction (s.srv.caps) — no hardcoded
// claims. Keys emitted (stable, machine-parseable):
//
//	version: <server version>
//	framing: text
//	framing: binary; format=<n>; max_frame_size=<bytes>
//	transport: <name>; tls=<true|false>   (one line per bound transport)
//	mtls: <true|false>
//	extension: X-PING
//	extension: X-CAPABILITIES
//
// Every value is a single token shape with no CRLF, so it is safe in both text
// (CRLF-delimited) and binary (length-framed) modes. Allocation here is on the
// cold control path (a client rarely asks for capabilities), not a hot path, so
// building the slice per call is fine.
func (s *session) cmdXCapabilities() {
	caps := s.srv.caps
	engines := s.engineNames()
	lines := make([]string, 0, 9+len(caps.Transports)+len(engines))
	lines = append(lines, "version: "+caps.Version)
	lines = append(lines, "framing: text")
	lines = append(lines, "framing: binary; format="+itoa(caps.BinaryFormatVersion)+"; max_frame_size="+itoa(caps.MaxFrameSize))
	for _, t := range caps.Transports {
		lines = append(lines, "transport: "+t.Name+"; tls="+boolStr(t.TLS))
	}
	lines = append(lines, "mtls: "+boolStr(caps.MTLS))
	// One engine line per enabled, non-EXCLUDED engine (sorted). Mirrors LIST
	// OUTPUT_MODULES / X-ENGINES (engines are modules under D1).
	for _, e := range engines {
		lines = append(lines, "engine: "+e)
	}
	lines = append(lines, "extension: X-PING")
	lines = append(lines, "extension: X-CAPABILITIES")
	lines = append(lines, "extension: X-ENGINES")
	lines = append(lines, "extension: X-LANGUAGES")
	lines = append(lines, "extension: X-VOICES")
	s.replyMulti(ssip.CodeOKCapabilities, lines, "OK CAPABILITIES")
}

// cmdXEngines emits the X-ENGINES introspection reply: one continuation line per
// enabled, non-EXCLUDED engine, then "282 OK ENGINE LIST SENT". Reproduces the
// pre-pivot-snapshot format exactly:
//
//	282-<name> enabled[ default]
//	...
//	282 OK ENGINE LIST SENT
//
// Per line: NAME, the literal "enabled" (every listed engine is enabled — a DEAD
// or never-spawned-lazy engine is still listed/selectable, §7.2/§7.7; EXCLUDED
// engines are absent), then "default" appended ONLY on the [defaults].engine.
// (The FROZEN wire has no "dead" field; a DEAD engine's dead-ness is host-side
// observability only, §7.6/D-V2-5, so it reads "enabled" here.)
func (s *session) cmdXEngines() {
	names := s.engineNames()
	lines := make([]string, 0, len(names))
	for _, n := range names {
		line := n + " enabled"
		if n == s.srv.defaultEngine {
			line += " default"
		}
		lines = append(lines, line)
	}
	s.replyMulti(ssip.CodeOKEngineList, lines, "OK ENGINE LIST SENT")
}

// cmdXLanguages emits the X-LANGUAGES <engine> reply: one continuation line per
// language (wire code + human name), then "283 OK LANGUAGE LIST SENT".
// Reproduces the pre-pivot-snapshot format. A lazy engine before first spawn has
// an empty sub-catalog (§7.7), so this lists nothing for it (still 283 OK).
//
//	283-<wire-code> <human-name>
//	...
//	283 OK LANGUAGE LIST SENT
func (s *session) cmdXLanguages(args []string) {
	if len(args) == 0 {
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM: X-LANGUAGES requires an engine name")
		return
	}
	cat, ok := s.lookupEngineCatalog(args[0])
	if !ok {
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM: unknown engine "+args[0]+"; known engines: "+s.knownEnginesHint())
		return
	}
	lines := make([]string, 0, len(cat.Languages))
	for _, l := range cat.Languages {
		name := l.GetName()
		if name == "" {
			name = l.GetCode()
		}
		lines = append(lines, l.GetCode()+" "+name)
	}
	s.replyMulti(ssip.CodeOKLanguageList, lines, "OK LANGUAGE LIST SENT")
}

// cmdXVoices emits the X-VOICES <engine> <language> reply: one continuation line
// per voice for that language, then "284 OK VOICE LIST SENT". Reproduces the
// pre-pivot-snapshot format:
//
//	284-<name> <gender> <preloaded|lazy>[ quality=N]
//	...
//	284 OK VOICE LIST SENT
//
// Per line: voice NAME, GENDER ("male"/"female", or "unknown"), then the
// load-state token. NOTE (v2): the plugin catalog (proto Voice) does NOT carry
// preloaded/quality (the host holds no per-engine load metadata, §1.7), so the
// load-state token is always "lazy" and the quality token is omitted — the
// FROZEN column structure is preserved (an SSIP client parses the columns it
// recognises), the absent optional data simply does not appear.
func (s *session) cmdXVoices(args []string) {
	if len(args) == 0 {
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM: X-VOICES requires an engine name and a language")
		return
	}
	cat, ok := s.lookupEngineCatalog(args[0])
	if !ok {
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM: unknown engine "+args[0]+"; known engines: "+s.knownEnginesHint())
		return
	}
	if len(args) < 2 {
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM: X-VOICES requires a language; available: "+languagesHint(cat))
		return
	}
	lang := args[1]
	if !cat.hasLanguage(lang) {
		s.reply(ssip.CodeErrInvalidParameter, "ERR INVALID PARAM: engine "+args[0]+" has no language "+lang+"; available: "+languagesHint(cat))
		return
	}
	voices := cat.voicesForLanguage(lang)
	lines := make([]string, 0, len(voices))
	for _, v := range voices {
		gender := v.GetGender()
		if gender == "" {
			gender = "unknown"
		}
		lines = append(lines, v.GetName()+" "+gender+" lazy")
	}
	s.replyMulti(ssip.CodeOKVoiceList, lines, "OK VOICE LIST SENT")
}

// lookupEngineCatalog returns the cached catalog for an enabled, non-EXCLUDED
// engine. An unknown OR EXCLUDED name returns ok=false (the caller maps both to
// the same 4xx, matching the pre-pivot-snapshot behaviour where disabled engines
// were absent).
func (s *session) lookupEngineCatalog(name string) (EngineCatalogSnapshot, bool) {
	if s.srv.engines.IsExcluded(name) {
		return EngineCatalogSnapshot{}, false
	}
	return s.srv.engines.Catalog(name)
}

// knownEnginesHint renders the enabled engine names as a comma-separated hint
// for an unknown-engine 4xx (order matches X-ENGINES / LIST OUTPUT_MODULES).
func (s *session) knownEnginesHint() string {
	return strings.Join(s.engineNames(), ", ")
}

// isKnownEngineName reports whether name resolves to a managed engine in the
// EngineDirectory snapshot. DEAD and never-spawned-lazy engines are KNOWN
// (their names still appear in §7.6 catalog + LIST OUTPUT_MODULES); only an
// EXCLUDED engine is filtered out (§7.7) — an excluded engine name is treated
// as unknown for SET purposes so a client cannot pin a session to a permanently
// failed plugin. An empty name is unknown.
//
// Hot path: called per SET OUTPUT_MODULE; the directory is a cached snapshot
// so this is allocation-free past the small []string scratch in engineNames.
func (s *session) isKnownEngineName(name string) bool {
	if name == "" {
		return false
	}
	for _, n := range s.engineNames() {
		if n == name {
			return true
		}
	}
	return false
}

// languagesHint renders an engine's wire-code languages as a comma-separated
// hint for an unsupported-language 4xx, in catalogue order.
func languagesHint(cat EngineCatalogSnapshot) string {
	return strings.Join(cat.languageCodes(), ", ")
}

// boolStr renders a bool as the stable lower-case token used in capability
// values.
func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// ---- dispatch.EventSink implementation ----
//
// Callbacks fire from the triple worker goroutine. They MUST NOT block
// (DESIGN_PHASE1 §2.3) — each method enqueues a writeOp and returns. The 225
// admission callback runs under the dispatcher's queue lock before the worker
// is woken, so no 701/702/703 frame for a message can precede its 225 reply.

// OnBegin emits a 701 BEGIN event for msgID.
func (s *session) OnBegin(msgID types.MessageID) {
	s.event(ssip.CodeEventBegin, uint64(msgID), uint64(s.id), "")
}

// OnEnd emits a 702 END event and clears the message from the active set.
// END is the SSIP completion notification for a message: a client-side
// say_all loop waits for it before advancing to the next chunk. Tagged
// priorityCritical so a drop on a saturated writer queue is accounted
// against CriticalWritesDropped() and logged at ERROR — wire ordering
// (BEGIN before END on the same msg id) is preserved by the single FIFO
// writer channel; the priority tag is for drop accounting only.
func (s *session) OnEnd(msgID types.MessageID) {
	if !s.takeActive(msgID) {
		return
	}
	s.srv.metrics.RequestCompleted()
	s.eventCritical(ssip.CodeEventEnd, uint64(msgID), uint64(s.id), "")
}

// OnCancel emits a 703 CANCELED event and clears the message. Like END,
// CANCELED is a terminal completion notification — the client is waiting
// for one of {END, CANCELED} per active msg id (binary sessions may instead
// receive an id-carrying 5xx ERR reply). Priority-tagged as critical for drop
// accounting.
func (s *session) OnCancel(msgID types.MessageID) {
	if !s.takeActive(msgID) {
		return
	}
	s.srv.metrics.RequestCancelled()
	s.eventCritical(ssip.CodeEventCancelled, uint64(msgID), uint64(s.id), "")
}

// OnIndexMark emits a 700 INDEX_MARK event.
func (s *session) OnIndexMark(msgID types.MessageID, name string) {
	s.event(ssip.CodeEventIndexMark, uint64(msgID), uint64(s.id), name)
}

// OnError surfaces a SPEAK-time synthesis failure (SPEC_V2 §1.6). The SPEAK
// itself already returned 225 OK MESSAGE QUEUED (the FROZEN queued model), so
// the failure is delivered asynchronously as a terminal notification for the
// message. Text sessions receive the 7xx-safe 703 CANCELED event (stock
// libspeechd / Python speechd 0.12.0 clients treat every non-7xx line as the
// reply to their next command). Binary-framing sessions receive the
// id-carrying 5xx reply: a DEAD engine (dispatch.ErrEngineDead, refused before
// any gRPC call) → 503 ERR ENGINE_DEAD; every other plugin-layer failure (synth
// INTERNAL, crash mid-stream, deadline, unknown voice) → 502 ERR INTERNAL. The
// error cause is always logged.
func (s *session) OnError(msgID types.MessageID, err error) {
	if !s.takeActive(msgID) {
		return
	}
	s.srv.metrics.RequestFailed(dispatch.ErrorClassOf(err))
	code := ssip.CodeErrInternal
	msg := "ERR INTERNAL"
	if dispatch.IsEngineDead(err) {
		code = ssip.CodeErrEngineDead
		msg = "ERR ENGINE_DEAD"
	}
	errStr := "<nil>"
	if err != nil {
		errStr = err.Error()
	}
	s.logger.Warn("session: dispatcher error",
		slog.Uint64("msg_id", uint64(msgID)),
		slog.Int("code", code),
		slog.String("err", errStr))
	s.asyncError(msgID, code, msg)
}

// asyncError delivers a terminal failure for msgID without desynchronising
// stock text SSIP clients. Binary-framing sessions get the id-carrying 5xx
// reply unchanged (the continuation line names the failed message). Text
// sessions must not emit an unsolicited non-7xx line: libspeechd / Python
// speechd 0.12.0 treat every non-7xx line as the reply to their next command,
// shifting every subsequent reply by one. Emit the terminal 703 CANCELED event
// for the msgID instead; the error cause stays in the log.
func (s *session) asyncError(msgID types.MessageID, code int, msg string) {
	if !s.binaryMode {
		s.eventCritical(ssip.CodeEventCancelled, uint64(msgID), uint64(s.id), "")
		return
	}
	_ = s.enqueueWrite(writeOp{multi: &multiOp{code: code, lines: []string{itoa64(uint64(msgID))}, final: msg}}, priorityCritical)
}

// ---- active message tracking ----

func (s *session) markActive(msgID types.MessageID) {
	s.activeMu.Lock()
	if s.activeMsgs != nil {
		s.activeMsgs[msgID] = struct{}{}
	}
	s.activeMu.Unlock()
}

func (s *session) clearActive(msgID types.MessageID) {
	s.activeMu.Lock()
	if s.activeMsgs != nil {
		delete(s.activeMsgs, msgID)
	}
	s.activeMu.Unlock()
}

// takeActive returns true iff msgID was in the active set; the entry is
// removed atomically.
func (s *session) takeActive(msgID types.MessageID) bool {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.activeMsgs == nil {
		return false
	}
	if _, ok := s.activeMsgs[msgID]; !ok {
		return false
	}
	delete(s.activeMsgs, msgID)
	return true
}
