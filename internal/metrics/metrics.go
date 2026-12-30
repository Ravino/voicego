// Package metrics provides a small, dependency-free, allocation-free runtime
// metrics registry for voicegod.
//
// Design constraints:
//   - No package-level mutable state: callers construct a Registry and inject
//     it into the components they want to observe. A nil *Registry is a safe
//     no-op so wiring is optional in tests.
//   - The hot paths (counter increment, gauge add, histogram observe) use only
//     sync/atomic operations and pre-allocated fixed-size storage; no locks,
//     no map lookups and no allocations.
//   - Latency histograms use a fixed exponential bucket set. Snapshots expose
//     cumulative bucket counts plus min/max/sum/count and approximate
//     percentiles (bucket upper bound clamped to max).
package metrics

import (
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Verb identifies the SSIP verb that admitted a request. The fixed enum keeps
// the accepted-by-verb counter array allocation-free on the hot path.
type Verb int

const (
	// VerbSpeak is the SSIP SPEAK verb.
	VerbSpeak Verb = iota
	// VerbChar is the SSIP CHAR verb.
	VerbChar
	// VerbKey is the SSIP KEY verb.
	VerbKey
	// VerbSoundIcon is the SSIP SOUND_ICON verb.
	VerbSoundIcon
	verbCount
)

// String returns the canonical label for v ("SPEAK", "CHAR", ...).
func (v Verb) String() string {
	switch v {
	case VerbSpeak:
		return "SPEAK"
	case VerbChar:
		return "CHAR"
	case VerbKey:
		return "KEY"
	case VerbSoundIcon:
		return "SOUND_ICON"
	default:
		return "unknown"
	}
}

// ErrorClass groups request failures by cause. The fixed enum keeps the
// failed-by-class counter array allocation-free.
type ErrorClass int

const (
	// ErrorInternal is an unclassified local failure (e.g. a panic).
	ErrorInternal ErrorClass = iota
	// ErrorEngineDead means the target engine is DEAD (restart budget spent).
	ErrorEngineDead
	// ErrorEngineExcluded means the target engine was excluded at validation.
	ErrorEngineExcluded
	// ErrorEngineWedge means stream.Recv exceeded the wedge deadline.
	ErrorEngineWedge
	// ErrorSynthesize means EnsureReady/Synthesize/stream failed.
	ErrorSynthesize
	// ErrorSink means opening, writing to or draining the audio sink failed.
	ErrorSink
	// ErrorFormatMismatch means the engine/sink PCM format was incompatible.
	ErrorFormatMismatch
	errorClassCount
)

// String returns the canonical label for c.
func (c ErrorClass) String() string {
	switch c {
	case ErrorInternal:
		return "internal"
	case ErrorEngineDead:
		return "engine_dead"
	case ErrorEngineExcluded:
		return "engine_excluded"
	case ErrorEngineWedge:
		return "engine_wedge"
	case ErrorSynthesize:
		return "synthesize"
	case ErrorSink:
		return "sink"
	case ErrorFormatMismatch:
		return "format_mismatch"
	default:
		return "unknown"
	}
}

// Counter is a monotonic uint64 counter. Safe for concurrent use.
type Counter struct {
	v atomic.Uint64
}

// Inc adds one.
func (c *Counter) Inc() { c.v.Add(1) }

// Add adds delta.
func (c *Counter) Add(delta uint64) {
	if delta == 0 {
		return
	}
	c.v.Add(delta)
}

// Load returns the current value.
func (c *Counter) Load() uint64 { return c.v.Load() }

// Gauge is an int64 gauge. Safe for concurrent use.
type Gauge struct {
	v atomic.Int64
}

// Add adds delta to the gauge.
func (g *Gauge) Add(delta int64) {
	if delta == 0 {
		return
	}
	g.v.Add(delta)
}

// Set stores v.
func (g *Gauge) Set(v int64) { g.v.Store(v) }

// Load returns the current value.
func (g *Gauge) Load() int64 { return g.v.Load() }

// Histogram is a lock-free latency histogram with fixed upper bounds. Observe
// is allocation-free; Snapshot allocates the exported copy.
type Histogram struct {
	bounds []int64         // nanosecond upper bounds, strictly increasing
	counts []atomic.Uint64 // len(bounds)+1; last is the +Inf overflow bucket
	count  atomic.Uint64
	sum    atomic.Uint64 // nanoseconds
	min    atomic.Int64  // nanoseconds; math.MaxInt64 when empty
	max    atomic.Int64  // nanoseconds
}

// init resets h to an empty histogram with the supplied bounds. Call once
// before the histogram is shared; not safe concurrently with Observe.
func (h *Histogram) init(bounds []time.Duration) {
	h.bounds = make([]int64, len(bounds))
	for i, b := range bounds {
		h.bounds[i] = int64(b)
	}
	h.counts = make([]atomic.Uint64, len(bounds)+1)
	h.count.Store(0)
	h.sum.Store(0)
	h.min.Store(math.MaxInt64)
	h.max.Store(0)
}

// Observe records one duration. Negative durations are clamped to zero.
func (h *Histogram) Observe(d time.Duration) {
	ns := int64(d)
	if ns < 0 {
		ns = 0
	}
	// Binary search for the first bound >= ns; fall through to +Inf.
	idx := len(h.bounds)
	lo, hi := 0, len(h.bounds)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if ns <= h.bounds[mid] {
			idx = mid
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	h.counts[idx].Add(1)
	h.count.Add(1)
	h.sum.Add(uint64(ns))
	for {
		cur := h.min.Load()
		if ns >= cur || h.min.CompareAndSwap(cur, ns) {
			break
		}
	}
	for {
		cur := h.max.Load()
		if ns <= cur || h.max.CompareAndSwap(cur, ns) {
			break
		}
	}
}

// BucketCount is one cumulative histogram bucket in a snapshot.
type BucketCount struct {
	// UpperBound is the inclusive upper bound of the bucket.
	UpperBound time.Duration
	// Cumulative is the number of observations <= UpperBound.
	Cumulative uint64
}

// HistogramSnapshot is a consistent-enough copy of a Histogram's counters.
type HistogramSnapshot struct {
	Count uint64
	Sum   time.Duration
	Min   time.Duration
	Max   time.Duration
	// Overflow is the number of observations above the largest finite bucket
	// (i.e. the count in the +Inf bucket).
	Overflow uint64
	Buckets  []BucketCount // cumulative, in increasing bound order
}

// Quantile returns an approximate quantile (0..1) from the fixed buckets.
// The estimate is the upper bound of the first bucket whose cumulative count
// reaches the rank, clamped to [Min, Max]. Returns 0 when Count is 0.
func (h HistogramSnapshot) Quantile(q float64) time.Duration {
	if h.Count == 0 {
		return 0
	}
	if q <= 0 {
		return h.Min
	}
	if q >= 1 {
		return h.Max
	}
	rank := uint64(math.Ceil(q * float64(h.Count)))
	if rank == 0 {
		rank = 1
	}
	for _, b := range h.Buckets {
		if b.Cumulative >= rank {
			upper := b.UpperBound
			if upper > h.Max {
				upper = h.Max
			}
			if upper < h.Min {
				upper = h.Min
			}
			return upper
		}
	}
	return h.Max
}

func (h *Histogram) snapshot() HistogramSnapshot {
	cnt := h.count.Load()
	hs := HistogramSnapshot{
		Count: cnt,
		Sum:   time.Duration(h.sum.Load()),
	}
	if cnt > 0 {
		hs.Min = time.Duration(h.min.Load())
		hs.Max = time.Duration(h.max.Load())
	}
	hs.Buckets = make([]BucketCount, 0, len(h.bounds)+1)
	var cum uint64
	for i := range h.counts {
		n := h.counts[i].Load()
		cum += n
		upper := time.Duration(0)
		if i < len(h.bounds) {
			upper = time.Duration(h.bounds[i])
		} else {
			// +Inf bucket: expose the largest observed value as its upper bound
			// in the snapshot. The Prometheus exporter labels this bucket +Inf.
			upper = hs.Max
			hs.Overflow = n
		}
		hs.Buckets = append(hs.Buckets, BucketCount{UpperBound: upper, Cumulative: cum})
	}
	return hs
}

// VerbCounts holds accepted-request totals by verb.
type VerbCounts struct {
	Speak     uint64
	Char      uint64
	Key       uint64
	SoundIcon uint64
}

// Total returns the sum of all verb counts.
func (v VerbCounts) Total() uint64 {
	return v.Speak + v.Char + v.Key + v.SoundIcon
}

// ErrorCounts holds failed-request totals by error class.
type ErrorCounts struct {
	Internal       uint64
	EngineDead     uint64
	EngineExcluded uint64
	EngineWedge    uint64
	Synthesize     uint64
	Sink           uint64
	FormatMismatch uint64
}

// Total returns the sum of all error-class counts.
func (e ErrorCounts) Total() uint64 {
	return e.Internal + e.EngineDead + e.EngineExcluded + e.EngineWedge +
		e.Synthesize + e.Sink + e.FormatMismatch
}

// Snapshot is a point-in-time copy of every metric in a Registry.
type Snapshot struct {
	SessionsConnected uint64
	SessionsActive    int64

	RequestsAccepted  VerbCounts
	RequestsCompleted uint64
	RequestsCancelled uint64
	RequestsFailed    ErrorCounts

	// EngineRestarts is the unlabeled global sum of successful engine restarts,
	// derived from EngineRestartsOK so it always equals the per-engine sum.
	EngineRestarts uint64
	// EngineRestartTriggers counts dispatcher wedge signals requesting an
	// engine restart (distinct from the successful-restart counter; a trigger
	// may coalesce with an in-flight crash or target a dead engine).
	EngineRestartTriggers uint64
	EngineExclusions      uint64

	// EngineStates is the sorted one-hot map of engine lifecycle states:
	// every (engine, state) pair observed since start, Active=true for the
	// engine's current state and false for its previous states.
	EngineStates []EngineStateSample
	// EngineCrashes counts crashes by engine and bounded reason
	// (exit|health|wedge|spawn).
	EngineCrashes []EngineReasonCount
	// EngineRestartAttempts counts scheduled restart attempts per engine.
	EngineRestartAttempts []EngineCount
	// EngineRestartsOK counts successful respawns per engine.
	EngineRestartsOK []EngineCount
	// EngineDead reports the per-engine DEAD gauge (1 when DEAD, recoverable
	// or terminal).
	EngineDead []EngineDeadSample
	// EngineRecoveryAttempts counts recovery probes started per engine.
	EngineRecoveryAttempts []EngineCount
	// EngineRecoveryFailures counts recovery probes that failed (excluding
	// shutdown-aborted probes) per engine.
	EngineRecoveryFailures []EngineCount
	// EngineRecoveries counts recovery probes that reached READY per engine.
	EngineRecoveries []EngineCount
	// EngineRecoveryPending reports the per-engine recovery-pending gauge
	// (1 while DEAD and quarantined/probing, 0 otherwise).
	EngineRecoveryPending []EnginePendingSample
	// EngineRecoveryCooldown observes the cooldown duration armed before each
	// recovery probe.
	EngineRecoveryCooldown HistogramSnapshot
	// EngineKillAbandoned counts bounded-kill timeouts that escalated to a
	// process-group SIGKILL per engine.
	EngineKillAbandoned []EngineCount
	// EngineRestartBackoff observes the backoff duration before each respawn.
	EngineRestartBackoff HistogramSnapshot
	// EngineHealthStarved counts health-probe deadlines skipped because the
	// daemon itself was scheduling-starved, by engine (ADR-0022).
	EngineHealthStarved []EngineCount
	// EngineHealthUnresponsive counts confirmed non-starved unresponsive events
	// that triggered timeout quarantine, by engine (ADR-0022).
	EngineHealthUnresponsive []EngineCount
	// EngineTimeoutFailures counts timeout-class spawn/probe failures by
	// engine and bounded kind (spawn|probe) (ADR-0022).
	EngineTimeoutFailures []EngineKindCount

	SinkOpensOK      uint64
	SinkOpensFail    uint64
	SinkPrewarmsOK   uint64
	SinkPrewarmsFail uint64
	// SinkUnderruns counts cumulative device underruns/xruns reported by the
	// active sink's optional Diagnostics interface.
	SinkUnderruns uint64
	// SinkUnderrunCounts breaks SinkUnderruns down by output module and backend
	// kind. It is bounded by configured output endpoints and loaded backend kinds.
	SinkUnderrunCounts []SinkUnderrunCount
	// SinkResidualCancels counts arbiter-issued residual Cancel calls on
	// preemption or a missing worker terminal op.
	SinkResidualCancels uint64
	// SinkStuckEvents counts modules marked stuck after an op ignored
	// cancellation beyond the teardown budget.
	SinkStuckEvents uint64
	// SinkDeviceLoss counts asynchronous device-loss/reset events reported by
	// EventSource sinks by module and kind (lost|reset).
	SinkDeviceLoss []SinkDeviceLossCount
	// SinkFallbacks counts "auto" output-module fallback transitions by
	// from->to module pair.
	SinkFallbacks []SinkFallbackCount

	// PreemptionsQueued counts queued requests removed by admission-time
	// preemption; PreemptionsActive counts active requests cancelled by
	// preemption (per-triple and device-lease).
	PreemptionsQueued uint64
	PreemptionsActive uint64

	AudioBytesWritten uint64

	QueueDepth      int64
	QueueRejections uint64

	QueueDwell  HistogramSnapshot
	SynthStart  HistogramSnapshot
	SynthRPC    HistogramSnapshot
	SinkOpen    HistogramSnapshot
	SinkHandoff HistogramSnapshot
	FirstChunk  HistogramSnapshot
	Total       HistogramSnapshot

	// PauseActive is the number of clients whose dispatch pause gate is set;
	// PauseTotal counts successful pause-gate transitions by action.
	PauseActive int64
	PauseTotal  PauseCounts

	// Build is the static build/runtime identity (voicegod_build_info).
	Build BuildInfo
	// GoGoroutines, GoHeapAllocBytes, GoGCCyclesTotal and
	// ProcessResidentMemoryBytes are sampled from Go runtime/metrics (and
	// /proc/self/statm on Linux) at Snapshot time, i.e. on cache refresh.
	GoGoroutines               int64
	GoHeapAllocBytes           uint64
	GoGCCyclesTotal            uint64
	ProcessResidentMemoryBytes uint64
}

// EngineStateSample is one voicegod_engine_state{engine,state} series.
type EngineStateSample struct {
	Engine string
	State  string
	Active bool
}

// EngineReasonCount is one labeled engine crash counter series.
type EngineReasonCount struct {
	Engine string
	Reason string
	Count  uint64
}

// EngineCount is one per-engine counter series.
type EngineCount struct {
	Engine string
	Count  uint64
}

// EngineKindCount is one per-engine/bounded-kind counter series.
type EngineKindCount struct {
	Engine string
	Kind   string
	Count  uint64
}

// EngineDeadSample is one per-engine DEAD gauge series.
type EngineDeadSample struct {
	Engine string
	Dead   bool
}

// EnginePendingSample is one per-engine recovery-pending gauge series.
type EnginePendingSample struct {
	Engine  string
	Pending bool
}

// SinkDeviceLossCount is one per-module/kind device-loss counter series.
type SinkDeviceLossCount struct {
	Module string
	Kind   string
	Count  uint64
}

// SinkUnderrunCount is one per-module/backend-kind underrun counter series.
type SinkUnderrunCount struct {
	Module string
	Kind   string
	Count  uint64
}

// SinkFallbackCount is one from->to auto sink fallback counter series.
type SinkFallbackCount struct {
	From  string
	To    string
	Count uint64
}

type engineReasonKey struct{ engine, reason string }
type engineKindKey struct{ engine, kind string }
type moduleKindKey struct{ module, kind string }
type sinkFallbackKey struct{ from, to string }

// Registry is the process-local metrics collector. Construct with New and
// inject the pointer into servers, dispatchers and adapters. All methods are
// safe for concurrent use and nil-safe (a nil *Registry records nothing).
type Registry struct {
	sessionsConnected Counter
	sessionsActive    Gauge

	requestsAccepted  [verbCount]Counter
	requestsCompleted Counter
	requestsCancelled Counter
	requestsFailed    [errorClassCount]Counter

	engineRestartTriggers Counter
	engineExclusions      Counter

	// Cold-path labeled engine metrics, guarded by engineMu (never touched on
	// the audio hot path).
	engineMu                 sync.Mutex
	engineStateMap           map[string]map[string]bool // engine -> state -> active (key exists once seen)
	engineCrashes            map[engineReasonKey]uint64
	engineRestartAttempts    map[string]uint64
	engineRestartsOK         map[string]uint64
	engineDeadMap            map[string]bool
	engineRecoveryAttempts   map[string]uint64
	engineRecoveryFailures   map[string]uint64
	engineRecoveries         map[string]uint64
	engineRecoveryPending    map[string]bool
	engineRecoveryCooldown   Histogram
	engineKillAbandonedMap   map[string]uint64
	engineRestartBackoff     Histogram
	engineHealthStarved      map[string]uint64
	engineHealthUnresponsive map[string]uint64
	engineTimeoutFailures    map[engineKindKey]uint64

	sinkDeviceLossMu sync.Mutex
	sinkDeviceLoss   map[moduleKindKey]uint64

	sinkUnderrunMu   sync.Mutex
	sinkUnderrunKeys map[moduleKindKey]uint64

	sinkFallbackMu sync.Mutex
	sinkFallbacks  map[sinkFallbackKey]uint64

	sinkOpensOK      Counter
	sinkOpensFail    Counter
	sinkPrewarmsOK   Counter
	sinkPrewarmsFail Counter
	sinkUnderruns    Counter

	sinkResidualCancels Counter
	sinkStuckEvents     Counter
	preemptionsQueued   Counter
	preemptionsActive   Counter

	audioBytesWritten Counter

	queueDepth      Gauge
	queueRejections Counter

	queueDwell  Histogram
	synthStart  Histogram
	synthRPC    Histogram
	sinkOpen    Histogram
	sinkHandoff Histogram
	firstChunk  Histogram
	total       Histogram

	pauseActive Gauge
	pauseTotal  [2]Counter // action: 0=pause, 1=resume

	buildInfo atomic.Pointer[BuildInfo]
}

// New constructs an empty Registry. It allocates all counters and histograms
// up front; subsequent hot-path updates allocate nothing.
func New() *Registry {
	r := &Registry{}
	bi := readBuildInfoStatic()
	r.buildInfo.Store(&bi)
	r.queueDwell.initSeconds()
	r.synthStart.initSeconds()
	r.synthRPC.initSeconds()
	r.sinkOpen.initSeconds()
	r.sinkHandoff.initSeconds()
	r.firstChunk.initSeconds()
	r.total.initSeconds()
	r.engineRestartBackoff.init([]time.Duration{
		10 * time.Millisecond,
		50 * time.Millisecond,
		100 * time.Millisecond,
		250 * time.Millisecond,
		500 * time.Millisecond,
		time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
	})
	r.engineRecoveryCooldown.init([]time.Duration{
		time.Second,
		5 * time.Second,
		15 * time.Second,
		30 * time.Second,
		time.Minute,
		2 * time.Minute,
		5 * time.Minute,
		10 * time.Minute,
		30 * time.Minute,
		time.Hour,
	})
	return r
}

// latencyBounds is the shared fixed bucket set for every latency histogram.
// It includes the 30 ms synth-start target, the 50 ms first-chunk target and
// the 1.5 s default sink-open timeout, plus sub-millisecond bounds for local
// queue-dwell/median resolution.
var latencyBounds = []time.Duration{
	100 * time.Microsecond,
	250 * time.Microsecond,
	500 * time.Microsecond,
	time.Millisecond,
	2500 * time.Microsecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	25 * time.Millisecond,
	30 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	1500 * time.Millisecond,
	2500 * time.Millisecond,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

func (h *Histogram) initSeconds() {
	h.init(latencyBounds)
}

// SessionConnected records a newly admitted client session and increments the
// active-session gauge.
func (r *Registry) SessionConnected() {
	if r == nil {
		return
	}
	r.sessionsConnected.Inc()
	r.sessionsActive.Add(1)
}

// SessionDisconnected decrements the active-session gauge.
func (r *Registry) SessionDisconnected() {
	if r == nil {
		return
	}
	r.sessionsActive.Add(-1)
}

// RequestAccepted records a request admitted to the dispatcher for verb.
func (r *Registry) RequestAccepted(verb Verb) {
	if r == nil || verb < 0 || verb >= verbCount {
		return
	}
	r.requestsAccepted[verb].Inc()
}

// RequestCompleted records a request that reached END.
func (r *Registry) RequestCompleted() {
	if r == nil {
		return
	}
	r.requestsCompleted.Inc()
}

// RequestCancelled records a request that ended in CANCELLED (or was dropped
// when its session disconnected).
func (r *Registry) RequestCancelled() {
	if r == nil {
		return
	}
	r.requestsCancelled.Inc()
}

// RequestFailed records a request that ended in an error of class c.
func (r *Registry) RequestFailed(c ErrorClass) {
	if r == nil || c < 0 || c >= errorClassCount {
		return
	}
	r.requestsFailed[c].Inc()
}

// EngineRestart records a dispatcher wedge signal requesting an engine restart
// (the distinct dispatcher-side trigger counter). Successful restarts are
// counted per engine by EngineRestartOK; the unlabeled restarts total is their
// sum.
func (r *Registry) EngineRestart() {
	if r == nil {
		return
	}
	r.engineRestartTriggers.Inc()
}

// EngineExclusion records an engine exclusion.
func (r *Registry) EngineExclusion() {
	if r == nil {
		return
	}
	r.engineExclusions.Inc()
}

// EngineState sets the one-hot engine state gauge: engine's prior states are
// cleared and state becomes the active series. Cold path (mutex-guarded).
func (r *Registry) EngineState(engine, state string) {
	if r == nil || engine == "" || state == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineStateMap == nil {
		r.engineStateMap = make(map[string]map[string]bool)
	}
	m := r.engineStateMap[engine]
	if m == nil {
		m = make(map[string]bool)
		r.engineStateMap[engine] = m
	}
	for k := range m {
		m[k] = false
	}
	m[state] = true
}

// EngineCrash records an engine crash by bounded reason
// (exit|health|wedge|spawn).
func (r *Registry) EngineCrash(engine, reason string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineCrashes == nil {
		r.engineCrashes = make(map[engineReasonKey]uint64)
	}
	r.engineCrashes[engineReasonKey{engine: engine, reason: reason}]++
}

// EngineRestartAttempt records a scheduled restart attempt (CRASHED→RESTARTING).
func (r *Registry) EngineRestartAttempt(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineRestartAttempts == nil {
		r.engineRestartAttempts = make(map[string]uint64)
	}
	r.engineRestartAttempts[engine]++
}

// EngineRestartOK records a successful engine respawn per engine. The
// unlabeled global EngineRestarts total is derived as the sum of these series
// in Snapshot so the two can never diverge.
func (r *Registry) EngineRestartOK(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineRestartsOK == nil {
		r.engineRestartsOK = make(map[string]uint64)
	}
	r.engineRestartsOK[engine]++
}

// EngineDead sets the per-engine DEAD gauge.
func (r *Registry) EngineDead(engine string, dead bool) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineDeadMap == nil {
		r.engineDeadMap = make(map[string]bool)
	}
	r.engineDeadMap[engine] = dead
}

// EngineRecoveryAttempt records one recovery probe start for engine.
func (r *Registry) EngineRecoveryAttempt(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineRecoveryAttempts == nil {
		r.engineRecoveryAttempts = make(map[string]uint64)
	}
	r.engineRecoveryAttempts[engine]++
}

// EngineRecoveryFailure records one failed recovery probe for engine.
func (r *Registry) EngineRecoveryFailure(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineRecoveryFailures == nil {
		r.engineRecoveryFailures = make(map[string]uint64)
	}
	r.engineRecoveryFailures[engine]++
}

// EngineRecoveryOK records one recovery probe that reached READY for engine.
func (r *Registry) EngineRecoveryOK(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineRecoveries == nil {
		r.engineRecoveries = make(map[string]uint64)
	}
	r.engineRecoveries[engine]++
}

// EngineRecoveryPending sets the per-engine recovery-pending gauge (1 while
// the engine is DEAD and quarantined/probing, 0 otherwise).
func (r *Registry) EngineRecoveryPending(engine string, pending bool) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineRecoveryPending == nil {
		r.engineRecoveryPending = make(map[string]bool)
	}
	r.engineRecoveryPending[engine] = pending
}

// ObserveEngineRecoveryCooldown records the cooldown armed before a recovery
// probe.
func (r *Registry) ObserveEngineRecoveryCooldown(d time.Duration) {
	if r == nil {
		return
	}
	r.engineMu.Lock()
	r.engineRecoveryCooldown.Observe(d)
	r.engineMu.Unlock()
}

// EngineHealthStarved records a health probe deadline skipped because the
// daemon itself was scheduling-starved (ADR-0022 §2.2).
func (r *Registry) EngineHealthStarved(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineHealthStarved == nil {
		r.engineHealthStarved = make(map[string]uint64)
	}
	r.engineHealthStarved[engine]++
}

// EngineHealthUnresponsive records a confirmed non-starved unresponsive event
// that triggered timeout quarantine (ADR-0022 §2.2).
func (r *Registry) EngineHealthUnresponsive(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineHealthUnresponsive == nil {
		r.engineHealthUnresponsive = make(map[string]uint64)
	}
	r.engineHealthUnresponsive[engine]++
}

// EngineTimeoutFailure records one timeout-class spawn/probe failure for
// engine; kind is bounded to spawn|probe (ADR-0022 §2.3).
func (r *Registry) EngineTimeoutFailure(engine, kind string) {
	if r == nil || engine == "" || kind == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineTimeoutFailures == nil {
		r.engineTimeoutFailures = make(map[engineKindKey]uint64)
	}
	r.engineTimeoutFailures[engineKindKey{engine: engine, kind: kind}]++
}

// EngineKillAbandoned records one bounded-kill timeout that escalated to a
// process-group SIGKILL.
func (r *Registry) EngineKillAbandoned(engine string) {
	if r == nil || engine == "" {
		return
	}
	r.engineMu.Lock()
	defer r.engineMu.Unlock()
	if r.engineKillAbandonedMap == nil {
		r.engineKillAbandonedMap = make(map[string]uint64)
	}
	r.engineKillAbandonedMap[engine]++
}

// ObserveEngineBackoff records the backoff duration observed before a respawn.
func (r *Registry) ObserveEngineBackoff(d time.Duration) {
	if r == nil {
		return
	}
	r.engineMu.Lock()
	r.engineRestartBackoff.Observe(d)
	r.engineMu.Unlock()
}

// SinkDeviceLoss records one asynchronous sink device-loss/reset event by
// module and kind (lost|reset).
func (r *Registry) SinkDeviceLoss(module, kind string) {
	if r == nil || module == "" {
		return
	}
	r.sinkDeviceLossMu.Lock()
	defer r.sinkDeviceLossMu.Unlock()
	if r.sinkDeviceLoss == nil {
		r.sinkDeviceLoss = make(map[moduleKindKey]uint64)
	}
	r.sinkDeviceLoss[moduleKindKey{module: module, kind: kind}]++
}

// SinkFallback records one "auto" output-module fallback transition from one
// module to the next candidate after an open/acquire failure.
func (r *Registry) SinkFallback(from, to string) {
	if r == nil || from == "" || to == "" {
		return
	}
	r.sinkFallbackMu.Lock()
	defer r.sinkFallbackMu.Unlock()
	if r.sinkFallbacks == nil {
		r.sinkFallbacks = make(map[sinkFallbackKey]uint64)
	}
	r.sinkFallbacks[sinkFallbackKey{from: from, to: to}]++
}

// SinkOpenOK records a successful sink open.
func (r *Registry) SinkOpenOK() {
	if r == nil {
		return
	}
	r.sinkOpensOK.Inc()
}

// SinkOpenFail records a failed sink open.
func (r *Registry) SinkOpenFail() {
	if r == nil {
		return
	}
	r.sinkOpensFail.Inc()
}

// SinkPrewarmOK records a successful sink prewarm (including a prewarm that
// reused an already-open compatible handle).
func (r *Registry) SinkPrewarmOK() {
	if r == nil {
		return
	}
	r.sinkPrewarmsOK.Inc()
}

// SinkPrewarmFail records a failed sink prewarm.
func (r *Registry) SinkPrewarmFail() {
	if r == nil {
		return
	}
	r.sinkPrewarmsFail.Inc()
}

// SinkUnderrunsAdd adds delta to the cumulative device xrun/underrun counter
// without a module/kind breakdown (aggregate-only callers and tests).
func (r *Registry) SinkUnderrunsAdd(delta uint64) {
	if r == nil || delta == 0 {
		return
	}
	r.sinkUnderruns.Add(delta)
}

// SinkUnderrunsAddFor adds delta to the cumulative device xrun/underrun
// counter and its bounded per-module/backend-kind series. module is the
// configured output endpoint ID and kind is the backend kind; an empty module
// updates only the aggregate (no invented labels), and an empty kind falls back
// to module, matching outputBackendKind.
func (r *Registry) SinkUnderrunsAddFor(module, kind string, delta uint64) {
	if r == nil || delta == 0 {
		return
	}
	r.sinkUnderruns.Add(delta)
	if module == "" {
		return
	}
	if kind == "" {
		kind = module
	}
	r.sinkUnderrunMu.Lock()
	defer r.sinkUnderrunMu.Unlock()
	if r.sinkUnderrunKeys == nil {
		r.sinkUnderrunKeys = make(map[moduleKindKey]uint64)
	}
	r.sinkUnderrunKeys[moduleKindKey{module: module, kind: kind}] += delta
}

// SinkResidualCancel records one arbiter-issued residual sink Cancel.
func (r *Registry) SinkResidualCancel() {
	if r == nil {
		return
	}
	r.sinkResidualCancels.Inc()
}

// SinkStuck records one module being marked stuck after a device op ignored
// cancellation.
func (r *Registry) SinkStuck() {
	if r == nil {
		return
	}
	r.sinkStuckEvents.Inc()
}

// PreemptionQueued records n queued requests removed by preemption.
func (r *Registry) PreemptionQueued(n uint64) {
	if r == nil || n == 0 {
		return
	}
	r.preemptionsQueued.Add(n)
}

// PreemptionActive records one active request cancelled by preemption.
func (r *Registry) PreemptionActive() {
	if r == nil {
		return
	}
	r.preemptionsActive.Inc()
}

// AudioBytesWritten records PCM bytes successfully handed to the sink.
func (r *Registry) AudioBytesWritten(n int) {
	if r == nil || n <= 0 {
		return
	}
	r.audioBytesWritten.Add(uint64(n))
}

// QueueDepthAdd adjusts the current queue-depth gauge by delta.
func (r *Registry) QueueDepthAdd(delta int64) {
	if r == nil {
		return
	}
	r.queueDepth.Add(delta)
}

// QueueRejected records one Enqueue rejection because the triple queue was
// full.
func (r *Registry) QueueRejected() {
	if r == nil {
		return
	}
	r.queueRejections.Inc()
}

// ObserveQueueDwell records enqueue-to-worker-pickup latency.
func (r *Registry) ObserveQueueDwell(d time.Duration) {
	if r == nil {
		return
	}
	r.queueDwell.Observe(d)
}

// ObserveSynthStart records enqueue-to-first-non-empty-engine-PCM latency.
func (r *Registry) ObserveSynthStart(d time.Duration) {
	if r == nil {
		return
	}
	r.synthStart.Observe(d)
}

// ObserveSynthRPC records Synthesize-call-to-first-PCM latency for the
// segment that produced the first PCM.
func (r *Registry) ObserveSynthRPC(d time.Duration) {
	if r == nil {
		return
	}
	r.synthRPC.Observe(d)
}

// ObserveSinkOpen records one sink Open attempt duration (including prewarm
// attempts and failures/timeouts).
func (r *Registry) ObserveSinkOpen(d time.Duration) {
	if r == nil {
		return
	}
	r.sinkOpen.Observe(d)
}

// ObserveSinkHandoff records first-PCM-arrival-to-first-successful-sink-write
// latency.
func (r *Registry) ObserveSinkHandoff(d time.Duration) {
	if r == nil {
		return
	}
	r.sinkHandoff.Observe(d)
}

// ObserveFirstChunk records enqueue-to-first-successful-sink-write latency
// (the first non-empty PCM chunk handed to the audio device).
func (r *Registry) ObserveFirstChunk(d time.Duration) {
	if r == nil {
		return
	}
	r.firstChunk.Observe(d)
}

// ObserveTotal records enqueue-to-END latency.
func (r *Registry) ObserveTotal(d time.Duration) {
	if r == nil {
		return
	}
	r.total.Observe(d)
}

// Snapshot returns a point-in-time copy of all metrics.
func (r *Registry) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{}
	}
	var s Snapshot
	s.SessionsConnected = r.sessionsConnected.Load()
	s.SessionsActive = r.sessionsActive.Load()

	s.RequestsAccepted = VerbCounts{
		Speak:     r.requestsAccepted[VerbSpeak].Load(),
		Char:      r.requestsAccepted[VerbChar].Load(),
		Key:       r.requestsAccepted[VerbKey].Load(),
		SoundIcon: r.requestsAccepted[VerbSoundIcon].Load(),
	}
	s.RequestsCompleted = r.requestsCompleted.Load()
	s.RequestsCancelled = r.requestsCancelled.Load()
	s.RequestsFailed = ErrorCounts{
		Internal:       r.requestsFailed[ErrorInternal].Load(),
		EngineDead:     r.requestsFailed[ErrorEngineDead].Load(),
		EngineExcluded: r.requestsFailed[ErrorEngineExcluded].Load(),
		EngineWedge:    r.requestsFailed[ErrorEngineWedge].Load(),
		Synthesize:     r.requestsFailed[ErrorSynthesize].Load(),
		Sink:           r.requestsFailed[ErrorSink].Load(),
		FormatMismatch: r.requestsFailed[ErrorFormatMismatch].Load(),
	}

	s.EngineRestartTriggers = r.engineRestartTriggers.Load()
	s.EngineExclusions = r.engineExclusions.Load()

	s.SinkOpensOK = r.sinkOpensOK.Load()
	s.SinkOpensFail = r.sinkOpensFail.Load()
	s.SinkPrewarmsOK = r.sinkPrewarmsOK.Load()
	s.SinkPrewarmsFail = r.sinkPrewarmsFail.Load()
	s.SinkUnderruns = r.sinkUnderruns.Load()
	s.SinkResidualCancels = r.sinkResidualCancels.Load()
	s.SinkStuckEvents = r.sinkStuckEvents.Load()
	s.PreemptionsQueued = r.preemptionsQueued.Load()
	s.PreemptionsActive = r.preemptionsActive.Load()

	s.AudioBytesWritten = r.audioBytesWritten.Load()

	s.QueueDepth = r.queueDepth.Load()
	s.QueueRejections = r.queueRejections.Load()

	s.QueueDwell = r.queueDwell.snapshot()
	s.SynthStart = r.synthStart.snapshot()
	s.SynthRPC = r.synthRPC.snapshot()
	s.SinkOpen = r.sinkOpen.snapshot()
	s.SinkHandoff = r.sinkHandoff.snapshot()
	s.FirstChunk = r.firstChunk.snapshot()
	s.Total = r.total.snapshot()

	r.engineMu.Lock()
	engines := make([]string, 0, len(r.engineStateMap))
	seen := make(map[string]bool)
	for eng := range r.engineStateMap {
		seen[eng] = true
	}
	for k := range r.engineCrashes {
		seen[k.engine] = true
	}
	for eng := range r.engineRestartAttempts {
		seen[eng] = true
	}
	for eng := range r.engineRestartsOK {
		seen[eng] = true
	}
	for eng := range r.engineDeadMap {
		seen[eng] = true
	}
	for eng := range r.engineRecoveryAttempts {
		seen[eng] = true
	}
	for eng := range r.engineRecoveryFailures {
		seen[eng] = true
	}
	for eng := range r.engineRecoveries {
		seen[eng] = true
	}
	for eng := range r.engineRecoveryPending {
		seen[eng] = true
	}
	for eng := range r.engineKillAbandonedMap {
		seen[eng] = true
	}
	for eng := range r.engineHealthStarved {
		seen[eng] = true
	}
	for eng := range r.engineHealthUnresponsive {
		seen[eng] = true
	}
	for k := range r.engineTimeoutFailures {
		seen[k.engine] = true
	}
	for eng := range seen {
		engines = append(engines, eng)
	}
	sort.Strings(engines)
	for _, eng := range engines {
		states := make([]string, 0, len(r.engineStateMap[eng]))
		for st := range r.engineStateMap[eng] {
			states = append(states, st)
		}
		sort.Strings(states)
		for _, st := range states {
			s.EngineStates = append(s.EngineStates, EngineStateSample{
				Engine: eng, State: st, Active: r.engineStateMap[eng][st],
			})
		}
	}
	crashKeys := make([]engineReasonKey, 0, len(r.engineCrashes))
	for k := range r.engineCrashes {
		crashKeys = append(crashKeys, k)
	}
	sort.Slice(crashKeys, func(i, j int) bool {
		if crashKeys[i].engine != crashKeys[j].engine {
			return crashKeys[i].engine < crashKeys[j].engine
		}
		return crashKeys[i].reason < crashKeys[j].reason
	})
	for _, k := range crashKeys {
		s.EngineCrashes = append(s.EngineCrashes, EngineReasonCount{
			Engine: k.engine, Reason: k.reason, Count: r.engineCrashes[k],
		})
	}
	for _, eng := range engines {
		if n, ok := r.engineRestartAttempts[eng]; ok {
			s.EngineRestartAttempts = append(s.EngineRestartAttempts, EngineCount{Engine: eng, Count: n})
		}
		if n, ok := r.engineRestartsOK[eng]; ok {
			s.EngineRestartsOK = append(s.EngineRestartsOK, EngineCount{Engine: eng, Count: n})
			s.EngineRestarts += n
		}
		if dead, ok := r.engineDeadMap[eng]; ok {
			s.EngineDead = append(s.EngineDead, EngineDeadSample{Engine: eng, Dead: dead})
		}
		if n, ok := r.engineRecoveryAttempts[eng]; ok {
			s.EngineRecoveryAttempts = append(s.EngineRecoveryAttempts, EngineCount{Engine: eng, Count: n})
		}
		if n, ok := r.engineRecoveryFailures[eng]; ok {
			s.EngineRecoveryFailures = append(s.EngineRecoveryFailures, EngineCount{Engine: eng, Count: n})
		}
		if n, ok := r.engineRecoveries[eng]; ok {
			s.EngineRecoveries = append(s.EngineRecoveries, EngineCount{Engine: eng, Count: n})
		}
		if pending, ok := r.engineRecoveryPending[eng]; ok {
			s.EngineRecoveryPending = append(s.EngineRecoveryPending, EnginePendingSample{Engine: eng, Pending: pending})
		}
		if n, ok := r.engineKillAbandonedMap[eng]; ok {
			s.EngineKillAbandoned = append(s.EngineKillAbandoned, EngineCount{Engine: eng, Count: n})
		}
		if n, ok := r.engineHealthStarved[eng]; ok {
			s.EngineHealthStarved = append(s.EngineHealthStarved, EngineCount{Engine: eng, Count: n})
		}
		if n, ok := r.engineHealthUnresponsive[eng]; ok {
			s.EngineHealthUnresponsive = append(s.EngineHealthUnresponsive, EngineCount{Engine: eng, Count: n})
		}
	}
	timeoutKeys := make([]engineKindKey, 0, len(r.engineTimeoutFailures))
	for k := range r.engineTimeoutFailures {
		timeoutKeys = append(timeoutKeys, k)
	}
	sort.Slice(timeoutKeys, func(i, j int) bool {
		if timeoutKeys[i].engine != timeoutKeys[j].engine {
			return timeoutKeys[i].engine < timeoutKeys[j].engine
		}
		return timeoutKeys[i].kind < timeoutKeys[j].kind
	})
	for _, k := range timeoutKeys {
		s.EngineTimeoutFailures = append(s.EngineTimeoutFailures, EngineKindCount{
			Engine: k.engine, Kind: k.kind, Count: r.engineTimeoutFailures[k],
		})
	}
	s.EngineRestartBackoff = r.engineRestartBackoff.snapshot()
	s.EngineRecoveryCooldown = r.engineRecoveryCooldown.snapshot()
	r.engineMu.Unlock()

	r.sinkDeviceLossMu.Lock()
	lossKeys := make([]moduleKindKey, 0, len(r.sinkDeviceLoss))
	for k := range r.sinkDeviceLoss {
		lossKeys = append(lossKeys, k)
	}
	sort.Slice(lossKeys, func(i, j int) bool {
		if lossKeys[i].module != lossKeys[j].module {
			return lossKeys[i].module < lossKeys[j].module
		}
		return lossKeys[i].kind < lossKeys[j].kind
	})
	for _, k := range lossKeys {
		s.SinkDeviceLoss = append(s.SinkDeviceLoss, SinkDeviceLossCount{
			Module: k.module, Kind: k.kind, Count: r.sinkDeviceLoss[k],
		})
	}
	r.sinkDeviceLossMu.Unlock()

	r.sinkUnderrunMu.Lock()
	urKeys := make([]moduleKindKey, 0, len(r.sinkUnderrunKeys))
	for k := range r.sinkUnderrunKeys {
		urKeys = append(urKeys, k)
	}
	sort.Slice(urKeys, func(i, j int) bool {
		if urKeys[i].module != urKeys[j].module {
			return urKeys[i].module < urKeys[j].module
		}
		return urKeys[i].kind < urKeys[j].kind
	})
	for _, k := range urKeys {
		s.SinkUnderrunCounts = append(s.SinkUnderrunCounts, SinkUnderrunCount{
			Module: k.module, Kind: k.kind, Count: r.sinkUnderrunKeys[k],
		})
	}
	r.sinkUnderrunMu.Unlock()

	r.sinkFallbackMu.Lock()
	fbKeys := make([]sinkFallbackKey, 0, len(r.sinkFallbacks))
	for k := range r.sinkFallbacks {
		fbKeys = append(fbKeys, k)
	}
	sort.Slice(fbKeys, func(i, j int) bool {
		if fbKeys[i].from != fbKeys[j].from {
			return fbKeys[i].from < fbKeys[j].from
		}
		return fbKeys[i].to < fbKeys[j].to
	})
	for _, k := range fbKeys {
		s.SinkFallbacks = append(s.SinkFallbacks, SinkFallbackCount{
			From: k.from, To: k.to, Count: r.sinkFallbacks[k],
		})
	}
	r.sinkFallbackMu.Unlock()

	s.PauseActive = r.pauseActive.Load()
	s.PauseTotal = PauseCounts{
		Pause:  r.pauseTotal[0].Load(),
		Resume: r.pauseTotal[1].Load(),
	}
	if bi := r.buildInfo.Load(); bi != nil {
		s.Build = *bi
	}
	s.GoGoroutines, s.GoHeapAllocBytes, s.GoGCCyclesTotal, s.ProcessResidentMemoryBytes = sampleRuntimeMetrics()
	return s
}

// EngineStatesString renders the active engine states as a compact sorted
// string for logs (e.g. "espeak=ready,piper=restarting").
func (s Snapshot) EngineStatesString() string {
	var parts []string
	for _, e := range s.EngineStates {
		if e.Active {
			parts = append(parts, e.Engine+"="+e.State)
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}
