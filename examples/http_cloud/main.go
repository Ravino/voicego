// Command voicego-engine-http-cloud is a reference voicego engine plugin that
// proxies synthesis to an HTTP TTS API (POST text -> raw PCM audio bytes).
//
// The pattern fits any provider exposing "POST text, return audio" (OpenAI
// /v1/audio/speech, self-hosted inference, etc.). Configure it through
// environment variables for the example:
//
//	VOICEGO_HTTPCLOUD_URL       endpoint URL (required; Validate fails if unset)
//	VOICEGO_HTTPCLOUD_API_KEY   bearer token (optional)
//	VOICEGO_HTTPCLOUD_VOICE     default voice id (default "alloy")
//	VOICEGO_HTTPCLOUD_RATE      PCM sample rate of the response (default 24000)
//
// Rename the directory/cmd to voicego-engine-http-cloud so EngineInfo.Name
// matches the binary suffix, and adopt the request JSON body to your provider.
// The response must be raw mono S16LE PCM (the default of OpenAI's
// response_format "pcm"); change pcmFormat/request JSON if yours differs.
//
// Build: go build -o voicego-engine-http-cloud ./examples/http_cloud
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

type httpCloudEngine struct {
	url        string
	apiKey     string
	voice      string
	sampleRate uint32
	client     *http.Client
}

var _ enginesdk.Engine = (*httpCloudEngine)(nil)

func newHTTPCloudEngine() *httpCloudEngine {
	rate := uint32(24000)
	if raw := os.Getenv("VOICEGO_HTTPCLOUD_RATE"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			rate = uint32(n)
		}
	}
	voice := os.Getenv("VOICEGO_HTTPCLOUD_VOICE")
	if voice == "" {
		voice = "alloy"
	}
	return &httpCloudEngine{
		url:        os.Getenv("VOICEGO_HTTPCLOUD_URL"),
		apiKey:     os.Getenv("VOICEGO_HTTPCLOUD_API_KEY"),
		voice:      voice,
		sampleRate: rate,
		client:     &http.Client{Timeout: 30 * time.Second},
	}
}

func (e *httpCloudEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           "http-cloud",
		PluginVersion:  "0.1.0",
		LibraryVersion: "none (HTTP example)",
		Caps: &enginev1.Capabilities{
			SupportsCancel:     false,
			SupportsIndexMarks: false,
			SupportsSsml:       false,
			SupportsProgress:   false,
			ReentrantSynthesis: true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:    e.voice,
		DefaultLanguage: "en-US",
	}, nil
}

func (e *httpCloudEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{{Code: "en-US", Name: "English (US)"}}, nil
}

func (e *httpCloudEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	if language != "" && language != "en-US" {
		return nil, nil
	}
	return []*enginev1.Voice{
		{Name: e.voice, Language: "en-US", SampleRate: e.sampleRate},
	}, nil
}

func (e *httpCloudEngine) Validate(_ context.Context, _ *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	if strings.TrimSpace(e.url) == "" {
		return &enginev1.ValidationResult{
			Valid:   false,
			Detail:  "VOICEGO_HTTPCLOUD_URL is not set",
			Missing: []string{"VOICEGO_HTTPCLOUD_URL"},
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *httpCloudEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	text := strings.TrimSpace(req.GetText())
	if text == "" {
		return nil
	}

	voice := req.GetVoice()
	if voice == "" {
		voice = e.voice
	}
	// Adapt this body to your provider. This mirrors OpenAI /v1/audio/speech.
	body, err := json.Marshal(map[string]any{
		"model":           "tts-1",
		"input":           text,
		"voice":           voice,
		"speed":           speedFromRate(req.GetRate()),
		"response_format": "pcm",
	})
	if err != nil {
		return err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+e.apiKey)
	}

	resp, err := e.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("http-cloud: request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("http-cloud: status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	// Stream the response straight into the sink: the SDK re-frames arbitrary
	// buffer sizes into its target chunk size, and WritePCM back-pressures on
	// the gRPC stream. Do not add an extra buffering layer here.
	const chunkSize = 4096
	buf := make([]byte, chunkSize)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if werr := sink.WritePCM(buf[:n], e.sampleRate, 1, enginev1.PCMFormat_PCM_S16LE); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("http-cloud: read response: %w", rerr)
		}
	}
}

// speedFromRate maps the SSIP wire rate (-100..100) to a provider speed
// multiplier where 1.0 is normal. Tune the slope to your provider's range
// (OpenAI accepts 0.25..4.0, ElevenLabs 0.5..2.0, etc.).
func speedFromRate(rate int32) float64 {
	if rate >= 0 {
		return 1.0 + float64(rate)/100.0
	}
	return 1.0 + float64(rate)/200.0
}

func (e *httpCloudEngine) Cancel(_ context.Context, _ string) (bool, error) {
	// The host cancels the Synthesize context (which aborts the HTTP request
	// and the stream) on STOP/CANCEL; no out-of-band cancel endpoint is used.
	return false, nil
}

func (e *httpCloudEngine) Shutdown(_ context.Context) error {
	e.client.CloseIdleConnections()
	return nil
}

func main() {
	enginesdk.Serve(enginesdk.Adapt(newHTTPCloudEngine()))
}
