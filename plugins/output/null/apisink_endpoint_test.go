package null_test

import (
	"context"
	"sync"
	"testing"

	apisink "voicego/pkg/api/sink"
	"voicego/pkg/api/types"
	outnull "voicego/plugins/output/null"
)

func TestNullEndpointSharedUnbounded(t *testing.T) {
	p := outnull.NewAPIPlugin()
	info := p.Info()
	if info.Caps.Concurrency != apisink.ConcurrencyShared {
		t.Fatalf("Concurrency = %v, want shared", info.Caps.Concurrency)
	}
	if info.Caps.MaxStreams != 0 {
		t.Fatalf("MaxStreams = %d, want 0 (unbounded)", info.Caps.MaxStreams)
	}
	if !info.Caps.StreamConfigurable || !info.Caps.Pausable {
		t.Fatalf("Caps = %+v", info.Caps)
	}
	cfg := apisink.Config{
		Name:       "null",
		EndpointID: "speakers",
		Format:     types.PCMFormat{SampleRate: 48000, Channels: 2, SampleFormat: types.FormatS16LE},
	}
	if err := p.OpenEndpoint(t.Context(), cfg); err != nil {
		t.Fatalf("OpenEndpoint: %v", err)
	}
	if got := p.Info().Achieved; got.SampleRate != 48000 || got.Channels != 2 {
		t.Fatalf("Achieved = %+v", got)
	}

	const n = 8
	streams := make([]apisink.Stream, n)
	for i := range streams {
		st, err := p.OpenStream(t.Context(), apisink.StreamConfig{
			StreamID: uint64(i + 1),
			Format:   cfg.Format,
			Priority: types.PriorityImportant,
		})
		if err != nil {
			t.Fatalf("OpenStream(%d): %v", i, err)
		}
		if _, ok := st.(apisink.PausableStream); !ok {
			t.Fatalf("stream %d lacks PausableStream", i)
		}
		if _, ok := st.(apisink.StreamDiagnostics); !ok {
			t.Fatalf("stream %d lacks StreamDiagnostics", i)
		}
		streams[i] = st
	}
	if got := p.StreamsOpened(); got != n {
		t.Fatalf("StreamsOpened = %d, want %d", got, n)
	}
	// Streams are independent: concurrent operations do not interfere.
	var wg sync.WaitGroup
	errs := make(chan error, n*6)
	for i, st := range streams {
		wg.Add(1)
		go func(i int, st apisink.Stream) {
			defer wg.Done()
			ctx := context.Background()
			if err := st.Write(ctx, apisink.AudioChunk{PCM: []byte{byte(i)}, Format: cfg.Format}); err != nil {
				errs <- err
				return
			}
			ps := st.(apisink.PausableStream)
			if err := ps.Pause(ctx); err != nil {
				errs <- err
				return
			}
			if err := ps.Resume(ctx); err != nil {
				errs <- err
				return
			}
			if err := st.Cancel(ctx); err != nil {
				errs <- err
				return
			}
			if err := st.Drain(ctx); err != nil {
				errs <- err
				return
			}
			if err := st.Close(ctx); err != nil {
				errs <- err
				return
			}
			if d := st.(apisink.StreamDiagnostics); d.Underruns() != 0 {
				errs <- context.Canceled
			}
		}(i, st)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("stream operation: %v", err)
	}
	if err := p.CloseEndpoint(t.Context()); err != nil {
		t.Fatalf("CloseEndpoint: %v", err)
	}
}
