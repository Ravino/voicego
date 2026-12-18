package metrics

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCounterAndGaugeAndNilRegistry(t *testing.T) {
	var nilReg *Registry
	// Nil-safe hot paths must not panic.
	nilReg.SessionConnected()
	nilReg.SessionDisconnected()
	nilReg.RequestAccepted(VerbSpeak)
	nilReg.RequestCompleted()
	nilReg.RequestCancelled()
	nilReg.RequestFailed(ErrorSink)
	nilReg.EngineRestart()
	nilReg.EngineExclusion()
	nilReg.SinkOpenOK()
	nilReg.SinkOpenFail()
	nilReg.AudioBytesWritten(100)
	nilReg.QueueDepthAdd(1)
	nilReg.QueueRejected()
	nilReg.ObserveQueueDwell(time.Millisecond)
	nilReg.ObserveFirstChunk(time.Millisecond)
	nilReg.ObserveTotal(time.Millisecond)
	if got := nilReg.Snapshot(); !reflect.DeepEqual(got, Snapshot{}) {
		t.Fatalf("nil snapshot = %+v, want zero", got)
	}

	r := New()
	r.SessionConnected()
	r.SessionConnected()
	r.SessionDisconnected()
	r.RequestAccepted(VerbSpeak)
	r.RequestAccepted(VerbSpeak)
	r.RequestAccepted(VerbChar)
	r.RequestAccepted(VerbKey)
	r.RequestAccepted(VerbSoundIcon)
	r.RequestCompleted()
	r.RequestCancelled()
	r.RequestFailed(ErrorEngineDead)
	r.RequestFailed(ErrorSink)
	r.EngineRestart()
	r.EngineExclusion()
	r.SinkOpenOK()
	r.SinkOpenFail()
	r.AudioBytesWritten(160)
	r.QueueDepthAdd(3)
	r.QueueDepthAdd(-1)
	r.QueueRejected()
	r.ObserveQueueDwell(2 * time.Millisecond)
	r.ObserveFirstChunk(10 * time.Millisecond)
	r.ObserveTotal(50 * time.Millisecond)

	s := r.Snapshot()
	if s.SessionsConnected != 2 || s.SessionsActive != 1 {
		t.Errorf("sessions = (%d,%d), want (2,1)", s.SessionsConnected, s.SessionsActive)
	}
	if s.RequestsAccepted != (VerbCounts{Speak: 2, Char: 1, Key: 1, SoundIcon: 1}) {
		t.Errorf("accepted = %+v", s.RequestsAccepted)
	}
	if s.RequestsAccepted.Total() != 5 {
		t.Errorf("accepted total = %d, want 5", s.RequestsAccepted.Total())
	}
	if s.RequestsCompleted != 1 || s.RequestsCancelled != 1 {
		t.Errorf("completed/cancelled = %d/%d", s.RequestsCompleted, s.RequestsCancelled)
	}
	if s.RequestsFailed.EngineDead != 1 || s.RequestsFailed.Sink != 1 || s.RequestsFailed.Total() != 2 {
		t.Errorf("failed = %+v", s.RequestsFailed)
	}
	if s.EngineRestarts != 1 || s.EngineExclusions != 1 {
		t.Errorf("engine restarts/exclusions = %d/%d", s.EngineRestarts, s.EngineExclusions)
	}
	if s.SinkOpensOK != 1 || s.SinkOpensFail != 1 {
		t.Errorf("sink opens = %d/%d", s.SinkOpensOK, s.SinkOpensFail)
	}
	if s.AudioBytesWritten != 160 {
		t.Errorf("audio bytes = %d", s.AudioBytesWritten)
	}
	if s.QueueDepth != 2 || s.QueueRejections != 1 {
		t.Errorf("queue depth/rejections = %d/%d", s.QueueDepth, s.QueueRejections)
	}
	if s.QueueDwell.Count != 1 || s.FirstChunk.Count != 1 || s.Total.Count != 1 {
		t.Errorf("latency counts = %d/%d/%d", s.QueueDwell.Count, s.FirstChunk.Count, s.Total.Count)
	}
}

func TestHistogramBucketsAndQuantiles(t *testing.T) {
	r := New()
	samples := []time.Duration{
		500 * time.Microsecond,
		2 * time.Millisecond,
		15 * time.Millisecond,
		60 * time.Millisecond,
		40 * time.Second,
	}
	for _, d := range samples {
		r.ObserveFirstChunk(d)
	}
	h := r.Snapshot().FirstChunk
	if h.Count != 5 {
		t.Fatalf("count = %d, want 5", h.Count)
	}
	if h.Min != 500*time.Microsecond || h.Max != 40*time.Second {
		t.Errorf("min/max = %v/%v", h.Min, h.Max)
	}
	var wantSum time.Duration
	for _, d := range samples {
		wantSum += d
	}
	if h.Sum != wantSum {
		t.Errorf("sum = %v, want %v", h.Sum, wantSum)
	}
	// Cumulative buckets must be non-decreasing and end at Count.
	prev := uint64(0)
	for i, b := range h.Buckets {
		if b.Cumulative < prev {
			t.Fatalf("bucket %d cumulative %d < prev %d", i, b.Cumulative, prev)
		}
		prev = b.Cumulative
	}
	if got := h.Buckets[len(h.Buckets)-1].Cumulative; got != 5 {
		t.Errorf("last cumulative = %d, want 5", got)
	}
	// p50 rank = 3 → 15 ms sample lands in the 25 ms bucket.
	if got := h.Quantile(0.50); got != 25*time.Millisecond {
		t.Errorf("p50 = %v, want 25ms", got)
	}
	if got := h.Quantile(0); got != h.Min {
		t.Errorf("q0 = %v, want min %v", got, h.Min)
	}
	if got := h.Quantile(1); got != h.Max {
		t.Errorf("q1 = %v, want max %v", got, h.Max)
	}
	if got := (HistogramSnapshot{}).Quantile(0.5); got != 0 {
		t.Errorf("empty quantile = %v, want 0", got)
	}

	// Negative duration clamps to zero (first bucket).
	r2 := New()
	r2.ObserveTotal(-time.Second)
	h2 := r2.Snapshot().Total
	if h2.Count != 1 || h2.Min != 0 || h2.Max != 0 || h2.Sum != 0 {
		t.Errorf("negative clamp snapshot = %+v", h2)
	}
}

func TestPrometheusExposition(t *testing.T) {
	r := New()
	r.SessionConnected()
	r.SessionConnected()
	r.RequestAccepted(VerbSpeak)
	r.RequestAccepted(VerbChar)
	r.RequestCompleted()
	r.RequestFailed(ErrorEngineDead)
	r.EngineRestart()
	r.EngineExclusion()
	r.SinkOpenOK()
	r.SinkOpenFail()
	r.AudioBytesWritten(320)
	r.QueueDepthAdd(4)
	r.QueueRejected()
	r.ObserveQueueDwell(time.Millisecond)
	r.ObserveFirstChunk(20 * time.Millisecond)
	r.ObserveTotal(time.Second)

	var b strings.Builder
	if err := r.WritePrometheus(&b); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	out := b.String()
	wants := []string{
		"# HELP voicegod_sessions_connected_total",
		"# TYPE voicegod_sessions_connected_total counter",
		"voicegod_sessions_connected_total 2\n",
		"# TYPE voicegod_sessions_active gauge",
		"voicegod_sessions_active 2\n",
		`voicegod_requests_accepted_total{verb="SPEAK"} 1`,
		`voicegod_requests_accepted_total{verb="CHAR"} 1`,
		`voicegod_requests_accepted_total{verb="KEY"} 0`,
		`voicegod_requests_accepted_total{verb="SOUND_ICON"} 0`,
		"voicegod_requests_completed_total 1\n",
		"voicegod_requests_cancelled_total 0\n",
		`voicegod_requests_failed_total{class="engine_dead"} 1`,
		`voicegod_requests_failed_total{class="sink"} 0`,
		"voicegod_engine_restarts_total 1\n",
		"voicegod_engine_exclusions_total 1\n",
		`voicegod_sink_opens_total{result="ok"} 1`,
		`voicegod_sink_opens_total{result="fail"} 1`,
		"voicegod_audio_bytes_written_total 320\n",
		"voicegod_queue_depth 4\n",
		"voicegod_queue_rejections_total 1\n",
		"# TYPE voicegod_request_queue_dwell_seconds histogram",
		`voicegod_request_queue_dwell_seconds_bucket{le="0.001"} 1`,
		`voicegod_request_queue_dwell_seconds_bucket{le="+Inf"} 1`,
		"voicegod_request_queue_dwell_seconds_sum 0.001\n",
		"voicegod_request_queue_dwell_seconds_count 1\n",
		"voicegod_request_first_chunk_seconds_count 1\n",
		"voicegod_request_total_seconds_sum 1\n",
		"voicegod_request_total_seconds_count 1\n",
	}
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("exposition missing %q\nfull output:\n%s", want, out)
		}
	}
	// Empty histogram still emits +Inf bucket and zero count.
	if !strings.Contains(out, "voicegod_request_first_chunk_seconds_bucket{le=\"+Inf\"} 1") {
		t.Errorf("missing +Inf bucket for first chunk")
	}

	// HTTP handler: GET sets content type and body; POST is rejected.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != prometheusContentType {
		t.Errorf("Content-Type = %q, want %q", ct, prometheusContentType)
	}
	if !strings.Contains(rec.Body.String(), "voicegod_sessions_active 2") {
		t.Errorf("GET body missing sessions_active")
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}

func TestLogSnapshotFields(t *testing.T) {
	var b strings.Builder
	logger := slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelInfo}))
	r := New()
	r.SessionConnected()
	r.RequestAccepted(VerbSpeak)
	r.RequestCompleted()
	r.RequestFailed(ErrorSynthesize)
	r.EngineRestart()
	r.SinkOpenOK()
	r.AudioBytesWritten(64)
	r.QueueDepthAdd(2)
	r.QueueRejected()
	r.ObserveQueueDwell(3 * time.Millisecond)
	r.ObserveFirstChunk(12 * time.Millisecond)
	r.ObserveTotal(40 * time.Millisecond)
	r.LogSnapshot(logger)

	line := b.String()
	if !strings.Contains(line, `msg="metrics snapshot"`) {
		t.Fatalf("missing msg=\"metrics snapshot\": %s", line)
	}
	wants := []string{
		"sessions_connected_total=1",
		"sessions_active=1",
		"requests_accepted_speak=1",
		"requests_completed_total=1",
		"requests_failed_synthesize_total=1",
		"engine_restarts_total=1",
		"sink_opens_ok_total=1",
		"audio_bytes_written_total=64",
		"queue_depth=2",
		"queue_rejections_total=1",
		"queue_dwell_ms_p50=",
		"queue_dwell_ms_p99=",
		"queue_dwell_ms_min=3",
		"queue_dwell_ms_max=3",
		"queue_dwell_count=1",
		"first_chunk_ms_min=12",
		"first_chunk_ms_max=12",
		"first_chunk_count=1",
		"total_ms_min=40",
		"total_ms_max=40",
		"total_count=1",
	}
	for _, want := range wants {
		if !strings.Contains(line, want) {
			t.Errorf("log line missing %q: %s", want, line)
		}
	}
	// Exactly one INFO line per snapshot.
	if got := strings.Count(line, "level=INFO"); got != 1 {
		t.Errorf("level=INFO count = %d, want 1", got)
	}
}

// syncBuffer is a goroutine-safe io.Writer for the reporter tests.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestReporterPeriodicAndFinalSnapshot(t *testing.T) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	r := New()
	r.RequestCompleted()

	rep := &Reporter{Metrics: r, Logger: logger, Interval: 5 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rep.Run(ctx)
	}()

	// Wait for at least one periodic line.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(buf.String(), `msg="metrics snapshot"`) {
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(buf.String(), `msg="metrics snapshot"`) {
		t.Fatal("reporter emitted no periodic snapshot")
	}

	// Change a counter and cancel: the final snapshot must reflect the update.
	r.RequestCompleted()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Reporter.Run did not return after cancel")
	}
	out := buf.String()
	if got := strings.Count(out, `msg="metrics snapshot"`); got < 2 {
		t.Errorf("snapshot lines = %d, want >= 2 (periodic + final):\n%s", got, out)
	}
	last := out[strings.LastIndex(out, `metrics snapshot`):]
	if !strings.Contains(last, "requests_completed_total=2") {
		t.Errorf("final snapshot missing updated counter: %s", last)
	}
}

func TestReporterDisabledAndNoGoroutineLeak(t *testing.T) {
	buf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	r := New()
	r.RequestCompleted()

	// Interval 0 disables reporting completely (even final snapshot).
	rep := &Reporter{Metrics: r, Logger: logger, Interval: 0}
	done := make(chan struct{})
	go func() {
		defer close(done)
		rep.Run(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("disabled Reporter.Run did not return immediately")
	}
	if buf.String() != "" {
		t.Errorf("disabled reporter logged: %s", buf.String())
	}

	// Start/cancel many reporters: joining each Run must leave no goroutines
	// behind.
	baseline := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		rep := &Reporter{Metrics: r, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Interval: time.Millisecond}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			rep.Run(ctx)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("iteration %d: Reporter.Run did not stop", i)
		}
	}
	// Allow the runtime to reap exited goroutine descriptors.
	for i := 0; i < 50; i++ {
		if runtime.NumGoroutine() <= baseline+2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseline+2 {
		t.Errorf("goroutines after reporters = %d, baseline = %d (possible leak)", got, baseline)
	}
}

func TestConcurrentUpdates(t *testing.T) {
	r := New()
	const workers = 8
	const perWorker = 5000
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				r.SessionConnected()
				r.SessionDisconnected()
				r.RequestAccepted(Verb(id % int(verbCount)))
				r.RequestCompleted()
				r.RequestCancelled()
				r.RequestFailed(ErrorClass(id % int(errorClassCount)))
				r.EngineRestart()
				r.EngineExclusion()
				r.SinkOpenOK()
				r.SinkOpenFail()
				r.AudioBytesWritten(4)
				r.QueueDepthAdd(1)
				r.QueueDepthAdd(-1)
				r.QueueRejected()
				r.ObserveQueueDwell(time.Duration(i) * time.Microsecond)
				r.ObserveFirstChunk(time.Duration(i) * time.Microsecond)
				r.ObserveTotal(time.Duration(i) * time.Microsecond)
			}
		}(w)
	}
	wg.Wait()
	s := r.Snapshot()
	want := uint64(workers * perWorker)
	if s.SessionsConnected != want || s.SessionsActive != 0 {
		t.Errorf("sessions = (%d,%d), want (%d,0)", s.SessionsConnected, s.SessionsActive, want)
	}
	if s.RequestsAccepted.Total() != want || s.RequestsCompleted != want || s.RequestsCancelled != want {
		t.Errorf("requests accepted/completed/cancelled = %d/%d/%d, want %d",
			s.RequestsAccepted.Total(), s.RequestsCompleted, s.RequestsCancelled, want)
	}
	if s.RequestsFailed.Total() != want {
		t.Errorf("failed = %d, want %d", s.RequestsFailed.Total(), want)
	}
	if s.QueueDepth != 0 || s.QueueRejections != want {
		t.Errorf("queue depth/rejections = %d/%d", s.QueueDepth, s.QueueRejections)
	}
	if s.AudioBytesWritten != want*4 {
		t.Errorf("audio bytes = %d, want %d", s.AudioBytesWritten, want*4)
	}
	for name, h := range map[string]HistogramSnapshot{
		"queue": s.QueueDwell, "first": s.FirstChunk, "total": s.Total,
	} {
		if h.Count != want {
			t.Errorf("%s count = %d, want %d", name, h.Count, want)
		}
	}
}

func TestConcurrentObserveSnapshotAndScrape(t *testing.T) {
	r := New()
	const observers = 4
	const perObserver = 2000
	var negative atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < observers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perObserver; i++ {
				r.SessionConnected()
				r.RequestAccepted(Verb(id % int(verbCount)))
				r.RequestCompleted()
				r.RequestFailed(ErrorClass(id % int(errorClassCount)))
				r.QueueDepthAdd(1)
				r.ObserveQueueDwell(time.Duration(i) * time.Microsecond)
				r.ObserveFirstChunk(time.Duration(i) * time.Microsecond)
				r.ObserveTotal(time.Duration(i) * time.Microsecond)
				r.QueueDepthAdd(-1)
			}
		}(w)
	}
	scrapers := []func(){
		func() { _ = r.Snapshot() },
		func() {
			var b strings.Builder
			_ = r.WritePrometheus(&b)
		},
		func() { r.LogSnapshot(slog.New(slog.DiscardHandler)) },
		func() {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		},
	}
	stop := make(chan struct{})
	var scrapeWG sync.WaitGroup
	for _, scrape := range scrapers {
		scrapeWG.Add(1)
		go func(fn func()) {
			defer scrapeWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if r.Snapshot().QueueDepth < 0 {
					negative.Store(true)
				}
				fn()
				runtime.Gosched()
			}
		}(scrape)
	}
	wg.Wait()
	close(stop)
	scrapeWG.Wait()

	if negative.Load() {
		t.Error("queue depth observed negative under concurrent observe/scrape")
	}
	s := r.Snapshot()
	want := uint64(observers * perObserver)
	if s.SessionsConnected != want || s.SessionsActive != int64(want) {
		t.Errorf("sessions = (%d,%d), want (%d,%d)", s.SessionsConnected, s.SessionsActive, want, want)
	}
	if s.RequestsAccepted.Total() != want || s.RequestsCompleted != want || s.RequestsFailed.Total() != want {
		t.Errorf("requests accepted/completed/failed = %d/%d/%d, want %d",
			s.RequestsAccepted.Total(), s.RequestsCompleted, s.RequestsFailed.Total(), want)
	}
	if s.QueueDepth != 0 {
		t.Errorf("queue depth = %d, want 0", s.QueueDepth)
	}
	for name, h := range map[string]HistogramSnapshot{
		"queue": s.QueueDwell, "first": s.FirstChunk, "total": s.Total,
	} {
		if h.Count != want {
			t.Errorf("%s count = %d, want %d", name, h.Count, want)
		}
	}
}

func BenchmarkObserveHotPath(b *testing.B) {
	r := New()
	const sample = 12 * time.Millisecond
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.RequestAccepted(VerbSpeak)
		r.RequestCompleted()
		r.AudioBytesWritten(4)
		r.QueueDepthAdd(1)
		r.ObserveQueueDwell(sample)
		r.ObserveFirstChunk(sample)
		r.ObserveTotal(sample)
		r.QueueDepthAdd(-1)
	}
}
