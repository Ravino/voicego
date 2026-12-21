package main

import (
	"log/slog"
	"sync"

	"voicego/internal/dispatch"
)

// foreignWedgeOnce limits the "foreign client" warning to one line per process
// rather than once per dropped wedge signal.
var foreignWedgeOnce sync.Once

// RestartOnWedgeClient implements dispatch.WedgeRestarter (ADR-0014, M4/S1):
// it unwraps the SynthClient returned by EnsureReady and forwards a
// client-fenced wedge signal to the supervisor, which restarts the engine only
// if client is still the current live generation's client. A foreign client
// (not produced by this adapter) is ignored — never falling back to the
// unbound legacy RestartOnWedge, which could kill a fresh generation.
func (a routerAdapter) RestartOnWedgeClient(engine string, client dispatch.SynthClient) {
	ca, ok := client.(clientAdapter)
	if !ok || ca.c == nil {
		foreignWedgeOnce.Do(func() {
			if a.log != nil {
				a.log.Warn("voicegod: restart-on-wedge ignored (foreign synth client)",
					slog.String("engine", engine),
					slog.String("cause", "wedge"))
			}
		})
		return
	}
	if err := a.sup.RestartOnWedgeClient(engine, ca.c); err != nil && a.log != nil {
		a.log.Warn("voicegod: restart-on-wedge failed",
			slog.String("engine", engine),
			slog.String("cause", "wedge"),
			slog.String("err", err.Error()))
	}
}
