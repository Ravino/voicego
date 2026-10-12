package safego

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestRecoverLogsStackAndRunsHandler(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	before := Panics()
	var got any
	func() {
		defer Recover(log, "unit", func(v any) { got = v })
		panic("boom")
	}()
	if got != "boom" {
		t.Fatalf("handler value = %v", got)
	}
	if Panics() != before+1 {
		t.Fatalf("panic counter did not advance")
	}
	out := buf.String()
	if !strings.Contains(out, "panic contained") || !strings.Contains(out, "TestRecoverLogsStackAndRunsHandler") {
		t.Fatalf("log lacks message or stack: %s", out)
	}
}

func TestRecoverSurvivesPanickingHandler(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	func() {
		defer Recover(log, "unit", func(any) { panic("again") })
		panic("first")
	}()
}

func TestRecoverNoPanicIsNoop(t *testing.T) {
	called := false
	func() {
		defer Recover(nil, "unit", func(any) { called = true })
	}()
	if called {
		t.Fatal("handler ran without a panic")
	}
}
