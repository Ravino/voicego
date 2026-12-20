// Package factory constructs the in-process audio sinks behind the
// pkg/api/sink.Plugin contract (SPEC_V2 §2.1, ARCHITECTURE_V2 "Sink interface").
//
// Sinks stay IN-PROCESS in v2 (real-time timing; no subprocess jitter) — this
// factory is the in-process analogue of the engine-plugin supervisor: given a
// sink NAME it returns a fresh, unopened pkg/api/sink.Plugin. The dispatcher /
// main obtain their sink here rather than via gRPC.
//
// Build-tag gating is PRESERVED exactly as in Phase 2: each plugin package
// (plugins/output/{alsa,jack2,null,pipewire}) selects its real-CGO vs
// pure-Go-stub backend at compile time via its OWN build tags
// (alsa_real / jack_real / pipewire_real). The
// factory is tag-agnostic — it always references the same constructor; which
// backend that constructor opens is decided inside the plugin package. So a
// default build links the stubs and a `-tags alsa_real,jack_real` build links
// the CGO backends, with no change to this file.
//
// Why a factory and not the compile-time sink.Register registry: the v2
// pkg/api/sink.Plugin is a STATEFUL, single-use handle (Open → Write* → Close),
// unlike the old internal/sink.Plugin which was a stateless Open factory. Each
// output module needs its own freshly-constructed Plugin, so the factory hands
// back a new instance per call rather than a shared registered singleton.
package factory

import (
	"fmt"
	"log/slog"
	"sort"

	apisink "voicego/pkg/api/sink"
	"voicego/plugins/output/alsa"
	"voicego/plugins/output/jack2"
	"voicego/plugins/output/null"
	"voicego/plugins/output/pipewire"
)

// New returns a fresh, unopened pkg/api/sink.Plugin for the named sink
// ("alsa", "jack2", "null", "pipewire"). logger is injected into the sink for
// its open-time / drain diagnostics; a nil logger falls back to slog.Default
// inside the plugin. An unknown name returns an error listing the known names.
func New(name string, logger *slog.Logger) (apisink.Plugin, error) {
	switch name {
	case "alsa":
		return alsa.NewAPIPlugin(logger), nil
	case "jack2":
		return jack2.NewAPIPlugin(logger), nil
	case "null":
		return null.NewAPIPlugin(), nil
	case "pipewire":
		return pipewire.NewAPIPlugin(logger), nil
	default:
		return nil, fmt.Errorf("sink/factory: unknown sink %q (known: %v)", name, Names())
	}
}

// Names returns the sink names the factory can construct, sorted for stable
// logs and error messages.
func Names() []string {
	out := []string{"alsa", "jack2", "null", "pipewire"}
	sort.Strings(out)
	return out
}
