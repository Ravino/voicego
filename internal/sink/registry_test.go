package sink_test

import (
	"context"
	"slices"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// fakePlugin is a minimal sink.Plugin used to feed Register.
type fakePlugin struct{ name string }

func (p *fakePlugin) Name() string { return p.name }

func (*fakePlugin) Open(_ context.Context, _ sink.OutputConfig, pcm sink.PCMFormat) (sink.Sink, sink.AchievedParams, error) {
	return &fakeSink{}, sink.AchievedParams{SampleRate: pcm.SampleRate, Channels: pcm.Channels}, nil
}

type fakeSink struct{}

func (*fakeSink) Write(context.Context, engine.AudioChunk) error { return nil }
func (*fakeSink) Drain(context.Context) error                    { return nil }
func (*fakeSink) Cancel(context.Context) error                   { return nil }
func (*fakeSink) Close() error                                   { return nil }

func uniq(t *testing.T, suffix string) string {
	t.Helper()
	return "test/sink/" + t.Name() + "/" + suffix
}

func TestRegisterAndLookup(t *testing.T) {
	name := uniq(t, "ok")
	sink.Register(name, &fakePlugin{name: name})

	p, ok := sink.Lookup(name)
	if !ok {
		t.Fatalf("Lookup(%q) returned ok=false", name)
	}
	if p.Name() != name {
		t.Fatalf("plugin name=%q want %q", p.Name(), name)
	}
}

func TestLookupMiss(t *testing.T) {
	_, ok := sink.Lookup(uniq(t, "missing"))
	if ok {
		t.Fatal("Lookup of unregistered name returned ok=true")
	}
}

func TestNamesContainsRegistered(t *testing.T) {
	cases := []string{uniq(t, "a"), uniq(t, "b"), uniq(t, "c")}
	for _, n := range cases {
		sink.Register(n, &fakePlugin{name: n})
	}
	names := sink.Names()
	for _, want := range cases {
		if !slices.Contains(names, want) {
			t.Fatalf("Names() missing %q: %v", want, names)
		}
	}
}

func TestRegisterDuplicatePanics(t *testing.T) {
	name := uniq(t, "dup")
	sink.Register(name, &fakePlugin{name: name})

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("duplicate Register did not panic")
		}
	}()
	sink.Register(name, &fakePlugin{name: name})
}

func TestRegisterNilPluginPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("nil-plugin Register did not panic")
		}
	}()
	sink.Register(uniq(t, "nil"), nil)
}
