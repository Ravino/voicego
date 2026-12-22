package pluginmgr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
)

// ReloadReasons describes the installed changes that may affect a running
// daemon.
type ReloadReasons struct {
	DropInPaths    []string `json:"dropin_paths,omitempty"`
	SymlinkChanged bool     `json:"symlink_changed,omitempty"`
	ConfigPaths    []string `json:"config_paths,omitempty"`
	RootEntry      bool     `json:"root_entry,omitempty"`
}

// ReloadOutcome reports what plugin auto-reload did.
type ReloadOutcome struct {
	Attempted bool                `json:"attempted"`
	Skipped   bool                `json:"skipped,omitempty"`
	Reason    string              `json:"reason,omitempty"`
	Relevant  bool                `json:"relevant,omitempty"`
	Result    *ctlrt.ReloadResult `json:"result,omitempty"`
	Error     string              `json:"error,omitempty"`
	ExitCode  int                 `json:"exit_code"`
}

func (o *ReloadOutcome) rejected() bool {
	return o != nil && o.Result != nil && o.Result.ExitCode() != configedit.ExitOK
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return ctlrt.SameConfigPath(a, b)
}

func containsPath(list []string, target string) bool {
	for _, p := range list {
		if samePath(p, target) {
			return true
		}
	}
	return false
}

func reasonAffectsRuntime(opts ReloadReasons, rt *ctlrt.RuntimeFile, pluginsRoot string) (bool, string) {
	if rt == nil {
		return false, "daemon runtime state unavailable"
	}
	for _, p := range opts.DropInPaths {
		if p == "" {
			continue
		}
		if containsPath(rt.LoadedDropinDirs, filepath.Dir(p)) {
			return true, "loaded drop-in directory changed"
		}
	}
	if opts.SymlinkChanged {
		if containsPath(rt.SearchDirs, pluginsRoot) {
			return true, "plugin search directory changed"
		}
	}
	if len(opts.ConfigPaths) > 0 {
		// Engine config files participate in the daemon config digest; a
		// verified daemon on the same root config may read them.
		for _, p := range opts.ConfigPaths {
			if p != "" {
				return true, "engine config changed"
			}
		}
	}
	if opts.RootEntry {
		if containsPath(rt.SearchDirs, pluginsRoot) {
			return true, "plugin search directory changed"
		}
	}
	return false, "running daemon is not affected by this change"
}

// AutoReload notifies a verified running daemon after a successful plugin
// transaction. Daemon absence or an unaffected daemon is a clean skip; it
// never fails the already-committed config change. ExitCode carries the
// reload result code (0, 3 rejected, 4 timeout/unreachable).
func (m *Manager) AutoReload(ctx context.Context, reasons ReloadReasons) *ReloadOutcome {
	if ctx == nil {
		ctx = context.Background()
	}
	out := &ReloadOutcome{}
	if m.EUID == 0 && !m.SetEUID {
		// Plugins are user-scoped; root handling is enforced by the CLI. Do
		// not attempt to signal as root either.
		out.Skipped = true
		out.Reason = "plugin manager is not available for root"
		return out
	}
	procRoot := m.ProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	state := ctlrt.ReadState(m.RuntimePath, m.EUID, procRoot)
	if !state.Present || state.Runtime == nil {
		out.Skipped = true
		out.Reason = "daemon is not running"
		return out
	}
	if !state.Verified {
		out.Skipped = true
		if state.Stale {
			out.Reason = "daemon is not running (stale runtime state)"
		} else {
			out.Reason = "daemon is not running (" + state.Reason() + ")"
		}
		return out
	}
	rt := state.Runtime
	if !ctlrt.SameConfigPath(m.Root, rt.ConfigPath) {
		out.Skipped = true
		out.Reason = "running daemon uses config " + rt.ConfigPath + ", not " + m.Root
		return out
	}
	relevant, why := reasonAffectsRuntime(reasons, rt, m.pluginsRoot())
	out.Relevant = relevant
	if !relevant {
		out.Skipped = true
		out.Reason = why
		return out
	}
	out.Attempted = true
	res, err := ctlrt.Reload(ctx, ctlrt.ReloadOptions{
		RuntimePath:      m.RuntimePath,
		TargetConfigPath: m.Root,
		EUID:             m.EUID,
		ProcRoot:         procRoot,
		Signaler:         m.Signaler,
		SelfPID:          m.SelfPID,
		Wait:             m.Wait,
		NoWait:           m.NoWait,
	})
	if err != nil {
		out.Error = err.Error()
		if errors.Is(err, context.Canceled) {
			out.ExitCode = configedit.ExitOperational
		} else {
			code := ctlrt.ExitCode(err)
			if code == 0 {
				code = configedit.ExitRuntime
			}
			out.ExitCode = code
		}
		return out
	}
	out.Result = res
	out.ExitCode = res.ExitCode()
	if out.ExitCode == configedit.ExitOK {
		switch res.Outcome {
		case "requested":
			out.Reason = "reload requested (--no-wait)"
		case "accepted":
			out.Reason = "daemon reloaded"
		case "accepted_with_warnings":
			out.Reason = "daemon reloaded with warnings"
		default:
			out.Reason = "reload outcome: " + res.Outcome
		}
	} else {
		out.Reason = "reload rejected: " + res.Outcome
	}
	return out
}

// cleanupStagingTmp removes an empty staging root entry; helper for tests.
func stagingDirName(path string) string {
	return strings.TrimSpace(filepath.Base(path))
}

var _ = os.Geteuid
