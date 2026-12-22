package enginehost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"voicego/internal/testutil/fakeengine"
)

var (
	fakeEngineOnce sync.Once
	fakeEngineBin  string
	fakeEngineErr  error
)

// buildFakeEngine builds the committed fake engine plugin once per test binary.
// The package cannot import voicego/internal/testutil directly (it imports
// enginehost), so this mirrors buildStub using internal/testutil/fakeengine's
// command only.
func buildFakeEngine(t testing.TB) string {
	t.Helper()
	fakeEngineOnce.Do(func() {
		dir, err := newTestBuildDir("voicego-fake-bin-")
		if err != nil {
			fakeEngineErr = err
			return
		}
		out := filepath.Join(dir, "voicego-engine-fake")
		cmd := exec.Command("go", "build", "-o", out, "./internal/testutil/fakeengine/cmd/voicego-engine-fake")
		cmd.Dir = moduleRoot(t)
		if b, berr := cmd.CombinedOutput(); berr != nil {
			fakeEngineErr = &buildError{out: string(b), err: berr}
			return
		}
		if err := os.Chmod(out, 0o755); err != nil {
			fakeEngineErr = err
			return
		}
		fakeEngineBin = out
	})
	if fakeEngineErr != nil {
		t.Fatalf("building fake engine: %v", fakeEngineErr)
	}
	return fakeEngineBin
}

// fakeEngineDir lays the fake engine binary into a fresh plugin search dir
// under each requested engine name.
func fakeEngineDir(t *testing.T, names ...string) string {
	t.Helper()
	src := buildFakeEngine(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod plugin dir: %v", err)
	}
	for _, n := range names {
		linkOrCopy(t, src, filepath.Join(dir, "voicego-engine-"+n))
	}
	return dir
}

func newReconcileSupervisor(t *testing.T, dir string, specs []EngineSpec, mutate func(*Config)) *Supervisor {
	t.Helper()
	s := newSupervisionSupervisor(t, dir, "", specs, func(c *Config) {
		c.HandshakeTimeout = 2 * time.Second
		if mutate != nil {
			mutate(c)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	return s
}

// anchorSupervisor boots one lazy unconfigured anchor engine (kept in most
// reconcile plans so Boot's zero-engine rule is satisfied and removals can be
// tested against added engines).
func anchorSupervisor(t *testing.T, dir string, mutate func(*Config)) *Supervisor {
	t.Helper()
	return newReconcileSupervisor(t, dir, []EngineSpec{{Name: "anchor", Load: LoadLazy}}, mutate)
}

// anchorDesired matches the fingerprint New computed for the lazy anchor spec
// (no config bytes, empty logical config path, default warn validation).
func anchorDesired(dir string) DesiredEngine {
	p := filepath.Join(dir, "voicego-engine-anchor")
	return DesiredEngine{
		Name:   "anchor",
		Load:   LoadLazy,
		Binary: Discovered{Name: "anchor", Path: p, ResolvedPath: p, Dir: dir},
	}
}

// anchorDesiredFor reads the discovered identity the supervisor actually
// pinned, avoiding any symlink/resolve mismatch in anchorDesired fixtures.
func anchorDesiredFor(t *testing.T, s *Supervisor) DesiredEngine {
	t.Helper()
	s.mu.RLock()
	p := s.plugins["anchor"]
	var disc Discovered
	if p != nil {
		disc = p.disc
	}
	s.mu.RUnlock()
	if p == nil {
		t.Fatalf("anchor engine missing")
	}
	return DesiredEngine{Name: "anchor", Load: LoadLazy, Binary: disc}
}

func mustTOML(t *testing.T, cfg fakeengine.Config) string {
	t.Helper()
	b, err := cfg.TOML()
	if err != nil {
		t.Fatalf("encode fake config: %v", err)
	}
	return b
}

func fakeDesired(t *testing.T, dir, name string, load LoadMode, validate ValidateMode, cfg fakeengine.Config) DesiredEngine {
	t.Helper()
	body := []byte(mustTOML(t, cfg))
	p := filepath.Join(dir, "voicego-engine-"+name)
	d := DesiredEngine{
		Name:         name,
		Load:         load,
		Validate:     validate,
		ConfigPath:   "/configured/voicego/engines/" + name + ".toml",
		ConfigBytes:  body,
		OutputModule: "null",
		Binary:       Discovered{Name: name, Path: p, ResolvedPath: p, Dir: dir},
	}
	d.Fingerprint = ComputeEngineFingerprint(d)
	return d
}

func quickFakeConfig(echoPath, spawnMarker string, mutate func(*fakeengine.Config)) fakeengine.Config {
	cfg := fakeengine.Config{
		EchoPath:        echoPath,
		SpawnMarker:     spawnMarker,
		MinDuration:     "2ms",
		DurationPerChar: "0s",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return cfg
}

func desiredNames(list []DesiredEngine) []string {
	out := make([]string, 0, len(list))
	for _, d := range list {
		out = append(out, d.Name)
	}
	return out
}

func waitCond(t *testing.T, desc string, within time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: condition not met within %s", desc, within)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readEchoNow(path string) (fakeengine.EchoReport, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fakeengine.EchoReport{}, false
	}
	var rep fakeengine.EchoReport
	if err := json.Unmarshal(data, &rep); err != nil {
		return fakeengine.EchoReport{}, false
	}
	return rep, true
}

func waitEcho(t *testing.T, path string) fakeengine.EchoReport {
	t.Helper()
	var rep fakeengine.EchoReport
	waitCond(t, "fake echo report "+path, 10*time.Second, func() bool {
		r, ok := readEchoNow(path)
		if !ok {
			return false
		}
		rep = r
		return true
	})
	return rep
}

func waitSpawnMarkerPID(t *testing.T, path string) int {
	t.Helper()
	var pid int
	waitCond(t, "fake spawn marker "+path, 10*time.Second, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		var p int
		if _, err := fmtSscanf(strings.TrimSpace(string(data)), &p); err != nil {
			return false
		}
		pid = p
		return true
	})
	return pid
}

func fmtSscanf(s string, out *int) (int, error) {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("non-digit in pid")
		}
		n = n*10 + int(s[i]-'0')
	}
	if len(s) == 0 {
		return 0, errors.New("empty pid")
	}
	*out = n
	return 1, nil
}

func processGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	err := syscall.Kill(pid, 0)
	return errors.Is(err, syscall.ESRCH)
}

func waitProcessGone(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	waitCond(t, "engine process gone", within, func() bool { return processGone(pid) })
}

func findStatus(t *testing.T, s *Supervisor, name string) EngineStatus {
	t.Helper()
	for _, st := range s.EngineStatuses() {
		if st.Name == name {
			return st
		}
	}
	t.Fatalf("engine status %q not found in %v", name, s.AllEngines())
	return EngineStatus{}
}

func findStatusInSnapshot(t *testing.T, snap *DirectorySnapshot, name string) EngineStatus {
	t.Helper()
	for _, st := range snap.EngineStatuses() {
		if st.Name == name {
			return st
		}
	}
	t.Fatalf("engine status %q not found in snapshot %v", name, snap.AllEngines())
	return EngineStatus{}
}

func pluginByName(t *testing.T, s *Supervisor, name string) *enginePlugin {
	t.Helper()
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := s.plugins[name]
	if p == nil {
		t.Fatalf("engine %q not in current map", name)
	}
	return p
}

func genDirs(t *testing.T, s *Supervisor) []string {
	t.Helper()
	entries, err := os.ReadDir(s.runtimePluginDir)
	if err != nil {
		t.Fatalf("read runtime dir %s: %v", s.runtimePluginDir, err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "g-") {
			out = append(out, filepath.Join(s.runtimePluginDir, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

func ownedSocketDirs(p *enginePlugin) []string {
	if p == nil || p.ownSocketDirs == nil {
		return nil
	}
	p.ownSocketDirs.mu.Lock()
	defer p.ownSocketDirs.mu.Unlock()
	out := make([]string, 0, len(p.ownSocketDirs.dirs))
	for d := range p.ownSocketDirs.dirs {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func isUnder(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// assertStagedConfig verifies that echo proves VOICEGO_PLUGIN_CONFIG pointed at
// the staged 0600 config inside a private 0700 per-generation directory holding
// exactly wantBytes, and that the logical configured path was retained.
func assertStagedConfig(t *testing.T, s *Supervisor, echo fakeengine.EchoReport, wantBytes []byte, logical string) string {
	t.Helper()
	if !echo.ConfigPresent {
		t.Fatalf("fake engine reported no config; staged config missing")
	}
	if echo.ConfigEnv == "" {
		t.Fatalf("VOICEGO_PLUGIN_CONFIG empty in plugin env")
	}
	if echo.ConfigEnv != echo.ConfigPath {
		t.Fatalf("VOICEGO_PLUGIN_CONFIG=%q, plugin read %q", echo.ConfigEnv, echo.ConfigPath)
	}
	if echo.ConfigPath == logical {
		t.Fatalf("plugin read logical configured path %q instead of staged copy", logical)
	}
	if !isUnder(echo.ConfigPath, s.runtimePluginDir) {
		t.Fatalf("staged config %q is not under runtime plugin dir %q", echo.ConfigPath, s.runtimePluginDir)
	}
	genDir := filepath.Dir(echo.ConfigPath)
	if !strings.HasPrefix(filepath.Base(genDir), "g-") {
		t.Fatalf("staged config parent %q is not a per-generation g-* dir", genDir)
	}
	gi, err := os.Lstat(genDir)
	if err != nil {
		t.Fatalf("lstat gen dir %s: %v", genDir, err)
	}
	if !gi.IsDir() || gi.Mode().Perm() != 0o700 {
		t.Fatalf("gen dir %s mode = %v, want dir 0700", genDir, gi.Mode())
	}
	fi, err := os.Lstat(echo.ConfigPath)
	if err != nil {
		t.Fatalf("lstat staged config %s: %v", echo.ConfigPath, err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("staged config %s mode = %v, want regular 0600", echo.ConfigPath, fi.Mode())
	}
	data, err := os.ReadFile(echo.ConfigPath)
	if err != nil {
		t.Fatalf("read staged config %s: %v", echo.ConfigPath, err)
	}
	if string(data) != string(wantBytes) {
		t.Fatalf("staged config bytes mismatch:\n got %q\nwant %q", data, wantBytes)
	}
	if echo.ConfigSize != len(wantBytes) {
		t.Fatalf("echo ConfigSize = %d, want %d", echo.ConfigSize, len(wantBytes))
	}
	if echo.ConfigSHA256 != sha256Hex(wantBytes) {
		t.Fatalf("echo ConfigSHA256 = %s, want %s", echo.ConfigSHA256, sha256Hex(wantBytes))
	}
	return genDir
}

func waitSnapshotNameAbsent(t *testing.T, snap *DirectorySnapshot, name string) {
	t.Helper()
	waitCond(t, "snapshot dropped "+name, 10*time.Second, func() bool {
		_, ok := snap.Catalog(name)
		return !ok
	})
}

func waitGenerationReleased(t *testing.T, s *Supervisor, p *enginePlugin, within time.Duration) {
	t.Helper()
	waitCond(t, "generation retired and released", within, func() bool {
		s.mu.RLock()
		_, inRetired := s.retired[p]
		_, inGens := s.generations[p]
		s.mu.RUnlock()
		return !inRetired && !inGens
	})
}

func snapshotRetiredCount(s *Supervisor) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.retired)
}

func snapshotGenerationCount(s *Supervisor) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.generations)
}
