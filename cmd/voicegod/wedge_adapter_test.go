package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/dispatch"
	enginehost "voicego/internal/plugin"
	enginev1 "voicego/pkg/api/engine/v1"
)

type foreignSynthClient struct{}

func (foreignSynthClient) Synthesize(context.Context, *enginev1.SynthRequest) (dispatch.SynthStream, error) {
	return nil, errors.New("unused")
}

func (foreignSynthClient) Cancel(context.Context, string) error { return nil }

func TestRouterAdapterRestartOnWedgeClient(t *testing.T) {
	dir := pluginDirFor(t, stubEngineSpec{name: "stub"})
	sup, err := enginehost.New(enginehost.Config{
		Logger:      slog.New(slog.DiscardHandler),
		RuntimeBase: shortActDir(t),
	}, dir, []enginehost.EngineSpec{{Name: "stub", Load: enginehost.LoadLazy}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sup.Shutdown(ctx)
	})

	// Foreign and nil clients are ignored without touching the supervisor or
	// falling back to the unbound legacy signal.
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a := routerAdapter{sup: sup, log: logger}

	foreignWedgeOnce = sync.Once{}
	a.RestartOnWedgeClient("stub", foreignSynthClient{})
	a.RestartOnWedgeClient("stub", nil)
	a.RestartOnWedgeClient("stub", clientAdapter{})
	logs := buf.String()
	if strings.Count(logs, "restart-on-wedge ignored (foreign synth client)") != 1 {
		t.Fatalf("foreign client warning count != 1:\n%s", logs)
	}
	if strings.Contains(logs, "restart-on-wedge failed") {
		t.Fatalf("foreign client fell through to supervisor:\n%s", logs)
	}

	// A client produced by this adapter is unwrapped and forwarded; the
	// unknown-engine error is advisory and logged.
	a.RestartOnWedgeClient("missing", clientAdapter{c: &enginehost.Client{}})
	logs = buf.String()
	if !strings.Contains(logs, "restart-on-wedge failed") || !strings.Contains(logs, "cause=wedge") {
		t.Fatalf("unwrapped client was not forwarded to supervisor:\n%s", logs)
	}
}

var _ dispatch.WedgeRestarter = routerAdapter{}
