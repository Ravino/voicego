//go:build linux && newfon && cgo

package main

import (
	"context"
	"encoding/xml"
	"io"
	"strings"
	"sync"

	"golang.org/x/text/encoding/charmap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
	enginesdk "voicego/pkg/sdk/engine"
)

const (
	engineName   = "newfon"
	languageCode = "ru"
	pcmFormat    = enginev1.PCMFormat_PCM_S16LE
)

// Ordered as in newfon_core.h. These IDs are part of the advertised catalog.
var voices = [...]struct{ name, gender string }{
	{"newfon-male-1", "male"},
	{"newfon-female-1", "female"},
	{"newfon-male-2", "male"},
	{"newfon-female-2", "female"},
}

type newfon struct {
	cfg    config
	rulex  *rulexDictionary
	mu     sync.Mutex
	active map[string]context.CancelFunc
}

var _ enginesdk.Engine = (*newfon)(nil)

func (e *newfon) Info(context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:            engineName,
		PluginVersion:   "0.2.0",
		LibraryVersion:  "Newfon_core a1ea7e1",
		DefaultFormat:   pcmFormat,
		DefaultVoice:    e.cfg.DefaultVoice,
		DefaultLanguage: languageCode,
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsPitchRange: true,
			SupportsSpelling:   true,
			ReentrantSynthesis: true, // Newfon allocates its synthesis state per transfer.
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
	}, nil
}

func (e *newfon) Languages(context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{{Code: languageCode, Name: "Russian"}}, nil
}

func (e *newfon) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	if !supportsLanguage(language) {
		return nil, nil
	}
	result := make([]*enginev1.Voice, 0, len(voices))
	for _, voice := range voices {
		result = append(result, &enginev1.Voice{
			Name: voice.name, Language: languageCode, Gender: voice.gender, SampleRate: e.cfg.outputRate(),
		})
	}
	return result, nil
}

func supportsLanguage(language string) bool {
	return language == "" || apitypes.MatchLanguage(language, languageCode)
}

func voiceIndex(name string) int {
	if name == "" {
		return 0
	}
	for i, voice := range voices {
		if strings.EqualFold(name, voice.name) {
			return i
		}
	}
	return -1
}

func (e *newfon) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	result := &enginev1.ValidationResult{Valid: true}
	if voiceIndex(req.GetVoice()) < 0 {
		result.Missing = append(result.Missing, "voice "+req.GetVoice())
	}
	if !supportsLanguage(req.GetLanguage()) {
		result.Missing = append(result.Missing, "language "+req.GetLanguage())
	}
	if len(result.Missing) != 0 {
		result.Valid = false
		result.Detail = "unknown Newfon voice or language"
	}
	return result, nil
}

func (e *newfon) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	name := req.GetVoice()
	if name == "" {
		name = e.cfg.DefaultVoice
	}
	voice := voiceIndex(name)
	if voice < 0 || !supportsLanguage(req.GetLanguage()) {
		return status.Error(codes.InvalidArgument, "unknown Newfon voice or language")
	}
	text := req.GetText()
	if req.GetSsml() {
		// Some SSIP clients keep SSML_MODE on when changing engines. Read the
		// textual content and leave SSML-specific events and prosody unsupported.
		plain, err := speechText(text)
		if err != nil {
			return status.Error(codes.InvalidArgument, "malformed SSML")
		}
		text = plain
	}
	id := req.GetUtteranceId()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if id != "" {
		e.mu.Lock()
		if _, present := e.active[id]; present {
			e.mu.Unlock()
			return status.Error(codes.AlreadyExists, "Newfon utterance ID is already active")
		}
		if e.active == nil {
			e.active = make(map[string]context.CancelFunc)
		}
		e.active[id] = cancel
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			delete(e.active, id)
			e.mu.Unlock()
		}()
	}
	prepared, err := e.prepare(ctx, text, req.GetSpelling() || req.GetKind() == enginev1.UtteranceKind_UTTERANCE_KIND_CHAR)
	if err != nil {
		return err
	}
	return synthesizeNative(ctx, encodeText(prepared), voice, e.cfg, req, sink)
}

func (e *newfon) Cancel(_ context.Context, id string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cancel := e.active[id]
	if cancel == nil {
		return false, nil
	}
	// Keep the entry until Synthesize exits, preventing ID reuse during unwind.
	e.active[id] = nil
	cancel()
	return true, nil
}

func (e *newfon) Shutdown(context.Context) error {
	if e.rulex != nil {
		return e.rulex.close()
	}
	return nil
}

func speechText(markup string) (string, error) {
	decoder := xml.NewDecoder(strings.NewReader(markup))
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return text.String(), nil
		}
		if err != nil {
			return "", err
		}
		switch token := token.(type) {
		case xml.CharData:
			text.Write(token)
		case xml.EndElement:
			if token.Name.Local == "p" || token.Name.Local == "s" {
				text.WriteByte('\n')
			}
		}
	}
}

func encodeText(text string) string {
	var encoded strings.Builder
	encoded.Grow(len(text))
	for _, r := range text {
		switch r {
		case '\t', '\x00':
			r = ' '
		case '–', '—', '−':
			r = '-'
		case '…':
			encoded.WriteString("...")
			continue
		}
		b, ok := charmap.KOI8R.EncodeRune(r)
		if !ok || (b >= 0x80 && b < 0xc0 && r != 'ё' && r != 'Ё') {
			// Use a separator so unrepresentable symbols cannot join adjacent words.
			b = ' '
		}
		encoded.WriteByte(b)
	}
	return encoded.String()
}
