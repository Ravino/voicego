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
	"unicode/utf8"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/metrics"
	"voicego/internal/safego"
	"voicego/internal/ssip"
	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apitransport "voicego/pkg/api/transport"
)

// minReaderBufferSize caps the eager per-session bufio.Reader buffer at 64 KiB
// (a session reader is sized min(srv.maxFrameSize, 64 KiB)). Lines longer than
// the buffer are accumulated across fragments by ssip.ReaderLimited up to the
// configured max_frame_size, so gorca's >4 KiB SPEAK bodies still fit while an
// idle connection does not allocate ~1 MiB up front.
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

	// maxDataBytes is the total decoded SPEAK data-body cap (bytes) for a
	// text-mode data block, > 0. Carried from [ssip.limits].max_data_bytes
	// via config.DefaultsSection.MaxDataBytes; defaults to
	// config.DefaultMaxDataBytes when unset. Binary data frames are bounded by
	// maxFrameSize (and config validation keeps maxDataBytes >= maxFrameSize).
	maxDataBytes int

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
	// goroutine. cleanup consults it so that an early return from run — before
	// the writer is ever launched (e.g. a binary-version detection failure) —
	// does not block forever on <-writerStarted. Atomic because the
	// critical-drop close helper may inspect it from another goroutine.
	writerLaunched atomic.Bool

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
	// notifyMask is the per-session SET NOTIFICATION subscription mask
	// (default 0 = no events, matching upstream speech-dispatcher). It is
	// snapshotted into each admitted message (Request.Notify) so a later SET
	// never changes an already-queued message's subscription.
	notifyMask types.NotifyMask
	// punctSet distinguishes an explicit SET PUNCTUATION from the zero-value
	// default (PunctNone). When false the snapshot forwards "" so the engine
	// plugin's TOML punctuation default (operator config) stays in effect;
	// an explicit SET PUNCTUATION none forwards "none" and overrides it.
	punctSet bool
	// Explicit-setting masks for fields mirrored in [defaults]. Unset fields
	// follow the live RuntimeSnapshot so a reload changes omitted request
	// fields and GET output without mutating explicit session settings
	// (ADR-0017 §7.5). All guarded by settingsMu.
	languageSet  bool
	voiceSet     bool
	voiceTypeSet bool
	rateSet      bool
	pitchSet     bool
	volumeSet    bool
	// debug and pauseContext record SET DEBUG / SET PAUSE_CONTEXT values
	// (validated; GET does not expose them, matching upstream).
	debug        bool
	pauseContext int
	// criticalCloseOnce ensures a critical-frame drop closes the connection
	// at most once.
	criticalCloseOnce sync.Once
	// drainOnce ensures a DrainSessions wakeup (read-deadline poke) runs once.
	drainOnce sync.Once
	// displayName is the cosmetic client label. On an mTLS session it starts as
	// the leaf CN and SET CLIENT_NAME updates ONLY this (never certID). On a
	// non-mTLS session it is the self-asserted CLIENT_NAME (legacy behaviour).
	displayName string
	priority    types.Priority
	// blockGID is the active BLOCK group ID for this connection (0 = outside,
	// ADR-0009 §7.2). Session reader goroutine only.
	blockGID uint64
	// engineName is the dispatcher.Request.Engine selector. SSIP does not
	// expose a SET ENGINE verb; SET OUTPUT_MODULE updates ONLY this field
	// (frozen D1: OUTPUT_MODULE == engine in the SSIP wire model). The sink is
	// never selected by SSIP; the dispatcher resolves it per request as
	// Request.OutputMod > engine output_module override > [defaults].
	// It holds ONLY an explicit session pin (empty means defer to the current
	// RuntimeSnapshot Defaults.Engine, so live default changes apply to omitted
	// request fields without mutating explicit session settings).
	engineName string
	// cmdSnap is the RuntimeSnapshot captured once at command start (nil
	// outside a command handler, in which case snapshot() loads the current
	// one). The session read loop is single-goroutine, so no lock is needed.
	cmdSnap *RuntimeSnapshot

	// activeMu guards activeMsgs which tracks in-flight message IDs and the
	// notification mask snapshotted for each at admission. It suppresses
	// duplicate terminal events and gates event emission on the snapshot.
	activeMu   sync.Mutex
	activeMsgs map[types.MessageID]types.NotifyMask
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
	// Cap the eager per-session read buffer at 64 KiB (min(maxFrameSize,
	// minReaderBufferSize)) so an idle connection allocates ~64 KiB rather
	// than the full 1 MiB max_frame_size. The text reader accumulates
	// fragments up to maxFrameSize (ssip.NewReaderLimited), so long SPEAK
	// lines/bodies still work under the same configured cap.
	readBufSize := srv.maxFrameSize
	if readBufSize > minReaderBufferSize {
		readBufSize = minReaderBufferSize
	}
	br := bufio.NewReaderSize(conn, readBufSize)
	bw := bufio.NewWriter(conn)
	snap := srv.snapshot()
	maxDataBytes := snap.Defaults.MaxDataBytes
	if maxDataBytes <= 0 {
		maxDataBytes = config.DefaultMaxDataBytes
	}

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
		maxDataBytes: maxDataBytes,
		// r/w are assigned ONCE in run after the encoding is decided (see
		// selectEncoding), before the writer goroutine starts. Leaving them
		// nil here is intentional: run is the first and only writer.
		writeCh:       make(chan writeOp, writeChCap),
		writeClose:    make(chan struct{}),
		writerDone:    make(chan struct{}),
		writerStarted: make(chan struct{}),
		settings:      defaultsToWire(snap.Defaults),
		priority:      types.PriorityMessage,
		activeMsgs:    make(map[types.MessageID]types.NotifyMask),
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

// effectiveSettingsLocked overlays the live snapshot defaults onto fields the
// session has not explicitly SET. Caller holds settingsMu.
func (s *session) effectiveSettingsLocked(snap *RuntimeSnapshot) types.WireSettings {
	out := s.settings
	var d config.DefaultsSection
	if snap != nil {
		d = snap.Defaults
	}
	if !s.languageSet {
		out.Language = types.NormalizeLanguageTag(d.Language)
	}
	if s.voiceTypeSet {
		out.Voice = ""
	} else if !s.voiceSet {
		out.Voice = d.Voice
	}
	if !s.rateSet {
		out.Rate = d.Params.Rate
	}
	if !s.pitchSet {
		out.Pitch = d.Params.Pitch
	}
	if !s.volumeSet {
		out.Volume = d.Params.Volume
	}
	return out
}

// defaultsToWire converts the TOML [defaults] block into the wire-shape
// settings every new session starts from.
func defaultsToWire(d config.DefaultsSection) types.WireSettings {
	return types.WireSettings{
		// OutputModule is a reserved explicit session sink pin (no SSIP verb
		// sets it in v2.3). Leave it empty so the dispatcher resolves the
		// effective engine's override or [defaults].output_module per request.
		Language: types.NormalizeLanguageTag(d.Language),
		Voice:    d.Voice,
		Rate:     d.Params.Rate,
		Pitch:    d.Params.Pitch,
		Volume:   d.Params.Volume,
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
			if errors.Is(err, ssip.ErrLineTooLong) {
				// Text line exceeded the configured max_frame_size cap.
				s.logger.Warn("session: text line exceeds max_frame_size, closing",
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
		s.logDebugCommand(line)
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
	prev := s.cmdSnap
	s.cmdSnap = s.srv.snapshot()
	defer func() { s.cmdSnap = prev }()
	return s.handle(line)
}

// snapshot returns the RuntimeSnapshot captured for the current command, or
// the server's current snapshot outside a command handler.
func (s *session) snapshot() *RuntimeSnapshot {
	if s.cmdSnap != nil {
		return s.cmdSnap
	}
	return s.srv.snapshot()
}

// engineListed reports whether name is a currently listed (known and not
// EXCLUDED) engine in the directory.
func engineListed(dir EngineDirectory, name string) bool {
	if dir == nil || name == "" || dir.IsExcluded(name) {
		return false
	}
	for _, n := range dir.Engines() {
		if n == name {
			return true
		}
	}
	return false
}

// enginePresent reports whether name is still listed in the directory
// snapshot (including DEAD/lazy). An EXCLUDED name is hidden and behaves like
// an absent engine for effective-engine resolution and request defaulting; a
// session pin to it is retained (not cleared), so a later reload that
// reintroduces the engine makes the pin effective again.
func enginePresent(dir EngineDirectory, name string) bool {
	return engineListed(dir, name)
}

// pinnedEngine returns the explicit session engine pin when it is currently
// listed in snap, or "" when the pin is absent, EXCLUDED, or removed (the
// caller then uses snap.Defaults.Engine). The pin itself is never mutated, so
// a later reload that reintroduces the engine makes the pin effective again.
func (s *session) pinnedEngine(snap *RuntimeSnapshot) string {
	s.settingsMu.Lock()
	name := s.engineName
	s.settingsMu.Unlock()
	if !enginePresent(snap.Engines, name) {
		return ""
	}
	return name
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
	// Text mode: bounded line accumulation up to the max-frame cap and a
	// bounded total SPEAK data body (max_data_bytes).
	s.r = ssip.NewReaderLimitedWithMaxData(s.br, s.maxFrameSize, s.maxDataBytes)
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
	s.writerLaunched.Store(true)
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
		if pri == priorityCritical {
			// A dropped reply / terminal frame would leave the client
			// hanging on a reply or message id: poison the session and close
			// the connection so it observes EOF instead of a silent stall
			// (conformance contract C-7 / G14).
			s.beginCriticalDropClose()
		}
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

// criticalDrainTimeout bounds how long the critical-drop close helper waits
// for the writer goroutine to drain already-queued frames after a critical
// frame was dropped before it closes the connection to unblock a stalled peer.
const criticalDrainTimeout = 100 * time.Millisecond

// writerDrainTimeout bounds how long cleanup waits for the writer goroutine to
// flush queued frames before falling back to closing the connection. A peer
// that stopped reading can leave the writer blocked in a conn write; without
// this bound, cleanup's writer join would pin the session (and its goroutine)
// until the peer went away.
const writerDrainTimeout = 250 * time.Millisecond

// beginCriticalDropClose implements the C-7 writer drop policy: a critical
// frame (any command reply, 225/2xx terminator, 702 END, 703 CANCELED, binary
// 5xx) dropped because writeCh was full cannot be silently ignored, or a
// client-side say_all / command loop would hang. The session is poisoned:
// further writes are refused (writeClose closed), the writer drains what it
// can, and then the connection is closed so the client observes EOF. Runs at
// most once per session.
func (s *session) beginCriticalDropClose() {
	s.criticalCloseOnce.Do(func() {
		s.closeWriter()
		go func() {
			if s.writerLaunched.Load() {
				select {
				case <-s.writerDone:
				case <-time.After(criticalDrainTimeout):
				}
			}
			s.cancel()
			_ = s.conn.Close()
		}()
	})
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
	_ = s.enqueueWrite(writeOp{reply: &replyOp{code: code, msg: msg}}, priorityCritical)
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
	_ = s.enqueueWrite(writeOp{multi: &multiOp{code: code, lines: lines, final: final}}, priorityCritical)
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

// hasActiveMessages reports whether the session has in-flight dispatcher
// messages (activeMsgs tracks admitted through terminal events).
func (s *session) hasActiveMessages() bool {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	return len(s.activeMsgs) > 0
}

// triggerDrain wakes an idle session's ReadCommand so its run loop exits and
// cleanup flushes the writer before closing the connection.
func (s *session) triggerDrain() {
	s.drainOnce.Do(func() {
		if s.nc != nil {
			_ = s.nc.SetReadDeadline(time.Now())
			return
		}
		_ = s.conn.Close()
	})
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
	if s.writerLaunched.Load() {
		<-s.writerStarted
		s.closeWriter()
		timer := time.NewTimer(writerDrainTimeout)
		select {
		case <-s.writerDone:
			timer.Stop()
		case <-timer.C:
			// The peer is not reading (or the write is otherwise stuck).
			// Closing the conn unblocks the writer's pending write so the
			// drain finishes and the join below cannot hang.
			_ = s.conn.Close()
			<-s.writerDone
		}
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
	// In-block gate (ADR-0009 §7.3): upstream parser-table compatibility.
	// These verbs are refused on verb recognition, before argument parsing or
	// scope validation, while this connection is inside a BLOCK.
	if s.blockGID != 0 {
		switch verb {
		case "HISTORY", "STOP", "CANCEL", "PAUSE", "RESUME", "LIST", "GET", "HELP":
			s.reply(ssip.CodeCanonicalNotAllowedInsideBlock, "ERR NOT ALLOWED INSIDE BLOCK")
			return false
		}
	}
	switch verb {
	case "":
		s.replyBadSyntax()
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
			s.replyErr(ssip.CodeCanonicalMissingParameter, ssip.CodeErrInvalidCommand,
				"ERR MISSING PARAMETER", "ERR BAD SYNTAX")
			return false
		}
		// G13: only the FIRST parameter is the payload (upstream NO_CONV
		// parser). Validate it as UTF-8 and apply the upstream CHAR/KEY
		// "space" -> " " token mapping before dispatch.
		arg := args[0]
		if !utf8.ValidString(arg) {
			s.replyErr(ssip.CodeCanonicalInvalidEncoding, ssip.CodeErrInvalidEncoding,
				"ERR INVALID ENCODING", "ERR INVALID ENCODING")
			return false
		}
		if (verb == "CHAR" || verb == "KEY") && arg == "space" {
			arg = " "
		}
		verbKind := metrics.VerbChar
		kind := types.MsgChar
		switch verb {
		case "KEY":
			verbKind = metrics.VerbKey
			kind = types.MsgKey
		case "SOUND_ICON":
			verbKind = metrics.VerbSoundIcon
			kind = types.MsgSoundIcon
		}
		id, err := s.enqueueSpeakOpts(arg, enqueueOpts{forcePlainText: true, verb: verbKind, kind: kind})
		if err != nil {
			s.replyEnqueueError(id, err)
			return false
		}
	case "STOP":
		scope, serr := s.parseScopeArgs(args)
		if serr != nil {
			s.reply(serr.code, serr.msg)
			break
		}
		if dispatch.OrderingOn() {
			dispatch.TraceOrdering(s.logger, "session.stop_received", 0, "",
				"client_id", uint64(s.id), "target", uint64(scope.UID), "scope", int(scope.Kind))
		}
		s.stopScope(scope)
		s.reply(ssip.CodeOKStopped, "OK STOPPED")
	case "CANCEL":
		scope, serr := s.parseScopeArgs(args)
		if serr != nil {
			s.reply(serr.code, serr.msg)
			break
		}
		if dispatch.OrderingOn() {
			dispatch.TraceOrdering(s.logger, "session.cancel_received", 0, "",
				"client_id", uint64(s.id), "target", uint64(scope.UID), "scope", int(scope.Kind))
		}
		s.cancelScope(scope)
		s.reply(ssip.CodeOKCancelled, "OK CANCELED")
	case "PAUSE", "RESUME":
		// Real PAUSE/RESUME (ADR-0008 §2.1): shared scope grammar with
		// STOP/CANCEL; update the dispatcher pause gate for every live target
		// session, then acknowledge. Replies acknowledge the gate and never
		// wait for audio/engine work.
		scope, serr := s.parseScopeArgs(args)
		if serr != nil {
			s.reply(serr.code, serr.msg)
			break
		}
		if dispatch.OrderingOn() {
			dispatch.TraceOrdering(s.logger, "session.pause_verb", 0, "",
				"client_id", uint64(s.id), "target", uint64(scope.UID), "scope", int(scope.Kind), "verb", verb)
		}
		if verb == "PAUSE" {
			s.pauseScope(scope)
			s.reply(ssip.CodeOKPaused, "OK PAUSED")
		} else {
			s.resumeScope(scope)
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
		s.replyUnknownCommand()
	}
	return false
}

// ---- reply-code profile helpers (conformance contract C-1) ----

// legacyCodes reports whether the deprecated legacy voicego 4xx reply-code
// family is active. The default is the canonical upstream speech-dispatcher
// numbering ("upstream").
func (s *session) legacyCodes() bool {
	return s.srv.replyProfile == config.ReplyCodeProfileLegacy
}

// replyErr emits a reply selecting the canonical upstream code/phrase or the
// legacy voicego code/phrase depending on the configured profile.
func (s *session) replyErr(canonical, legacy int, canonicalMsg, legacyMsg string) {
	if s.legacyCodes() {
		s.reply(legacy, legacyMsg)
		return
	}
	s.reply(canonical, canonicalMsg)
}

func (s *session) invalidParamCodeMsg() (int, string) {
	if s.legacyCodes() {
		return ssip.CodeErrInvalidParameter, "ERR INVALID PARAM"
	}
	return ssip.CodeCanonicalParamInvalid, "ERR PARAMETER INVALID"
}

func (s *session) replyInvalidParam() {
	code, msg := s.invalidParamCodeMsg()
	s.reply(code, msg)
}

func (s *session) replyInvalidParamHint(hint string) {
	code, msg := s.invalidParamCodeMsg()
	s.reply(code, msg+": "+hint)
}

// replyUnknownCommand answers an unknown verb / bad command syntax. Upstream
// uses 500 ERR INVALID COMMAND; legacy voicego used 420 ERR UNKNOWN COMMAND.
func (s *session) replyUnknownCommand() {
	s.replyErr(ssip.CodeCanonicalInvalidCommand, ssip.CodeErrUnknownCommand,
		"ERR INVALID COMMAND", "ERR UNKNOWN COMMAND")
}

// replyBadSyntax answers malformed command syntax. Canonical upstream reports
// 500 ERR INVALID COMMAND; legacy voicego used 411 ERR BAD SYNTAX.
func (s *session) replyBadSyntax() {
	s.replyErr(ssip.CodeCanonicalInvalidCommand, ssip.CodeErrInvalidCommand,
		"ERR INVALID COMMAND", "ERR BAD SYNTAX")
}

func (s *session) replyMissingParameter() {
	s.replyErr(ssip.CodeCanonicalMissingParameter, ssip.CodeErrMissingParameter,
		"ERR MISSING PARAMETER", "ERR MISSING PARAMETER")
}

// replyNotImplemented answers an unsupported HISTORY / SET HISTORY form.
func (s *session) replyNotImplemented() {
	s.replyErr(ssip.CodeCanonicalNotYetImplemented, ssip.CodeOKNotImplemented,
		"ERR NOT YET IMPLEMENTED", "OK BUT NOT IMPLEMENTED")
}

// replyCouldntSet answers a SET failure whose canonical and legacy codes
// differ but whose phrase is identical (all COULDNT SET * parameters).
func (s *session) replyCouldntSet(canonical, legacy int, msg string) {
	s.replyErr(canonical, legacy, msg, msg)
}

// replyNotANumber answers a non-integer numeric parameter. Canonical upstream
// 511 ERR PARAMETER NOT A NUMBER; legacy voicego per-parameter COULDNT_SET.
func (s *session) replyNotANumber(legacy int, legacyMsg string) {
	s.replyErr(ssip.CodeCanonicalParamNotNumber, legacy, "ERR PARAMETER NOT A NUMBER", legacyMsg)
}

// replyNotOnOff answers a non-on/off boolean parameter. Canonical upstream
// 513 ERR PARAMETER NOT ON OR OFF; legacy voicego per-parameter COULDNT_SET.
func (s *session) replyNotOnOff(legacy int, legacyMsg string) {
	s.replyErr(ssip.CodeCanonicalParamNotOnOff, legacy, "ERR PARAMETER NOT ON OR OFF", legacyMsg)
}

// ScopeKind is the SSIP command target selector shared by STOP, CANCEL,
// PAUSE, RESUME and SET: self, all live sessions, or one numeric client UID
// (the HISTORY GET CLIENT_ID value, never a message id).
type ScopeKind int

const (
	ScopeSelf ScopeKind = iota
	ScopeAll
	ScopeUID
)

// Scope is a parsed SSIP target scope.
type Scope struct {
	Kind ScopeKind
	UID  types.ClientID
}

// ssipError is a protocol error reply (code + text) produced by parsing
// helpers before any state is touched.
type ssipError struct {
	code int
	msg  string
}

// parseScope parses one SSIP scope token (C-3 shared grammar). Missing
// tokens are accepted as "self" (lenient voicego divergence; upstream returns
// missing-parameter). Numeric tokens must be a positive client UID; numeric
// <= 0 returns 406 ERR ID DOESNT EXIST and any other unknown token returns
// 514 ERR PARAMETER INVALID (canonical) or 410 ERR INVALID PARAM (legacy).
func (s *session) parseScope(token string) (Scope, *ssipError) {
	token = strings.ToLower(strings.TrimSpace(token))
	switch token {
	case "", "self":
		return Scope{Kind: ScopeSelf, UID: s.id}, nil
	case "all":
		return Scope{Kind: ScopeAll}, nil
	}
	uid, err := strconv.ParseInt(token, 10, 64)
	if err != nil {
		code, msg := s.invalidParamCodeMsg()
		return Scope{}, &ssipError{code: code, msg: msg}
	}
	if uid <= 0 {
		return Scope{}, &ssipError{code: ssip.CodeErrIDNotExist, msg: "ERR ID DOESNT EXIST"}
	}
	return Scope{Kind: ScopeUID, UID: types.ClientID(uid)}, nil
}

// parseScopeArgs parses the optional leading scope argument of a verb.
func (s *session) parseScopeArgs(args []string) (Scope, *ssipError) {
	if len(args) == 0 {
		return s.parseScope("")
	}
	return s.parseScope(args[0])
}

func (s *session) stopScope(scope Scope) {
	switch scope.Kind {
	case ScopeAll:
		s.srv.dispatcher.StopAll()
	case ScopeUID:
		s.srv.dispatcher.StopClient(scope.UID)
	default:
		s.srv.dispatcher.StopClient(s.id)
	}
}

func (s *session) cancelScope(scope Scope) {
	switch scope.Kind {
	case ScopeAll:
		s.srv.dispatcher.CancelAll()
	case ScopeUID:
		s.srv.dispatcher.CancelClient(scope.UID)
	default:
		s.srv.dispatcher.CancelClient(s.id)
	}
}

// pauseScope applies PAUSE to every live session target (self, all, or one
// numeric client UID). Unknown positive UIDs resolve to no targets and are a
// successful no-op (ADR-0008 §2.1). No lock is held across dispatcher calls.
func (s *session) pauseScope(scope Scope) {
	for _, t := range s.scopeTargets(scope) {
		s.srv.dispatcher.PauseClient(t.id)
	}
}

// resumeScope applies RESUME to every live session target; unknown positive
// UIDs are a successful no-op.
func (s *session) resumeScope(scope Scope) {
	for _, t := range s.scopeTargets(scope) {
		s.srv.dispatcher.ResumeClient(t.id)
	}
}

// cmdSet processes SET. Numeric parameters clamp into [-100,100] per
// SPEC §7.5 (lenient voicego divergence documented in WIRE_DIVERGENCES).
// Validation failures use the configured reply-code profile: canonical
// upstream speech-dispatcher codes by default, or the deprecated legacy
// voicego 4xx family when [ssip] reply_code_profile = "legacy".
//
// Scope grammar (shared with STOP/CANCEL): self | all | <client_uid>. `self`
// mutates the caller; `all` broadcasts to every live session; a numeric UID
// targets that live session (unknown UID returns the parameter's COULDNT_SET
// code). New sessions start from defaults and are unaffected by an earlier
// `all`. PRIORITY, CLIENT_NAME, NOTIFICATION and HISTORY accept only self.
func (s *session) cmdSet(args []string) {
	if len(args) < 2 {
		// Missing parameter (bare SET / SET without a parameter name).
		s.replyErr(ssip.CodeCanonicalMissingParameter, ssip.CodeErrInvalidCommand,
			"ERR MISSING PARAMETER", "ERR BAD SYNTAX")
		return
	}
	param := strings.ToUpper(args[1])
	// In-block SET gate (ADR-0009 §7.3): recognized gated parameter tokens
	// answer 332 before scope/arity/value validation. Missing parameter names
	// keep the 510/413 path above; unknown parameters keep 500 below.
	if s.blockGID != 0 && blockGatedSetParams[param] {
		s.reply(ssip.CodeCanonicalNotAllowedInsideBlock, "ERR NOT ALLOWED INSIDE BLOCK")
		return
	}
	scope, serr := s.parseScope(args[0])
	if serr != nil {
		s.reply(serr.code, serr.msg)
		return
	}
	if len(args) < 3 {
		s.replyMissingParameter()
		return
	}
	value := unquote(strings.Join(args[2:], " "))

	// selfOnlyInvalid rejects all/uid scopes for parameters that accept only
	// the calling client's scope. Both profiles answer with the invalid-
	// parameter code (canonical 514 / legacy 410).
	selfOnlyInvalid := func() bool {
		if scope.Kind == ScopeSelf {
			return true
		}
		s.replyInvalidParam()
		return false
	}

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
		if !selfOnlyInvalid() {
			return
		}
		if value == "" {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetClientName, ssip.CodeErrCouldntSetClientName,
				"ERR COULDNT SET CLIENT NAME")
			return
		}
		s.settingsMu.Lock()
		s.displayName = value
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKClientNameSet, "OK CLIENT NAME SET")
	case "PRIORITY":
		if scope.Kind != ScopeSelf {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetPriority, ssip.CodeErrCouldntSetPriority,
				"ERR COULDNT SET PRIORITY")
			return
		}
		p, ok := types.ParsePriority(strings.ToLower(value))
		if !ok {
			s.replyErr(ssip.CodeCanonicalUnknownPriority, ssip.CodeErrCouldntSetPriority,
				"ERR UNKNOWN PRIORITY", "ERR COULDNT SET PRIORITY")
			return
		}
		s.settingsMu.Lock()
		s.priority = p
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKPrioritySet, "OK PRIORITY SET")
	case "OUTPUT_MODULE":
		v := strings.ToLower(value)
		// Stock Orca 48.1 with `--speech-system speechdispatcherfactory` sends
		// `SET OUTPUT_MODULE default` (speechServerInfo=['Default Synthesizer',
		// 'default']). Upstream speech-dispatcher stores any name and resolves
		// it per SPEAK: when no module has that name, get_some_output_module_
		// by_name() falls back to the configured default output module
		// (src/server/output.c, 0.12.0). In voicego that is the deferred default
		// lookup ("clear the pin"), unless a real engine is literally named
		// "default" — real module names keep their existing selection path.
		defaultAlias := v == "default" && !s.isKnownEngineName(v)
		if defaultAlias {
			v = ""
		}
		// v2.0.2 BREAKING: an UNKNOWN engine name is refused at SET time (fail
		// fast: legacy 422 / canonical 312); empty is a deferred lookup that
		// clears the pin.
		if v != "" && !s.isKnownEngineName(v) {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetOutputModule, ssip.CodeErrCouldntSetOutputModule,
				"ERR COULDN'T SET OUTPUT MODULE: unknown module "+strconv.Quote(v)+"; known modules: "+s.knownEnginesHint())
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetOutputModule, ssip.CodeErrCouldntSetOutputModule,
				"ERR COULDN'T SET OUTPUT MODULE: no such client")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			// SSIP has no separate SET ENGINE verb; the OUTPUT_MODULE name IS
			// the engine selector (D1). The sink stays a global config concern.
			t.engineName = v
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKOutputModuleSet, "OK OUTPUT MODULE SET")
		kick := v
		if defaultAlias {
			kick = s.configuredDefaultEngineName()
		}
		if kick != "" && s.isKnownEngineName(kick) {
			if err := s.snapshot().Engines.KickSpawn(kick); err != nil {
				s.logger.Debug("session: SET OUTPUT_MODULE kick-spawn", "engine", kick, "err", err)
			}
		}
	case "LANGUAGE":
		if !utf8.ValidString(value) {
			s.replyErr(ssip.CodeCanonicalInvalidEncoding, ssip.CodeErrInvalidEncoding,
				"ERR INVALID ENCODING", "ERR INVALID ENCODING")
			return
		}
		norm := types.NormalizeLanguageTag(value)
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetLanguage, ssip.CodeErrCouldntSetLanguage,
				"ERR COULDNT SET LANGUAGE")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.Language = norm
			t.languageSet = true
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKLanguageSet, "OK LANGUAGE SET")
	case "VOICE", "SYNTHESIS_VOICE":
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetVoice, ssip.CodeErrCouldntSetVoice,
				"ERR COULDNT SET VOICE")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.Voice = value
			t.settings.VoiceType = ""
			t.voiceSet = true
			t.voiceTypeSet = false
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKVoiceSet, "OK VOICE SET")
	case "VOICE_TYPE":
		if !isSymbolicVoiceType(value) {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetVoice, ssip.CodeErrCouldntSetVoice,
				"ERR COULDNT SET VOICE")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetVoice, ssip.CodeErrCouldntSetVoice,
				"ERR COULDNT SET VOICE")
			return
		}
		vtype := strings.ToLower(strings.TrimSpace(value))
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.VoiceType = vtype
			t.settings.Voice = ""
			t.voiceTypeSet = true
			t.voiceSet = false
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKVoiceSet, "OK VOICE SET")
	case "RATE":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.replyNotANumber(ssip.CodeErrCouldntSetRate, "ERR COULDNT SET RATE")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetRate, ssip.CodeErrCouldntSetRate,
				"ERR COULDNT SET RATE")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.Rate = n
			t.rateSet = true
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKRateSet, "OK RATE SET")
	case "PITCH":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.replyNotANumber(ssip.CodeErrCouldntSetPitch, "ERR COULDNT SET PITCH")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetPitch, ssip.CodeErrCouldntSetPitch,
				"ERR COULDNT SET PITCH")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.Pitch = n
			t.pitchSet = true
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKPitchSet, "OK PITCH SET")
	case "PITCH_RANGE":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.replyNotANumber(ssip.CodeErrCouldntSetPitchRange, "ERR COULDNT SET PITCH RANGE")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetPitchRange, ssip.CodeErrCouldntSetPitchRange,
				"ERR COULDNT SET PITCH RANGE")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.PitchRange = n
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKPitchRangeSet, "OK PITCH RANGE SET")
	case "VOLUME":
		n, ok := parseClampedInt(value, -100, 100)
		if !ok {
			s.replyNotANumber(ssip.CodeErrCouldntSetVolume, "ERR COULDNT SET VOLUME")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetVolume, ssip.CodeErrCouldntSetVolume,
				"ERR COULDNT SET VOLUME")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.Volume = n
			t.volumeSet = true
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKVolumeSet, "OK VOLUME SET")
	case "PUNCTUATION":
		p, ok := types.ParsePunctuation(strings.ToLower(value))
		if !ok {
			s.replyErr(ssip.CodeCanonicalParamInvalid, ssip.CodeErrCouldntSetPunctuation,
				"ERR PARAMETER INVALID", "ERR COULDNT SET PUNCT MODE")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetPunctuation, ssip.CodeErrCouldntSetPunctuation,
				"ERR COULDNT SET PUNCT MODE")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.Punctuation = p
			t.punctSet = true
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKPunctuationSet, "OK PUNCT MODE SET")
	case "SPELLING":
		on, ok := parseOnOff(value)
		if !ok {
			s.replyNotOnOff(ssip.CodeErrCouldntSetSpelling, "ERR COULDNT SET SPELLING")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetSpelling, ssip.CodeErrCouldntSetSpelling,
				"ERR COULDNT SET SPELLING")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.SpellingMode = on
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKSpellingSet, "OK SPELLING SET")
	case "CAP_LET_RECOGN":
		v := strings.ToLower(value)
		if v != "none" && v != "spell" && v != "icon" {
			s.replyErr(ssip.CodeCanonicalParamInvalid, ssip.CodeErrCouldntSetCapLet,
				"ERR PARAMETER INVALID", "ERR COULDNT SET CAP LET RECOGN")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetCapLet, ssip.CodeErrCouldntSetCapLet,
				"ERR COULDNT SET CAP LET RECOGN")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.CapLetRecog = v
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKCapLetSet, "OK CAP LET RECOGN SET")
	case "SSML_MODE":
		on, ok := parseOnOff(value)
		if !ok {
			s.replyNotOnOff(ssip.CodeErrCouldntSetSsmlMode, "ERR COULDNT SET SSML MODE")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetSsmlMode, ssip.CodeErrCouldntSetSsmlMode,
				"ERR COULDNT SET SSML MODE")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.settings.SsmlMode = on
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKSsmlModeSet, "OK SSML MODE SET")
	case "NOTIFICATION":
		if !selfOnlyInvalid() {
			return
		}
		if len(args) < 4 {
			s.replyMissingParameter()
			return
		}
		if len(args) > 4 {
			s.replyInvalidParam()
			return
		}
		event := strings.ToLower(strings.TrimSpace(args[2]))
		state := strings.ToLower(strings.TrimSpace(args[3]))
		mask, ok := types.ParseNotifyEvent(event)
		if !ok {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetNotification, ssip.CodeErrCouldntSetNotification,
				"ERR COULDNT SET NOTIFICATION")
			return
		}
		var on bool
		switch state {
		case "on":
			on = true
		case "off":
			on = false
		default:
			s.replyInvalidParam()
			return
		}
		s.settingsMu.Lock()
		if on {
			s.notifyMask |= mask
		} else {
			s.notifyMask &^= mask
		}
		s.settingsMu.Unlock()
		s.reply(ssip.CodeOKNotificationSet, "OK NOTIFICATION SET")
	case "DEBUG":
		on, ok := parseOnOff(value)
		if !ok {
			s.replyNotOnOff(ssip.CodeErrCouldntSetDebugging, "ERR COULDNT SET DEBUGGING")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetDebugging, ssip.CodeErrCouldntSetDebugging,
				"ERR COULDNT SET DEBUGGING")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.debug = on
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKDebugging, "OK DEBUGGING SET")
	case "PAUSE_CONTEXT":
		n, err := strconv.Atoi(value)
		if err != nil {
			s.replyNotANumber(ssip.CodeErrCouldntSetPauseContext, "ERR COULDNT SET PAUSE CONTEXT")
			return
		}
		targets := s.scopeTargets(scope)
		if targets == nil {
			s.replyCouldntSet(ssip.CodeCanonicalCouldntSetPauseContext, ssip.CodeErrCouldntSetPauseContext,
				"ERR COULDNT SET PAUSE CONTEXT")
			return
		}
		for _, t := range targets {
			t.settingsMu.Lock()
			t.pauseContext = n
			t.settingsMu.Unlock()
		}
		s.reply(ssip.CodeOKPauseContextSet, "OK PAUSE CONTEXT SET")
	case "HISTORY":
		if !selfOnlyInvalid() {
			return
		}
		s.replyErr(ssip.CodeCanonicalNotYetImplemented, ssip.CodeOKNotImplemented,
			"ERR NOT YET IMPLEMENTED", "OK BUT NOT IMPLEMENTED -- DOES NOTHING")
	default:
		s.replyErr(ssip.CodeCanonicalInvalidCommand, ssip.CodeErrInvalidParameter,
			"ERR INVALID COMMAND", "ERR INVALID PARAM")
	}
}

// scopeTargets resolves a parsed SET scope to live session targets. A nil
// slice means the numeric UID does not name a live session. For ScopeAll the
// caller is always included even if a unit-test fixture did not register it.
func (s *session) scopeTargets(scope Scope) []*session {
	switch scope.Kind {
	case ScopeAll:
		live := s.srv.sessionsSnapshot()
		for _, t := range live {
			if t == s {
				return live
			}
		}
		return append(live, s)
	case ScopeUID:
		if scope.UID == s.id {
			return []*session{s}
		}
		if t := s.srv.sessionByID(scope.UID); t != nil {
			return []*session{t}
		}
		return nil
	default:
		return []*session{s}
	}
}

func parseOnOff(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on":
		return true, true
	case "off":
		return false, true
	}
	return false, false
}

// symbolicVoiceTypes is the FIXED 8-entry list of symbolic voice types
// defined by upstream speech-dispatcher and surfaced as LIST VOICES and
// accepted by SET VOICE_TYPE. Lower-case canonical names.
var symbolicVoiceTypesLower = map[string]struct{}{
	"male1": {}, "male2": {}, "male3": {},
	"female1": {}, "female2": {}, "female3": {},
	"child_male": {}, "child_female": {},
}

func isSymbolicVoiceType(value string) bool {
	_, ok := symbolicVoiceTypesLower[strings.ToLower(strings.TrimSpace(value))]
	return ok
}

// cmdGet emits one continuation line with the requested setting value.
func (s *session) cmdGet(args []string) {
	if len(args) == 0 {
		s.replyMissingParameter()
		return
	}
	snap := s.snapshot()
	s.settingsMu.Lock()
	settings := s.effectiveSettingsLocked(snap)
	prio := s.priority
	punctSet := s.punctSet
	s.settingsMu.Unlock()
	var value string
	switch strings.ToUpper(args[0]) {
	case "OUTPUT_MODULE":
		// D1: OUTPUT_MODULE == the engine selector (engineName), not the global
		// sink. GET returns the EFFECTIVE engine: engineName if set, else
		// defaults.Engine, else the first enabled engine — never an empty
		// continuation (Orca's cycle_synthesizer skips empty current modules).
		value = sanitizeMetadata(s.effectiveEngineName())
	case "LANGUAGE":
		value = types.NormalizeLanguageTag(settings.Language)
	case "VOICE", "SYNTHESIS_VOICE":
		value = settings.Voice
	case "VOICE_TYPE":
		if settings.VoiceType == "" {
			value = "NO_VOICE"
		} else {
			value = strings.ToUpper(settings.VoiceType)
		}
	case "RATE":
		value = itoa(settings.Rate)
	case "PITCH":
		value = itoa(settings.Pitch)
	case "PITCH_RANGE":
		value = itoa(settings.PitchRange)
	case "VOLUME":
		value = itoa(settings.Volume)
	case "PUNCTUATION":
		// ADR-0014 §2.5/§3.3: an explicit SET PUNCTUATION always wins
		// (including an explicit "none"); otherwise report the effective
		// engine's advertised config default when known and canonical, else
		// the v2.3 "none" fallback. GET never sets punctSet, and SPEAK keeps
		// forwarding "" until an explicit SET so the plugin TOML default is
		// applied once by the plugin.
		if punctSet {
			value = settings.Punctuation.String()
		} else {
			value = s.engineDefaultPunctuation()
		}
	case "SPELLING":
		if settings.SpellingMode {
			value = "on"
		} else {
			value = "off"
		}
	case "CAP_LET_RECOGN":
		if settings.CapLetRecog == "" {
			value = "none"
		} else {
			value = settings.CapLetRecog
		}
	case "SSML_MODE":
		if settings.SsmlMode {
			value = "on"
		} else {
			value = "off"
		}
	case "PRIORITY":
		value = prio.String()
	default:
		s.replyInvalidParam()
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
		} else if errors.Is(err, ssip.ErrLineTooLong) {
			s.logger.Warn("session: SPEAK data line exceeds max_frame_size, closing",
				"err", err)
		} else if errors.Is(err, ssip.ErrDataTooLarge) {
			s.logger.Warn("session: SPEAK data exceeds max_data_bytes, closing",
				"err", err)
		} else if !errors.Is(err, ssip.ErrConnClosed) && !isExpectedReadErr(err) {
			s.logger.Warn("session: SPEAK data read", "err", err)
		}
		return true
	}
	if text == "" {
		// Upstream parse.c enddata: a zero-byte SPEAK payload is answered
		// with a single-line 227 OK MESSAGE CANCELED — no message id, no 225,
		// no lifecycle events.
		s.reply(ssip.CodeOKMsgCancelled, "OK MESSAGE CANCELED")
		return false
	}
	// ADR-0014 §2.6/§3.4: validate the decoded data-block payload as UTF-8
	// synchronously, matching CHAR/KEY/SOUND_ICON and SET LANGUAGE. The reply
	// is the canonical 501 / legacy 412 ERR INVALID ENCODING; no message ID is
	// allocated, no 225/events are emitted and nothing is enqueued. ReadData
	// has already consumed the whole data block (including dot-unstuffing or
	// the binary data frame), so the session and parser stay synchronized and
	// the connection stays open. This runs AFTER ReadData and after the empty
	// check, so max_data_bytes/max_frame_size violations still close the
	// connection and an empty body still yields 227.
	if !utf8.ValidString(text) {
		s.replyErr(ssip.CodeCanonicalInvalidEncoding, ssip.CodeErrInvalidEncoding,
			"ERR INVALID ENCODING", "ERR INVALID ENCODING")
		return false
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
		engine := s.effectiveEngineName()
		snap := s.snapshot()
		s.settingsMu.Lock()
		voice := s.effectiveSettingsLocked(snap).Voice
		lang := s.effectiveSettingsLocked(snap).Language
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
	// kind is the SSIP verb kind snapshot forwarded to the engine plugin
	// (ProtocolMinor 2). Zero value is types.MsgSpeak.
	kind types.MessageKind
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
	if s.srv.draining.Load() {
		return 0, dispatch.ErrShutdown
	}
	snap := s.snapshot()
	s.settingsMu.Lock()
	settings := s.effectiveSettingsLocked(snap)
	prio := s.priority
	engineName := s.engineName
	notify := s.notifyMask
	punctSet := s.punctSet
	s.settingsMu.Unlock()

	// Capture the client-requested triple BEFORE any fallback / catalog
	// substitution. These three feed the PART 0 breadcrumb just before
	// dispatcher.Enqueue (see "voicegod: SPEAK resolved" below) so the journal
	// shows BOTH sides of every voice/lang/engine resolution.
	requestedEngine := engineName
	requestedVoice := settings.Voice
	requestedLang := settings.Language
	if engineName == "" || !enginePresent(snap.Engines, engineName) {
		// Explicit pin absent/removed/EXCLUDED from this snapshot, or no pin:
		// fall back to the live effective default without mutating the pin (a
		// later reload that lists the pinned engine again makes it effective).
		engineName = snap.effectiveDefaultEngine()
	}
	// G5: when VOICE_TYPE is set and no explicit voice is set, let the engine
	// resolve the symbolic type rather than substituting a host voice name —
	// but only when the plugin can actually resolve it (ProtocolMinor >= 2 and
	// Capabilities.supports_voice_type). Older plugins or engines without
	// voice_type support fall through to the normal voice/language-default
	// tier instead of landing on the plugin default (e.g. piper's English
	// default for a ru-RU request). Unknown/lazy metadata (zero snapshot, or
	// no cached catalog entry yet) is conservative: no delegation on the first
	// SPEAK; later SPEAKs follow the advertised bit once the catalog is cached
	// (ADR-0014 §2.4). VoiceType itself is still forwarded to the plugin.
	voiceTypeDelegated := false
	if settings.VoiceType != "" && settings.Voice == "" && snap.Engines != nil {
		if cat, ok := snap.Engines.Catalog(engineName); ok && cat.supportsVoiceType() {
			voiceTypeDelegated = true
		}
	}
	// OutputMod is only an explicit session-level pin (none exists on the
	// SSIP wire in v2.3). Empty lets the dispatcher apply the precedence
	// engine override > [defaults].output_module for the effective engine.
	outputMod := settings.OutputModule
	lang := types.NormalizeLanguageTag(settings.Language)
	if lang == "" {
		lang = types.NormalizeLanguageTag(snap.Defaults.Language)
	}
	voice := settings.Voice
	if voice == "" && !voiceTypeDelegated {
		voice = snap.Defaults.Voice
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
	//
	// G5: when VOICE_TYPE is active (VoiceType set, Voice empty) the voice
	// stage is skipped so the engine plugin resolves the symbolic voice type
	// itself; language/engine resolution still runs.
	if eng := snap.Engines; eng != nil {
		if cat, ok := eng.Catalog(engineName); ok {
			// LANGUAGE STAGE (capture the client's requested lang BEFORE any
			// substitution — used as the per-language hint for the voice stage).
			requestedLangPreSub := lang

			// Language: if the engine doesn't advertise it, prefer the plugin's
			// default; if that's empty, keep the client's value (the plugin may
			// still handle it — don't lie about availability).
			if lang != "" && !cat.hasLanguage(lang) && cat.DefaultLanguage != "" {
				s.debugLimit("catalog:lang:"+engineName,
					"voicegod: lang not in engine catalog; falling back to plugin default",
					"engine", engineName,
					"requested", lang,
					"fallback", cat.DefaultLanguage)
				lang = types.NormalizeLanguageTag(cat.DefaultLanguage)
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
			if !voiceTypeDelegated && voice != "" {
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
					s.debugLimit("catalog:voice-lang:"+engineName,
						"voicegod: voice valid under different lang; aligning lang to catalog",
						"engine", engineName,
						"voice", voice,
						"prev_lang", lang,
						"adopted_lang", adoptedLang)
					if adoptedLang != "" {
						lang = types.NormalizeLanguageTag(adoptedLang)
					}
				case requestedLangPreSub != "" && cat.defaultVoiceForLanguage(requestedLangPreSub) != "":
					perLangDefault := cat.defaultVoiceForLanguage(requestedLangPreSub)
					s.debugLimit("catalog:voice-langdefault:"+engineName,
						"voicegod: voice not in engine catalog; using per-language default",
						"engine", engineName,
						"requested", voice,
						"requested_lang", requestedLangPreSub,
						"fallback", perLangDefault)
					voice = perLangDefault
					// The per-lang default IS for requestedLangPreSub by
					// construction — restore lang to match so we don't ship a
					// mismatched (voice, lang) pair downstream.
					if newLang := cat.voiceLanguage(perLangDefault); newLang != "" {
						lang = types.NormalizeLanguageTag(newLang)
					}
				case cat.DefaultVoice != "":
					s.debugLimit("catalog:voice-default:"+engineName,
						"voicegod: voice not in engine catalog; falling back to plugin default",
						"engine", engineName,
						"requested", voice,
						"fallback", cat.DefaultVoice)
					voice = cat.DefaultVoice
				}
			} else if !voiceTypeDelegated && requestedLangPreSub != "" {
				// No voice requested but a language WAS — the v2.0.3 fast path
				// left voice="" and relied on the engine's per-lang routing,
				// which the piper bug demonstrated does NOT survive a plugin
				// whose single defaultVoice is in the wrong language. If the
				// catalog has a per-lang default for the requested lang, use
				// it — falls back to the existing global default chain when it
				// doesn't.
				if perLangDefault := cat.defaultVoiceForLanguage(requestedLangPreSub); perLangDefault != "" {
					s.debugLimit("catalog:empty-voice:"+engineName,
						"voicegod: empty voice + requested lang; using per-language default",
						"engine", engineName,
						"requested_lang", requestedLangPreSub,
						"fallback", perLangDefault)
					voice = perLangDefault
					if newLang := cat.voiceLanguage(perLangDefault); newLang != "" {
						lang = types.NormalizeLanguageTag(newLang)
					}
				}
			}
		}
	}
	lang = types.NormalizeLanguageTag(lang)

	msgID := s.srv.ids.NextMessageID()
	s.markActiveWithMask(msgID, notify)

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
	// mapping; voicegod does NOT clamp or scale here). OutputMod is normally
	// empty; the dispatcher resolves the sink per request (engine override >
	// [defaults].output_module). SET OUTPUT_MODULE changes only the engine (D1).
	// SSML lane resolution. SPEAK honours the session SSML_MODE; CHAR/KEY/
	// SOUND_ICON force plain text (see enqueueOpts.forcePlainText and the
	// rationale at the cmdRun CHAR/KEY/SOUND_ICON case for the live silence bug
	// this avoids).
	ssml := settings.SsmlMode
	if opts.forcePlainText {
		ssml = false
	}
	// C-4/G2: punctuation is forwarded only when the client explicitly SET it;
	// "" keeps the plugin's TOML punctuation default in effect. CapLetRecogn
	// is already "" when unset. G13 kind carries the verb snapshot.
	punctuation := ""
	if punctSet {
		punctuation = settings.Punctuation.String()
	}
	req := dispatch.Request{
		ClientID:     s.id,
		Priority:     prio,
		GroupID:      s.blockGID,
		Engine:       engineName,
		Voice:        voice,
		Language:     lang,
		OutputMod:    outputMod,
		MessageID:    msgID,
		Events:       s,
		Text:         text,
		SSML:         ssml,
		Spelling:     settings.SpellingMode,
		Punctuation:  punctuation,
		CapLetRecogn: settings.CapLetRecog,
		VoiceType:    settings.VoiceType,
		Kind:         opts.kind,
		Notify:       notify,
		Params: dispatch.WireParams{
			Rate:       settings.Rate,
			Pitch:      settings.Pitch,
			PitchRange: settings.PitchRange,
			Volume:     settings.Volume,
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
	if len(args) == 0 || strings.EqualFold(args[0], "GET") && len(args) < 2 {
		// Malformed HISTORY (bare verb or GET without a sub-verb): missing
		// parameter (canonical 510 / legacy 413).
		s.replyMissingParameter()
		return
	}
	if strings.EqualFold(args[0], "GET") && strings.EqualFold(args[1], "CLIENT_ID") {
		s.replyMulti(ssip.CodeOKClientIDSent,
			[]string{itoa64(uint64(s.id))},
			"OK CLIENT ID SENT")
		return
	}
	// Every other HISTORY sub-form (GET LAST, GET CLIENT_LIST, GET
	// CLIENT_MESSAGES, SORT, cursors, ...) replies 380 ERR NOT YET IMPLEMENTED
	// under the canonical profile (legacy 299 OK BUT NOT IMPLEMENTED). Full
	// HISTORY remains a later watchlist item.
	s.replyNotImplemented()
}

// blockGatedSetParams are the SET parameter tokens refused with 332 while the
// connection is inside a BLOCK (ADR-0009 §7.3). All other parameters remain
// allowed and behave exactly as outside a block.
var blockGatedSetParams = map[string]bool{
	"PRIORITY":      true,
	"CLIENT_NAME":   true,
	"OUTPUT_MODULE": true,
	"SPELLING":      true,
}

// cmdBlock implements BLOCK BEGIN/END session state (ADR-0009 §7.2). The
// numeric 330/331 codes are used under both reply profiles. BLOCK END only
// clears the session state; already-admitted messages retain their GroupID.
func (s *session) cmdBlock(args []string) {
	if len(args) == 0 {
		s.replyMissingParameter()
		return
	}
	switch strings.ToUpper(args[0]) {
	case "BEGIN":
		if s.blockGID != 0 {
			s.reply(ssip.CodeCanonicalAlreadyInsideBlock, "ERR ALREADY INSIDE BLOCK")
			return
		}
		s.blockGID = s.srv.nextBlockGID()
		s.reply(ssip.CodeOKInsideBlock, "OK INSIDE BLOCK")
	case "END":
		if s.blockGID == 0 {
			s.reply(ssip.CodeCanonicalAlreadyOutsideBlock, "ERR ALREADY OUTSIDE BLOCK")
			return
		}
		s.blockGID = 0
		s.reply(ssip.CodeOKOutsideBlock, "OK OUTSIDE BLOCK")
	default:
		s.replyInvalidParam()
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
		s.replyErr(ssip.CodeCanonicalMissingParameter, ssip.CodeErrInvalidCommand,
			"ERR MISSING PARAMETER", "ERR BAD SYNTAX")
		return
	}
	switch strings.ToUpper(args[0]) {
	case "OUTPUT_MODULES", "MODULES":
		// One continuation line per enabled, non-EXCLUDED engine (sorted), then
		// the terminator — wire-identical to sd's "250-<name>" / "250 OK MODULE
		// LIST SENT". DEAD + lazy engines are listed (§7.2, §7.7); EXCLUDED are
		// absent.
		lines := sanitizeNames(s.engineNames())
		s.replyMulti(ssip.CodeOKModulesListSent, lines, "OK MODULE LIST SENT")
	case "SYNTHESIS_VOICES":
		s.cmdListSynthesisVoices(args[1:])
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
		s.replyInvalidParam()
	}
}

// engineNames returns the enabled, non-EXCLUDED engine names sorted — the shared
// source for LIST OUTPUT_MODULES, X-ENGINES, and the unknown-engine hints (so
// the order matches across verbs). A DEAD or never-spawned-lazy engine IS listed
// (§7.2, §7.7); an EXCLUDED engine is filtered out (§7.7).
func (s *session) engineNames() []string {
	eng := s.snapshot().Engines
	all := sortedEngines(eng)
	out := make([]string, 0, len(all))
	for _, n := range all {
		if eng.IsExcluded(n) {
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

// cmdListSynthesisVoices implements LIST SYNTHESIS_VOICES [language [variant]]:
// all voices of the session's CURRENT output module (= current engine), one
// continuation line "249-NAME\tLANGUAGE\tVARIANT" (TAB-separated), terminated
// by "249 OK VOICE LIST SENT". Optional language/variant arguments filter the
// catalogue: language is matched case-insensitively with the primary-tag
// fallback rule (G11); variant is case-insensitive exact, with "none" matching
// an empty variant. No arguments lists every voice in catalogue order; an
// empty match still emits the 249 terminator with zero continuation lines.
//
// Empty-field convention (matching upstream module_process.c): a missing
// language or variant emits the literal token "none"; a nameless voice is
// skipped. Emitted language codes are canonicalised (en-us -> en-US).
func (s *session) cmdListSynthesisVoices(filterArgs []string) {
	if len(filterArgs) > 2 {
		s.replyInvalidParam()
		return
	}
	cat, ok := s.resolveCurrentCatalog()
	if !ok {
		s.replyInvalidParamHint("no current output module; known modules: " + s.knownEnginesHint())
		return
	}
	var langFilter, variantFilter string
	if len(filterArgs) >= 1 {
		langFilter = strings.TrimSpace(filterArgs[0])
	}
	if len(filterArgs) >= 2 {
		variantFilter = strings.TrimSpace(filterArgs[1])
	}
	lines := make([]string, 0, len(cat.Voices))
	for _, v := range cat.Voices {
		rawName := v.GetName()
		if rawName == "" {
			continue // upstream skips a nameless voice
		}
		if langFilter != "" && !types.MatchLanguage(v.GetLanguage(), langFilter) {
			continue
		}
		if !variantMatches(variantFilter, v.GetVariant()) {
			continue
		}
		name := sanitizeMetadata(rawName)
		lang := v.GetLanguage()
		if lang == "" {
			lang = "none"
		} else {
			lang = sanitizeMetadata(types.NormalizeLanguageTag(lang))
		}
		variant := sanitizeMetadata(v.GetVariant())
		if variant == "" {
			variant = "none"
		}
		lines = append(lines, name+"\t"+lang+"\t"+variant)
	}
	s.replyMulti(ssip.CodeOKVoiceListSent, lines, "OK VOICE LIST SENT")
}

func variantMatches(filter, variant string) bool {
	if filter == "" {
		return true
	}
	f := strings.ToLower(filter)
	if f == "none" {
		return variant == ""
	}
	return strings.EqualFold(variant, f)
}

// cmdListLanguages implements LIST LANGUAGES: the CURRENT output module's
// languages, one continuation line "WIRE-CODE HUMAN-NAME" (human name defaults
// to the canonical code when the engine reports none), terminated by "247 OK
// LANGUAGE LIST SENT". Emitted codes are canonicalised (G11).
func (s *session) cmdListLanguages() {
	cat, ok := s.resolveCurrentCatalog()
	if !ok {
		s.replyInvalidParamHint("no current output module; known modules: " + s.knownEnginesHint())
		return
	}
	lines := languageLines(cat.Languages)
	s.replyMulti(ssip.CodeOKLanguageListSent, lines, "OK LANGUAGE LIST SENT")
}

// effectiveEngineName resolves the session's effective output module
// (= engine): the explicit engineName selection, else [defaults].engine, else
// the first enabled engine. Used by GET OUTPUT_MODULE and the no-argument
// X-LANGUAGES / X-VOICES forms so the wire value is never empty.
func (s *session) effectiveEngineName() string {
	snap := s.snapshot()
	if name := s.pinnedEngine(snap); name != "" {
		return name
	}
	return s.configuredDefaultEngineName()
}

// configuredDefaultEngineName resolves the server-wide effective default
// output module (engine) without consulting any session pin: the live
// effective default (configured [defaults].engine, or a temporary fallback for
// a terminal unavailable one), else the first enabled engine. Used by GET
// OUTPUT_MODULE / effective-engine verbs and to warm the default engine on
// `SET OUTPUT_MODULE default` (the upstream speech-dispatcher sentinel for the
// configured default module).
func (s *session) configuredDefaultEngineName() string {
	if def := s.snapshot().effectiveDefaultEngine(); def != "" {
		return def
	}
	if names := s.engineNames(); len(names) > 0 {
		return names[0]
	}
	return ""
}

// resolveCurrentCatalog returns the cached catalog for the session's CURRENT
// output module (= current engine, §7.6). Resolution: the session's engineName
// (SET OUTPUT_MODULE) when currently listed in the snapshot, else the snapshot
// default engine (an EXCLUDED or disappeared pin falls back without clearing
// the pin). ok=false → the caller emits an actionable 4xx. engineName is read
// under settingsMu (SET OUTPUT_MODULE writes it under the same lock).
func (s *session) resolveCurrentCatalog() (EngineCatalogSnapshot, bool) {
	s.settingsMu.Lock()
	current := s.engineName
	s.settingsMu.Unlock()

	if current != "" && engineListed(s.snapshot().Engines, current) {
		if cat, ok := s.lookupEngineCatalog(current); ok {
			return cat, true
		}
	}
	if def := s.snapshot().effectiveDefaultEngine(); def != "" && def != current {
		if cat, ok := s.lookupEngineCatalog(def); ok {
			return cat, true
		}
	}
	if eff := s.effectiveEngineName(); eff != "" && eff != current {
		if cat, ok := s.lookupEngineCatalog(eff); ok {
			return cat, true
		}
	}
	return EngineCatalogSnapshot{}, false
}

// ---- voicego X- extension verbs (Phase 3.7) ----

// cmdExtension dispatches the reserved X- namespace. verb is the upper-cased
// verb (already known to start with "X-"). The five implemented extension
// verbs are recognised; any other X-... verb falls through to the standard
// unknown-command path — identical to an unknown standard verb, so a client
// probing extensions gets a clean error, never a crash, in either framing. The
// handlers emit replies via the encoding-agnostic ResponseWriter, so each verb
// is written ONCE and is automatically correct over both text and binary
// framing (framing is orthogonal to dispatch, per Phase 3.4).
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
		s.replyUnknownCommand()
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
//	engine: <name>                        (one line per enabled engine)
//	extension: X-PING
//	extension: X-CAPABILITIES
//	extension: X-ENGINES
//	extension: X-LANGUAGES
//	extension: X-VOICES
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
		lines = append(lines, "engine: "+sanitizeMetadata(e))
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
	snap := s.snapshot()
	defaultEngine := snap.effectiveDefaultEngine()
	for _, n := range names {
		line := sanitizeMetadata(n) + " enabled"
		if n == defaultEngine {
			line += " default"
		}
		lines = append(lines, line)
	}
	s.replyMulti(ssip.CodeOKEngineList, lines, "OK ENGINE LIST SENT")
}

// cmdXLanguages emits the X-LANGUAGES [engine] reply: one continuation line
// per language (canonical wire code + human name), then "283 OK LANGUAGE LIST
// SENT". The engine argument is optional; omitted it uses the session's
// effective current engine. An explicit unknown/EXCLUDED engine is an error
// with the known-engines hint. A lazy engine before first spawn has an empty
// sub-catalog (§7.7), so this lists nothing for it (still 283 OK).
//
//	283-<canonical-code> <human-name>
//	...
//	283 OK LANGUAGE LIST SENT
func (s *session) cmdXLanguages(args []string) {
	if len(args) > 1 {
		s.replyInvalidParam()
		return
	}
	engine := s.effectiveEngineName()
	if len(args) > 0 {
		engine = args[0]
	}
	cat, ok := s.lookupEngineCatalog(engine)
	if !ok {
		s.replyInvalidParamHint("unknown engine " + strconv.Quote(engine) + "; known engines: " + s.knownEnginesHint())
		return
	}
	lines := languageLines(cat.Languages)
	s.replyMulti(ssip.CodeOKLanguageList, lines, "OK LANGUAGE LIST SENT")
}

// languageLines formats a catalog's languages as canonical "code human-name"
// lines, preserving catalogue order and collapsing canonical duplicates (e.g.
// a catalog listing both "en-us" and "en-US"; the first entry's name wins).
func languageLines(langs []*enginev1.Language) []string {
	lines := make([]string, 0, len(langs))
	seen := make(map[string]struct{}, len(langs))
	for _, l := range langs {
		code := types.NormalizeLanguageTag(l.GetCode())
		if code == "" {
			continue
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		code = sanitizeMetadata(code)
		name := sanitizeMetadata(l.GetName())
		if name == "" {
			name = code
		}
		lines = append(lines, code+" "+name)
	}
	return lines
}

// cmdXVoices emits the X-VOICES [engine [language]] reply: one continuation
// line per voice, then "284 OK VOICE LIST SENT". The engine argument is
// optional (omitted -> the session's effective current engine); a single
// argument that is not a known engine but names a language is accepted as the
// language filter for the current engine. The language argument is optional
// (omitted -> all voices of the engine); when present it is matched by the
// G11 case-insensitive/primary-tag rule, and an unknown language returns an
// explicit error with the available-languages hint. A lazy engine before its
// first spawn emits 284 with zero lines (§7.7).
//
//	284-<name> <gender> lazy
//	...
//	284 OK VOICE LIST SENT
func (s *session) cmdXVoices(args []string) {
	if len(args) > 2 {
		s.replyInvalidParam()
		return
	}
	var engine, lang string
	switch len(args) {
	case 0:
		engine = s.effectiveEngineName()
	case 1:
		if _, ok := s.lookupEngineCatalog(args[0]); ok {
			engine = args[0]
		} else if cur := s.effectiveEngineName(); cur != "" {
			// Normalise the language shorthand before the tag-shape check so
			// "en_US" behaves like "en-US" (as two-arg X-VOICES and
			// LIST SYNTHESIS_VOICES already do).
			tok := types.NormalizeLanguageTag(args[0])
			if cat, ok := s.lookupEngineCatalog(cur); ok && (cat.hasLanguage(tok) || looksLikeLanguageTag(tok)) {
				engine = cur
				lang = tok
			}
		}
		if engine == "" {
			s.replyInvalidParamHint("unknown engine " + strconv.Quote(args[0]) + "; known engines: " + s.knownEnginesHint())
			return
		}
	default:
		engine = args[0]
		lang = args[1]
	}
	cat, ok := s.lookupEngineCatalog(engine)
	if !ok {
		s.replyInvalidParamHint("unknown engine " + strconv.Quote(engine) + "; known engines: " + s.knownEnginesHint())
		return
	}
	var voices []*enginev1.Voice
	if lang != "" {
		if !cat.hasLanguage(lang) {
			s.replyInvalidParamHint("engine " + sanitizeMetadata(engine) + " has no language " + sanitizeMetadata(lang) + "; available: " + languagesHint(cat))
			return
		}
		voices = cat.voicesForLanguage(lang)
	} else {
		voices = cat.Voices
	}
	lines := make([]string, 0, len(voices))
	for _, v := range voices {
		rawName := v.GetName()
		if rawName == "" {
			continue
		}
		name := sanitizeMetadata(rawName)
		gender := sanitizeMetadata(v.GetGender())
		if gender == "" {
			gender = "unknown"
		}
		lines = append(lines, name+" "+gender+" lazy")
	}
	s.replyMulti(ssip.CodeOKVoiceList, lines, "OK VOICE LIST SENT")
}

// looksLikeLanguageTag reports whether token has the shape of a BCP-47 tag
// (a 2-3 letter primary subtag, optionally followed by '-' subtags), used to
// decide whether a single X-VOICES argument that is not an engine name was
// intended as a language filter.
func looksLikeLanguageTag(token string) bool {
	if token == "" {
		return false
	}
	prim := token
	if i := strings.IndexByte(token, '-'); i >= 0 {
		prim = token[:i]
		if i == len(token)-1 {
			return false
		}
	}
	if len(prim) < 2 || len(prim) > 3 {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if c == '-' {
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

// engineDefaultPunctuation returns the effective engine's advertised default
// punctuation token for GET PUNCTUATION when the session has no explicit SET
// PUNCTUATION (ADR-0014 §2.5/§3.3). It resolves the effective engine (same as
// GET OUTPUT_MODULE) against the cached directory snapshot; lazy uncached
// engines, old-minor plugins, invalid/empty tokens, EXCLUDED/unknown engines
// and the no-directory case all fall back to "none".
func (s *session) engineDefaultPunctuation() string {
	debugDefault := types.PunctNone.String()
	eng := s.effectiveEngineName()
	if eng == "" || s.snapshot().Engines == nil {
		return debugDefault
	}
	cat, ok := s.lookupEngineCatalog(eng)
	if !ok {
		return debugDefault
	}
	// default_punctuation is an additive MINOR 3 field; be defensive here even
	// though the production adapter already projects it empty for minor < 3.
	if cat.ProtocolMinor < 3 {
		return debugDefault
	}
	if tok, valid := canonicalPunctuationToken(cat.DefaultPunctuation); valid {
		return tok
	}
	return debugDefault
}

// lookupEngineCatalog returns the cached catalog for an enabled, non-EXCLUDED
// engine. An unknown OR EXCLUDED name returns ok=false (the caller maps both to
// the same 4xx, matching the pre-pivot-snapshot behaviour where disabled engines
// were absent).
func (s *session) lookupEngineCatalog(name string) (EngineCatalogSnapshot, bool) {
	eng := s.snapshot().Engines
	if eng.IsExcluded(name) {
		return EngineCatalogSnapshot{}, false
	}
	return eng.Catalog(name)
}

// knownEnginesHint renders the enabled engine names as a comma-separated hint
// for an unknown-engine 4xx (order matches X-ENGINES / LIST OUTPUT_MODULES).
func (s *session) knownEnginesHint() string {
	return strings.Join(sanitizeNames(s.engineNames()), ", ")
}

// sanitizeMetadata bounds and sanitises an untrusted engine/catalog metadata
// string before it is placed in an SSIP reply: invalid UTF-8 becomes U+FFFD,
// CR/LF and C0 controls (including TAB, which is a field separator in the
// catalogue replies) become spaces, and the result is capped to
// maxMetadataRunes runes. The SSIP Writer also sanitises every reply line as
// defence in depth.
func sanitizeMetadata(s string) string {
	return ssip.SanitizeLine(s, maxMetadataRunes)
}

// sanitizeNames returns a copy of names with each element sanitised.
func sanitizeNames(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = sanitizeMetadata(n)
	}
	return out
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
	return strings.Join(sanitizeNames(cat.languageCodes()), ", ")
}

// boolStr renders a bool as the stable lower-case token used in capability
// values.
func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// Compile-time assertion: session implements the optional pause event sink
// (ADR-0008 §2.2). EventSink itself is unchanged.
var _ dispatch.PauseEventSink = (*session)(nil)

// ---- dispatch.EventSink implementation ----
//
// Callbacks fire from the triple worker goroutine. They MUST NOT block
// (DESIGN_PHASE1 §2.3) — each method enqueues a writeOp and returns. The 225
// admission callback runs under the dispatcher's queue lock before the worker
// is woken, so no 701/702/703 frame for a message can precede its 225 reply.

// OnBegin emits a 701 BEGIN event for msgID when the message's notification
// snapshot subscribes to BEGIN.
func (s *session) OnBegin(msgID types.MessageID) {
	if s.notifyMaskFor(msgID)&types.NotifyBegin == 0 {
		return
	}
	s.event(ssip.CodeEventBegin, uint64(msgID), uint64(s.id), "")
}

// OnEnd emits a 702 END event and clears the message from the active set.
// END is the SSIP completion notification for a message: a client-side
// say_all loop waits for it before advancing to the next chunk. Tagged
// priorityCritical so a drop on a saturated writer queue is accounted
// against CriticalWritesDropped() and logged at ERROR (and closes the
// poisoned connection) — wire ordering (BEGIN before END on the same msg id)
// is preserved by the single FIFO writer channel. Emission is gated on the
// message's Notify snapshot bit; metrics still record completion.
func (s *session) OnEnd(msgID types.MessageID) {
	mask, ok := s.takeActiveMask(msgID)
	if !ok {
		return
	}
	s.srv.metrics.RequestCompleted()
	if mask&types.NotifyEnd == 0 {
		return
	}
	s.eventCritical(ssip.CodeEventEnd, uint64(msgID), uint64(s.id), "")
}

// OnCancel emits a 703 CANCELED event and clears the message. Like END,
// CANCELED is a terminal completion notification — gated on the message's
// Notify.Cancel snapshot bit; metrics still record cancellation.
func (s *session) OnCancel(msgID types.MessageID) {
	mask, ok := s.takeActiveMask(msgID)
	if !ok {
		return
	}
	s.srv.metrics.RequestCancelled()
	if mask&types.NotifyCancel == 0 {
		return
	}
	s.eventCritical(ssip.CodeEventCancelled, uint64(msgID), uint64(s.id), "")
}

// OnPause emits a 704 PAUSED event for msgID when the message's admission
// snapshot subscribes to PAUSE. A late callback for an already-terminal
// message is dropped (no events after terminal, ADR-0008 §2.2).
func (s *session) OnPause(msgID types.MessageID) {
	mask, ok := s.activeMaskFor(msgID)
	if !ok || mask&types.NotifyPause == 0 {
		return
	}
	s.event(ssip.CodeEventPaused, uint64(msgID), uint64(s.id), "")
}

// OnResume emits a 705 RESUMED event for msgID when the message's admission
// snapshot subscribes to RESUME. Dropped if the message is no longer active.
func (s *session) OnResume(msgID types.MessageID) {
	mask, ok := s.activeMaskFor(msgID)
	if !ok || mask&types.NotifyResume == 0 {
		return
	}
	s.event(ssip.CodeEventResumed, uint64(msgID), uint64(s.id), "")
}

// OnIndexMark emits a 700 INDEX_MARK event when the message's snapshot
// subscribes to index marks. The mark text is sanitised (CR/LF -> space,
// length capped) so it cannot break SSIP line framing.
func (s *session) OnIndexMark(msgID types.MessageID, name string) {
	if s.notifyMaskFor(msgID)&types.NotifyIndexMarks == 0 {
		return
	}
	s.event(ssip.CodeEventIndexMark, uint64(msgID), uint64(s.id), sanitizeIndexMark(name))
}

// maxIndexMarkRunes caps the index-mark text carried in a 700 event so a
// misbehaving engine cannot inject an unbounded line into the client stream.
const maxIndexMarkRunes = 256

// maxMetadataRunes caps every engine/catalog metadata field rendered into an
// SSIP reply (engine, language, voice name/language/variant/gender) so a
// third-party engine cannot emit unbounded reply lines.
const maxMetadataRunes = 256

// sanitizeIndexMark replaces CR and LF (and other C0 control characters) with
// spaces and truncates to maxIndexMarkRunes runes, preserving valid UTF-8.
func sanitizeIndexMark(name string) string {
	return ssip.SanitizeLine(name, maxIndexMarkRunes)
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
//
// Safety exception (conformance contract C-6): a terminal failure is ALWAYS
// delivered regardless of the message's notification mask, because silently
// losing a queued utterance is worse than an unsubscribed event.
func (s *session) OnError(msgID types.MessageID, err error) {
	if _, ok := s.takeActiveMask(msgID); !ok {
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

// markActive records msgID as active with the full notification mask. Kept
// for tests that inject synthetic active ids; production enqueue uses
// markActiveWithMask with the per-message snapshot.
func (s *session) markActive(msgID types.MessageID) {
	s.markActiveWithMask(msgID, types.NotifyAll)
}

func (s *session) markActiveWithMask(msgID types.MessageID, mask types.NotifyMask) {
	s.activeMu.Lock()
	if s.activeMsgs != nil {
		s.activeMsgs[msgID] = mask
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
	_, ok := s.takeActiveMask(msgID)
	return ok
}

// takeActiveMask returns the message's snapshotted notification mask and
// removes the entry atomically. ok=false means the id was not active.
func (s *session) takeActiveMask(msgID types.MessageID) (types.NotifyMask, bool) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.activeMsgs == nil {
		return 0, false
	}
	mask, ok := s.activeMsgs[msgID]
	if !ok {
		return 0, false
	}
	delete(s.activeMsgs, msgID)
	return mask, true
}

// activeMaskFor returns the notification mask snapshotted for an active
// message without deleting the entry. ok=false when the message is not active
// (already terminal or unknown), so late pause/resume callbacks are dropped.
func (s *session) activeMaskFor(msgID types.MessageID) (types.NotifyMask, bool) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.activeMsgs == nil {
		return 0, false
	}
	mask, ok := s.activeMsgs[msgID]
	return mask, ok
}

// notifyMaskFor returns the notification mask snapshotted for an active
// message, or 0 when the id is not tracked.
func (s *session) notifyMaskFor(msgID types.MessageID) types.NotifyMask {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.activeMsgs == nil {
		return 0
	}
	return s.activeMsgs[msgID]
}
