package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
)

// TLSManager owns all mutable mTLS state for the TLS-wrapping transports:
//
//   - the live server certificate (cert+key), held as ONE unit in an
//     atomic.Pointer so a reload swaps both halves in a single store and a
//     handshake never sees a cert paired with the wrong key (point 4);
//   - the live revoked-serial set, also atomic, swapped whole on reload
//     (point 5);
//   - a registry of active TLS sessions keyed by peer-cert serial, so a
//     revoked-set reload can close any live session whose serial is NEWLY
//     revoked (point 2);
//   - the reload loaders (cert + revoked) and the two watcher goroutines
//     (fsnotify directory watch + periodic revoked interval).
//
// One TLSManager is shared by every TLS-wrapped transport in the process; it
// produces the single *tls.Config they all hand to tls.Server. Construct via
// NewTLSManager, then Start (launches the watchers) and Stop (joins them).
//
// Goroutine inventory (no naked goroutines):
//
//   - watchFiles (1, optional): fsnotify watch of the cert/key directory.
//     Owner: TLSManager.Start. Stop: Stop cancels mgrCtx and closes the
//     fsnotify.Watcher; the goroutine drains and returns. Observation point:
//     its select over watcher.Events / mgrCtx.Done.
//   - watchInterval (1): periodic revoked-set reload ticker. Owner:
//     TLSManager.Start. Stop: Stop cancels mgrCtx; the ticker goroutine
//     returns. Observation point: its select over ticker.C / mgrCtx.Done.
//
// All reload work (cert + revoked) funnels through reloadCert / reloadRevoked,
// which are safe to call concurrently from SIGHUP, the fsnotify goroutine, and
// the interval goroutine (each guarded by reloadMu so two reloads of the same
// resource never interleave a half-built set).
type TLSManager struct {
	logger *slog.Logger

	// File paths (already env-expanded by config.Load). caPath and the cert
	// pair are validated at construction; revokedPath is optional.
	certPath    string
	keyPath     string
	caPath      string
	revokedPath string // "" when no revoked file is configured

	autoReload    bool
	checkInterval time.Duration
	minVersion    uint16 // TLS MinVersion, plumbed from config (MEDIUM-1)

	// caPool is the client-CA trust anchor set, loaded once at construction.
	// A CA rotation is a restart-level event (point 5 lists CA as fatal at
	// startup); we do not hot-reload the CA pool.
	caPool *x509.CertPool

	// cert holds the live server certificate+key as one unit. GetCertificate
	// loads it on every handshake; reloadCert stores a new one atomically.
	cert atomic.Pointer[tls.Certificate]

	// revoked holds the live revoked-serial set. VerifyConnection reads it on
	// every handshake; reloadRevoked stores a new one atomically.
	revoked atomic.Pointer[revokedSet]

	// reloadMu serialises reloads so two concurrent triggers (SIGHUP +
	// fsnotify, say) never race to store interleaved state. It does NOT guard
	// the atomic reads on the handshake path — those are lock-free.
	reloadMu sync.Mutex

	// sessions is the active-session-by-serial registry. Keyed by the
	// canonical serial hex (serialKey); each entry is the set of live sessions
	// presenting that serial (a client may hold several connections). On a
	// revoked-set reload, any session whose serial is newly revoked is closed.
	sessMu   sync.Mutex
	sessions map[string]map[*tlsSession]struct{}

	// Lifecycle for the watcher goroutines. lifeMu guards started + the
	// Start/Stop transition (LOW-1) so a future concurrent caller cannot race
	// the started flag or double-launch the watchers. The handshake hot path
	// never touches it.
	lifeMu    sync.Mutex
	mgrCtx    context.Context
	mgrCancel context.CancelFunc
	watcher   *fsnotify.Watcher // nil when autoReload is off
	wg        sync.WaitGroup
	started   bool
}

// TLSManagerConfig is the validated input to NewTLSManager. The caller
// (main, from the [mtls] config block) is responsible for env-expanding the
// paths; NewTLSManager loads and validates the cert pair and CA pool at
// construction so a broken mTLS config fails fast at startup (point 5: missing
// cert/key or CA is fatal).
type TLSManagerConfig struct {
	CertPath      string
	KeyPath       string
	CAPath        string
	RevokedPath   string // optional; "" means no revoked file
	AutoReload    bool
	CheckInterval time.Duration // periodic revoked reload; <=0 → default 5m
	// MinVersion is the minimum negotiated TLS version, plumbed from
	// [mtls].min_tls_version (MEDIUM-1). Config validation guarantees TLS 1.3;
	// <=0 falls back to tls.VersionTLS13 so the knob is no longer cosmetic but
	// the floor is unchanged.
	MinVersion uint16
}

// defaultRevokedCheckInterval is used when CheckInterval is unset.
const defaultRevokedCheckInterval = 5 * time.Minute

// revokedCloseWaitBound bounds how long reloadRevoked waits for the
// asynchronous victim-close goroutine before returning. The victim close
// itself aborts the underlying transport connection (never blocks on a client
// write), so the wait is normally instantaneous; the bound guarantees a
// pathological Conn.Close implementation cannot stall a reload or shutdown.
const revokedCloseWaitBound = 500 * time.Millisecond

// handshakeTimeout bounds a single TLS handshake so a peer that opens a
// connection and then stalls mid-handshake cannot pin a handshake worker for
// long. Lowered 10s → 3s (HIGH-1): TLS 1.3 over a local a11y socket completes
// in well under that; a stalling peer now only occupies a bounded worker slot
// (handshakeWorkers) for at most this long, never the accept goroutine.
const handshakeTimeout = 3 * time.Second

// NewTLSManager loads the CA pool and the initial cert+key, builds the initial
// revoked set, and returns a ready-but-not-started manager. It does NOT launch
// the watcher goroutines (call Start for that) so a caller can construct the
// manager, build the *tls.Config and wrap transports, and only then begin
// watching.
//
// Fatal-at-startup policy (point 5):
//   - cert/key fail to load or are not a matching pair → error.
//   - CA fails to load or contains no certs → error.
//   - revoked file missing/unreadable → NOT fatal: WARN + empty set.
func NewTLSManager(cfg TLSManagerConfig, logger *slog.Logger) (*TLSManager, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if cfg.CertPath == "" || cfg.KeyPath == "" {
		return nil, errors.New("transport: tls: server_cert and server_key are required")
	}
	if cfg.CAPath == "" {
		return nil, errors.New("transport: tls: ca_path is required")
	}
	interval := cfg.CheckInterval
	if interval <= 0 {
		interval = defaultRevokedCheckInterval
	}
	minVersion := cfg.MinVersion
	if minVersion == 0 {
		// Defensive default: config validation already pins TLS 1.3, but a
		// programmatic caller that leaves MinVersion unset must still get the
		// owner-mandated floor rather than Go's library default (TLS 1.2).
		minVersion = tls.VersionTLS13
	}

	m := &TLSManager{
		logger:        logger,
		certPath:      cfg.CertPath,
		keyPath:       cfg.KeyPath,
		caPath:        cfg.CAPath,
		revokedPath:   cfg.RevokedPath,
		autoReload:    cfg.AutoReload,
		checkInterval: interval,
		minVersion:    minVersion,
		sessions:      make(map[string]map[*tlsSession]struct{}),
	}

	// CA pool: load once. Missing/empty CA is fatal (point 5).
	pool, err := loadCAPool(cfg.CAPath)
	if err != nil {
		return nil, err
	}
	m.caPool = pool

	// Initial cert+key: missing/unparseable/mismatched is fatal (point 5).
	cert, err := loadCertPair(cfg.CertPath, cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	m.cert.Store(cert)

	// Initial revoked set: missing/unreadable is NOT fatal (point 5) — WARN +
	// empty. A present-but-partly-bad file logs per-line skips and keeps the
	// good entries.
	m.revoked.Store(m.loadInitialRevoked())

	return m, nil
}

// loadInitialRevoked loads the revoked set for construction. No configured
// path → empty set silently. Configured-but-unreadable → WARN + empty set.
func (m *TLSManager) loadInitialRevoked() *revokedSet {
	if m.revokedPath == "" {
		return newRevokedSet()
	}
	set, skipped, err := loadRevokedFile(m.revokedPath)
	if err != nil {
		m.logger.Warn("mtls: revoked file unreadable at startup, using empty set",
			slog.String("path", m.revokedPath),
			slog.String("err", err.Error()))
		return newRevokedSet()
	}
	logRevokedSkips(m.logger, m.revokedPath, skipped)
	m.logger.Info("mtls: revoked set loaded",
		slog.String("path", m.revokedPath),
		slog.Int("count", set.len()))
	return set
}

// loadCAPool reads a PEM bundle from ca_path into a client-CA trust pool.
//
// Single-CA constraint (HIGH-2): voicego supports EXACTLY ONE client CA for
// now. Revocation keys on serial alone (revoked.txt is serials), and X.509
// serials are unique only per-issuer, so a multi-CA bundle would make the
// revoked set ambiguous (a revoked serial from CA-A could falsely revoke a
// same-serial live cert from CA-B). Multi-CA + (issuer, serial) revocation is
// deferred to a future phase; until then a bundle with >1 certificate is a
// fatal config error. (Full doc lives in MTLS_SETUP.md.)
//
// We count by iterating PEM CERTIFICATE blocks and parsing each, because
// AppendCertsFromPEM does not report how many certs it accepted. An empty pool
// (no usable certificate) stays fatal — a trust anchor that accepts nobody is a
// config mistake.
func loadCAPool(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("transport: tls: read ca %s: %w", path, err)
	}

	count, err := countCACerts(data)
	if err != nil {
		return nil, fmt.Errorf("transport: tls: ca %s: %w", path, err)
	}
	if count == 0 {
		return nil, fmt.Errorf("transport: tls: ca %s contains no usable certificates", path)
	}
	if count > 1 {
		return nil, fmt.Errorf("mtls: ca_path contains %d certificates; voicego supports a single client CA (multi-CA revocation deferred to a future phase)", count)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("transport: tls: ca %s contains no usable certificates", path)
	}
	return pool, nil
}

// countCACerts counts parseable X.509 CERTIFICATE PEM blocks in data. A
// CERTIFICATE block that fails to parse is a fatal malformed-CA error. Non-
// CERTIFICATE PEM blocks (and trailing non-PEM bytes) are ignored, matching
// AppendCertsFromPEM's tolerance.
func countCACerts(data []byte) (int, error) {
	count := 0
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return count, nil
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return 0, fmt.Errorf("unparseable certificate: %w", err)
		}
		count++
	}
}

// loadCertPair reads the cert and key files and validates they form a matching
// pair via tls.X509KeyPair. Returning a *tls.Certificate lets the caller store
// it atomically as one unit (point 4: never a half-swap).
func loadCertPair(certPath, keyPath string) (*tls.Certificate, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("transport: tls: read server_cert %s: %w", certPath, err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("transport: tls: read server_key %s: %w", keyPath, err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("transport: tls: server cert/key are not a matching pair: %w", err)
	}
	return &cert, nil
}

// BuildServerTLSConfig returns the *tls.Config every TLS-wrapped transport
// hands to tls.Server. It pins all nine owner-decided knobs:
//
//   - MinVersion is plumbed from [mtls].min_tls_version (MEDIUM-1); config
//     validation pins it to TLS 1.3, so the floor is unchanged but the knob is
//     no longer cosmetic. No CipherSuites field: Go fixes the TLS 1.3 suites at
//     runtime, so there is no no-op knob to expose.
//   - ClientAuth = RequireAndVerifyClientCert + ClientCAs = loaded CA pool
//     (point 3): Go runs full chain/expiry/EKU verification before our hook.
//   - GetCertificate returns the live atomic cert (point 4): every handshake
//     reads whatever was last atomically stored, so a hot-reload is visible to
//     the next handshake with no listener restart.
//   - VerifyConnection (NOT VerifyPeerCertificate, point 3) runs AFTER Go's
//     default verification to add the revoked-serial check + identity extract
//   - audit log. It does not replace the default chain build.
//   - SessionTicketsDisabled left false (point 6): Go's default auto-rotating
//     tickets stay on.
func (m *TLSManager) BuildServerTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:       m.minVersion, // from config (MEDIUM-1); validation pins 1.3
		ClientAuth:       tls.RequireAndVerifyClientCert,
		ClientCAs:        m.caPool,
		GetCertificate:   m.getCertificate,
		VerifyConnection: m.verifyConnection,
		// SessionTicketsDisabled intentionally left false (point 6).
		// CipherSuites intentionally omitted (point 1): not configurable for
		// TLS 1.3.
	}
}

// getCertificate is the tls.Config.GetCertificate hook. It returns the live
// atomic cert. The *tls.ClientHelloInfo is unused: we serve one server cert
// regardless of SNI (voicego is not a virtual-host multiplexer).
func (m *TLSManager) getCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	c := m.cert.Load()
	if c == nil {
		// Should be impossible: NewTLSManager stores a cert and reloadCert
		// keeps the old one on failure. Defence-in-depth.
		return nil, errors.New("transport: tls: no server certificate loaded")
	}
	return c, nil
}

// verifyConnection is the tls.Config.VerifyConnection hook (point 3). It runs
// AFTER Go's default chain/expiry/EKU verification, so by the time we are
// called the peer's certificate chain is already trusted and unexpired. We
// add three things:
//
//	(a) revoked-serial check: reject if the leaf serial is in the revoked set.
//	(b) identity extraction: CN + SANs + serial, for audit + per-client limits.
//	(c) audit log of the accept/reject decision with full detail.
//
// The error returned here surfaces to the *server* (logged in full by the
// wrapping transport's audit log); the CLIENT only ever sees a generic
// "handshake failed" because TLS alerts do not carry our error string
// verbatim (point 9). We still keep the returned error generic-ish and put the
// real detail in the audit log emitted here.
func (m *TLSManager) verifyConnection(cs tls.ConnectionState) error {
	// Go guarantees at least one verified chain (and thus a leaf) reached this
	// hook under RequireAndVerifyClientCert; PeerCertificates[0] is the leaf.
	if len(cs.PeerCertificates) == 0 {
		// Defence-in-depth: should not happen with RequireAndVerifyClientCert.
		m.logger.Warn("mtls: verify: no peer certificate presented")
		return errors.New("no client certificate")
	}
	leaf := cs.PeerCertificates[0]
	id := identityFromCert(leaf)

	revoked := m.revoked.Load()
	if revoked.contains(leaf.SerialNumber) {
		// Detailed audit log (point 9): full serial + reason. The client gets
		// only a generic TLS alert.
		m.logger.Warn("mtls: handshake rejected",
			slog.String("reason", "revoked"),
			slog.String("serial", id.Serial),
			slog.String("cn", id.CommonName),
			slog.Any("san", id.SANs))
		return fmt.Errorf("client certificate revoked")
	}

	m.logger.Info("mtls: handshake accepted",
		slog.String("serial", id.Serial),
		slog.String("cn", id.CommonName),
		slog.Any("san", id.SANs))
	return nil
}

// reloadCert re-reads the cert + key files, validates them as a matching pair,
// and atomically swaps them as ONE unit (point 4). A failed reload keeps the
// OLD cert and logs the error — it never breaks the listener or crashes
// (point 4). Safe to call from SIGHUP and the fsnotify goroutine concurrently.
func (m *TLSManager) reloadCert() {
	_, _ = m.reloadCertStatus()
}

// reloadCertStatus is reloadCert with a change/error result for the daemon
// SIGHUP runtime status record. Logging and keep-last-good semantics are
// identical to reloadCert.
func (m *TLSManager) reloadCertStatus() (bool, error) {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	cert, err := loadCertPair(m.certPath, m.keyPath)
	if err != nil {
		m.logger.Error("mtls: cert reload failed, keeping previous certificate",
			slog.String("err", err.Error()))
		return false, err
	}
	old := m.cert.Load()
	changed := old == nil || len(old.Certificate) == 0 || len(cert.Certificate) == 0 ||
		!bytes.Equal(old.Certificate[0], cert.Certificate[0])
	m.cert.Store(cert)
	m.logger.Info("mtls: server certificate reloaded")
	return changed, nil
}

// reloadRevoked re-reads the revoked-serials file, swaps the set atomically,
// then closes any live session whose serial is NEWLY revoked (point 2). A
// reload failure (file vanished / perm denied) keeps the last-good set and
// logs the error (point 5). No configured path → no-op. Safe to call from
// SIGHUP and the interval goroutine concurrently.
func (m *TLSManager) reloadRevoked() {
	_, _ = m.reloadRevokedStatus()
}

// reloadRevokedStatus is reloadRevoked with a change/error result for the
// daemon SIGHUP runtime status record. Logging and keep-last-good semantics
// are identical to reloadRevoked.
func (m *TLSManager) reloadRevokedStatus() (bool, error) {
	if m.revokedPath == "" {
		return false, nil
	}

	// Hold reloadMu only for the file load + atomic swap. Closing victims is
	// deliberately done AFTER releasing the lock so a slow/blocked connection
	// close can never block a concurrent SIGHUP/fsnotify cert reload or the
	// next revocation reload.
	m.reloadMu.Lock()
	set, skipped, err := loadRevokedFile(m.revokedPath)
	if err != nil {
		m.reloadMu.Unlock()
		m.logger.Error("mtls: revoked reload failed, keeping last-good set",
			slog.String("path", m.revokedPath),
			slog.String("err", err.Error()))
		return false, err
	}
	old := m.revoked.Load()
	changed := !revokedSetsEqual(old, set)
	m.revoked.Store(set)
	m.reloadMu.Unlock()

	logRevokedSkips(m.logger, m.revokedPath, skipped)
	m.logger.Info("mtls: revoked set reloaded",
		slog.String("path", m.revokedPath),
		slog.Int("count", set.len()))

	// Close any live session whose serial is now revoked. New handshakes are
	// already rejected by verifyConnection reading the freshly-stored set; this
	// closes the connections that were established BEFORE the revocation.
	m.closeRevokedSessions(set)
	return changed, nil
}

func revokedSetsEqual(a, b *revokedSet) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.serials) != len(b.serials) {
		return false
	}
	for k := range a.serials {
		if _, ok := b.serials[k]; !ok {
			return false
		}
	}
	return true
}

// closeRevokedSessions walks the active-session registry and closes every
// session whose serial is present in the freshly-loaded revoked set. We
// snapshot the victims and remove them from the registry under sessMu, then
// close them OUTSIDE the lock asynchronously with a bounded wait so a slow
// close can never block the reload path. Each session's closeRevoked hook is
// idempotent; tlsConn.Close's deregisterSession call remains a harmless no-op
// for a victim already removed here.
func (m *TLSManager) closeRevokedSessions(set *revokedSet) {
	m.sessMu.Lock()
	var victims []*tlsSession
	for key, sessSet := range m.sessions {
		if _, ok := set.serials[key]; !ok {
			continue
		}
		for s := range sessSet {
			victims = append(victims, s)
		}
		delete(m.sessions, key)
	}
	m.sessMu.Unlock()
	if len(victims) == 0 {
		return
	}

	done := make(chan struct{})
	// Goroutine: one-shot revoked-victim closer.
	//   owner: reloadRevoked / recheck path's caller
	//   stop: runs to completion after closing the snapshot (each close is a
	//         non-blocking transport abort, bounded even if a Conn.Close stalls)
	//   observed: done channel below, waited up to revokedCloseWaitBound
	go func() {
		defer close(done)
		for _, s := range victims {
			m.logger.Warn("mtls: revoked cert in active session, closing",
				slog.String("peer", s.peer),
				slog.String("serial", s.serial))
			s.closeRevoked()
		}
	}()

	timer := time.NewTimer(revokedCloseWaitBound)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		m.logger.Warn("mtls: revoked session close still running after bound; continuing",
			slog.Int("victims", len(victims)))
	}
}

// registerSession adds a live TLS session to the by-serial registry so a
// revoked-set reload can find and close it (point 2). deregisterSession must
// be called exactly once when the session ends.
func (m *TLSManager) registerSession(s *tlsSession) {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	set := m.sessions[s.serial]
	if set == nil {
		set = make(map[*tlsSession]struct{})
		m.sessions[s.serial] = set
	}
	set[s] = struct{}{}
}

// recheckRevokedAfterRegister closes the revoke-during-connect TOCTOU window
// (MEDIUM-2). verifyConnection reads the revoked set during the handshake, but
// the session is registered only AFTER the handshake; a serial revoked in that
// window passes the stale check AND is missed by closeRevokedSessions (it was
// not yet registered). Immediately after registerSession we snapshot the
// CURRENT revoked set once and, if the session's serial is now revoked, close
// it via the same close-on-revoke path — shrinking the window to ~zero instead
// of waiting up to one revoked_check_interval. Race-free: a single atomic load
// of the set pointer; if a reload stores a newer set concurrently, either this
// check sees it (and closes here) or closeRevokedSessions sees the now-
// registered session (and closes there) — the session cannot survive either
// way. Returns true if it closed the session.
//
// When it closes the session it ALSO deregisters it from the by-serial
// registry (NEW-1): registerSession added the entry just before this runs, but
// the caller's revoked branch returns (nil, false) and so never builds the
// *tlsConn wrapper whose Close is the only other deregister hook — without the
// deregister here the registry entry would leak. deregisterSession is
// idempotent and lock-safe, so co-locating close+deregister here is correct.
func (m *TLSManager) recheckRevokedAfterRegister(s *tlsSession) bool {
	set := m.revoked.Load()
	if !set.contains(s.serialBig) {
		return false
	}
	m.logger.Warn("mtls: cert revoked during connect window, closing session",
		slog.String("peer", s.peer),
		slog.String("serial", s.serial))
	s.closeRevoked()
	m.deregisterSession(s)
	return true
}

// deregisterSession removes a session from the by-serial registry. Idempotent.
func (m *TLSManager) deregisterSession(s *tlsSession) {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	set := m.sessions[s.serial]
	if set == nil {
		return
	}
	delete(set, s)
	if len(set) == 0 {
		delete(m.sessions, s.serial)
	}
}

// Reload runs the SIGHUP reload path: cert + revoked, in that order (point 4:
// SIGHUP triggers the SAME reload path as the watchers). Exposed for main to
// wire to the signal handler and for tests.
func (m *TLSManager) Reload() {
	m.ReloadWithResult()
}

// ReloadResult is the independent outcome of one SIGHUP mTLS reload attempt.
// A cert failure and a revoked-set failure are reported separately and never
// prevent the other side from being attempted.
type ReloadResult struct {
	CertChanged       bool
	RevokedChanged    bool
	RevokedConfigured bool
	CertErr           error
	RevokedErr        error
}

// Changed reports whether any live TLS material changed.
func (r ReloadResult) Changed() bool { return r.CertChanged || r.RevokedChanged }

// Err joins independent cert/revoked reload failures, or nil.
func (r ReloadResult) Err() error {
	return errors.Join(r.CertErr, r.RevokedErr)
}

// ReloadWithResult runs the SIGHUP reload path (cert + revoked, in that order)
// and reports whether material changed or which independent load failed. The
// live certificate/revoked state keeps its last-good value on failure.
func (m *TLSManager) ReloadWithResult() ReloadResult {
	var r ReloadResult
	r.CertChanged, r.CertErr = m.reloadCertStatus()
	r.RevokedConfigured = m.revokedPath != ""
	r.RevokedChanged, r.RevokedErr = m.reloadRevokedStatus()
	return r
}

// Start launches the watcher goroutines: the periodic revoked-reload ticker
// (always) and, when autoReload is set, the fsnotify directory watch of the
// cert/key directory (point 4). Calling Start more than once is a no-op after
// the first. ctx governs the watcher lifetime in addition to Stop.
func (m *TLSManager) Start(ctx context.Context) error {
	m.lifeMu.Lock()
	defer m.lifeMu.Unlock()
	if m.started {
		return nil
	}
	m.started = true
	m.mgrCtx, m.mgrCancel = context.WithCancel(ctx)

	if m.autoReload {
		w, err := fsnotify.NewWatcher()
		if err != nil {
			// fsnotify init failure degrades to SIGHUP + interval only; it
			// must not stop the server. Log and continue without the watch.
			m.logger.Error("mtls: fsnotify watcher init failed, file-watch disabled (SIGHUP + interval still active)",
				slog.String("err", err.Error()))
		} else {
			m.watcher = w
			if err := m.addWatchDirs(); err != nil {
				m.logger.Error("mtls: fsnotify add-watch failed, file-watch disabled",
					slog.String("err", err.Error()))
				_ = w.Close()
				m.watcher = nil
			} else {
				m.wg.Add(1)
				go m.watchFiles()
			}
		}
	}

	m.wg.Add(1)
	go m.watchInterval()
	return nil
}

// addWatchDirs registers the DIRECTORIES holding the cert, key, and (if set)
// revoked file with fsnotify. We watch directories, not files (point 4):
// editors and provisioning tools write tmp+rename, producing a new inode a
// per-file watch would miss. De-dup so a single dir holding all three is
// watched once.
func (m *TLSManager) addWatchDirs() error {
	dirs := map[string]struct{}{
		filepath.Dir(m.certPath): {},
		filepath.Dir(m.keyPath):  {},
	}
	if m.revokedPath != "" {
		dirs[filepath.Dir(m.revokedPath)] = struct{}{}
	}
	for d := range dirs {
		if err := m.watcher.Add(d); err != nil {
			return fmt.Errorf("transport: tls: watch dir %s: %w", d, err)
		}
	}
	return nil
}

// watchFiles is the fsnotify goroutine. On a Create/Write/Rename/Remove event
// touching one of our watched paths it re-stats and reloads the affected
// resource. We reload conservatively: a cert/key event reloads the cert pair;
// a revoked-file event reloads the revoked set. Events are coalesced naturally
// by the reloadMu serialisation (a burst of writes during a rename just runs
// the loader a couple of times, each idempotent).
//
// Owner: Start. Stop: Stop cancels mgrCtx and closes the watcher (which closes
// Events); the loop returns on either. Observation point: the select below.
func (m *TLSManager) watchFiles() {
	defer m.wg.Done()
	for {
		select {
		case <-m.mgrCtx.Done():
			return
		case ev, ok := <-m.watcher.Events:
			if !ok {
				return
			}
			// Only act on events for paths we care about. fsnotify reports the
			// affected path; compare by clean base path so a tmp+rename of the
			// real file (Create of the final name) triggers a reload.
			name := filepath.Clean(ev.Name)
			if name == filepath.Clean(m.certPath) || name == filepath.Clean(m.keyPath) {
				m.reloadCert()
			}
			if m.revokedPath != "" && name == filepath.Clean(m.revokedPath) {
				m.reloadRevoked()
			}
		case err, ok := <-m.watcher.Errors:
			if !ok {
				return
			}
			m.logger.Warn("mtls: fsnotify error", slog.String("err", err.Error()))
		}
	}
}

// watchInterval is the periodic revoked-reload ticker (point 5: periodic
// reload every checkInterval, in addition to SIGHUP and fsnotify). Owner:
// Start. Stop: Stop cancels mgrCtx; the loop returns. Observation point: the
// select below.
func (m *TLSManager) watchInterval() {
	defer m.wg.Done()
	t := time.NewTicker(m.checkInterval)
	defer t.Stop()
	for {
		select {
		case <-m.mgrCtx.Done():
			return
		case <-t.C:
			m.reloadRevoked()
		}
	}
}

// Stop cancels the watcher goroutines, closes the fsnotify watcher, and joins
// both goroutines. Idempotent-ish: a second Stop after the first is a no-op
// (mgrCancel and watcher.Close tolerate repeats). Safe to call even if Start
// was never invoked.
func (m *TLSManager) Stop() {
	m.lifeMu.Lock()
	if !m.started {
		m.lifeMu.Unlock()
		return
	}
	if m.mgrCancel != nil {
		m.mgrCancel()
	}
	if m.watcher != nil {
		_ = m.watcher.Close()
	}
	// Release lifeMu BEFORE wg.Wait so a watcher goroutine that wants the lock
	// (none does today) cannot deadlock the join; started stays true, so a
	// concurrent Stop short-circuits and a concurrent Start is a no-op.
	m.lifeMu.Unlock()
	m.wg.Wait()
}

// ---- identity ----

// certIdentity is the audit + per-client-limit identity extracted from a peer
// leaf certificate (point 8). Serial is the canonical lower-case hex of the
// X.509 serial number; CertID is the SHA-256-derived stable identity (3.3.5).
type certIdentity struct {
	CommonName string
	SANs       []string
	Serial     string
}

// identityFromCert extracts CN, the union of all SAN forms (DNS, email, IP,
// URI), and the serial (canonical hex) from a leaf certificate. The SAN list
// is for audit visibility; the per-client limit keys on CertID (3.3.5).
func identityFromCert(cert *x509.Certificate) certIdentity {
	id := certIdentity{
		CommonName: cert.Subject.CommonName,
		Serial:     serialKey(cert.SerialNumber),
	}
	id.SANs = append(id.SANs, cert.DNSNames...)
	id.SANs = append(id.SANs, cert.EmailAddresses...)
	for _, ip := range cert.IPAddresses {
		id.SANs = append(id.SANs, ip.String())
	}
	for _, u := range cert.URIs {
		id.SANs = append(id.SANs, u.String())
	}
	return id
}

// CertBoundIdentity is the cert-derived identity the session layer binds to an
// mTLS connection (Phase 3.3.5). It is computed once at handshake time from the
// VERIFIED leaf certificate (cs.PeerCertificates[0]) and is immutable for the
// life of the connection:
//
//   - CertID is the stable SECURITY identity: hex(sha256(cert.Raw)[:16]),
//     32 hex chars. It keys the per-client connection limit (3.6) and is the
//     real client identity SSIP SET CLIENT_NAME must NOT be able to change.
//   - DisplayName is the cosmetic label only: the leaf Subject CN. SET
//     CLIENT_NAME updates the session's display name, never CertID.
//   - AuditSerial is the canonical serial-hex (serialKey form) for audit logs.
//     The revoked check still keys on this serial (revoked.txt is serials);
//     only the identity/limit key is CertID.
type CertBoundIdentity struct {
	CertID      string
	DisplayName string
	AuditSerial string
}

// certIDFromRaw computes the stable cert identity: hex(sha256(cert.Raw)[:16]).
// cert.Raw is the DER of the whole leaf, so the id is stable across reconnects
// of the SAME credential and distinct across different certs (even ones that
// share a serial under different issuers).
func certIDFromRaw(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// certBoundIdentityFromCert derives the three 3.3.5 fields from a verified leaf.
func certBoundIdentityFromCert(leaf *x509.Certificate) CertBoundIdentity {
	return CertBoundIdentity{
		CertID:      certIDFromRaw(leaf.Raw),
		DisplayName: leaf.Subject.CommonName,
		AuditSerial: serialKey(leaf.SerialNumber),
	}
}

// identityBearer is implemented by the *tlsConn wrapper so the per-client-limit
// key (ClientIdentity) and the session layer can read the cert-bound identity
// through the wrapper without unwrapping to the embedded *tls.Conn (embedding
// does not satisfy a *tls.Conn type assertion). The identity is captured at
// handshake time on the session record.
type identityBearer interface {
	peerCertID() (string, bool)
	certBoundIdentity() (CertBoundIdentity, bool)
}

// CertBoundIdentityOf returns the cert-bound identity for a completed-handshake
// TLS conn (the *tlsConn wrapper), and ok=false for any non-TLS conn. The
// server session layer uses it to bind cert_id / display_name / audit_serial
// to a session (3.3.5). A non-mTLS conn returns ok=false, so the session falls
// back to the legacy (self-asserted CLIENT_NAME) identity path unchanged.
func CertBoundIdentityOf(conn net.Conn) (CertBoundIdentity, bool) {
	if ib, ok := conn.(identityBearer); ok {
		return ib.certBoundIdentity()
	}
	// A bare *tls.Conn (e.g. in a unit test that did not go through the
	// wrapper) is supported too, by recomputing from its connection state.
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return CertBoundIdentity{}, false
	}
	cs := tc.ConnectionState()
	if len(cs.PeerCertificates) == 0 {
		return CertBoundIdentity{}, false
	}
	return certBoundIdentityFromCert(cs.PeerCertificates[0]), true
}

// tlsCertIDFromConn returns the cert-bound CertID of a completed-handshake TLS
// conn's peer leaf certificate, and ok=false for a non-TLS conn or a conn whose
// handshake produced no peer certificate. It recognises both a bare *tls.Conn
// and the *tlsConn wrapper (via identityBearer). Used by ClientIdentity to key
// the per-client limit on cert_id for TLS conns (3.3.5: serial → cert_id).
func tlsCertIDFromConn(conn net.Conn) (string, bool) {
	if ib, ok := conn.(identityBearer); ok {
		return ib.peerCertID()
	}
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return "", false
	}
	cs := tc.ConnectionState()
	if len(cs.PeerCertificates) == 0 {
		return "", false
	}
	return certIDFromRaw(cs.PeerCertificates[0].Raw), true
}
