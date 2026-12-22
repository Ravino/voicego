package enginehost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/testutil/fakeengine"
	enginev1 "voicego/pkg/api/engine/v1"
)

type longEngineFixture struct {
	s           *Supervisor
	desired     DesiredEngine
	client      *Client
	stream      *SynthStream
	cancel      context.CancelFunc
	startMarker string
	echo        fakeengine.EchoReport
	p           *enginePlugin
	genDir      string
	chunks      *atomic.Int64
	recvErr     chan error
}

// startLongEngine adds alpha lazily via reconcile, spawns it on EnsureReady,
// starts one unbounded long_synth stream, and drains its chunks in the
// background so the server never blocks on a full HTTP/2 window.
func startLongEngine(t *testing.T, base string) *longEngineFixture {
	t.Helper()
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	startMarker := filepath.Join(base, "long-start")
	echo := filepath.Join(base, "long-echo.json")
	spawn := filepath.Join(base, "long-spawn")
	cfg := quickFakeConfig(echo, spawn, func(c *fakeengine.Config) {
		c.Mode = fakeengine.ModeLongSynth
		c.LongSynthDuration = "0s"
		c.LongSynthChunkInterval = "10ms"
		c.StartMarker = startMarker
	})
	desired := fakeDesired(t, dir, "alpha", LoadLazy, ValidateModeStrict, cfg)
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), desired})
	if err != nil {
		t.Fatalf("PlanReconcile long engine: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare long engine: %v", err)
	}
	s.Commit(prep)
	client, err := s.EnsureReady(ctx, "alpha")
	if err != nil {
		t.Fatalf("EnsureReady long engine: %v", err)
	}
	rep := waitEcho(t, echo)
	p := pluginByName(t, s, "alpha")
	genDir := assertStagedConfig(t, s, rep, desired.ConfigBytes, desired.ConfigPath)

	sctx, scancel := context.WithCancel(ctx)
	stream, err := client.Synthesize(sctx, &enginev1.SynthRequest{
		Text:        "long stream",
		Voice:       "fake-en-us",
		UtteranceId: "u-long",
	})
	if err != nil {
		scancel()
		t.Fatalf("Synthesize long: %v", err)
	}
	waitCond(t, "long stream start marker", 5*time.Second, func() bool {
		_, statErr := os.Stat(startMarker)
		return statErr == nil
	})
	waitCond(t, "long stream tracked active", 5*time.Second, func() bool {
		return p.tracker.activeCount() == 1
	})
	chunks := &atomic.Int64{}
	recvErr := make(chan error, 1)
	go func() {
		for {
			if _, rerr := stream.Recv(); rerr != nil {
				recvErr <- rerr
				return
			}
			chunks.Add(1)
		}
	}()
	waitCond(t, "long stream first chunk", 5*time.Second, func() bool {
		return chunks.Load() > 0
	})
	return &longEngineFixture{
		s:           s,
		desired:     desired,
		client:      client,
		stream:      stream,
		cancel:      scancel,
		startMarker: startMarker,
		echo:        rep,
		p:           p,
		genDir:      genDir,
		chunks:      chunks,
		recvErr:     recvErr,
	}
}

// removeLongEngine plans and commits removal of alpha, returning the old
// snapshot and the retired set (not yet passed to Retire).
func removeLongEngine(t *testing.T, f *longEngineFixture) (*DirectorySnapshot, *Retired) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	plan, err := f.s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, f.s)})
	if err != nil {
		t.Fatalf("PlanReconcile remove: %v", err)
	}
	if !slices.Equal(plan.Remove, []string{"alpha"}) {
		t.Fatalf("plan.Remove = %v, want [alpha]", plan.Remove)
	}
	oldSnap := f.s.DirectorySnapshot()
	prep, err := f.s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare remove: %v", err)
	}
	retired := f.s.Commit(prep)
	if retired.Len() != 1 || !slices.Equal(retired.Names(), []string{"alpha"}) {
		t.Fatalf("retired = %d %v, want alpha", retired.Len(), retired.Names())
	}
	return oldSnap, retired
}

func finishLongStream(t *testing.T, f *longEngineFixture) {
	t.Helper()
	f.cancel()
	select {
	case <-f.recvErr:
	case <-time.After(5 * time.Second):
		t.Fatalf("long stream did not terminate after cancel")
	}
}

func TestReconcileRetireDrainsActiveStream(t *testing.T) {
	base := t.TempDir()
	f := startLongEngine(t, base)
	oldSnap, retired := removeLongEngine(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := f.s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("EnsureReady removed = %v, want ErrUnknownEngine", err)
	}
	f.s.Retire(ctx, retired)
	waitCond(t, "retired map tracks active generation", 5*time.Second, func() bool {
		return snapshotRetiredCount(f.s) == 1
	})
	// While the stream is active the generation must keep running and keep
	// producing chunks; the old directory snapshot marks it retiring so new
	// spawn requests are refused.
	before := f.chunks.Load()
	waitCond(t, "stream continues after removal", 5*time.Second, func() bool {
		return f.chunks.Load() > before
	})
	if processGone(f.echo.PID) {
		t.Fatalf("retired engine process %d stopped while stream still active", f.echo.PID)
	}
	if err := oldSnap.KickSpawn("alpha"); !errors.Is(err, ErrEngineRetired) {
		t.Fatalf("old snapshot KickSpawn = %v, want ErrEngineRetired", err)
	}
	if cat, ok := oldSnap.Catalog("alpha"); !ok || cat == nil {
		t.Fatalf("old snapshot lost catalog while retiring: %v %v", cat, ok)
	}
	if cat, ok := f.s.DirectorySnapshot().Catalog("alpha"); ok || cat != nil {
		t.Fatalf("new snapshot still lists removed alpha: %v %v", cat, ok)
	}

	finishLongStream(t, f)
	waitGenerationReleased(t, f.s, f.p, 10*time.Second)
	waitProcessGone(t, f.echo.PID, 5*time.Second)
	if _, err := os.Stat(f.p.genDir); !os.IsNotExist(err) {
		t.Fatalf("retired generation dir still present: %v", err)
	}
	if _, err := os.Stat(f.genDir); !os.IsNotExist(err) {
		t.Fatalf("retired staged config dir still present: %v", err)
	}
	if snapshotRetiredCount(f.s) != 0 {
		t.Fatalf("retired map not empty after drain")
	}
	// Retire is idempotent and Retire(nil/empty) is a no-op.
	f.s.Retire(ctx, retired)
	f.s.Retire(ctx, nil)
	f.s.Retire(ctx, &Retired{})
}

func TestReconcileRetireDrainGraceBoundsStop(t *testing.T) {
	base := t.TempDir()
	f := startLongEngine(t, base)
	_, retired := removeLongEngine(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	f.s.Retire(ctx, retired)
	// Immediately after Retire the active stream keeps the process alive.
	time.Sleep(300 * time.Millisecond)
	if processGone(f.echo.PID) {
		t.Fatalf("process %d stopped before drain grace (%s)", f.echo.PID, reloadDrainGrace)
	}
	if snapshotRetiredCount(f.s) != 1 {
		t.Fatalf("generation released before stream drain/grace")
	}
	// Even though the stream is still open, the bounded reloadDrainGrace forces
	// process teardown and resource release.
	waitGenerationReleased(t, f.s, f.p, reloadDrainGrace+8*time.Second)
	elapsed := time.Since(start)
	if elapsed < reloadDrainGrace-150*time.Millisecond {
		t.Fatalf("retirement finished in %s, before %s grace", elapsed, reloadDrainGrace)
	}
	waitProcessGone(t, f.echo.PID, 5*time.Second)
	if _, err := os.Stat(f.genDir); !os.IsNotExist(err) {
		t.Fatalf("gen dir still present after grace retirement: %v", err)
	}
	if snapshotRetiredCount(f.s) != 0 {
		t.Fatalf("retired map not empty after grace expiry")
	}
	finishLongStream(t, f)
}

func TestReconcileShutdownCancelsRetireDrain(t *testing.T) {
	base := t.TempDir()
	f := startLongEngine(t, base)
	_, retired := removeLongEngine(t, f)
	retireCtx, retireCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer retireCancel()
	f.s.Retire(retireCtx, retired)
	waitCond(t, "retire started draining", 5*time.Second, func() bool {
		return snapshotRetiredCount(f.s) == 1
	})
	if processGone(f.echo.PID) {
		t.Fatalf("process stopped before shutdown while stream active")
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	start := time.Now()
	if err := f.s.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown during retire drain: %v (elapsed %s)", err, time.Since(start))
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Shutdown took %s, expected drain wait to be cancelled quickly", elapsed)
	}
	// Shutdown joins the retire goroutine, so the generation is fully released
	// and the process is already gone on return. The legacy boot-time anchor
	// remains in the generation tracking map until the supervisor is dropped.
	waitGenerationReleased(t, f.s, f.p, time.Second)
	if snapshotRetiredCount(f.s) != 0 {
		t.Fatalf("retired map not empty after shutdown: %d", snapshotRetiredCount(f.s))
	}
	if snapshotGenerationCount(f.s) != 1 {
		t.Fatalf("generation tracking = %d, want only the boot anchor", snapshotGenerationCount(f.s))
	}
	waitProcessGone(t, f.echo.PID, 5*time.Second)
	if _, err := os.Stat(f.genDir); !os.IsNotExist(err) {
		t.Fatalf("gen dir still present after shutdown: %v", err)
	}
	if err := f.s.Shutdown(shutCtx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	finishLongStream(t, f)
}

// TestReconcileCommitContextCanceledLeavesSnapshotUntouched proves a context
// cancellation observed under the supervisor lock discards the prepared
// generation without publishing a partial swap.
func TestReconcileCommitContextCanceledLeavesSnapshotUntouched(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	base := t.TempDir()
	desired := fakeDesired(t, dir, "alpha", LoadLazy, ValidateModeWarn,
		quickFakeConfig(filepath.Join(base, "echo.json"), filepath.Join(base, "spawn"), nil))
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), desired})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	staged := prep.staged["alpha"]
	if staged == nil || staged.genDir == "" {
		t.Fatalf("staged alpha generation missing: %+v", staged)
	}
	genDir := staged.genDir
	beforeSnapshot := s.DirectorySnapshot()

	// Hold the supervisor lock so CommitContext passes its initial ctx check
	// and blocks on s.mu; cancel then, exercising the under-lock check.
	cctx, ccancel := context.WithCancel(ctx)
	defer ccancel()
	s.mu.Lock()
	type commitResult struct {
		retired *Retired
		err     error
	}
	resCh := make(chan commitResult, 1)
	go func() {
		r, e := s.CommitContext(cctx, prep)
		resCh <- commitResult{retired: r, err: e}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for prep.mu.TryLock() {
		prep.mu.Unlock()
		select {
		case res := <-resCh:
			s.mu.Unlock()
			t.Fatalf("CommitContext returned before cancellation: retired=%v err=%v", res.retired, res.err)
		default:
		}
		if time.Now().After(deadline) {
			s.mu.Unlock()
			t.Fatal("CommitContext never reached the supervisor lock")
		}
		time.Sleep(time.Millisecond)
	}
	ccancel()
	s.mu.Unlock()
	res := <-resCh
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("CommitContext canceled error = %v, want context.Canceled", res.err)
	}
	if res.retired == nil || res.retired.Len() != 0 {
		t.Fatalf("canceled CommitContext retired = %v, want empty", res.retired)
	}
	if s.DirectorySnapshot() != beforeSnapshot {
		t.Fatal("canceled CommitContext replaced directory snapshot")
	}
	if _, ok := s.State("alpha"); ok {
		t.Fatal("canceled CommitContext published alpha")
	}
	prep.Discard()
	waitGenerationReleased(t, s, staged, time.Second)
	if snapshotRetiredCount(s) != 0 {
		t.Fatalf("retired map not empty after cancelled commit cleanup: %d", snapshotRetiredCount(s))
	}
	if snapshotGenerationCount(s) != 1 {
		t.Fatalf("generation tracking = %d, want only the boot anchor", snapshotGenerationCount(s))
	}
	if _, err := os.Stat(genDir); !os.IsNotExist(err) {
		t.Fatalf("staged gen dir still present after cancelled commit cleanup: %v", err)
	}
}

// TestReconcileCommitContextClosedReturnsError proves a closed supervisor
// rejects CommitContext with ErrSupervisorClosed and does not publish staged
// generations, leaving the caller's snapshots untouched.
func TestReconcileCommitContextClosedReturnsError(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	base := t.TempDir()
	desired := fakeDesired(t, dir, "alpha", LoadLazy, ValidateModeWarn,
		quickFakeConfig(filepath.Join(base, "echo.json"), filepath.Join(base, "spawn"), nil))
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), desired})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	staged := prep.staged["alpha"]
	if staged == nil || staged.genDir == "" {
		t.Fatalf("staged alpha generation missing: %+v", staged)
	}
	genDir := staged.genDir
	beforeSnapshot := s.DirectorySnapshot()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	retired, err := s.CommitContext(ctx, prep)
	if !errors.Is(err, ErrSupervisorClosed) {
		t.Fatalf("CommitContext after Shutdown error = %v, want ErrSupervisorClosed", err)
	}
	if retired.Len() != 1 || !slices.Equal(retired.Names(), []string{"alpha"}) {
		t.Fatalf("closed CommitContext retired = %d %v, want staged alpha", retired.Len(), retired.Names())
	}
	if s.DirectorySnapshot() != beforeSnapshot {
		t.Fatal("closed CommitContext replaced directory snapshot")
	}
	if _, ok := s.State("alpha"); ok {
		t.Fatal("closed CommitContext published alpha")
	}
	s.Retire(ctx, retired)
	prep.Discard()
	waitGenerationReleased(t, s, staged, time.Second)
	if snapshotRetiredCount(s) != 0 {
		t.Fatalf("retired map not empty after closed commit cleanup: %d", snapshotRetiredCount(s))
	}
	if _, err := os.Stat(genDir); !os.IsNotExist(err) {
		t.Fatalf("staged gen dir still present after closed commit cleanup: %v", err)
	}
}

func TestReconcileCommitAfterShutdownHandsBackStaged(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	base := t.TempDir()
	desired := fakeDesired(t, dir, "alpha", LoadLazy, ValidateModeWarn,
		quickFakeConfig(filepath.Join(base, "echo.json"), filepath.Join(base, "spawn"), nil))
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), desired})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	staged := prep.staged["alpha"]
	if staged == nil || staged.genDir == "" {
		t.Fatalf("staged alpha generation missing: %+v", staged)
	}
	genDir := staged.genDir
	beforeSnapshot := s.DirectorySnapshot()

	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s)}); !errors.Is(err, ErrSupervisorClosed) {
		t.Fatalf("PlanReconcile after Shutdown = %v, want ErrSupervisorClosed", err)
	}
	if _, err := s.Prepare(ctx, plan); !errors.Is(err, ErrSupervisorClosed) {
		t.Fatalf("Prepare after Shutdown = %v, want ErrSupervisorClosed", err)
	}

	retired := s.Commit(prep)
	if retired.Len() != 1 || !slices.Equal(retired.Names(), []string{"alpha"}) {
		t.Fatalf("Commit after Shutdown retired = %d %v, want staged alpha", retired.Len(), retired.Names())
	}
	if again := s.Commit(prep); again.Len() != 0 {
		t.Fatalf("second Commit after Shutdown returned %d", again.Len())
	}
	if s.DirectorySnapshot() != beforeSnapshot {
		t.Fatalf("closed Commit replaced directory snapshot")
	}
	if _, ok := s.State("alpha"); ok {
		t.Fatalf("closed Commit published alpha")
	}
	// Retire after Shutdown performs bounded cleanup synchronously.
	s.Retire(ctx, retired)
	waitGenerationReleased(t, s, staged, time.Second)
	if snapshotRetiredCount(s) != 0 {
		t.Fatalf("retired map not empty after closed Commit cleanup: %d", snapshotRetiredCount(s))
	}
	if snapshotGenerationCount(s) != 1 {
		t.Fatalf("generation tracking = %d, want only the boot anchor", snapshotGenerationCount(s))
	}
	if _, err := os.Stat(genDir); !os.IsNotExist(err) {
		t.Fatalf("staged gen dir still present after cleanup: %v", err)
	}
	if _, err := s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrUnknownEngine) && !errors.Is(err, ErrSupervisorClosed) {
		t.Fatalf("EnsureReady after shutdown = %v", err)
	}
}
