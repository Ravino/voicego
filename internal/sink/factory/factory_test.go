package factory

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

func TestNames(t *testing.T) {
	got := Names()
	want := []string{"alsa", "jack2", "null", "pipewire"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
	// The list is sorted and a fresh slice each call (callers may mutate it).
	got[0] = "mutated"
	if again := Names(); !reflect.DeepEqual(again, want) {
		t.Fatalf("Names() result shares backing array with caller: %v", again)
	}
}

func TestNew_KnownSinksAreFreshInstances(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	for _, name := range []string{"alsa", "jack2", "null", "pipewire"} {
		t.Run(name, func(t *testing.T) {
			p1, err := New(name, logger)
			if err != nil {
				t.Fatalf("New(%q) error: %v", name, err)
			}
			if p1 == nil {
				t.Fatalf("New(%q) returned nil plugin", name)
			}
			p2, err := New(name, logger)
			if err != nil {
				t.Fatalf("New(%q) second call error: %v", name, err)
			}
			if p1 == p2 {
				t.Fatalf("New(%q) returned the same instance twice; sink handles must be fresh", name)
			}
			// A nil logger is explicitly supported (plugins fall back to
			// slog.Default inside the plugin).
			if _, err := New(name, nil); err != nil {
				t.Fatalf("New(%q, nil logger) error: %v", name, err)
			}
		})
	}
}

func TestNew_UnknownSinkNamesError(t *testing.T) {
	for _, name := range []string{"", "pulse", "ALSA", "jack", "nul"} {
		t.Run("name="+name, func(t *testing.T) {
			p, err := New(name, nil)
			if err == nil {
				t.Fatalf("New(%q) succeeded unexpectedly (plugin=%T)", name, p)
			}
			if p != nil {
				t.Fatalf("New(%q) returned non-nil plugin with error", name)
			}
			msg := err.Error()
			if !strings.Contains(msg, name) {
				t.Errorf("error %q does not name the unknown sink %q", msg, name)
			}
			for _, known := range []string{"alsa", "jack2", "null", "pipewire"} {
				if !strings.Contains(msg, known) {
					t.Errorf("error %q does not list known sink %q", msg, known)
				}
			}
		})
	}
}
