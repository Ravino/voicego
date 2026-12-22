package enginetest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
	enginesdk "voicego/pkg/sdk/engine"
)

// --- Fake thin Engine ------------------------------------------------------

type fakeEngine struct {
	infoFn     func(context.Context) (*enginev1.EngineInfo, error)
	langsFn    func(context.Context) ([]*enginev1.Language, error)
	voicesFn   func(context.Context, string) ([]*enginev1.Voice, error)
	validateFn func(context.Context, *enginev1.ValidateRequest) (*enginev1.ValidationResult, error)
	synthFn    func(context.Context, *enginev1.SynthRequest, enginesdk.Sink) error
	cancelFn   func(context.Context, string) (bool, error)
	shutdownFn func(context.Context) error
}

func (f *fakeEngine) Info(ctx context.Context) (*enginev1.EngineInfo, error) {
	if f.infoFn != nil {
		return f.infoFn(ctx)
	}
	return f.defaultInfo(), nil
}
func (f *fakeEngine) Languages(ctx context.Context) ([]*enginev1.Language, error) {
	if f.langsFn != nil {
		return f.langsFn(ctx)
	}
	return []*enginev1.Language{{Code: "en-US", Name: "English (US)"}}, nil
}
func (f *fakeEngine) Voices(ctx context.Context, lang string) ([]*enginev1.Voice, error) {
	if f.voicesFn != nil {
		return f.voicesFn(ctx, lang)
	}
	all := []*enginev1.Voice{{Name: "en-test", Language: "en-US", SampleRate: 22050}}
	if lang == "" {
		return all, nil
	}
	var out []*enginev1.Voice
	for _, v := range all {
		if apitypes.MatchLanguage(v.GetLanguage(), lang) {
			out = append(out, v)
		}
	}
	return out, nil
}
func (f *fakeEngine) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	if f.validateFn != nil {
		return f.validateFn(ctx, req)
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}
func (f *fakeEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if f.synthFn != nil {
		return f.synthFn(ctx, req, sink)
	}
	return goodSynth(ctx, req, sink)
}
func (f *fakeEngine) Cancel(ctx context.Context, id string) (bool, error) {
	if f.cancelFn != nil {
		return f.cancelFn(ctx, id)
	}
	return false, nil
}
func (f *fakeEngine) Shutdown(ctx context.Context) error {
	if f.shutdownFn != nil {
		return f.shutdownFn(ctx)
	}
	return nil
}

func (f *fakeEngine) defaultInfo() *enginev1.EngineInfo {
	return &enginev1.EngineInfo{
		Name:            "enginetest",
		PluginVersion:   "1.0.0",
		LibraryVersion:  "fake",
		ProtocolVersion: enginev1.ProtocolVersion,
		ProtocolMinor:   enginev1.ProtocolMinor,
		SdkVersion:      "1.3.0",
		Caps: &enginev1.Capabilities{
			SupportsCancel:     true,
			SupportsIndexMarks: true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:    "en-test",
		DefaultLanguage: "en-US",
	}
}

func goodFakeEngine() *fakeEngine { return &fakeEngine{} }

func goodSynth(ctx context.Context, _ *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sink.Mark("start"); err != nil {
		return err
	}
	block := make([]byte, 22050*20/1000*2)
	for i := 0; i < 3; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sink.WritePCM(block, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
	}
	return nil
}

// --- Raw in-process EngineServiceServer ------------------------------------

type rawServer struct {
	enginev1.UnimplementedEngineServiceServer
	info          *enginev1.EngineInfo
	langs         []*enginev1.Language
	voices        []*enginev1.Voice
	voicesFn      func(string) []*enginev1.Voice
	validateFn    func(*enginev1.ValidateRequest) *enginev1.ValidationResult
	getInfoFn     func() *enginev1.EngineInfo
	synthFn       func(*enginev1.SynthRequest, enginev1.EngineService_SynthesizeServer) error
	cancelFn      func(string) *enginev1.CancelResult
	shutdownFn    func() error
	validatePanic bool
}

func goodRaw() *rawServer {
	return &rawServer{
		info: &enginev1.EngineInfo{
			Name:            "enginetest",
			PluginVersion:   "1.0.0",
			LibraryVersion:  "fake raw",
			ProtocolVersion: enginev1.ProtocolVersion,
			ProtocolMinor:   enginev1.ProtocolMinor,
			SdkVersion:      "1.3.0",
			Caps: &enginev1.Capabilities{
				SupportsCancel:     true,
				SupportsIndexMarks: true,
				SharingMode:        enginev1.SharingMode_SHARING_SHARED,
			},
			DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
			DefaultVoice:    "en-test",
			DefaultLanguage: "en-US",
		},
		langs:  []*enginev1.Language{{Code: "en-US", Name: "English (US)"}},
		voices: []*enginev1.Voice{{Name: "en-test", Language: "en-US", SampleRate: 22050}},
	}
}

func (s *rawServer) GetInfo(_ context.Context, _ *enginev1.Empty) (*enginev1.EngineInfo, error) {
	if s.getInfoFn != nil {
		return s.getInfoFn(), nil
	}
	return s.info, nil
}

func (s *rawServer) ListLanguages(_ context.Context, _ *enginev1.Empty) (*enginev1.LanguageList, error) {
	return &enginev1.LanguageList{Languages: s.langs}, nil
}

func (s *rawServer) ListVoices(_ context.Context, req *enginev1.ListVoicesRequest) (*enginev1.VoiceList, error) {
	if s.voicesFn != nil {
		return &enginev1.VoiceList{Voices: s.voicesFn(req.GetLanguage())}, nil
	}
	lang := req.GetLanguage()
	if lang == "" {
		return &enginev1.VoiceList{Voices: s.voices}, nil
	}
	var out []*enginev1.Voice
	for _, v := range s.voices {
		if apitypes.MatchLanguage(v.GetLanguage(), lang) {
			out = append(out, v)
		}
	}
	return &enginev1.VoiceList{Voices: out}, nil
}

func (s *rawServer) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	if s.validatePanic && req.GetVoice() == "" && req.GetLanguage() == "" {
		panic("boom in Validate")
	}
	if s.validateFn != nil {
		return s.validateFn(req), nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (s *rawServer) Synthesize(req *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
	if s.synthFn != nil {
		return s.synthFn(req, stream)
	}
	if err := stream.Send(&enginev1.AudioChunk{Event: &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: "start"}}}); err != nil {
		return err
	}
	pcm := make([]byte, 882)
	for i := 0; i < 3; i++ {
		if err := stream.Send(&enginev1.AudioChunk{Pcm: pcm, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE}); err != nil {
			return err
		}
	}
	return nil
}

func (s *rawServer) Cancel(_ context.Context, req *enginev1.CancelRequest) (*enginev1.CancelResult, error) {
	if s.cancelFn != nil {
		return s.cancelFn(req.GetUtteranceId()), nil
	}
	return &enginev1.CancelResult{Accepted: false}, nil
}

func (s *rawServer) Shutdown(_ context.Context, _ *enginev1.Empty) (*enginev1.Empty, error) {
	if s.shutdownFn != nil {
		return &enginev1.Empty{}, s.shutdownFn()
	}
	return &enginev1.Empty{}, nil
}

// --- Passing self-tests ----------------------------------------------------

func TestCheckEngineGood(t *testing.T) {
	CheckEngine(t, goodFakeEngine())
}

func TestCheckServerGoodRaw(t *testing.T) {
	CheckServer(t, goodRaw())
}

func TestCheckServerCrossLanguageDuplicateVoiceNameAllowed(t *testing.T) {
	s := goodRaw()
	s.langs = []*enginev1.Language{{Code: "en-US", Name: "English (US)"}, {Code: "ru", Name: "Russian"}}
	s.voices = []*enginev1.Voice{
		{Name: "default", Language: "en-US", SampleRate: 22050},
		{Name: "default", Language: "ru", SampleRate: 22050},
	}
	s.info.DefaultVoice = "default"
	CheckServer(t, s)
}

// TestCheckEngineSupportsCancelFalseSkipsCancelRPC proves contract v1.3:
// engines advertising supports_cancel=false are not invoked via the Cancel RPC
// (their Cancel implementation may be a non-cancel stub), while stream-context
// cancellation and subsequent synthesis still get exercised.
func TestCheckEngineSupportsCancelFalseSkipsCancelRPC(t *testing.T) {
	f := goodFakeEngine()
	f.infoFn = func(context.Context) (*enginev1.EngineInfo, error) {
		info := f.defaultInfo()
		info.Caps.SupportsCancel = false
		return info, nil
	}
	f.cancelFn = func(context.Context, string) (bool, error) {
		return false, errors.New("Cancel RPC must not be invoked when supports_cancel=false")
	}
	CheckEngine(t, f)
}

// --- Unit checks for kit helpers -------------------------------------------

func TestHelperPredicates(t *testing.T) {
	for _, tc := range []struct {
		tag  string
		want bool
	}{
		{"en", true}, {"en-US", true}, {"zh-Hans-CN", true}, {"de-CH-1996", true},
		{"en-us", false}, {"en_US", false}, {"EN", false}, {"en US", false},
		{"e", false}, {"", false}, {"en-", false}, {".en", false},
	} {
		if got := isCanonicalLanguageTag(tc.tag); got != tc.want {
			t.Errorf("isCanonicalLanguageTag(%q) = %v, want %v", tc.tag, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"hello", true}, {"espeak-ng", true}, {"a.b_c-1", true},
		{"", false}, {"-bad", false}, {".bad", false}, {"bad name", false}, {"bad/name", false},
	} {
		if got := isValidEngineName(tc.name); got != tc.want {
			t.Errorf("isValidEngineName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"1.0.0", true}, {"v1.2.3", true}, {"0.1.0-rc.1", true}, {"1.2.3+build.5", true},
		{"", false}, {"1.2", false}, {"1.2.x", false}, {"1.2.3-", false}, {"stub-1.0.0", false},
	} {
		if got := isSemver(tc.v); got != tc.want {
			t.Errorf("isSemver(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
}

func TestSanitizedPluginEnv(t *testing.T) {
	base := []string{
		"HOME=/home/u", "PATH=/bin", "KEEP=1",
		"VOICEGO_ENGINE_STANDALONE=1",
		"VOICEGO_ENGINE_OTHER=x",
		"VOICEGO_PLUGIN_CONFIG=/old.toml",
		"PLUGIN_MIN_PORT=1",
		"ENGINETEST_BREAK=panic",
	}
	got := sanitizedPluginEnv(base, "")
	joined := strings.Join(got, "\n")
	for _, gone := range []string{"VOICEGO_ENGINE_STANDALONE", "VOICEGO_ENGINE_OTHER", "VOICEGO_PLUGIN_CONFIG", "PLUGIN_MIN_PORT"} {
		if strings.Contains(joined, gone) {
			t.Errorf("sanitizedPluginEnv(with cfg) retained %q:\n%s", gone, joined)
		}
	}
	for _, kept := range []string{"HOME=/home/u", "PATH=/bin", "KEEP=1", "ENGINETEST_BREAK=panic"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("sanitizedPluginEnv dropped %q:\n%s", kept, joined)
		}
	}
	gotCfg := strings.Join(sanitizedPluginEnv(base, "/etc/hello.toml"), "\n")
	if !strings.Contains(gotCfg, "VOICEGO_PLUGIN_CONFIG=/etc/hello.toml") {
		t.Errorf("sanitizedPluginEnv(with cfg) missing config env:\n%s", gotCfg)
	}
}

// --- Broken in-process fakes (run in a subprocess so failures are expected) --

func chunkServer(fn func(*enginev1.SynthRequest, enginev1.EngineService_SynthesizeServer) error) *rawServer {
	s := goodRaw()
	s.synthFn = fn
	return s
}

func sendChunk(ch *enginev1.AudioChunk) func(*enginev1.SynthRequest, enginev1.EngineService_SynthesizeServer) error {
	return func(_ *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
		return stream.Send(ch)
	}
}

func runBrokenInProcess(t *testing.T) {
	t.Run("bad_name", func(t *testing.T) {
		f := goodFakeEngine()
		info := f.defaultInfo()
		info.Name = "bad name!"
		f.infoFn = func(context.Context) (*enginev1.EngineInfo, error) { return info, nil }
		CheckEngine(t, f)
	})
	t.Run("empty_name", func(t *testing.T) {
		f := goodFakeEngine()
		info := f.defaultInfo()
		info.Name = ""
		f.infoFn = func(context.Context) (*enginev1.EngineInfo, error) { return info, nil }
		CheckEngine(t, f)
	})
	t.Run("version_major", func(t *testing.T) {
		f := goodFakeEngine()
		info := f.defaultInfo()
		info.ProtocolVersion = 2
		f.infoFn = func(context.Context) (*enginev1.EngineInfo, error) { return info, nil }
		CheckEngine(t, f)
	})
	t.Run("missing_minor", func(t *testing.T) {
		s := goodRaw()
		s.info.ProtocolMinor = 0
		CheckServer(t, s)
	})
	t.Run("default_format", func(t *testing.T) {
		s := goodRaw()
		s.info.DefaultFormat = enginev1.PCMFormat(9)
		CheckServer(t, s)
	})
	t.Run("default_punctuation", func(t *testing.T) {
		s := goodRaw()
		s.info.DefaultPunctuation = "loud"
		CheckServer(t, s)
	})
	t.Run("nil_caps", func(t *testing.T) {
		s := goodRaw()
		s.info.Caps = nil
		CheckServer(t, s)
	})
	t.Run("bad_sharing_mode", func(t *testing.T) {
		s := goodRaw()
		s.info.Caps.SharingMode = enginev1.SharingMode(7)
		CheckServer(t, s)
	})
	t.Run("plugin_version", func(t *testing.T) {
		s := goodRaw()
		s.info.PluginVersion = "not-semver"
		CheckServer(t, s)
	})
	t.Run("sdk_version", func(t *testing.T) {
		s := goodRaw()
		s.info.SdkVersion = "dev"
		CheckServer(t, s)
	})
	t.Run("bad_language", func(t *testing.T) {
		s := goodRaw()
		s.langs = []*enginev1.Language{{Code: "en_us"}}
		s.voices = []*enginev1.Voice{{Name: "en-test", Language: "en_us", SampleRate: 22050}}
		CheckServer(t, s)
	})
	t.Run("dup_language", func(t *testing.T) {
		s := goodRaw()
		s.langs = []*enginev1.Language{{Code: "en-US"}, {Code: "en-US"}}
		CheckServer(t, s)
	})
	t.Run("empty_languages", func(t *testing.T) {
		s := goodRaw()
		s.langs = nil
		CheckServer(t, s)
	})
	t.Run("dup_voice", func(t *testing.T) {
		s := goodRaw()
		s.voices = append(s.voices, &enginev1.Voice{Name: "en-test", Language: "en-US", SampleRate: 22050})
		CheckServer(t, s)
	})
	t.Run("dup_voice_variant", func(t *testing.T) {
		s := goodRaw()
		s.voices = []*enginev1.Voice{
			{Name: "en-test", Language: "en-US", SampleRate: 22050},
			{Name: "variant-dup", Language: "en-US", Variant: "a", SampleRate: 22050},
			{Name: "variant-dup", Language: "en-US", Variant: "b", SampleRate: 22050},
		}
		CheckServer(t, s)
	})
	t.Run("dup_voice_base_variant", func(t *testing.T) {
		s := goodRaw()
		s.voices = []*enginev1.Voice{
			{Name: "en-test", Language: "en-US", SampleRate: 22050},
			{Name: "base-dup", Language: "en-US", SampleRate: 22050},
			{Name: "base-dup", Language: "en-US", Variant: "f3", SampleRate: 22050},
		}
		CheckServer(t, s)
	})
	t.Run("dup_voice_normalized_language", func(t *testing.T) {
		s := goodRaw()
		s.voices = []*enginev1.Voice{
			{Name: "norm-dup", Language: "en-US", SampleRate: 22050},
			{Name: "norm-dup", Language: "en-us", SampleRate: 22050},
		}
		CheckServer(t, s)
	})
	t.Run("voice_space_name", func(t *testing.T) {
		s := goodRaw()
		s.voices[0].Name = "bad voice"
		CheckServer(t, s)
	})
	t.Run("voice_undeclared_language", func(t *testing.T) {
		s := goodRaw()
		s.voices[0].Language = "fr-FR"
		CheckServer(t, s)
	})
	t.Run("voice_bad_language_tag", func(t *testing.T) {
		s := goodRaw()
		s.voices[0].Language = "en_US"
		CheckServer(t, s)
	})
	t.Run("voice_gender", func(t *testing.T) {
		s := goodRaw()
		s.voices[0].Gender = "robot"
		CheckServer(t, s)
	})
	t.Run("voice_variant", func(t *testing.T) {
		s := goodRaw()
		s.voices[0].Variant = "a\nb"
		CheckServer(t, s)
	})
	t.Run("default_voice_missing", func(t *testing.T) {
		s := goodRaw()
		s.info.DefaultVoice = "nope"
		CheckServer(t, s)
	})
	t.Run("default_lang_missing", func(t *testing.T) {
		s := goodRaw()
		s.info.DefaultLanguage = "fr-FR"
		CheckServer(t, s)
	})
	t.Run("voice_filter_mismatch", func(t *testing.T) {
		f := goodFakeEngine()
		f.langsFn = func(context.Context) ([]*enginev1.Language, error) {
			return []*enginev1.Language{{Code: "en-US"}, {Code: "fr-FR"}}, nil
		}
		f.voicesFn = func(context.Context, string) ([]*enginev1.Voice, error) {
			// Ignores the requested language filter: returns a foreign voice.
			return []*enginev1.Voice{
				{Name: "en-test", Language: "en-US", SampleRate: 22050},
				{Name: "fr-test", Language: "fr-FR", SampleRate: 22050},
			}, nil
		}
		CheckEngine(t, f)
	})
	t.Run("validate_invalid", func(t *testing.T) {
		f := goodFakeEngine()
		f.validateFn = func(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
			if req.GetVoice() == "" && req.GetLanguage() == "" {
				return &enginev1.ValidationResult{Valid: false, Detail: "catalog broken"}, nil
			}
			return &enginev1.ValidationResult{Valid: true}, nil
		}
		CheckEngine(t, f)
	})
	t.Run("synthesize_unknown_format", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Pcm: []byte{0, 0, 0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat(7),
		})))
	})
	t.Run("synthesize_stereo", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Pcm: []byte{0, 0, 0, 0}, SampleRate: 22050, Channels: 2, Format: enginev1.PCMFormat_PCM_S16LE,
		})))
	})
	t.Run("synthesize_zero_rate", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Pcm: []byte{0, 0}, SampleRate: 0, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE,
		})))
	})
	t.Run("synthesize_misaligned", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Pcm: []byte{0, 0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE,
		})))
	})
	t.Run("synthesize_format_change", func(t *testing.T) {
		CheckServer(t, chunkServer(func(_ *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
			if err := stream.Send(&enginev1.AudioChunk{Pcm: []byte{0, 0, 0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE}); err != nil {
				return err
			}
			return stream.Send(&enginev1.AudioChunk{Pcm: []byte{0, 0, 0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_F32LE})
		}))
	})
	t.Run("synthesize_rate_change", func(t *testing.T) {
		CheckServer(t, chunkServer(func(_ *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
			if err := stream.Send(&enginev1.AudioChunk{Pcm: []byte{0, 0, 0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE}); err != nil {
				return err
			}
			return stream.Send(&enginev1.AudioChunk{Pcm: []byte{0, 0, 0, 0}, SampleRate: 16000, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE})
		}))
	})
	t.Run("synthesize_empty_chunk", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{})))
	})
	t.Run("synthesize_mark_offset", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Pcm: []byte{0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE,
			Event: &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: "m", PcmOffset: 99}},
		})))
	})
	t.Run("synthesize_mark_empty_name", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Event: &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: ""}},
		})))
	})
	t.Run("synthesize_progress", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Event: &enginev1.AudioChunk_Progress{Progress: &enginev1.Progress{Percent: 101}},
		})))
	})
	t.Run("synthesize_no_pcm", func(t *testing.T) {
		CheckServer(t, chunkServer(sendChunk(&enginev1.AudioChunk{
			Event: &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: "start"}},
		})))
	})
	t.Run("synthesize_no_chunks", func(t *testing.T) {
		CheckServer(t, chunkServer(func(*enginev1.SynthRequest, enginev1.EngineService_SynthesizeServer) error { return nil }))
	})
	t.Run("synthesize_error", func(t *testing.T) {
		CheckServer(t, chunkServer(func(_ *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
			if err := stream.Send(&enginev1.AudioChunk{Pcm: []byte{0, 0}, SampleRate: 22050, Channels: 1, Format: enginev1.PCMFormat_PCM_S16LE}); err != nil {
				return err
			}
			return status.Error(codes.Internal, "boom in synth")
		}))
	})
	t.Run("synthesize_hang_first", func(t *testing.T) {
		CheckServer(t, chunkServer(func(_ *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error {
			<-stream.Context().Done()
			return stream.Context().Err()
		}))
	})
	t.Run("synthesize_slow_cancel", func(t *testing.T) {
		f := goodFakeEngine()
		release := make(chan struct{})
		defer close(release)
		f.synthFn = func(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
			if strings.HasPrefix(req.GetText(), "voicego enginetest cancel ") {
				if err := sink.Mark("start"); err != nil {
					return err
				}
				<-release // deliberately ignores ctx until the test releases it
				return nil
			}
			return goodSynth(ctx, req, sink)
		}
		CheckEngine(t, f)
	})
	t.Run("cancel_accepted_unknown", func(t *testing.T) {
		s := goodRaw()
		s.cancelFn = func(string) *enginev1.CancelResult { return &enginev1.CancelResult{Accepted: true} }
		CheckServer(t, s)
	})
	t.Run("cancel_error", func(t *testing.T) {
		f := goodFakeEngine()
		f.cancelFn = func(context.Context, string) (bool, error) { return false, errors.New("cancel boom") }
		CheckEngine(t, f)
	})
	t.Run("shutdown_error", func(t *testing.T) {
		f := goodFakeEngine()
		f.shutdownFn = func(context.Context) error { return errors.New("shutdown boom") }
		CheckEngine(t, f)
	})
	t.Run("panic_getinfo_raw", func(t *testing.T) {
		s := goodRaw()
		s.getInfoFn = func() *enginev1.EngineInfo { panic("boom in Info") }
		CheckServer(t, s)
	})
	t.Run("panic_validate_raw", func(t *testing.T) {
		s := goodRaw()
		s.validatePanic = true
		CheckServer(t, s)
	})
	t.Run("panic_getinfo_engine", func(t *testing.T) {
		f := goodFakeEngine()
		f.infoFn = func(context.Context) (*enginev1.EngineInfo, error) { panic("boom in Engine.Info") }
		CheckEngine(t, f)
	})
}

const (
	helperEnvVar      = "VOICEGO_ENGINETEST_HELPER"
	helperScenarioVar = "VOICEGO_ENGINETEST_SCENARIO"
	brokenBinVar      = "VOICEGO_ENGINETEST_BROKEN_BIN"
)

// TestEnginetestHelperProcess is the subprocess entry point for tests that are
// EXPECTED to fail (the conformance kit reports failures through testing.TB,
// which cannot be faked outside the testing package).
func TestEnginetestHelperProcess(t *testing.T) {
	if os.Getenv(helperEnvVar) != "1" {
		t.Skip("helper process only; driven by TestBrokenFakesFail / TestCheckBinaryBrokenPlugin")
	}

	// Generous for real work but short enough to keep hung-fake tests fast.
	rpcTimeout = 2 * time.Second
	firstChunkTimeout = 100 * time.Millisecond
	streamIdleTimeout = 100 * time.Millisecond
	synthTimeout = 5 * time.Second
	cancelBound = 100 * time.Millisecond
	shutdownTimeout = 2 * time.Second
	binaryStartTimeout = 15 * time.Second
	binaryExitTimeout = 2 * time.Second

	switch scene := os.Getenv(helperScenarioVar); scene {
	case "broken-inprocess":
		runBrokenInProcess(t)
	case "broken-binary":
		runBrokenBinary(t)
	default:
		t.Fatalf("unknown helper scenario %q", scene)
	}
}

func runHelper(t *testing.T, scenario string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestEnginetestHelperProcess$", "-test.v")
	env := append(os.Environ(), helperEnvVar+"=1", helperScenarioVar+"="+scenario)
	env = append(env, extraEnv...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCheckServerVoiceNameCaseSensitiveAllowed(t *testing.T) {
	s := goodRaw()
	s.langs = []*enginev1.Language{{Code: "en-US", Name: "English (US)"}}
	s.voices = []*enginev1.Voice{
		{Name: "en-test", Language: "en-US", SampleRate: 22050},
		{Name: "En-Test", Language: "en-US", SampleRate: 22050},
	}
	s.info.DefaultVoice = "en-test"
	CheckServer(t, s)
}

func TestBrokenFakesFail(t *testing.T) {
	out, err := runHelper(t, "broken-inprocess")
	if err == nil {
		t.Fatalf("expected the broken-fake helper to fail, but it passed:\n%s", out)
	}
	want := []string{
		`EngineInfo.name = "bad name!" is invalid`,
		"EngineInfo.name is empty",
		"protocol_version = 2",
		"protocol_minor = 0",
		"default_format = 9",
		`default_punctuation = "loud"`,
		"caps is nil",
		"sharing_mode = 7",
		"plugin_version = \"not-semver\"",
		"sdk_version = \"dev\"",
		"not a canonical BCP-47",
		"duplicate language code \"en-US\"",
		"empty language catalog",
		`duplicate voice name "en-test" for language "en-US" (entries 0 and 1)`,
		`duplicate voice name "variant-dup" for language "en-US" (entries 1 and 2)`,
		`duplicate voice name "base-dup" for language "en-US" (entries 1 and 2)`,
		`duplicate voice name "norm-dup" for language "en-US" (entries 0 and 1)`,
		"voice names must be unique per (canonical language, exact name)",
		"contains whitespace or control characters",
		"not present in ListLanguages",
		`gender = "robot"`,
		"variant \"a\\nb\"",
		`default_voice = "nope"`,
		`default_language = "fr-FR"`,
		"does not match the requested language",
		"overall (empty) request returned valid=false",
		"unknown PCM format 7",
		"channels = 2, want 1",
		"sample_rate = 0",
		"not a multiple of 2 bytes",
		"stream format changed mid-utterance",
		"empty AudioChunk",
		"pcm_offset = 99 exceeds",
		"IndexMark has an empty name",
		"Progress percent = 101",
		"emitted no PCM chunks",
		"before emitting any AudioChunk",
		"boom in synth",
		"waiting for the first AudioChunk",
		"did not return within",
		"accepted = true, want false",
		"cancel boom",
		"shutdown boom",
		"panic in /voicego.engine.v1.EngineService/GetInfo",
		"boom in Info",
		"panic in /voicego.engine.v1.EngineService/Validate",
		"boom in Validate",
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("broken-fake output missing diagnostic %q\n--- output ---\n%s", w, out)
		}
	}
}
