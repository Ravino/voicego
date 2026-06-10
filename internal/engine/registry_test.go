package engine_test

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"voicego/internal/engine"
)

// fakeEngine is a minimal engine.Engine used to feed Register.
type fakeEngine struct{ name string }

func (f *fakeEngine) Name() string                                         { return f.name }
func (*fakeEngine) Init(context.Context) error                             { return nil }
func (*fakeEngine) Close() error                                           { return nil }
func (*fakeEngine) Languages(context.Context) ([]string, error)            { return nil, nil }
func (*fakeEngine) Voices(context.Context, string) ([]engine.Voice, error) { return nil, nil }
func (*fakeEngine) ParamBounds() engine.ParamBounds                        { return engine.ParamBounds{} }
func (*fakeEngine) Normalize(r engine.SynthRequest) engine.SynthRequest    { return r }
func (*fakeEngine) Capabilities() engine.EngineCaps                        { return engine.EngineCaps{} }
func (*fakeEngine) Synthesize(context.Context, engine.SynthRequest) (<-chan engine.AudioChunk, error) {
	ch := make(chan engine.AudioChunk)
	close(ch)
	return ch, nil
}

func fakeFactory(name string) engine.Factory {
	return func(_ engine.EngineConfig, _ *slog.Logger) (engine.Engine, error) {
		return &fakeEngine{name: name}, nil
	}
}

// uniq returns a registry name unlikely to collide with other parallel tests
// or with plugin packages that may have run their init() during test binary
// startup.
func uniq(t *testing.T, suffix string) string {
	t.Helper()
	return "test/engine/" + t.Name() + "/" + suffix
}

func TestRegisterAndLookup(t *testing.T) {
	name := uniq(t, "ok")
	engine.Register(name, fakeFactory(name))

	factory, ok := engine.Lookup(name)
	if !ok {
		t.Fatalf("Lookup(%q) returned ok=false", name)
	}
	e, err := factory(engine.EngineConfig{Name: name}, nil)
	if err != nil {
		t.Fatalf("factory returned err: %v", err)
	}
	if e.Name() != name {
		t.Fatalf("engine name=%q want %q", e.Name(), name)
	}
}

func TestLookupMiss(t *testing.T) {
	_, ok := engine.Lookup(uniq(t, "missing"))
	if ok {
		t.Fatal("Lookup of unregistered name returned ok=true")
	}
}

func TestNamesContainsRegistered(t *testing.T) {
	cases := []string{uniq(t, "a"), uniq(t, "b"), uniq(t, "c")}
	for _, n := range cases {
		engine.Register(n, fakeFactory(n))
	}
	names := engine.Names()
	for _, want := range cases {
		if !slices.Contains(names, want) {
			t.Fatalf("Names() missing %q: %v", want, names)
		}
	}
}

func TestRegisterDuplicatePanics(t *testing.T) {
	name := uniq(t, "dup")
	engine.Register(name, fakeFactory(name))

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("duplicate Register did not panic")
		}
	}()
	engine.Register(name, fakeFactory(name))
}

func TestRegisterNilFactoryPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("nil-factory Register did not panic")
		}
	}()
	engine.Register(uniq(t, "nil"), nil)
}
