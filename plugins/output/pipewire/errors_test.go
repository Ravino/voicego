package pipewire

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	intsink "voicego/internal/sink"
	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
)

func TestOpenErrorMapping(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		wantOpen     bool
		wantUnavail  bool
		wantLibrary  bool
		wantDeadline bool
		wantCanceled bool
	}{
		{
			name:        "library",
			err:         openErrorFromRC(-1001, "dlopen failed"),
			wantOpen:    true,
			wantUnavail: true,
			wantLibrary: true,
		},
		{
			name:        "daemon-or-target-stream",
			err:         openErrorFromRC(-1002, "cannot connect to PipeWire daemon"),
			wantOpen:    true,
			wantUnavail: true,
		},
		{
			name:        "daemon-empty-message",
			err:         openErrorFromRC(-1002, ""),
			wantOpen:    true,
			wantUnavail: true,
		},
		{
			name:         "timeout",
			err:          errOpenWait(context.DeadlineExceeded),
			wantOpen:     true,
			wantUnavail:  true,
			wantDeadline: true,
		},
		{
			name:         "caller-cancel",
			err:          errOpenWait(context.Canceled),
			wantOpen:     true,
			wantCanceled: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errors.Is(tc.err, ErrOpenFailed); got != tc.wantOpen {
				t.Errorf("errors.Is(ErrOpenFailed)=%v want %v (%v)", got, tc.wantOpen, tc.err)
			}
			if got := errors.Is(tc.err, apisink.ErrUnavailable); got != tc.wantUnavail {
				t.Errorf("errors.Is(ErrUnavailable)=%v want %v (%v)", got, tc.wantUnavail, tc.err)
			}
			if got := errors.Is(tc.err, ErrLibraryUnavailable); got != tc.wantLibrary {
				t.Errorf("errors.Is(ErrLibraryUnavailable)=%v want %v (%v)", got, tc.wantLibrary, tc.err)
			}
			if got := errors.Is(tc.err, context.DeadlineExceeded); got != tc.wantDeadline {
				t.Errorf("errors.Is(DeadlineExceeded)=%v want %v (%v)", got, tc.wantDeadline, tc.err)
			}
			if got := errors.Is(tc.err, context.Canceled); got != tc.wantCanceled {
				t.Errorf("errors.Is(Canceled)=%v want %v (%v)", got, tc.wantCanceled, tc.err)
			}
		})
	}
}

func TestAPIOpenPreservesUnavailableClassification(t *testing.T) {
	cases := []struct {
		name        string
		backendErr  error
		wantUnavail bool
	}{
		{"backend-open-unavailable", errOpenUnavailable("pipewire stream entered error state"), true},
		{"backend-library-unavailable", errOpenLibraryUnavailable("missing"), true},
		{"backend-timeout", errOpenWait(context.DeadlineExceeded), true},
		{"backend-plain-unavailable", errUnavailable("daemon down"), true},
		{"backend-canceled", errOpenWait(context.Canceled), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewAPIPlugin(slog.New(slog.DiscardHandler))
			p.inner.openBackend = func(context.Context, extraConfig, intsink.PCMFormat, *slog.Logger) (pipewireHandle, resampler, error) {
				return nil, nil, tc.backendErr
			}
			err := p.Open(t.Context(), apisink.Config{
				Name: "pipewire",
				Format: types.PCMFormat{
					SampleRate:   22050,
					Channels:     1,
					SampleFormat: types.FormatS16LE,
				},
			})
			if err == nil {
				t.Fatal("Open returned nil")
			}
			if !errors.Is(err, ErrOpenFailed) {
				t.Errorf("Open err=%v does not wrap ErrOpenFailed", err)
			}
			if got := errors.Is(err, apisink.ErrUnavailable); got != tc.wantUnavail {
				t.Errorf("errors.Is(err, ErrUnavailable)=%v want %v (%v)", got, tc.wantUnavail, err)
			}
		})
	}
}
