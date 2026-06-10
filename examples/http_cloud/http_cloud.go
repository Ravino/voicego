//go:build ignore

// Package example/http_cloud is a reference module for backing voicego with
// a remote / cloud TTS service over HTTP. The pattern fits any provider that
// exposes "POST text, GET audio bytes":
//
//   - OpenAI TTS  /v1/audio/speech
//   - ElevenLabs  /v1/text-to-speech/{voice_id}
//   - Azure Cognitive Services /cognitiveservices/v1
//   - A self-hosted inference server on the LAN
//
// Copy to internal/module/http_cloud.go, drop the build-ignore, edit the
// request shape for your provider, register in cmd/voicegod/main.go.
//
// The Concurrent interface is implemented because each Speak() opens its
// own HTTP request — no shared state, scheduler can fan out freely.
package httpcloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"voicego/internal/audio"
	"voicego/internal/log"
	"voicego/internal/module"
	"voicego/internal/types"
)

// HTTPCloud talks to a remote TTS HTTP API.
type HTTPCloud struct {
	name   string
	url    string
	apiKey string
	client *http.Client
	sink   audio.Sink
	format audio.Format
}

// Config drives module construction. Adapt the fields to whatever shape
// your provider needs.
type Config struct {
	Name   string // module name used in SSIP SET OUTPUT_MODULE
	URL    string // POST endpoint
	APIKey string // bearer token / api key — read from env in production
	// PCM the provider returns. Most cloud TTS APIs offer s16le @ 24 kHz mono.
	Format audio.Format
}

// New constructs the module. Fail-fast if URL is empty so main.go can skip
// registration cleanly.
func New(cfg Config, sink audio.Sink) (*HTTPCloud, error) {
	if cfg.Name == "" {
		return nil, fmt.Errorf("httpcloud: Name is required")
	}
	if cfg.URL == "" {
		return nil, fmt.Errorf("httpcloud: URL is required")
	}
	if sink == nil {
		sink = audio.NullSink{}
	}
	if cfg.Format.Rate == 0 {
		cfg.Format = audio.Format{Rate: 24000, Channels: 1, Bits: 16, LE: true}
	}
	return &HTTPCloud{
		name:   cfg.Name,
		url:    cfg.URL,
		apiKey: cfg.APIKey,
		client: &http.Client{Timeout: 30 * time.Second},
		sink:   sink,
		format: cfg.Format,
	}, nil
}

func (h *HTTPCloud) Name() string { return h.name }
func (h *HTTPCloud) Close() error { return nil }

// Parallelism: HTTP calls have no shared state — run as many as the API
// quota allows. Adjust this number to match your provider's rate limit and
// the latency you're willing to tolerate during traffic bursts.
func (h *HTTPCloud) Parallelism() int { return 4 }

// Voices: hand-rolled list. A real implementation could call the provider's
// `/voices` endpoint at startup and cache it (similar to Espeak's
// `espeak-ng --voices` parsing in internal/module/espeak.go).
func (h *HTTPCloud) Voices() []module.VoiceInfo {
	return []module.VoiceInfo{
		{Name: "Default", Language: "en", Variant: ""},
		// {Name: "Alloy",   Language: "en", Variant: "alloy"},
		// {Name: "Echo",    Language: "en", Variant: "echo"},
		// ...
	}
}

// Speak: POST the text to the provider, stream the response body straight
// into the audio sink. The sink owns ctx cancellation; if the HTTP body
// stops mid-stream, sink.Play returns and we emit Cancel.
func (h *HTTPCloud) Speak(ctx context.Context, m *types.Message, events chan<- types.Event) error {
	text := strings.TrimSpace(m.Text)
	if text == "" {
		sendEvent(ctx, events, types.Event{Kind: types.EventBegin, MessageID: m.ID, ClientID: m.ClientID})
		sendEvent(ctx, events, types.Event{Kind: types.EventEnd, MessageID: m.ID, ClientID: m.ClientID})
		return nil
	}

	// Adapt the request body to your provider. This shape mirrors
	// OpenAI's /v1/audio/speech: { model, input, voice, response_format }.
	bodyData, _ := json.Marshal(map[string]any{
		"input":           text,
		"voice":           pickVoice(m.Settings),
		"speed":           speedFromRate(m.Settings.Rate),
		"response_format": "pcm",
	})
	req, err := http.NewRequestWithContext(ctx, "POST", h.url, bytes.NewReader(bodyData))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.apiKey)
	}

	sendEvent(ctx, events, types.Event{Kind: types.EventBegin, MessageID: m.ID, ClientID: m.ClientID})

	resp, err := h.client.Do(req)
	if err != nil {
		sendEvent(ctx, events, types.Event{Kind: types.EventCancel, MessageID: m.ID, ClientID: m.ClientID})
		return fmt.Errorf("httpcloud: http: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		log.Warnf("httpcloud: status %d: %s", resp.StatusCode, string(b))
		sendEvent(ctx, events, types.Event{Kind: types.EventCancel, MessageID: m.ID, ClientID: m.ClientID})
		return fmt.Errorf("httpcloud: status %d", resp.StatusCode)
	}

	// Stream PCM straight from the HTTP body to the audio sink — no buffering,
	// playback can start as soon as the first chunk arrives.
	if err := h.sink.Play(ctx, h.format, resp.Body); err != nil && ctx.Err() == nil {
		sendEvent(ctx, events, types.Event{Kind: types.EventCancel, MessageID: m.ID, ClientID: m.ClientID})
		return fmt.Errorf("httpcloud: sink: %w", err)
	}
	if ctx.Err() != nil {
		sendEvent(ctx, events, types.Event{Kind: types.EventCancel, MessageID: m.ID, ClientID: m.ClientID})
		return ctx.Err()
	}
	sendEvent(ctx, events, types.Event{Kind: types.EventEnd, MessageID: m.ID, ClientID: m.ClientID})
	return nil
}

// pickVoice maps SSIP voice selection to your provider's voice id.
func pickVoice(s types.Settings) string {
	if s.Voice != "" {
		return s.Voice
	}
	return "alloy" // sane default
}

// speedFromRate maps SSIP rate [-100, +100] to a provider speed multiplier
// where 1.0 = normal. Tune the slope to match your provider's tolerated
// range (OpenAI accepts 0.25 .. 4.0, ElevenLabs 0.5 .. 2.0, etc.).
func speedFromRate(rate int) float64 {
	if rate >= 0 {
		return 1.0 + float64(rate)/100.0 // rate=100 → 2.0×
	}
	return 1.0 + float64(rate)/200.0 // rate=-100 → 0.5×
}

func sendEvent(ctx context.Context, ch chan<- types.Event, ev types.Event) {
	select {
	case ch <- ev:
	case <-ctx.Done():
	}
}
