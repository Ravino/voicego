package ctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"voicego/internal/config"
	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/ssipclient"
	"voicego/internal/tomlspan"
)

// target is the resolved root config path and its provenance (report §2.3).
type target struct {
	Path        string
	Source      string // explicit, runtime, user, system
	Paths       configedit.Paths
	RuntimePath string
}

// resolveTarget implements report §2.3 target root config resolution and the
// euid 0 policy.
func (r *runner) resolveTarget() (target, error) {
	paths, err := configedit.ResolvePathsFromEnv(r.opts.Getenv)
	if err != nil {
		return target{}, err
	}
	explicit := strings.TrimSpace(r.opts.Global.ConfigPath)
	if explicit == "" {
		explicit = strings.TrimSpace(r.opts.Getenv("VOICEGO_CONFIG"))
	}
	if r.opts.EUID == 0 && explicit == "" {
		return target{}, &configedit.Error{Code: configedit.ExitUsage, Op: "euid", Msg: "refusing to run as root without an explicit --config path"}
	}

	t := target{Paths: paths, RuntimePath: paths.RuntimeFile()}
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return target{}, &configedit.Error{Code: configedit.ExitOperational, Op: "config", Msg: "resolve config path", Err: err}
		}
		abs = filepath.Clean(abs)
		if !readableRegular(abs) {
			return target{}, &configedit.Error{Code: configedit.ExitUsage, Op: "config", Msg: fmt.Sprintf("config file %s does not exist or is not readable", abs)}
		}
		t.Path = abs
		t.Source = "explicit"
		return t, nil
	}

	// Else inspect runtime.json (file-level verification only; process
	// identity is checked separately for status/reload).
	state := ctlrt.ReadState(t.RuntimePath, r.opts.EUID, r.opts.ProcRoot)
	if state.Present && state.Runtime != nil {
		if p := strings.TrimSpace(state.Runtime.ConfigPath); p != "" && readableRegular(p) {
			abs, aerr := filepath.Abs(p)
			if aerr == nil {
				t.Path = filepath.Clean(abs)
				t.Source = "runtime"
				return t, nil
			}
		}
	}

	if user := paths.RootConfig(); readableRegular(user) {
		t.Path = filepath.Clean(user)
		t.Source = "user"
		return t, nil
	}
	if sys := paths.SystemRootConfig(); readableRegular(sys) {
		t.Path = filepath.Clean(sys)
		t.Source = "system"
		return t, nil
	}
	return target{}, &configedit.Error{
		Code: configedit.ExitUsage,
		Op:   "config",
		Msg: fmt.Sprintf("no config found; create %s (e.g. copy configs/voicego.toml.example) or pass --config PATH",
			paths.RootConfig()),
	}
}

func readableRegular(path string) bool {
	if path == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode().IsRegular()
}

func (r *runner) newService(t target) (*configedit.Service, error) {
	svc, err := configedit.NewService(t.Path, t.Paths)
	if err != nil {
		return nil, err
	}
	svc.Now = r.opts.Now
	if r.opts.EUID >= 0 {
		svc.ActorUID = r.opts.EUID
	}
	return svc, nil
}

func (r *runner) runtimeState(t target) ctlrt.State {
	return ctlrt.ReadState(t.RuntimePath, r.opts.EUID, r.opts.ProcRoot)
}

// view is one read view over the target config, optionally with a console
// draft overlay.
type view struct {
	r       *runner
	t       target
	svc     *configedit.Service
	draft   *configedit.Draft
	overlay map[string][]byte
}

func (r *runner) newView(t target, draft *configedit.Draft) (*view, error) {
	svc, err := r.newService(t)
	if err != nil {
		return nil, err
	}
	v := &view{r: r, t: t, svc: svc, draft: draft}
	if draft != nil {
		v.overlay = draft.Overlay()
	}
	return v, nil
}

func (v *view) load(ctx context.Context) (*config.Loaded, error) {
	if v.draft != nil {
		return v.svc.LoadWithOverlay(ctx, v.draft.Overlay())
	}
	return v.svc.Load(ctx)
}

// readFile returns candidate draft bytes when present, else disk bytes.
// exists=false means neither. fromDraft reports a pending draft candidate.
func (v *view) readFile(path string) (data []byte, fromDraft, exists bool, err error) {
	if v.draft != nil {
		data, fromDraft, exists, err = v.draft.Read(path)
		if err != nil || exists {
			return data, fromDraft, exists, err
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, false, false, err
	}
	data, err = os.ReadFile(filepath.Clean(abs))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	return data, false, true, nil
}

// decodedMap returns the decoded TOML map for path (empty map when absent).
func (v *view) decodedMap(path string) (map[string]any, bool, error) {
	data, _, exists, err := v.readFile(path)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return map[string]any{}, false, nil
	}
	m, err := tomlspan.DecodeMap(data)
	if err != nil {
		return nil, exists, err
	}
	return m, exists, nil
}

// liveSocket resolves the live SSIP UNIX socket path per report §6.1. It
// prefers runtime.json's bound socket when runtime belongs to the target
// config, cross-checked against effective [transports.unix].path.
func (v *view) liveSocket(loaded *config.Loaded, state ctlrt.State) (string, string) {
	var cfgSocket string
	if loaded != nil {
		unix := loaded.Root.Transports.Unix
		if unix.Enabled && strings.TrimSpace(unix.Path) != "" {
			cfgSocket = filepath.Clean(unix.Path)
		}
	}
	var rtSocket string
	runtimeBelongs := state.Present && state.Runtime != nil && ctlrt.SameConfigPath(state.Runtime.ConfigPath, v.t.Path)
	if runtimeBelongs {
		if s := strings.TrimSpace(state.Runtime.Transport.UnixSocket); s != "" {
			rtSocket = filepath.Clean(s)
		}
	}
	if rtSocket != "" {
		return rtSocket, ""
	}
	if cfgSocket != "" {
		return cfgSocket, ""
	}
	if loaded != nil && !loaded.Root.Transports.Unix.Enabled {
		return "", "unix transport is disabled in the effective config"
	}
	return "", "unix transport is not configured"
}

// liveSnapshot queries the read-only SSIP client. A nil snapshot with a
// reason string means live view is unavailable (not an error).
func (v *view) liveSnapshot(ctx context.Context, loaded *config.Loaded, state ctlrt.State, opts ssipclient.Options) (*ssipclient.Snapshot, string) {
	socket, reason := v.liveSocket(loaded, state)
	if socket == "" {
		return nil, reason
	}
	client := ssipclient.New(socket)
	snap, err := client.Snapshot(ctx, opts)
	if err != nil {
		return nil, fmt.Sprintf("live SSIP unavailable at %s: %v", socket, err)
	}
	return snap, ""
}

// liveSnapshotStrict queries live SSIP and maps unavailability/timeouts to
// exit 4.
func (v *view) liveSnapshotStrict(ctx context.Context, loaded *config.Loaded, state ctlrt.State, opts ssipclient.Options) (*ssipclient.Snapshot, error) {
	snap, reason := v.liveSnapshot(ctx, loaded, state, opts)
	if snap == nil {
		return nil, runtimef("%s", reason)
	}
	return snap, nil
}
