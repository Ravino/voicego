package pluginmgr

import (
	"archive/tar"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrivateStagingDirSelectionAndCleanup(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	tmpDir := filepath.Join(root, "tmpdir")
	badTmp := filepath.Join(root, "tmp-is-a-file")
	if err := os.WriteFile(badTmp, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	t.Run("default uses xdg cache staging dir", func(t *testing.T) {
		dir, err := newPrivateStagingDir(env(map[string]string{}), filepath.Join(cacheDir, "voicego", "tmp"), "vg-stage-")
		requireNoError(t, err, "create default staging dir")
		defer os.RemoveAll(dir)
		if !strings.HasPrefix(dir, filepath.Join(cacheDir, "voicego", "tmp")+string(os.PathSeparator)) {
			t.Fatalf("staging dir %q not under XDG cache staging dir", dir)
		}
		fi, err := os.Stat(dir)
		requireNoError(t, err, "stat staging dir")
		if fi.Mode().Perm() != 0o700 {
			t.Fatalf("staging mode = %o, want 0700", fi.Mode().Perm())
		}
	})

	t.Run("explicit TMPDIR is honored", func(t *testing.T) {
		dir, err := newPrivateStagingDir(env(map[string]string{"TMPDIR": tmpDir}), filepath.Join(cacheDir, "voicego", "tmp"), "vg-stage-")
		requireNoError(t, err, "create TMPDIR staging dir")
		defer os.RemoveAll(dir)
		if !strings.HasPrefix(dir, tmpDir+string(os.PathSeparator)) {
			t.Fatalf("staging dir %q not under TMPDIR %q", dir, tmpDir)
		}
	})

	t.Run("unusable TMPDIR falls back to xdg cache", func(t *testing.T) {
		dir, err := newPrivateStagingDir(env(map[string]string{"TMPDIR": badTmp}), filepath.Join(cacheDir, "voicego", "tmp"), "vg-stage-")
		requireNoError(t, err, "create fallback staging dir")
		defer os.RemoveAll(dir)
		if !strings.HasPrefix(dir, filepath.Join(cacheDir, "voicego", "tmp")+string(os.PathSeparator)) {
			t.Fatalf("fallback staging dir %q not under XDG cache staging dir", dir)
		}
		if data, err := os.ReadFile(badTmp); err != nil || string(data) != "not a directory" {
			t.Fatalf("unusable TMPDIR file was modified: %q %v", data, err)
		}
	})

	t.Run("relative TMPDIR is ignored", func(t *testing.T) {
		dir, err := newPrivateStagingDir(env(map[string]string{"TMPDIR": "relative/tmp"}), filepath.Join(cacheDir, "voicego", "tmp"), "vg-stage-")
		requireNoError(t, err, "create staging dir with relative TMPDIR")
		defer os.RemoveAll(dir)
		if !strings.HasPrefix(dir, filepath.Join(cacheDir, "voicego", "tmp")+string(os.PathSeparator)) {
			t.Fatalf("staging dir %q not under XDG cache staging dir", dir)
		}
	})
}

func TestFreshInstallAssetStagingIndependentOfBrokenTMPDIR(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	badTmp := filepath.Join(e.parent, "broken-tmp")
	requireNoError(t, os.WriteFile(badTmp, []byte("not a directory"), 0o600), "write broken TMPDIR file")
	getenv := func(k string) string {
		if k == "TMPDIR" {
			return badTmp
		}
		return os.Getenv(k)
	}
	tr := &phase2CountingTransport{}
	mgr := w.manager(func(o *Options) {
		o.Getenv = getenv
		o.HTTPClient = &http.Client{Transport: tr}
	})
	ctx := t.Context()
	manifest := phase2GenericManifest()
	template := []byte("voice = \"en\"\n")
	stage, err := prepareFreshInstallAssets(ctx, mgr, "custom", manifest, "1.0.0", template, template, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
	})
	requireNoError(t, err, "stage selected asset with broken TMPDIR")
	stagedRoot := stage.Providers["voices"].Root
	stagingDir := e.paths.StagingDir()
	if !strings.HasPrefix(stagedRoot, stagingDir+string(os.PathSeparator)) {
		t.Fatalf("staged root %q not under voicego XDG staging dir %q", stagedRoot, stagingDir)
	}
	if !pathExists(filepath.Join(stagedRoot, "voice-small", "model.bin")) {
		t.Fatalf("staged asset tree missing under %s", stagedRoot)
	}
	stage.Cleanup()
	if entries, rerr := os.ReadDir(stagingDir); rerr == nil && len(entries) != 0 {
		t.Fatalf("staging cleanup left entries in %s: %v", stagingDir, entries)
	}

	res, err := mgr.Install(ctx, InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
	})
	requireNoError(t, err, "fresh install with broken TMPDIR")
	if !res.Changed || len(res.Assets) != 1 || !res.Assets[0].Installed {
		t.Fatalf("fresh install result = %+v", res)
	}
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small", "model.bin")
	if data, err := os.ReadFile(assetPath); err != nil || string(data) != "model-1.0.0" {
		t.Fatalf("installed asset = %q, %v", data, err)
	}
	if entries, rerr := os.ReadDir(stagingDir); rerr == nil && len(entries) != 0 {
		t.Fatalf("fresh install left staging entries in %s: %v", stagingDir, entries)
	}
	if data, err := os.ReadFile(badTmp); err != nil || string(data) != "not a directory" {
		t.Fatalf("broken TMPDIR file was modified: %q %v", data, err)
	}
}

func TestFreshInstallStagingCleanupOnFailure(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	getenv := func(k string) string {
		if k == "TMPDIR" {
			return ""
		}
		return os.Getenv(k)
	}
	mgr := w.manager(func(o *Options) {
		o.Getenv = getenv
		o.NoCheck = false
		o.ConformanceTimeout = 5 * time.Second
	})
	_, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
	})
	assertExitCode(t, err, 4)
	if entries, rerr := os.ReadDir(e.paths.StagingDir()); rerr == nil && len(entries) != 0 {
		t.Fatalf("failed install left staging entries in %s: %v", e.paths.StagingDir(), entries)
	}
	if pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")) {
		t.Fatal("failed install left final asset tree")
	}
}

func TestExtractAssetArchiveDefaultStagingLocation(t *testing.T) {
	e := newTestEnv(t)
	archive := writeRawTarGz(t, []rawTarEntry{{hdr: tar.Header{Name: "file.bin"}, data: []byte("x")}})

	t.Run("xdg cache when TMPDIR unset", func(t *testing.T) {
		t.Setenv("TMPDIR", "")
		ext, err := ExtractAssetArchive(archive, AssetFormatTarGz, "")
		requireNoError(t, err, "extract with empty stageParent")
		defer os.RemoveAll(ext.Dir)
		wantPrefix := e.paths.StagingDir() + string(os.PathSeparator)
		if !strings.HasPrefix(ext.Dir, wantPrefix) {
			t.Fatalf("extracted dir %q not under %q", ext.Dir, wantPrefix)
		}
	})

	t.Run("honors explicit TMPDIR", func(t *testing.T) {
		tmp := filepath.Join(e.parent, "explicit-tmp")
		requireNoError(t, os.MkdirAll(tmp, 0o700), "mkdir explicit TMPDIR")
		t.Setenv("TMPDIR", tmp)
		ext, err := ExtractAssetArchive(archive, AssetFormatTarGz, "")
		requireNoError(t, err, "extract with explicit TMPDIR")
		defer os.RemoveAll(ext.Dir)
		if !strings.HasPrefix(ext.Dir, tmp+string(os.PathSeparator)) {
			t.Fatalf("extracted dir %q not under TMPDIR %q", ext.Dir, tmp)
		}
	})
}
