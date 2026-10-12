//go:build !alsa_real

package alsa

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// panicHandle makes writeFrames panic while armed.
type panicHandle struct {
	pcmHandle
	armed atomic.Bool
}

func (h *panicHandle) writeFrames(data []byte, n int) (int, error) {
	if h.armed.Load() {
		panic("injected writeFrames panic")
	}
	return h.pcmHandle.writeFrames(data, n)
}

// A panic inside the backend must come back to the caller as ErrWriterPanic
// and must leave the writer goroutine (and the process) alive.
func TestWriterPanicIsContained(t *testing.T) {
	var ph *panicHandle
	p := newTestPlugin(t)
	p.openBackend = func(ctx context.Context, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (pcmHandle, error) {
		h, err := defaultOpenBackend(ctx, cfg, pcm, logger)
		ph = &panicHandle{pcmHandle: h}
		return ph, err
	}
	s, ach, err := p.Open(t.Context(), sink.OutputConfig{Name: "alsa", Extra: defaultExtra("panic")}, defaultPCM())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	pcm := make([]byte, ach.PeriodFrames*2)

	ph.armed.Store(true)
	err = s.Write(t.Context(), engine.AudioChunk{PCM: pcm})
	if !errors.Is(err, ErrWriterPanic) {
		t.Fatalf("Write after injected panic: err=%v want ErrWriterPanic", err)
	}

	// The writer goroutine still serves commands.
	ph.armed.Store(false)
	if err := s.Write(t.Context(), engine.AudioChunk{PCM: pcm}); err != nil {
		t.Fatalf("Write after recovery: %v", err)
	}
}
