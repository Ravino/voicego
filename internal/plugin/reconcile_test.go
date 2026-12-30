package enginehost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/testutil/fakeengine"
)

func TestReconcileAbsentToEagerAndLazy(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha", "beta")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()

	alphaEcho := filepath.Join(base, "alpha-echo.json")
	alphaMarker := filepath.Join(base, "alpha-spawn")
	betaEcho := filepath.Join(base, "beta-echo.json")
	betaMarker := filepath.Join(base, "beta-spawn")

	alpha := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(alphaEcho, alphaMarker, nil))
	beta := fakeDesired(t, dir, "beta", LoadLazy, ValidateModeWarn,
		quickFakeConfig(betaEcho, betaMarker, nil))
	desired := []DesiredEngine{anchorDesiredFor(t, s), alpha, beta}

	plan, err := s.PlanReconcile(desired)
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	if !slices.Equal(plan.Keep, []string{"anchor"}) {
		t.Fatalf("Plan.Keep = %v, want [anchor]", plan.Keep)
	}
	if !slices.Equal(desiredNames(plan.Add), []string{"alpha", "beta"}) {
		t.Fatalf("Plan.Add = %v, want [alpha beta]", desiredNames(plan.Add))
	}
	if len(plan.Replace)+len(plan.Remove)+len(plan.Retry) != 0 {
		t.Fatalf("unexpected plan actions: %+v", plan)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prep.Warnings()) != 0 || len(prep.Excluded()) != 0 {
		t.Fatalf("unexpected warnings/excluded: %v / %v", prep.Warnings(), prep.Excluded())
	}

	// Before Commit, eager alpha is staged and READY beside the current map,
	// while the directory view still only exposes the anchor.
	alphaEchoRep := waitEcho(t, alphaEcho)
	if alphaEchoRep.ConfigPath == "" {
		t.Fatalf("alpha echo has no staged config path")
	}
	alphaGenDir := assertStagedConfig(t, s, alphaEchoRep, alpha.ConfigBytes, alpha.ConfigPath)
	if _, err := os.Stat(alphaMarker); err != nil {
		t.Fatalf("eager alpha spawn marker missing: %v", err)
	}
	if _, err := os.Stat(betaMarker); !os.IsNotExist(err) {
		t.Fatalf("lazy beta spawned before first use (marker err=%v)", err)
	}
	beforeSnap := s.DirectorySnapshot()
	if beforeSnap == nil {
		t.Fatalf("nil snapshot")
	}
	if _, ok := beforeSnap.Catalog("alpha"); ok {
		t.Fatalf("alpha visible in snapshot before Commit")
	}
	if _, ok := beforeSnap.Catalog("beta"); ok {
		t.Fatalf("beta visible in snapshot before Commit")
	}
	if !slices.Equal(beforeSnap.Engines(), []string{"anchor"}) {
		t.Fatalf("before Commit Engines = %v, want [anchor]", beforeSnap.Engines())
	}
	// Current supervisor EnsureReady also does not see an uncommitted add.
	if _, err := s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("EnsureReady(alpha) before Commit = %v, want ErrUnknownEngine", err)
	}

	retired := s.Commit(prep)
	if retired.Len() != 0 {
		t.Fatalf("Commit returned retired %v, want none", retired.Names())
	}
	// Commit is idempotent and performs no second swap.
	if again := s.Commit(prep); again.Len() != 0 {
		t.Fatalf("second Commit returned retired %v", again.Names())
	}

	snap := s.DirectorySnapshot()
	if !slices.Equal(snap.Engines(), []string{"alpha", "anchor", "beta"}) {
		t.Fatalf("snapshot Engines = %v", snap.Engines())
	}
	if !slices.Equal(s.Engines(), []string{"alpha", "anchor", "beta"}) {
		t.Fatalf("supervisor Engines = %v", s.Engines())
	}
	if !slices.Equal(snap.AllEngines(), []string{"alpha", "anchor", "beta"}) {
		t.Fatalf("snapshot AllEngines = %v", snap.AllEngines())
	}

	st := findStatusInSnapshot(t, snap, "alpha")
	if st.State != StateReady.String() || st.PID != alphaEchoRep.PID {
		t.Fatalf("alpha status = %+v, echo PID %d", st, alphaEchoRep.PID)
	}
	if st.Load != "eager" || st.OutputModule != "null" {
		t.Fatalf("alpha status load/output = %q/%q", st.Load, st.OutputModule)
	}
	if st.Fingerprint != alpha.Fingerprint {
		t.Fatalf("alpha fingerprint %q, want %q", st.Fingerprint, alpha.Fingerprint)
	}
	if st.LogicalConfigPath != alpha.ConfigPath {
		t.Fatalf("logical config path %q, want %q", st.LogicalConfigPath, alpha.ConfigPath)
	}
	if st.StagedConfigPath == alpha.ConfigPath || !isUnder(st.StagedConfigPath, alphaGenDir) {
		t.Fatalf("staged config path %q not under gen dir %q (logical %q)",
			st.StagedConfigPath, alphaGenDir, alpha.ConfigPath)
	}
	cat, ok := snap.Catalog("alpha")
	if !ok || cat == nil || len(cat.Voices) == 0 {
		t.Fatalf("alpha catalog missing: cat=%v ok=%v", cat, ok)
	}
	betaCat, ok := snap.Catalog("beta")
	if !ok || betaCat != nil {
		t.Fatalf("lazy beta Catalog = %v, %v; want nil, true", betaCat, ok)
	}
	if bst, _ := snap.State("beta"); bst != StateRegistered {
		t.Fatalf("beta state = %v, want REGISTERED", bst)
	}

	// Lazy first use spawns only beta and keeps alpha's generation intact.
	betaClient, err := s.EnsureReady(ctx, "beta")
	if err != nil {
		t.Fatalf("EnsureReady(beta): %v", err)
	}
	if betaClient == nil {
		t.Fatalf("nil beta client")
	}
	betaEchoRep := waitEcho(t, betaEcho)
	betaGenDir := assertStagedConfig(t, s, betaEchoRep, beta.ConfigBytes, beta.ConfigPath)
	if betaGenDir == alphaGenDir {
		t.Fatalf("alpha and beta share generation dir %s", alphaGenDir)
	}
	if _, err := os.Stat(betaMarker); err != nil {
		t.Fatalf("beta spawn marker missing after EnsureReady: %v", err)
	}
	if betaEchoRep.PID == alphaEchoRep.PID {
		t.Fatalf("alpha and beta share PID %d", alphaEchoRep.PID)
	}
	if cat, ok := snap.Catalog("beta"); !ok || cat == nil {
		t.Fatalf("beta catalog not populated after spawn: %v %v", cat, ok)
	}
	if !snap.ClientAlive("beta", betaClient) {
		t.Fatalf("ClientAlive(beta) false for live client")
	}
	if !slices.Equal(genDirs(t, s), sortedStrings(alphaGenDir, betaGenDir)) {
		t.Fatalf("generation dirs = %v, want alpha/beta dirs", genDirs(t, s))
	}
}

func sortedStrings(v ...string) []string {
	slices.Sort(v)
	return v
}

func TestReconcileAbsentAbsentNoOp(t *testing.T) {
	dir := fakeEngineDir(t, "anchor")
	s := anchorSupervisor(t, dir, nil)
	before := s.DirectorySnapshot()
	beforeAnchor := pluginByName(t, s, "anchor")

	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s)})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	if !slices.Equal(plan.Keep, []string{"anchor"}) ||
		len(plan.Add)+len(plan.Replace)+len(plan.Remove)+len(plan.Retry) != 0 {
		t.Fatalf("plan = %+v, want only Keep anchor", plan)
	}
	prep, err := s.Prepare(context.Background(), plan)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	retired := s.Commit(prep)
	if retired.Len() != 0 {
		t.Fatalf("Retired = %v", retired.Names())
	}
	after := s.DirectorySnapshot()
	if !slices.Equal(after.Engines(), []string{"anchor"}) {
		t.Fatalf("Engines = %v", after.Engines())
	}
	if pluginByName(t, s, "anchor") != beforeAnchor {
		t.Fatalf("kept anchor generation replaced")
	}
	if before.Engines()[0] != "anchor" {
		t.Fatalf("before snapshot = %v", before.Engines())
	}
}

func TestReconcileKeepPreservesGenerationAndOutputModule(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	echo := filepath.Join(base, "alpha-echo.json")
	marker := filepath.Join(base, "alpha-spawn")
	alpha := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(echo, marker, nil))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), alpha})
	if err != nil {
		t.Fatalf("PlanReconcile add: %v", err)
	}
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare add: %v", err)
	}
	s.Commit(prep)
	oldP := pluginByName(t, s, "alpha")
	oldClient, err := s.EnsureReady(ctx, "alpha")
	if err != nil {
		t.Fatalf("EnsureReady alpha: %v", err)
	}
	oldPID := oldP.pid.Load()
	oldCat := oldP.getCatalog()
	oldStaged := oldP.configPath
	oldFingerprint := alpha.Fingerprint

	// Change only output_module; fingerprint must stay identical, Plan must
	// Keep, and Commit updates the routing field without restarting.
	kept := alpha
	kept.OutputModule = "alsa"
	kept.Fingerprint = ""
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), kept})
	if err != nil {
		t.Fatalf("PlanReconcile keep: %v", err)
	}
	if !slices.Equal(plan.Keep, []string{"alpha", "anchor"}) {
		t.Fatalf("Plan.Keep = %v, want alpha+anchor", plan.Keep)
	}
	if len(plan.Replace)+len(plan.Add)+len(plan.Remove)+len(plan.Retry) != 0 {
		t.Fatalf("unexpected actions on output_module change: %+v", plan)
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare keep: %v", err)
	}
	if len(prep.staged) != 0 {
		t.Fatalf("keep plan staged generations %v", prep.staged)
	}
	if retired := s.Commit(prep); retired.Len() != 0 {
		t.Fatalf("keep Commit retired %v", retired.Names())
	}

	gotP := pluginByName(t, s, "alpha")
	if gotP != oldP {
		t.Fatalf("keep replaced generation pointer")
	}
	if gotP.pid.Load() != oldPID {
		t.Fatalf("keep changed pid %d -> %d", oldPID, gotP.pid.Load())
	}
	if gotP.getCatalog() != oldCat {
		t.Fatalf("keep changed cached catalog")
	}
	if gotP.configPath != oldStaged {
		t.Fatalf("keep changed staged config path %q -> %q", oldStaged, gotP.configPath)
	}
	if gotP.fingerprint != oldFingerprint {
		t.Fatalf("keep changed fingerprint %q -> %q", oldFingerprint, gotP.fingerprint)
	}
	if gotP.getOutputModule() != "alsa" {
		t.Fatalf("output module = %q, want alsa", gotP.getOutputModule())
	}
	if st := findStatus(t, s, "alpha"); st.OutputModule != "alsa" {
		t.Fatalf("status output module = %q", st.OutputModule)
	}
	snap := s.DirectorySnapshot()
	if !snap.ClientAlive("alpha", oldClient) {
		t.Fatalf("kept client no longer alive")
	}
	if _, err := os.Stat(oldStaged); err != nil {
		t.Fatalf("kept staged config removed: %v", err)
	}
	if st, _ := snap.State("alpha"); st != StateReady {
		t.Fatalf("kept alpha state changed: %v", st)
	}
}

func TestReconcileRemoveUnlistsAndRetires(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	echo := filepath.Join(base, "alpha-echo.json")
	marker := filepath.Join(base, "alpha-spawn")
	alpha := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(echo, marker, nil))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, _ := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), alpha})
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare add: %v", err)
	}
	s.Commit(prep)
	oldEcho := waitEcho(t, echo)
	oldP := pluginByName(t, s, "alpha")
	oldSnapshot := s.DirectorySnapshot()
	oldClient, err := s.EnsureReady(ctx, "alpha")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	if !oldSnapshot.ClientAlive("alpha", oldClient) {
		t.Fatalf("old client not alive")
	}

	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s)})
	if err != nil {
		t.Fatalf("PlanReconcile remove: %v", err)
	}
	if !slices.Equal(plan.Remove, []string{"alpha"}) {
		t.Fatalf("Plan.Remove = %v, want [alpha]", plan.Remove)
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare remove: %v", err)
	}
	retired := s.Commit(prep)
	if retired.Len() != 1 || !slices.Equal(retired.Names(), []string{"alpha"}) {
		t.Fatalf("Retired = %v (%d)", retired.Names(), retired.Len())
	}
	if _, err := s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("EnsureReady removed = %v, want ErrUnknownEngine", err)
	}
	if s.IsExcluded("alpha") {
		t.Fatalf("removed alpha reported excluded")
	}
	snap := s.DirectorySnapshot()
	if !slices.Equal(snap.Engines(), []string{"anchor"}) {
		t.Fatalf("Engines after remove = %v", snap.Engines())
	}
	if _, ok := snap.Catalog("alpha"); ok {
		t.Fatalf("removed alpha still in snapshot")
	}
	// Old snapshot still pins the old generation, but retiring fences spawns.
	if err := oldSnapshot.KickSpawn("alpha"); !errors.Is(err, ErrEngineRetired) {
		t.Fatalf("old snapshot KickSpawn = %v, want ErrEngineRetired", err)
	}
	if got, ok := oldSnapshot.Catalog("alpha"); !ok || got == nil {
		t.Fatalf("old snapshot lost old catalog")
	}
	if _, err := s.ensureReadyOn(ctx, oldP); !errors.Is(err, ErrEngineRetired) {
		t.Fatalf("ensureReadyOn retiring = %v, want ErrEngineRetired", err)
	}

	s.Retire(ctx, retired)
	s.Retire(ctx, retired) // idempotent
	waitGenerationReleased(t, s, oldP, 10*time.Second)
	waitProcessGone(t, oldEcho.PID, 5*time.Second)
	if _, err := os.Stat(oldP.genDir); !os.IsNotExist(err) {
		t.Fatalf("retired gen dir %s still exists: %v", oldP.genDir, err)
	}
	if _, err := os.Stat(oldP.configPath); !os.IsNotExist(err) {
		t.Fatalf("retired staged config %s still exists: %v", oldP.configPath, err)
	}
	if snapshotRetiredCount(s) != 0 || snapshotGenerationCount(s) != 1 {
		t.Fatalf("tracking after retire: retired=%d generations=%d, want 0/1",
			snapshotRetiredCount(s), snapshotGenerationCount(s))
	}
	if dirs := genDirs(t, s); len(dirs) != 0 {
		t.Fatalf("generation dirs left after retire: %v", dirs)
	}
	if _, ok := oldSnapshot.Catalog("alpha"); !ok {
		t.Fatalf("old snapshot mutated by retire")
	}
}

func TestReconcileEagerReplaceSuccessNoGap(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	oldEchoPath := filepath.Join(base, "old-echo.json")
	oldMarker := filepath.Join(base, "old-spawn")
	newEchoPath := filepath.Join(base, "new-echo.json")
	newMarker := filepath.Join(base, "new-spawn")

	oldDesired := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(oldEchoPath, oldMarker, func(c *fakeengine.Config) {
			c.Voices = []fakeengine.VoiceConfig{{Name: "old-voice", Language: "en-US"}}
		}))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	plan, _ := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), oldDesired})
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare old add: %v", err)
	}
	s.Commit(prep)
	oldEcho := waitEcho(t, oldEchoPath)
	oldP := pluginByName(t, s, "alpha")
	oldSnap := s.DirectorySnapshot()
	oldClient, err := s.EnsureReady(ctx, "alpha")
	if err != nil {
		t.Fatalf("EnsureReady old: %v", err)
	}
	if cat, _ := oldSnap.Catalog("alpha"); cat == nil {
		t.Fatalf("nil old catalog")
	}
	oldStaged := oldP.configPath

	newDesired := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(newEchoPath, newMarker, func(c *fakeengine.Config) {
			c.Voices = []fakeengine.VoiceConfig{{Name: "new-voice", Language: "en-US"}}
		}))
	if newDesired.Fingerprint == oldDesired.Fingerprint {
		t.Fatalf("different config produced identical fingerprint")
	}
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), newDesired})
	if err != nil {
		t.Fatalf("PlanReconcile replace: %v", err)
	}
	if !slices.Equal(desiredNames(plan.Replace), []string{"alpha"}) {
		t.Fatalf("Plan.Replace = %v, want [alpha]", desiredNames(plan.Replace))
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare replace: %v", err)
	}
	newEcho := waitEcho(t, newEchoPath)
	newStagedGenDir := assertStagedConfig(t, s, newEcho, newDesired.ConfigBytes, newDesired.ConfigPath)
	if newEcho.PID == oldEcho.PID {
		t.Fatalf("new generation reused old pid %d", oldEcho.PID)
	}

	// Old and new generations coexist before Commit; the directory view and
	// EnsureReady still serve the old READY generation (no 503 gap).
	snapBefore := s.DirectorySnapshot()
	if snapBefore != oldSnap {
		t.Fatalf("snapshot changed during Prepare")
	}
	clientBefore, err := s.EnsureReady(ctx, "alpha")
	if err != nil || clientBefore != oldClient {
		t.Fatalf("EnsureReady before Commit = %v, %v; want old client", clientBefore, err)
	}
	if oldP.isRetiring() {
		t.Fatalf("old generation retiring before Commit")
	}
	if _, err := os.Stat(oldStaged); err != nil {
		t.Fatalf("old staged config vanished during Prepare: %v", err)
	}
	if oldCat, _ := oldSnap.Catalog("alpha"); oldCat == nil || len(oldCat.Voices) != 1 || oldCat.Voices[0].Name != "old-voice" {
		t.Fatalf("old catalog changed during Prepare: %+v", oldCat)
	}

	retired := s.Commit(prep)
	if retired.Len() != 1 || !slices.Equal(retired.Names(), []string{"alpha"}) {
		t.Fatalf("Retired = %v, want [alpha]", retired.Names())
	}
	// Immediately after Commit the new generation is READY and listed.
	newP := pluginByName(t, s, "alpha")
	if newP == oldP {
		t.Fatalf("Commit did not swap generation")
	}
	if !oldP.isRetiring() {
		t.Fatalf("old generation not marked retiring")
	}
	newSnap := s.DirectorySnapshot()
	if !slices.Equal(newSnap.Engines(), []string{"alpha", "anchor"}) {
		t.Fatalf("new snapshot Engines = %v", newSnap.Engines())
	}
	st := findStatusInSnapshot(t, newSnap, "alpha")
	if st.State != StateReady.String() || st.PID != newEcho.PID || st.Fingerprint != newDesired.Fingerprint {
		t.Fatalf("new status = %+v", st)
	}
	newCat, ok := newSnap.Catalog("alpha")
	if !ok || newCat == nil || len(newCat.Voices) != 1 || newCat.Voices[0].Name != "new-voice" {
		t.Fatalf("new catalog = %+v ok=%v", newCat, ok)
	}
	newClient, err := s.EnsureReady(ctx, "alpha")
	if err != nil || newClient == nil || newClient == oldClient {
		t.Fatalf("EnsureReady after Commit = %v, %v; want new client", newClient, err)
	}
	if !newSnap.ClientAlive("alpha", newClient) {
		t.Fatalf("new client not alive")
	}
	// The held old snapshot still reports the old generation and catalog.
	if oldCat, _ := oldSnap.Catalog("alpha"); oldCat == nil || oldCat.Voices[0].Name != "old-voice" {
		t.Fatalf("old snapshot mutated after Commit: %+v", oldCat)
	}

	s.Retire(ctx, retired)
	waitGenerationReleased(t, s, oldP, 10*time.Second)
	waitProcessGone(t, oldEcho.PID, 5*time.Second)
	if _, err := os.Stat(oldStaged); !os.IsNotExist(err) {
		t.Fatalf("old staged config still exists: %v", err)
	}
	// New generation's files/process are untouched.
	if _, err := os.Stat(newStagedGenDir); err != nil {
		t.Fatalf("new gen dir removed: %v", err)
	}
	if _, err := os.Stat(newP.genDir); err != nil {
		t.Fatalf("new generation dir missing: %v", err)
	}
	if processGone(newEcho.PID) {
		t.Fatalf("new generation process stopped by old retire")
	}
	if err := oldSnap.KickSpawn("alpha"); !errors.Is(err, ErrEngineRetired) {
		t.Fatalf("old snapshot KickSpawn = %v, want ErrEngineRetired", err)
	}
	// EnsureReady still returns the new generation after old retirement.
	if c, err := s.EnsureReady(ctx, "alpha"); err != nil || c != newClient {
		t.Fatalf("EnsureReady after retire = %v, %v", c, err)
	}
}

func TestReconcileEagerReplaceStrictFailureKeepsOldAndCleansBatch(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha", "gamma")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	oldEchoPath := filepath.Join(base, "old-echo.json")
	oldMarker := filepath.Join(base, "old-spawn")
	gammaEcho := filepath.Join(base, "gamma-echo.json")
	gammaMarker := filepath.Join(base, "gamma-spawn")

	oldDesired := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(oldEchoPath, oldMarker, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, _ := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), oldDesired})
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare old: %v", err)
	}
	s.Commit(prep)
	oldEcho := waitEcho(t, oldEchoPath)
	oldP := pluginByName(t, s, "alpha")
	oldSnap := s.DirectorySnapshot()
	oldStaged := oldP.configPath
	oldDirs := genDirs(t, s)
	if len(oldDirs) != 1 {
		t.Fatalf("initial gen dirs = %v, want 1", oldDirs)
	}

	bad := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(filepath.Join(base, "bad-echo.json"), filepath.Join(base, "bad-spawn.json"),
			func(c *fakeengine.Config) { c.Mode = fakeengine.ModeValidateFail }))
	good := fakeDesired(t, dir, "gamma", LoadEager, ValidateModeStrict,
		quickFakeConfig(gammaEcho, gammaMarker, nil))

	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), bad, good})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	if !slices.Equal(desiredNames(plan.Replace), []string{"alpha"}) ||
		!slices.Equal(desiredNames(plan.Add), []string{"gamma"}) {
		t.Fatalf("plan Replace/Add = %v / %v", desiredNames(plan.Replace), desiredNames(plan.Add))
	}
	_, err = s.Prepare(ctx, plan)
	if err == nil {
		t.Fatalf("Prepare succeeded, want strict validate failure")
	}
	if !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "strict") {
		t.Fatalf("Prepare error = %v, want alpha strict failure", err)
	}

	// The whole pass aborted: old alpha is untouched and still listed; no
	// gamma generation survived, and all staged dirs were cleaned.
	if gotP := pluginByName(t, s, "alpha"); gotP != oldP {
		t.Fatalf("old alpha replaced despite strict failure")
	}
	if oldP.isRetiring() {
		t.Fatalf("old alpha marked retiring despite strict failure")
	}
	if got, _ := s.State("alpha"); got != StateReady {
		t.Fatalf("old alpha state = %v, want READY", got)
	}
	if _, err := s.EnsureReady(ctx, "alpha"); err != nil {
		t.Fatalf("old alpha not ready after aborted reload: %v", err)
	}
	if _, err := os.Stat(oldStaged); err != nil {
		t.Fatalf("old staged config missing after abort: %v", err)
	}
	if processGone(oldEcho.PID) {
		t.Fatalf("old alpha process stopped by aborted reload")
	}
	if _, ok := oldSnap.Catalog("gamma"); ok {
		t.Fatalf("gamma appeared in snapshot after aborted Prepare")
	}
	if _, ok := s.DirectorySnapshot().Catalog("gamma"); ok {
		t.Fatalf("gamma present after aborted Prepare")
	}
	if dirs := genDirs(t, s); !slices.Equal(dirs, oldDirs) {
		t.Fatalf("gen dirs after abort = %v, want only old %v", dirs, oldDirs)
	}
	// Aborted staged gamma process must be gone even if it reached READY.
	if rep, ok := readEchoNow(gammaEcho); ok {
		waitProcessGone(t, rep.PID, 5*time.Second)
	}
	if snapshotRetiredCount(s) != 0 {
		t.Fatalf("retired entries after abort = %d", snapshotRetiredCount(s))
	}
	if snapshotGenerationCount(s) != 2 { // anchor + old alpha
		t.Fatalf("generations after abort = %d, want 2", snapshotGenerationCount(s))
	}
}

func TestReconcileEagerReplaceWarnFailureExcludes(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	oldEchoPath := filepath.Join(base, "old-echo.json")
	oldMarker := filepath.Join(base, "old-spawn")
	oldDesired := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeWarn,
		quickFakeConfig(oldEchoPath, oldMarker, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, _ := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), oldDesired})
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare old: %v", err)
	}
	s.Commit(prep)
	oldEcho := waitEcho(t, oldEchoPath)
	oldP := pluginByName(t, s, "alpha")

	bad := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeWarn,
		quickFakeConfig(filepath.Join(base, "bad-echo.json"), filepath.Join(base, "bad-spawn.json"),
			func(c *fakeengine.Config) { c.Mode = fakeengine.ModeCatalogFail }))
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), bad})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("warn Prepare errored: %v", err)
	}
	if !slices.Equal(prep.Excluded(), []string{"alpha"}) {
		t.Fatalf("Excluded = %v, want [alpha]", prep.Excluded())
	}
	warns := prep.Warnings()
	if len(warns) != 1 || !strings.Contains(warns[0].Path, "alpha") {
		t.Fatalf("Warnings = %+v", warns)
	}
	marker := prep.staged["alpha"]
	if marker == nil || !marker.marker || marker.getState() != StateExcluded {
		t.Fatalf("staged marker = %+v, want resource-free EXCLUDED", marker)
	}
	if marker.pid.Load() != 0 {
		t.Fatalf("excluded marker has pid %d", marker.pid.Load())
	}
	started, _ := marker.managerInfo()
	if marker.genDir != "" || started {
		t.Fatalf("excluded marker allocated resources: dir=%q started=%v", marker.genDir, started)
	}
	// Before Commit the old generation is still current.
	if gotP := pluginByName(t, s, "alpha"); gotP != oldP {
		t.Fatalf("old generation swapped during Prepare")
	}
	retired := s.Commit(prep)
	if retired.Len() != 1 || !slices.Equal(retired.Names(), []string{"alpha"}) {
		t.Fatalf("Retired = %v", retired.Names())
	}
	snap := s.DirectorySnapshot()
	if !slices.Equal(snap.Engines(), []string{"anchor"}) {
		t.Fatalf("Engines after warn exclusion = %v", snap.Engines())
	}
	if !slices.Equal(snap.AllEngines(), []string{"alpha", "anchor"}) {
		t.Fatalf("AllEngines = %v", snap.AllEngines())
	}
	if !snap.IsExcluded("alpha") || !s.IsExcluded("alpha") {
		t.Fatalf("alpha not reported EXCLUDED")
	}
	if st := findStatusInSnapshot(t, snap, "alpha"); st.State != StateExcluded.String() || st.PID != 0 {
		t.Fatalf("excluded status = %+v", st)
	}
	if cat, ok := snap.Catalog("alpha"); !ok || cat != nil {
		t.Fatalf("excluded Catalog = %v, %v", cat, ok)
	}
	if _, err := s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrEngineExcluded) {
		t.Fatalf("EnsureReady excluded = %v, want ErrEngineExcluded", err)
	}
	// Staged failing generation was discarded before Commit; only old gen dir
	// remains until Retire cleans it.
	if dirs := genDirs(t, s); len(dirs) > 1 {
		t.Fatalf("staged failing gen left behind: %v", dirs)
	}
	s.Retire(ctx, retired)
	waitGenerationReleased(t, s, oldP, 10*time.Second)
	waitProcessGone(t, oldEcho.PID, 5*time.Second)
	if dirs := genDirs(t, s); len(dirs) != 0 {
		t.Fatalf("gen dirs left after warn replace retire: %v", dirs)
	}
	if snapshotGenerationCount(s) != 1 { // anchor only; markers own no resources
		t.Fatalf("generations = %d, want anchor only", snapshotGenerationCount(s))
	}
}

func TestReconcileEagerAddFailureModes(t *testing.T) {
	type failureCase struct {
		name   string
		mutate func(t *testing.T, dir, base string, d *DesiredEngine, cfg *fakeengine.Config)
	}
	cases := []failureCase{
		{
			name: "missing_binary",
			mutate: func(t *testing.T, dir, base string, d *DesiredEngine, cfg *fakeengine.Config) {
				missing := filepath.Join(dir, "missing-voicego-engine-alpha")
				d.Binary.Path = missing
				d.Binary.ResolvedPath = missing
			},
		},
		{
			name: "name_mismatch",
			mutate: func(t *testing.T, dir, base string, d *DesiredEngine, cfg *fakeengine.Config) {
				cfg.Name = "other"
			},
		},
		{
			name: "catalog_fail",
			mutate: func(t *testing.T, dir, base string, d *DesiredEngine, cfg *fakeengine.Config) {
				cfg.Mode = fakeengine.ModeCatalogFail
			},
		},
		{
			name: "validate_fail",
			mutate: func(t *testing.T, dir, base string, d *DesiredEngine, cfg *fakeengine.Config) {
				cfg.Mode = fakeengine.ModeValidateFail
			},
		},
		{
			name: "warmup_fail",
			mutate: func(t *testing.T, dir, base string, d *DesiredEngine, cfg *fakeengine.Config) {
				cfg.Mode = fakeengine.ModeCrashOnSynth
				cfg.CrashOnSynthN = 1
			},
		},
		{
			name: "handshake_hang",
			mutate: func(t *testing.T, dir, base string, d *DesiredEngine, cfg *fakeengine.Config) {
				cfg.HandshakeHang = true
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, validate := range []ValidateMode{ValidateModeStrict, ValidateModeWarn} {
				t.Run(string(validate), func(t *testing.T) {
					dir := fakeEngineDir(t, "anchor", "alpha")
					var cfg fakeengine.Config
					echo := filepath.Join(t.TempDir(), "echo.json")
					marker := filepath.Join(t.TempDir(), "spawn")
					cfg = quickFakeConfig(echo, marker, nil)
					d := fakeDesired(t, dir, "alpha", LoadEager, validate, cfg)
					base := t.TempDir()
					// Let the case mutate the desired config before encoding it.
					d.ConfigBytes = nil
					tc.mutate(t, dir, base, &d, &cfg)
					body, err := cfg.TOML()
					if err != nil {
						t.Fatalf("TOML: %v", err)
					}
					d.ConfigBytes = []byte(body)
					d.Fingerprint = ""

					mutate := func(c *Config) { c.HandshakeTimeout = 400 * time.Millisecond }
					s := anchorSupervisor(t, dir, mutate)
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), d})
					if err != nil {
						t.Fatalf("PlanReconcile: %v", err)
					}
					if !slices.Equal(desiredNames(plan.Add), []string{"alpha"}) {
						t.Fatalf("Plan.Add = %v", desiredNames(plan.Add))
					}
					prep, err := s.Prepare(ctx, plan)
					if validate == ValidateModeStrict {
						if err == nil {
							t.Fatalf("strict Prepare succeeded, want failure")
						}
						if !strings.Contains(err.Error(), "alpha") {
							t.Fatalf("strict error = %v, want engine alpha mentioned", err)
						}
						// Nothing committed/published; no staged dirs or processes remain.
						if _, ok := s.State("alpha"); ok {
							t.Fatalf("strict failure published alpha")
						}
						if dirs := genDirs(t, s); len(dirs) != 0 {
							t.Fatalf("strict failure left gen dirs: %v", dirs)
						}
						if rep, ok := readEchoNow(echo); ok {
							waitProcessGone(t, rep.PID, 5*time.Second)
						}
						if snapshotGenerationCount(s) != 1 {
							t.Fatalf("generations = %d, want only anchor", snapshotGenerationCount(s))
						}
						return
					}

					if err != nil {
						t.Fatalf("warn Prepare: %v", err)
					}
					if tc.name == "handshake_hang" {
						// ADR-0022: a handshake timeout is timeout-class. Warn
						// keeps the staged generation in recoverable DEAD
						// quarantine (never an EXCLUDED marker) and warns.
						if len(prep.Excluded()) != 0 {
							t.Fatalf("Excluded = %v, want none for timeout quarantine", prep.Excluded())
						}
						if len(prep.Warnings()) != 1 || !strings.Contains(prep.Warnings()[0].Message, "timeout-class") {
							t.Fatalf("Warnings = %+v, want one timeout-class warning", prep.Warnings())
						}
						if dirs := genDirs(t, s); len(dirs) != 1 {
							t.Fatalf("timeout staged gen dirs = %v, want kept generation", dirs)
						}
						retired := s.Commit(prep)
						if retired.Len() != 0 {
							t.Fatalf("timeout add retired %v", retired.Names())
						}
						snap := s.DirectorySnapshot()
						if snap.IsExcluded("alpha") || s.IsExcluded("alpha") {
							t.Fatalf("timeout-class engine alpha marked EXCLUDED")
						}
						if st := findStatusInSnapshot(t, snap, "alpha"); st.State != StateDead.String() {
							t.Fatalf("timeout status = %+v, want DEAD/recoverable", st)
						}
						if p := pluginByName(t, s, "alpha"); p.marker || !p.isDeadRecoverable() || !p.isTimeoutQuarantined() {
							t.Fatalf("timeout generation marker=%v recoverable=%v timeoutQ=%v, want kept recoverable quarantine",
								p.marker, p.isDeadRecoverable(), p.isTimeoutQuarantined())
						}
						if _, err := s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrEngineDead) || errors.Is(err, ErrEngineExcluded) {
							t.Fatalf("EnsureReady(timeout) = %v, want ErrEngineDead (not EXCLUDED)", err)
						}
						tryPlan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), d})
						if err != nil {
							t.Fatalf("PlanReconcile after timeout quarantine: %v", err)
						}
						if slices.Equal(desiredNames(tryPlan.Retry), []string{"alpha"}) {
							t.Fatalf("replan treated timeout-quarantined engine as Retry: %+v", tryPlan)
						}
						return
					}
					if !slices.Equal(prep.Excluded(), []string{"alpha"}) {
						t.Fatalf("Excluded = %v, want [alpha]", prep.Excluded())
					}
					if len(prep.Warnings()) != 1 {
						t.Fatalf("Warnings = %+v", prep.Warnings())
					}
					if dirs := genDirs(t, s); len(dirs) != 0 {
						t.Fatalf("warn exclusion staged gen dirs not cleaned: %v", dirs)
					}
					if rep, ok := readEchoNow(echo); ok {
						waitProcessGone(t, rep.PID, 5*time.Second)
					}
					retired := s.Commit(prep)
					if retired.Len() != 0 {
						t.Fatalf("add exclusion retired %v", retired.Names())
					}
					snap := s.DirectorySnapshot()
					if !slices.Equal(snap.Engines(), []string{"anchor"}) {
						t.Fatalf("Engines = %v", snap.Engines())
					}
					if !snap.IsExcluded("alpha") || !s.IsExcluded("alpha") {
						t.Fatalf("alpha not EXCLUDED after warn failure")
					}
					if st := findStatusInSnapshot(t, snap, "alpha"); st.State != StateExcluded.String() || st.PID != 0 {
						t.Fatalf("status = %+v", st)
					}
					if _, err := s.EnsureReady(ctx, "alpha"); !errors.Is(err, ErrEngineExcluded) {
						t.Fatalf("EnsureReady = %v, want ErrEngineExcluded", err)
					}
					if dirs := genDirs(t, s); len(dirs) != 0 {
						t.Fatalf("gen dirs after exclusion = %v", dirs)
					}
					tryPlan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), d})
					if err != nil {
						t.Fatalf("PlanReconcile after exclusion: %v", err)
					}
					if !slices.Equal(desiredNames(tryPlan.Retry), []string{"alpha"}) {
						t.Fatalf("replan Excluded not Retry: %+v", tryPlan)
					}
				})
			}
		})
	}
}

func TestReconcileLazyAddReplaceAndMissingBinary(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	oldEchoPath := filepath.Join(base, "old-echo.json")
	oldMarker := filepath.Join(base, "old-spawn")
	oldDesired := fakeDesired(t, dir, "alpha", LoadLazy, ValidateModeStrict,
		quickFakeConfig(oldEchoPath, oldMarker, nil))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	plan, _ := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), oldDesired})
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare lazy add: %v", err)
	}
	// Lazy add builds a spec only; no spawn/handshake during Prepare.
	if _, err := os.Stat(oldMarker); !os.IsNotExist(err) {
		t.Fatalf("lazy add spawned during Prepare")
	}
	stagedOld := prep.staged["alpha"]
	if stagedOld == nil || stagedOld.getState() != StateRegistered {
		t.Fatalf("lazy staged state = %v", stagedOld.getState())
	}
	if _, err := os.Stat(stagedOld.configPath); err != nil {
		t.Fatalf("lazy staged config missing: %v", err)
	}
	s.Commit(prep)
	snap := s.DirectorySnapshot()
	if st, _ := snap.State("alpha"); st != StateRegistered {
		t.Fatalf("lazy add state = %v", st)
	}
	if cat, ok := snap.Catalog("alpha"); !ok || cat != nil {
		t.Fatalf("lazy add Catalog = %v, %v; want nil,true", cat, ok)
	}
	if st := findStatusInSnapshot(t, snap, "alpha"); st.Load != "lazy" || st.PID != 0 {
		t.Fatalf("lazy status = %+v", st)
	}
	// First use spawns.
	oldClient, err := s.EnsureReady(ctx, "alpha")
	if err != nil {
		t.Fatalf("EnsureReady lazy: %v", err)
	}
	if oldClient == nil {
		t.Fatalf("nil lazy client")
	}
	oldEcho := waitEcho(t, oldEchoPath)
	assertStagedConfig(t, s, oldEcho, oldDesired.ConfigBytes, oldDesired.ConfigPath)
	if _, err := os.Stat(oldMarker); err != nil {
		t.Fatalf("lazy spawn marker missing: %v", err)
	}
	if cat, ok := snap.Catalog("alpha"); !ok || cat == nil {
		t.Fatalf("lazy catalog not populated")
	}
	oldP := pluginByName(t, s, "alpha")
	oldStagedPath := oldP.configPath
	oldGenDir := oldP.genDir

	// Lazy replace with new config: Prepare only stages; old stays current and
	// running. Commit swaps to a registered-new spec and retires the old process.
	newEchoPath := filepath.Join(base, "new-echo.json")
	newMarker := filepath.Join(base, "new-spawn")
	newDesired := fakeDesired(t, dir, "alpha", LoadLazy, ValidateModeStrict,
		quickFakeConfig(newEchoPath, newMarker, nil))
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), newDesired})
	if err != nil {
		t.Fatalf("PlanReconcile lazy replace: %v", err)
	}
	if !slices.Equal(desiredNames(plan.Replace), []string{"alpha"}) {
		t.Fatalf("Plan.Replace = %v", desiredNames(plan.Replace))
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare lazy replace: %v", err)
	}
	if _, err := os.Stat(newMarker); !os.IsNotExist(err) {
		t.Fatalf("lazy replace spawned during Prepare")
	}
	if _, err := os.Stat(newEchoPath); !os.IsNotExist(err) {
		t.Fatalf("lazy replace handshook during Prepare")
	}
	if gotP := pluginByName(t, s, "alpha"); gotP != oldP {
		t.Fatalf("old lazy generation replaced during Prepare")
	}
	if got, err := s.EnsureReady(ctx, "alpha"); err != nil || got != oldClient {
		t.Fatalf("EnsureReady before commit = %v, %v; want old", got, err)
	}
	retired := s.Commit(prep)
	if retired.Len() != 1 || !slices.Equal(retired.Names(), []string{"alpha"}) {
		t.Fatalf("Retired = %v", retired.Names())
	}
	newP := pluginByName(t, s, "alpha")
	if newP == oldP {
		t.Fatalf("commit did not swap lazy generation")
	}
	if newP.getState() != StateRegistered {
		t.Fatalf("new lazy state = %v", newP.getState())
	}
	if _, err := os.Stat(newP.configPath); err != nil {
		t.Fatalf("new lazy staged config missing: %v", err)
	}
	s.Retire(ctx, retired)
	waitGenerationReleased(t, s, oldP, 10*time.Second)
	waitProcessGone(t, oldEcho.PID, 5*time.Second)
	if _, err := os.Stat(oldStagedPath); !os.IsNotExist(err) {
		t.Fatalf("old lazy staged config not removed: %v", err)
	}
	if _, err := os.Stat(oldGenDir); !os.IsNotExist(err) {
		t.Fatalf("old lazy gen dir not removed: %v", err)
	}
	if _, err := os.Stat(newMarker); !os.IsNotExist(err) {
		t.Fatalf("new lazy spawned due to old retire")
	}
	// First use of the new generation spawns with the new config.
	newClient, err := s.EnsureReady(ctx, "alpha")
	if err != nil {
		t.Fatalf("EnsureReady new lazy: %v", err)
	}
	if newClient == oldClient {
		t.Fatalf("new lazy returned old client")
	}
	newEcho := waitEcho(t, newEchoPath)
	assertStagedConfig(t, s, newEcho, newDesired.ConfigBytes, newDesired.ConfigPath)
	if newEcho.PID == oldEcho.PID {
		t.Fatalf("new lazy reused old pid %d", oldEcho.PID)
	}

	// Replace with a missing binary: strict rejects and keeps the old current
	// generation untouched; warn excludes and retires old at Commit.
	missing := newDesired
	missing.ConfigPath = "/configured/missing.toml"
	missing.ConfigBytes = []byte("mode = \"normal\"\n")
	missing.Binary.Path = filepath.Join(dir, "missing-alpha")
	missing.Binary.ResolvedPath = missing.Binary.Path
	missing.Fingerprint = ""
	for _, validate := range []ValidateMode{ValidateModeStrict, ValidateModeWarn} {
		md := missing
		md.Validate = validate
		md.Fingerprint = ""
		importPlan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), md})
		if err != nil {
			t.Fatalf("PlanReconcile missing %s: %v", validate, err)
		}
		if !slices.Equal(desiredNames(importPlan.Replace), []string{"alpha"}) {
			t.Fatalf("missing plan Replace = %v", desiredNames(importPlan.Replace))
		}
		prep, err := s.Prepare(ctx, importPlan)
		if validate == ValidateModeStrict {
			if err == nil {
				t.Fatalf("strict missing lazy Prepare succeeded")
			}
			if gotP := pluginByName(t, s, "alpha"); gotP != newP {
				t.Fatalf("strict missing lazy changed current generation")
			}
			if got, err := s.EnsureReady(ctx, "alpha"); err != nil || got != newClient {
				t.Fatalf("old lazy not usable after strict missing: %v %v", got, err)
			}
			if processGone(newEcho.PID) {
				t.Fatalf("strict missing stopped old lazy")
			}
			if _, err := os.Stat(newP.genDir); err != nil {
				t.Fatalf("strict missing removed old gen dir: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("warn missing lazy Prepare: %v", err)
		}
		if !slices.Equal(prep.Excluded(), []string{"alpha"}) {
			t.Fatalf("warn missing Excluded = %v", prep.Excluded())
		}
		retired = s.Commit(prep)
		if retired.Len() != 1 {
			t.Fatalf("warn missing replace retired %v", retired.Names())
		}
		if !s.DirectorySnapshot().IsExcluded("alpha") {
			t.Fatalf("alpha not excluded after warn missing")
		}
		s.Retire(ctx, retired)
		waitGenerationReleased(t, s, newP, 10*time.Second)
		waitProcessGone(t, newEcho.PID, 5*time.Second)
		if _, err := os.Stat(newP.genDir); !os.IsNotExist(err) {
			t.Fatalf("old lazy gen dir left after warn missing: %v", err)
		}
	}
}

func TestReconcileExcludedRetrySemantics(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	echo := filepath.Join(base, "echo.json")
	marker := filepath.Join(base, "spawn")
	bad := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(echo, marker, func(c *fakeengine.Config) {
			c.Mode = fakeengine.ModeValidateFail
		}))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, _ := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), bad})
	prep, err := s.Prepare(ctx, plan)
	if err == nil {
		t.Fatalf("strict bad Prepare succeeded")
	}
	if _, ok := s.State("alpha"); ok {
		t.Fatalf("strict bad published alpha")
	}

	// Switch the same desired engine to warn: now it becomes EXCLUDED.
	warnBad := bad
	warnBad.Validate = ValidateModeWarn
	warnBad.Fingerprint = ""
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), warnBad})
	if err != nil {
		t.Fatalf("PlanReconcile warn: %v", err)
	}
	if !slices.Equal(desiredNames(plan.Add), []string{"alpha"}) {
		t.Fatalf("first warn bad plan Add = %v", desiredNames(plan.Add))
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("warn bad Prepare: %v", err)
	}
	s.Commit(prep)
	markerP := pluginByName(t, s, "alpha")
	if !markerP.marker || !s.IsExcluded("alpha") {
		t.Fatalf("alpha marker not excluded")
	}
	badEcho, hadEcho := readEchoNow(echo)
	if hadEcho {
		waitProcessGone(t, badEcho.PID, 5*time.Second)
	}

	// Same fingerprint still classifies as Retry, not Keep/Replace, even under
	// strict validation; strict failure leaves the old marker in place.
	strictSame := warnBad
	strictSame.Validate = ValidateModeStrict
	strictSame.Fingerprint = warnBad.Fingerprint
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), strictSame})
	if err != nil {
		t.Fatalf("PlanReconcile retry strict: %v", err)
	}
	if !slices.Equal(desiredNames(plan.Retry), []string{"alpha"}) ||
		!slices.Equal(plan.Keep, []string{"anchor"}) ||
		len(plan.Replace)+len(plan.Add) != 0 {
		t.Fatalf("excluded retry plan = %+v", plan)
	}
	if _, err := s.Prepare(ctx, plan); err == nil {
		t.Fatalf("strict retry of excluded succeeded")
	}
	if pluginByName(t, s, "alpha") != markerP || !s.IsExcluded("alpha") {
		t.Fatalf("strict retry replaced excluded marker")
	}

	// Same-fingerprint retry can also succeed if the underlying failure clears
	// without changing binary identity (chmod a non-executable copy).
	noexecDir := fakeEngineDir(t, "anchor", "alpha")
	// Reuse existing supervisor? The binary identity changed by chmod only, so
	// build a fresh supervisor on this directory with the same non-exec path.
	alphaPath := filepath.Join(noexecDir, "voicego-engine-alpha")
	// fakeEngineDir hard-links fixtures to the shared built binary, so replace
	// alpha with a private copy before toggling its mode bits.
	raw, err := os.ReadFile(alphaPath)
	if err != nil {
		t.Fatalf("read alpha fixture: %v", err)
	}
	if err := os.Remove(alphaPath); err != nil {
		t.Fatalf("unlink alpha fixture: %v", err)
	}
	if err := os.WriteFile(alphaPath, raw, 0o644); err != nil {
		t.Fatalf("write non-exec alpha fixture: %v", err)
	}
	if err := os.Chmod(alphaPath, 0o644); err != nil {
		t.Fatalf("chmod alpha non-exec: %v", err)
	}
	s2 := anchorSupervisor(t, noexecDir, nil)
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		_ = s2.Shutdown(shutCtx)
	}()
	echo2 := filepath.Join(base, "echo2.json")
	marker2 := filepath.Join(base, "spawn2")
	pending := fakeDesired(t, noexecDir, "alpha", LoadLazy, ValidateModeWarn,
		quickFakeConfig(echo2, marker2, nil))
	plan2, err := s2.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s2), pending})
	if err != nil {
		t.Fatalf("PlanReconcile non-exec: %v", err)
	}
	warnPrep, err := s2.Prepare(ctx, plan2)
	if err != nil {
		t.Fatalf("Prepare non-exec warn: %v", err)
	}
	if !slices.Equal(warnPrep.Excluded(), []string{"alpha"}) {
		t.Fatalf("non-exec Excluded = %v", warnPrep.Excluded())
	}
	s2.Commit(warnPrep)
	if !s2.IsExcluded("alpha") {
		t.Fatalf("non-exec alpha not excluded")
	}
	if err := os.Chmod(alphaPath, 0o755); err != nil {
		t.Fatalf("chmod alpha exec: %v", err)
	}
	// Desired fingerprint is unchanged because mode bits are not part of the
	// fingerprint; planner must still pick Retry for EXCLUDED.
	same := pending
	same.Fingerprint = ""
	plan2, err = s2.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s2), same})
	if err != nil {
		t.Fatalf("PlanReconcile retry after chmod: %v", err)
	}
	if !slices.Equal(desiredNames(plan2.Retry), []string{"alpha"}) {
		t.Fatalf("after chmod plan not Retry: %+v", plan2)
	}
	retryPrep, err := s2.Prepare(ctx, plan2)
	if err != nil {
		t.Fatalf("Prepare retry: %v", err)
	}
	if len(retryPrep.Warnings()) != 0 || len(retryPrep.Excluded()) != 0 {
		t.Fatalf("retry success warnings=%v excluded=%v", retryPrep.Warnings(), retryPrep.Excluded())
	}
	s2.Commit(retryPrep)
	if s2.IsExcluded("alpha") {
		t.Fatalf("alpha still excluded after successful retry")
	}
	snap2 := s2.DirectorySnapshot()
	if st, _ := snap2.State("alpha"); st != StateRegistered {
		t.Fatalf("lazy retry state = %v, want REGISTERED", st)
	}
	if _, ok := snap2.Catalog("alpha"); !ok {
		t.Fatalf("lazy retry not listed")
	}
	if _, err := s2.EnsureReady(ctx, "alpha"); err != nil {
		t.Fatalf("EnsureReady after lazy retry: %v", err)
	}
	if _, err := os.Stat(marker2); err != nil {
		t.Fatalf("lazy retry spawn marker missing: %v", err)
	}

	// Fixing the config changes the fingerprint, but EXCLUDED still routes to
	// Retry; success makes it listed and READY.
	good := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeWarn,
		quickFakeConfig(filepath.Join(base, "good-echo.json"), filepath.Join(base, "good-spawn.json"), nil))
	plan, err = s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), good})
	if err != nil {
		t.Fatalf("PlanReconcile fix: %v", err)
	}
	if !slices.Equal(desiredNames(plan.Retry), []string{"alpha"}) || len(plan.Replace) != 0 {
		t.Fatalf("fixed excluded plan = %+v", plan)
	}
	prep, err = s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare fixed: %v", err)
	}
	s.Commit(prep)
	if s.IsExcluded("alpha") {
		t.Fatalf("alpha still excluded after fixed retry")
	}
	if st := findStatus(t, s, "alpha"); st.State != StateReady.String() || st.PID == 0 {
		t.Fatalf("fixed alpha status = %+v", st)
	}
}

func TestReconcilePlanPrepareValidation(t *testing.T) {
	dir := fakeEngineDir(t, "anchor")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	d := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(filepath.Join(base, "e"), filepath.Join(base, "s"), nil))

	if _, err := s.PlanReconcile([]DesiredEngine{d, d}); err == nil {
		t.Fatalf("duplicate desired accepted")
	}
	bad := d
	bad.Name = "../bad"
	if _, err := s.PlanReconcile([]DesiredEngine{bad}); err == nil {
		t.Fatalf("invalid desired name accepted")
	}
	bad = d
	bad.Validate = ValidateMode("bogus")
	if _, err := s.PlanReconcile([]DesiredEngine{bad}); err == nil {
		t.Fatalf("invalid validate accepted")
	}
	bad = d
	bad.Load = Load(7)
	if _, err := s.PlanReconcile([]DesiredEngine{bad}); err == nil {
		t.Fatalf("invalid load accepted")
	}
	if _, err := s.Prepare(ctxOrBackground(), nil); err == nil {
		t.Fatalf("nil plan accepted")
	}
	if _, err := s.Prepare(ctxOrBackground(), &Plan{}); err != nil {
		t.Fatalf("empty plan rejected: %v", err)
	}
	// Overlap between staged action and remove must be rejected.
	_, err := s.Prepare(ctxOrBackground(), &Plan{
		Add:    []DesiredEngine{d},
		Remove: []string{"alpha"},
	})
	if err == nil {
		t.Fatalf("overlap Add/Remove accepted")
	}
	// Invalid action fields are rejected before staging.
	badAdd := d
	badAdd.Name = "bad/name"
	if _, err := s.Prepare(ctxOrBackground(), &Plan{Add: []DesiredEngine{badAdd}}); err == nil {
		t.Fatalf("invalid Add name accepted")
	}
	// Cancelled context rejects Prepare without staging.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := s.Prepare(cctx, &Plan{Add: []DesiredEngine{d}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Prepare = %v, want context.Canceled", err)
	}
	if dirs := genDirs(t, s); len(dirs) != 0 {
		t.Fatalf("rejected prepare left dirs: %v", dirs)
	}
}

func ctxOrBackground() context.Context { return context.Background() }

func TestReconcileDirectorySnapshotViews(t *testing.T) {
	dir := fakeEngineDir(t, "anchor", "alpha")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	alpha := fakeDesired(t, dir, "alpha", LoadLazy, ValidateModeStrict,
		quickFakeConfig(filepath.Join(base, "e"), filepath.Join(base, "s"), nil))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, _ := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), alpha})
	prep, err := s.Prepare(ctx, plan)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	s.Commit(prep)
	snap := s.DirectorySnapshot()
	if snap != s.DirectorySnapshot() {
		t.Fatalf("DirectorySnapshot not cached between commits")
	}
	if !slices.Equal(snap.Engines(), []string{"alpha", "anchor"}) {
		t.Fatalf("Engines = %v", snap.Engines())
	}
	if _, ok := snap.Catalog("missing"); ok {
		t.Fatalf("unknown Catalog ok")
	}
	if _, ok := snap.State("missing"); ok {
		t.Fatalf("unknown State ok")
	}
	if snap.IsExcluded("missing") {
		t.Fatalf("unknown IsExcluded true")
	}
	if err := snap.KickSpawn("missing"); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("KickSpawn missing = %v", err)
	}
	if snap.ClientAlive("alpha", nil) {
		t.Fatalf("ClientAlive nil true")
	}
	// KickSpawn triggers a lazy spawn asynchronously.
	if err := snap.KickSpawn("alpha"); err != nil {
		t.Fatalf("KickSpawn alpha: %v", err)
	}
	waitCond(t, "lazy KickSpawn ready", 10*time.Second, func() bool {
		st, _ := snap.State("alpha")
		return st == StateReady
	})
	client, err := s.EnsureReady(ctx, "alpha")
	if err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}
	if !snap.ClientAlive("alpha", client) {
		t.Fatalf("ClientAlive false for live client")
	}
	statuses := snap.EngineStatuses()
	if len(statuses) != 2 || statuses[0].Name != "alpha" || statuses[1].Name != "anchor" {
		t.Fatalf("statuses = %+v", statuses)
	}
	if statuses[0].LogicalConfigPath != alpha.ConfigPath || statuses[0].StagedConfigPath == "" {
		t.Fatalf("status paths = %+v", statuses[0])
	}
}

func TestReconcilePrepareRaceConcurrentStaging(t *testing.T) {
	// Prepare executes actions concurrently; two independent eager adds must
	// both become READY in one pass, and a strict failure cancels the pass.
	dir := fakeEngineDir(t, "anchor", "alpha", "beta")
	s := anchorSupervisor(t, dir, nil)
	base := t.TempDir()
	alpha := fakeDesired(t, dir, "alpha", LoadEager, ValidateModeStrict,
		quickFakeConfig(filepath.Join(base, "a-echo"), filepath.Join(base, "a-spawn"), nil))
	beta := fakeDesired(t, dir, "beta", LoadEager, ValidateModeStrict,
		quickFakeConfig(filepath.Join(base, "b-echo"), filepath.Join(base, "b-spawn"), nil))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	plan, err := s.PlanReconcile([]DesiredEngine{anchorDesiredFor(t, s), alpha, beta})
	if err != nil {
		t.Fatalf("PlanReconcile: %v", err)
	}
	var wg sync.WaitGroup
	preps := make([]*Prepared, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			preps[i], errs[i] = s.Prepare(ctx, plan)
		}(i)
	}
	wg.Wait()
	// At least one Prepare succeeds; concurrent duplicate staging of the same
	// plan is caller misuse, but must not corrupt/deadlock and failed survivors
	// must be cleaned. Accept one success and, if both succeeded, commit only
	// one and retire/clean the other's staged generations safely.
	var chosen *Prepared
	for i := 0; i < 2; i++ {
		if errs[i] == nil {
			if chosen == nil {
				chosen = preps[i]
			} else {
				// Clean orphan prepared gens without publishing.
				for _, p := range preps[i].staged {
					if p != nil && !p.marker {
						s.discardGeneration(p)
					}
				}
			}
		}
	}
	if chosen == nil {
		t.Fatalf("both concurrent Prepare calls failed: %v", errs)
	}
	s.Commit(chosen)
	if !slices.Equal(s.DirectorySnapshot().Engines(), []string{"alpha", "anchor", "beta"}) {
		t.Fatalf("Engines = %v", s.DirectorySnapshot().Engines())
	}
}
