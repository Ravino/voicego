package dispatch

import (
	"testing"

	"voicego/internal/metrics"
)

func TestPauseGateMetricsCountTransitionsOnly(t *testing.T) {
	reg := metrics.New()
	d, _ := newPauseTestDispatcher(t, newPauseSink(), &FakeSynthClient{}, Config{Metrics: reg})

	check := func(stage string, active int64, pause, resume uint64) {
		t.Helper()
		s := reg.Snapshot()
		if s.PauseActive != active || s.PauseTotal.Pause != pause || s.PauseTotal.Resume != resume {
			t.Fatalf("%s: active=%d pause=%d resume=%d, want active=%d pause=%d resume=%d",
				stage, s.PauseActive, s.PauseTotal.Pause, s.PauseTotal.Resume, active, pause, resume)
		}
	}

	d.PauseClient(1)
	check("pause client 1", 1, 1, 0)
	d.PauseClient(1) // idempotent: no transition, no metric
	check("duplicate pause client 1", 1, 1, 0)

	d.PauseClient(2)
	check("pause client 2", 2, 2, 0)

	d.ResumeClient(1)
	check("resume client 1", 1, 2, 1)
	d.ResumeClient(1) // idempotent
	check("duplicate resume client 1", 1, 2, 1)

	// STOP clears the client's pause gate and counts the resume transition.
	d.StopClient(2)
	check("stop clears pause client 2", 0, 2, 2)
	d.ResumeClient(2) // already clear: no-op
	check("resume after stop", 0, 2, 2)

	d.PauseClient(3)
	d.PauseClient(4)
	check("pause clients 3/4", 2, 4, 2)
	d.StopAll()
	check("stop all clears pauses", 0, 4, 4)
}
