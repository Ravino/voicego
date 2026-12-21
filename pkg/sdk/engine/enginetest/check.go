package enginetest

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"google.golang.org/grpc"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// Timeout knobs. They are package variables so the kit's self-tests can shrink
// them for deliberately hanging fakes; production callers should not need to
// change them. All values are generous for real engines and still bound a hung
// RPC with an actionable failure.
var (
	// rpcTimeout bounds each unary control-plane RPC (GetInfo, catalogs,
	// Validate, Cancel, Shutdown).
	rpcTimeout = 20 * time.Second
	// firstChunkTimeout bounds the wait for the first AudioChunk of a
	// Synthesize stream.
	firstChunkTimeout = 10 * time.Second
	// streamIdleTimeout bounds the wait between chunks of a Synthesize stream.
	streamIdleTimeout = 10 * time.Second
	// synthTimeout is the overall deadline of a normal Synthesize check.
	synthTimeout = 120 * time.Second
	// cancelBound bounds how long a cooperative engine may take to return
	// from Synthesize after its stream context is cancelled (ADR-0007 §2.8.2:
	// bounded, e.g. <= 1 s for a cooperative engine; generationally generous).
	cancelBound = 2 * time.Second
	// shutdownTimeout bounds the Shutdown RPC.
	shutdownTimeout = 10 * time.Second
	// binaryStartTimeout bounds go-plugin start/handshake of a plugin binary.
	binaryStartTimeout = 30 * time.Second
	// binaryExitTimeout bounds how long the plugin process may take to exit
	// after Shutdown and closing the go-plugin connection.
	binaryExitTimeout = 5 * time.Second
)

// uniqueCounter feeds unique utterance IDs. Utterance IDs are opaque host
// strings; the kit never parses them back.
var uniqueCounter atomic.Uint64

func nextUtteranceID(kind string) string {
	n := uniqueCounter.Add(1)
	return fmt.Sprintf("voicego-enginetest-%s-%d", kind, n)
}

// checkClient runs every conformance check against a connected EngineService
// client. obs may be nil for black-box (binary) clients; when non-nil it
// observes server-side Synthesize handler completion to verify bounded
// cancellation.
func checkClient(t testing.TB, c enginev1.EngineServiceClient, obs *observeState, expectedBinaryName string) {
	t.Helper()

	var info *enginev1.EngineInfo
	var langs []*enginev1.Language
	var voices []*enginev1.Voice

	// --- GetInfo ---
	info = checkGetInfo(t, c, expectedBinaryName)

	// --- ListLanguages ---
	langs = checkLanguages(t, c)

	// --- ListVoices (+ default/catalog membership) ---
	voices = checkVoices(t, c, info, langs)

	// --- Validate ---
	checkValidate(t, c, voices)

	// --- Synthesize: normal utterance ---
	voice, lang := pickSynthVoice(info, voices, langs)
	finishedID := ""
	req := &enginev1.SynthRequest{
		Text:        "voicego enginetest hello",
		Voice:       voice,
		Language:    lang,
		UtteranceId: nextUtteranceID("synth"),
		Kind:        enginev1.UtteranceKind_UTTERANCE_KIND_TEXT,
	}
	if _, ok := checkSynthesize(t, c, "Synthesize", req); ok {
		finishedID = req.UtteranceId
	}

	// --- Cancel ---
	checkCancel(t, c, obs, info.GetCaps().GetSupportsCancel(), voice, lang, finishedID)

	// --- Shutdown (must be last: no RPC runs after it by contract) ---
	checkShutdown(t, c)
}

// --- GetInfo ---------------------------------------------------------------

func checkGetInfo(t testing.TB, c enginev1.EngineServiceClient, expectedBinaryName string) *enginev1.EngineInfo {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	defer cancel()
	info, err := c.GetInfo(ctx, &enginev1.Empty{})
	if err != nil {
		t.Errorf("GetInfo: RPC failed: %v", err)
		return nil
	}
	if info == nil {
		t.Errorf("GetInfo: returned nil EngineInfo")
		return nil
	}

	name := info.GetName()
	switch {
	case name == "":
		t.Errorf("GetInfo: EngineInfo.name is empty; it must equal the voicego-engine-<name> binary suffix")
	case !isValidEngineName(name):
		t.Errorf("GetInfo: EngineInfo.name = %q is invalid; names must match %s", name, engineNamePattern)
	case expectedBinaryName != "" && name != expectedBinaryName:
		t.Errorf("GetInfo: EngineInfo.name = %q, but the binary suffix is %q; they must match exactly (case-sensitive)", name, expectedBinaryName)
	}

	if got := info.GetProtocolVersion(); got != enginev1.ProtocolVersion {
		t.Errorf("GetInfo: protocol_version = %d, want %d (protocol MAJOR mismatch; go-plugin handshake uses the same value)", got, enginev1.ProtocolVersion)
	}
	switch minor := info.GetProtocolMinor(); {
	case minor == 0:
		t.Errorf("GetInfo: protocol_minor = 0 (not reported); plugins must report a truthful nonzero minor (SDK 1.3 reports %d)", enginev1.ProtocolMinor)
	case minor > enginev1.ProtocolMinor:
		t.Logf("GetInfo: plugin protocol_minor %d is newer than this kit's %d; additive compatibility is assumed and the host withholds newer fields", minor, enginev1.ProtocolMinor)
	}

	if pv := info.GetPluginVersion(); pv == "" {
		t.Errorf("GetInfo: plugin_version is empty; set the plugin binary's semver string")
	} else if !isSemver(pv) {
		t.Errorf("GetInfo: plugin_version = %q is not a valid semver string (e.g. 1.0.0)", pv)
	}
	// library_version is free-form and may be empty for pure-Go engines.
	if sv := info.GetSdkVersion(); sv != "" && !isSemver(sv) {
		t.Errorf("GetInfo: sdk_version = %q is not a valid semver string (use the SDK or leave it empty for raw gRPC plugins)", sv)
	}
	// Empty sdk_version is valid for raw gRPC (Route A) plugins (ADR-0007 §2.3).

	caps := info.GetCaps()
	if caps == nil {
		t.Errorf("GetInfo: caps is nil; set Capabilities (SharingMode and capability bits)")
	} else {
		switch caps.GetSharingMode() {
		case enginev1.SharingMode_SHARING_SHARED, enginev1.SharingMode_SHARING_PER_CLIENT:
		default:
			t.Errorf("GetInfo: caps.sharing_mode = %d is not a known SharingMode (want SHARING_SHARED or SHARING_PER_CLIENT)", caps.GetSharingMode())
		}
	}

	switch info.GetDefaultFormat() {
	case enginev1.PCMFormat_PCM_S16LE, enginev1.PCMFormat_PCM_F32LE:
	default:
		t.Errorf("GetInfo: default_format = %d is not a known PCMFormat (want PCM_S16LE or PCM_F32LE)", info.GetDefaultFormat())
	}

	// v1.3 (ProtocolMinor 3): default_punctuation is empty (unspecified) or a
	// canonical SSIP punctuation token.
	if dp := info.GetDefaultPunctuation(); dp != "" && !isCanonicalPunctuation(dp) {
		t.Errorf("GetInfo: default_punctuation = %q; want \"\" or one of none|some|most|all", dp)
	}
	return info
}

// --- ListLanguages ---------------------------------------------------------

func checkLanguages(t testing.TB, c enginev1.EngineServiceClient) []*enginev1.Language {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	defer cancel()
	resp, err := c.ListLanguages(ctx, &enginev1.Empty{})
	if err != nil {
		t.Errorf("ListLanguages: RPC failed: %v", err)
		return nil
	}
	if resp == nil {
		t.Errorf("ListLanguages: returned nil LanguageList")
		return nil
	}
	langs := resp.GetLanguages()
	if len(langs) == 0 {
		t.Errorf("ListLanguages: empty language catalog; at least one BCP-47 language is required")
		return nil
	}
	seen := make(map[string]string, len(langs))
	out := make([]*enginev1.Language, 0, len(langs))
	for i, l := range langs {
		if l == nil {
			t.Errorf("ListLanguages: entry %d is nil", i)
			continue
		}
		code := l.GetCode()
		if code == "" {
			t.Errorf("ListLanguages: entry %d has an empty code", i)
			continue
		}
		canonical := apitypes.NormalizeLanguageTag(code)
		if !isCanonicalLanguageTag(code) {
			t.Errorf("ListLanguages: entry %d code %q is not a canonical BCP-47 tag (canonical form: %q)", i, code, canonical)
			continue
		}
		if prev, dup := seen[code]; dup {
			t.Errorf("ListLanguages: duplicate language code %q (already declared as %q)", code, prev)
			continue
		}
		seen[code] = code
		out = append(out, l)
	}
	return out
}

// --- ListVoices ------------------------------------------------------------

func checkVoices(t testing.TB, c enginev1.EngineServiceClient, info *enginev1.EngineInfo, langs []*enginev1.Language) []*enginev1.Voice {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	resp, err := c.ListVoices(ctx, &enginev1.ListVoicesRequest{})
	cancel()
	if err != nil {
		t.Errorf("ListVoices: RPC failed: %v", err)
		return nil
	}
	if resp == nil {
		t.Errorf("ListVoices: returned nil VoiceList")
		return nil
	}
	voices := resp.GetVoices()
	if len(voices) == 0 {
		t.Errorf("ListVoices: empty voice catalog; at least one voice is required")
		return nil
	}

	seenNames := make(map[string]int, len(voices))
	out := make([]*enginev1.Voice, 0, len(voices))
	for i, v := range voices {
		if v == nil {
			t.Errorf("ListVoices: entry %d is nil", i)
			continue
		}
		name := v.GetName()
		if name == "" {
			t.Errorf("ListVoices: entry %d has an empty name", i)
			continue
		}
		if hasSpaceOrControl(name) {
			t.Errorf("ListVoices: voice %q contains whitespace or control characters (SSIP LIST SYNTHESIS_VOICES is tab-delimited)", name)
			continue
		}
		if prev, dup := seenNames[name]; dup {
			t.Errorf("ListVoices: duplicate voice name %q (entries %d and %d); voice names must be unique per engine", name, prev, i)
			continue
		}
		seenNames[name] = i

		vl := v.GetLanguage()
		switch {
		case vl == "":
			t.Errorf("ListVoices: voice %q has an empty language; it must be a declared BCP-47 language", name)
		case !isCanonicalLanguageTag(vl):
			t.Errorf("ListVoices: voice %q language %q is not a canonical BCP-47 tag (canonical form: %q)", name, vl, apitypes.NormalizeLanguageTag(vl))
		case !languageDeclared(langs, vl):
			t.Errorf("ListVoices: voice %q language %q is not present in ListLanguages", name, vl)
		}
		if hasControl(v.GetVariant()) {
			t.Errorf("ListVoices: voice %q variant %q contains tab/newline/control characters", name, v.GetVariant())
		}
		switch g := v.GetGender(); g {
		case "", "male", "female":
		default:
			t.Errorf("ListVoices: voice %q gender = %q; want \"male\", \"female\" or \"\"", name, g)
		}
		out = append(out, v)
	}

	// default_voice / default_language must exist in the catalog when non-empty.
	if info != nil {
		if dv := info.GetDefaultVoice(); dv != "" {
			if _, ok := seenNames[dv]; !ok {
				t.Errorf("GetInfo: default_voice = %q is not in the voice catalog (ListVoices)", dv)
			}
		}
		if dl := info.GetDefaultLanguage(); dl != "" {
			if !languageDeclared(langs, dl) {
				t.Errorf("GetInfo: default_language = %q is not in the language catalog (ListLanguages)", dl)
			}
		}
	}

	// ListVoices(language) filter consistency: returned voices must match the
	// requested language. Exact-bucket precedence is allowed, so completeness
	// is not asserted (only that the filter never returns a foreign language).
	for _, l := range langs {
		if l == nil {
			continue
		}
		code := l.GetCode()
		fctx, fcancel := context.WithTimeout(context.Background(), rpcTimeout)
		fresp, ferr := c.ListVoices(fctx, &enginev1.ListVoicesRequest{Language: code})
		fcancel()
		if ferr != nil {
			t.Errorf("ListVoices(%q): RPC failed: %v", code, ferr)
			continue
		}
		if fresp == nil {
			t.Errorf("ListVoices(%q): returned nil VoiceList", code)
			continue
		}
		for _, v := range fresp.GetVoices() {
			if v == nil {
				t.Errorf("ListVoices(%q): returned a nil voice", code)
				continue
			}
			if !apitypes.MatchLanguage(v.GetLanguage(), code) {
				t.Errorf("ListVoices(%q): returned voice %q with language %q, which does not match the requested language", code, v.GetName(), v.GetLanguage())
			}
		}
	}
	return out
}

// --- Validate --------------------------------------------------------------

func checkValidate(t testing.TB, c enginev1.EngineServiceClient, voices []*enginev1.Voice) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	res, err := c.Validate(ctx, &enginev1.ValidateRequest{})
	cancel()
	switch {
	case err != nil:
		t.Errorf("Validate: overall (empty) request failed: %v", err)
	case res == nil:
		t.Errorf("Validate: overall (empty) request returned nil ValidationResult")
	case !res.GetValid():
		t.Errorf("Validate: overall (empty) request returned valid=false (detail=%q missing=%v); the engine must pass its own overall check", res.GetDetail(), res.GetMissing())
	}

	// A catalog voice/language pair must validate for tools calling Validate.
	for _, v := range voices {
		if v == nil {
			continue
		}
		vctx, vcancel := context.WithTimeout(context.Background(), rpcTimeout)
		vres, verr := c.Validate(vctx, &enginev1.ValidateRequest{Voice: v.GetName(), Language: v.GetLanguage()})
		vcancel()
		switch {
		case verr != nil:
			t.Errorf("Validate(voice=%q, language=%q): RPC failed: %v", v.GetName(), v.GetLanguage(), verr)
		case vres == nil:
			t.Errorf("Validate(voice=%q, language=%q): returned nil ValidationResult", v.GetName(), v.GetLanguage())
		case !vres.GetValid():
			t.Errorf("Validate(voice=%q, language=%q): catalog voice returned valid=false (detail=%q missing=%v)", v.GetName(), v.GetLanguage(), vres.GetDetail(), vres.GetMissing())
		}
		break // one representative catalog pair is enough for conformance
	}
}

// --- Synthesize ------------------------------------------------------------

type synthSummary struct {
	chunks     int
	pcmChunks  int
	pcmBytes   int
	rate       uint32
	channels   uint32
	format     enginev1.PCMFormat
	formatSeen bool
}

type recvResult struct {
	chunk *enginev1.AudioChunk
	err   error
}

// streamPump receives from a server-streaming client in a goroutine so the
// check can apply per-chunk timeouts with select. Call close() when done (and
// always cancel the stream context so a blocked Recv returns).
type streamPump struct {
	ch   chan recvResult
	stop chan struct{}
	done chan struct{}
}

func newStreamPump(stream grpc.ServerStreamingClient[enginev1.AudioChunk]) *streamPump {
	p := &streamPump{
		ch:   make(chan recvResult, 1),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go func() {
		defer close(p.done)
		for {
			chunk, err := stream.Recv()
			select {
			case p.ch <- recvResult{chunk: chunk, err: err}:
			case <-p.stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *streamPump) next(timeout time.Duration) (recvResult, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-p.ch:
		return r, true
	case <-timer.C:
		return recvResult{}, false
	}
}

func (p *streamPump) close() {
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	// The caller must also cancel the stream context; wait briefly for the
	// pump goroutine so it is not left behind.
	select {
	case <-p.done:
	case <-time.After(time.Second):
	}
}

func checkSynthesize(t testing.TB, c enginev1.EngineServiceClient, label string, req *enginev1.SynthRequest) (synthSummary, bool) {
	t.Helper()
	var sum synthSummary
	ctx, cancel := context.WithTimeout(context.Background(), synthTimeout)
	stream, err := c.Synthesize(ctx, req)
	if err != nil {
		cancel()
		t.Errorf("%s: Synthesize RPC failed to start: %v", label, err)
		return sum, false
	}
	pump := newStreamPump(stream)
	// Cancel first so a blocked Recv returns, then stop the pump goroutine.
	defer func() {
		cancel()
		pump.close()
	}()

	ok := true
	first := true
	for {
		wait := streamIdleTimeout
		if first {
			wait = firstChunkTimeout
		}
		r, got := pump.next(wait)
		if !got {
			if first {
				t.Errorf("%s: timed out after %s waiting for the first AudioChunk", label, firstChunkTimeout)
			} else {
				t.Errorf("%s: timed out after %s waiting for the next AudioChunk (after %d chunk(s))", label, streamIdleTimeout, sum.chunks)
			}
			return sum, false
		}
		if r.err != nil {
			if r.err == io.EOF {
				if first {
					t.Errorf("%s: stream ended with EOF before emitting any AudioChunk", label)
					return sum, false
				}
				break
			}
			if first {
				t.Errorf("%s: first Recv failed before any AudioChunk: %v", label, r.err)
			} else {
				t.Errorf("%s: Synthesize stream ended with error after %d chunk(s): %v (want clean EOF)", label, sum.chunks, r.err)
			}
			return sum, false
		}
		first = false
		if r.chunk == nil {
			t.Errorf("%s: chunk %d is nil", label, sum.chunks+1)
			return sum, false
		}
		if !validateAudioChunk(t, label, sum.chunks+1, r.chunk, &sum) {
			ok = false
			break
		}
		sum.chunks++
	}
	if ok && sum.chunks == 0 {
		t.Errorf("%s: stream ended without any chunk", label)
		ok = false
	}
	if ok && !sum.formatSeen {
		t.Errorf("%s: emitted no PCM chunks for a non-empty text request (got %d event-only chunk(s))", label, sum.chunks)
		ok = false
	}
	return sum, ok
}

func validateAudioChunk(t testing.TB, label string, idx int, ch *enginev1.AudioChunk, sum *synthSummary) bool {
	t.Helper()
	pcm := ch.GetPcm()

	// Event sanity applies to PCM-carrying and event-only chunks alike.
	if m := ch.GetMark(); m != nil {
		if m.GetName() == "" {
			t.Errorf("%s: chunk %d: IndexMark has an empty name", label, idx)
			return false
		}
		if len(pcm) == 0 && m.GetPcmOffset() != 0 {
			t.Errorf("%s: chunk %d: IndexMark pcm_offset = %d with empty pcm (want 0)", label, idx, m.GetPcmOffset())
			return false
		}
		if uint64(m.GetPcmOffset()) > uint64(len(pcm)) {
			t.Errorf("%s: chunk %d: IndexMark pcm_offset = %d exceeds chunk pcm length %d", label, idx, m.GetPcmOffset(), len(pcm))
			return false
		}
	}
	if p := ch.GetProgress(); p != nil && p.GetPercent() > 100 {
		t.Errorf("%s: chunk %d: Progress percent = %d (want 0..100)", label, idx, p.GetPercent())
		return false
	}

	if len(pcm) == 0 {
		// Event-only chunks may carry zero format fields and are not validated
		// against the PCM contract (ADR-0007 §2.5).
		if ch.GetMark() == nil && ch.GetProgress() == nil {
			t.Errorf("%s: chunk %d: empty AudioChunk (no pcm and no event); a chunk must carry PCM, an event, or both", label, idx)
			return false
		}
		return true
	}

	var bps int
	switch ch.GetFormat() {
	case enginev1.PCMFormat_PCM_S16LE:
		bps = 2
	case enginev1.PCMFormat_PCM_F32LE:
		bps = 4
	default:
		t.Errorf("%s: chunk %d: unknown PCM format %d (want PCM_S16LE=0 or PCM_F32LE=1)", label, idx, ch.GetFormat())
		return false
	}
	rate := ch.GetSampleRate()
	channels := ch.GetChannels()
	if channels != 1 {
		t.Errorf("%s: chunk %d: channels = %d, want 1 (mono is the only v1.2 channel layout)", label, idx, channels)
		return false
	}
	if rate == 0 {
		t.Errorf("%s: chunk %d: sample_rate = 0, want > 0", label, idx)
		return false
	}
	if len(pcm)%bps != 0 {
		t.Errorf("%s: chunk %d: pcm length %d is not a multiple of %d bytes (%s mono frame size)", label, idx, len(pcm), bps, formatName(ch.GetFormat()))
		return false
	}

	if !sum.formatSeen {
		sum.formatSeen = true
		sum.rate, sum.channels, sum.format = rate, channels, ch.GetFormat()
	} else if rate != sum.rate || channels != sum.channels || ch.GetFormat() != sum.format {
		t.Errorf("%s: chunk %d: stream format changed mid-utterance from %s to %s; one Synthesize call must use a constant (sample_rate, channels, format)",
			label, idx, formatDesc(sum.rate, sum.channels, sum.format), formatDesc(rate, channels, ch.GetFormat()))
		return false
	}
	sum.pcmChunks++
	sum.pcmBytes += len(pcm)
	return true
}

// --- Cancel ----------------------------------------------------------------

// checkCancel verifies cancellation conformance. Contract v1.3 (ADR-0014):
// Cancel RPC assertions run only for engines advertising supports_cancel=true;
// stream-context cancellation, bounded termination and subsequent synthesis
// are checked for every engine.
func checkCancel(t testing.TB, c enginev1.EngineServiceClient, obs *observeState, supportsCancel bool, voice, lang, finishedID string) {
	t.Helper()

	if supportsCancel {
		// Unknown ID: must answer accepted=false without error.
		unknownID := "voicego-enginetest-unknown-utterance"
		cancelExpectFalse(t, c, unknownID, "unknown utterance id")

		// Empty ID is also unknown.
		cancelExpectFalse(t, c, "", "empty utterance id")

		// A completed utterance reused as a Cancel target must return false.
		if finishedID != "" {
			cancelExpectFalse(t, c, finishedID, "already finished utterance id")
		}
	}

	// In-flight / bounded-cancellation check.
	longID := nextUtteranceID("cancel")
	req := &enginev1.SynthRequest{
		Text:        strings.Repeat("voicego enginetest cancel ", 40),
		Voice:       voice,
		Language:    lang,
		UtteranceId: longID,
		Kind:        enginev1.UtteranceKind_UTTERANCE_KIND_TEXT,
	}
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := c.Synthesize(ctx, req)
	if err != nil {
		cancel()
		t.Errorf("Cancel: long Synthesize failed to start: %v", err)
		return
	}
	pump := newStreamPump(stream)
	r, got := pump.next(firstChunkTimeout)
	if !got {
		cancel()
		pump.close()
		t.Errorf("Cancel: long Synthesize emitted no chunk within %s, so cancellation could not be exercised", firstChunkTimeout)
		return
	}
	if r.err != nil {
		cancel()
		pump.close()
		if r.err == io.EOF {
			// The engine finished faster than we could cancel: verify the reused
			// ID is rejected when Cancel is supported, and that a subsequent
			// utterance still works.
			if supportsCancel {
				cancelExpectFalse(t, c, longID, "finished utterance id (fast engine)")
			}
			checkSynthesizeAfterCancel(t, c, voice, lang)
			return
		}
		t.Errorf("Cancel: long Synthesize failed before cancellation: %v", r.err)
		return
	}

	if supportsCancel {
		// Cooperative Cancel RPC on the in-flight utterance: must return a
		// result without error; accepted is advisory.
		cctx, ccancel := context.WithTimeout(context.Background(), rpcTimeout)
		res, cerr := c.Cancel(cctx, &enginev1.CancelRequest{UtteranceId: longID})
		ccancel()
		if cerr != nil {
			t.Errorf("Cancel: in-flight Cancel(%q) returned error: %v", longID, cerr)
		} else if res == nil {
			t.Errorf("Cancel: in-flight Cancel(%q) returned nil CancelResult", longID)
		}
	}

	// Stream-context cancellation is the guaranteed stop mechanism for all
	// engines (including those advertising supports_cancel=false).
	cancelAt := time.Now()
	cancel()
	handlerDone := true
	if obs != nil {
		if !obs.waitDone(longID, cancelBound) {
			handlerDone = false
			t.Errorf("Cancel: Synthesize handler did not return within %s after its stream context was cancelled", cancelBound)
		}
	}
	deadline := cancelAt.Add(cancelBound)
	terminated := false
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		rr, ok := pump.next(rem)
		if !ok {
			break
		}
		if rr.err != nil {
			terminated = true
			break
		}
	}
	pump.close()
	if !terminated {
		t.Errorf("Cancel: Synthesize stream did not terminate within %s after its context was cancelled", cancelBound)
	}

	// Reusing the cancelled/finished ID must not be accepted. For black-box
	// clients the server may still be unwinding; assert only when we observed
	// handler completion (in-process).
	if supportsCancel && (obs == nil || handlerDone) {
		cancelExpectFalse(t, c, longID, "already cancelled utterance id")
	}

	checkSynthesizeAfterCancel(t, c, voice, lang)
}

// checkSynthesizeAfterCancel verifies a Cancel (or stream cancellation) never
// disturbs a subsequent utterance.
func checkSynthesizeAfterCancel(t testing.TB, c enginev1.EngineServiceClient, voice, lang string) {
	t.Helper()
	afterReq := &enginev1.SynthRequest{
		Text:        "voicego enginetest after cancel",
		Voice:       voice,
		Language:    lang,
		UtteranceId: nextUtteranceID("after-cancel"),
		Kind:        enginev1.UtteranceKind_UTTERANCE_KIND_TEXT,
	}
	if _, ok := checkSynthesize(t, c, "Synthesize (after Cancel)", afterReq); !ok {
		t.Errorf("Cancel: a subsequent Synthesize failed after cancellation (Cancel must never interrupt later utterances)")
	}
}

func cancelExpectFalse(t testing.TB, c enginev1.EngineServiceClient, id, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	defer cancel()
	res, err := c.Cancel(ctx, &enginev1.CancelRequest{UtteranceId: id})
	switch {
	case err != nil:
		t.Errorf("Cancel(%s, id=%q): RPC failed: %v", what, id, err)
	case res == nil:
		t.Errorf("Cancel(%s, id=%q): returned nil CancelResult", what, id)
	case res.GetAccepted():
		t.Errorf("Cancel(%s, id=%q): accepted = true, want false (only an in-flight utterance may be accepted)", what, id)
	}
}

// --- Shutdown --------------------------------------------------------------

func checkShutdown(t testing.TB, c enginev1.EngineServiceClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if _, err := c.Shutdown(ctx, &enginev1.Empty{}); err != nil {
		t.Errorf("Shutdown: RPC failed: %v", err)
	}
}

// --- Helpers ---------------------------------------------------------------

const engineNamePattern = "[A-Za-z0-9][A-Za-z0-9._-]*"

func isValidEngineName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		switch {
		case ok:
		case (c == '.' || c == '_' || c == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

// isCanonicalLanguageTag reports whether tag is a syntactically valid BCP-47
// tag in canonical form (equal to apitypes.NormalizeLanguageTag(tag)).
func isCanonicalLanguageTag(tag string) bool {
	if tag == "" || tag != apitypes.NormalizeLanguageTag(tag) {
		return false
	}
	parts := strings.Split(tag, "-")
	if len(parts) == 0 {
		return false
	}
	for i, p := range parts {
		if p == "" || len(p) > 8 {
			return false
		}
		for j := 0; j < len(p); j++ {
			c := p[j]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
				return false
			}
		}
		if i == 0 {
			if len(p) < 2 || len(p) > 8 {
				return false
			}
			for j := 0; j < len(p); j++ {
				c := p[j]
				if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
					return false
				}
			}
		}
	}
	return true
}

func languageDeclared(langs []*enginev1.Language, tag string) bool {
	for _, l := range langs {
		if l != nil && apitypes.MatchLanguage(l.GetCode(), tag) {
			return true
		}
	}
	return false
}

// isCanonicalPunctuation reports whether token is one of the canonical SSIP
// punctuation values accepted for EngineInfo.default_punctuation.
func isCanonicalPunctuation(token string) bool {
	switch token {
	case "none", "some", "most", "all":
		return true
	default:
		return false
	}
}

func hasSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == '\t' || r == '\n' || r == '\r' {
			return true
		}
	}
	return false
}

// isSemver accepts MAJOR.MINOR.PATCH with optional leading v, optional
// -prerelease and +build metadata. It is a conformance diagnostic, not a full
// semver implementation.
func isSemver(s string) bool {
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return false
	}
	core := s
	if i := strings.IndexByte(core, '+'); i >= 0 {
		if i == len(core)-1 {
			return false
		}
		core = core[:i]
	}
	if i := strings.IndexByte(core, '-'); i >= 0 {
		if i == len(core)-1 {
			return false
		}
		core = core[:i]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}

func pickSynthVoice(info *enginev1.EngineInfo, voices []*enginev1.Voice, langs []*enginev1.Language) (voice, lang string) {
	if info != nil {
		if dv := info.GetDefaultVoice(); dv != "" {
			for _, v := range voices {
				if v != nil && v.GetName() == dv {
					return v.GetName(), v.GetLanguage()
				}
			}
		}
	}
	if len(voices) > 0 && voices[0] != nil {
		return voices[0].GetName(), voices[0].GetLanguage()
	}
	if info != nil && info.GetDefaultLanguage() != "" {
		return "", info.GetDefaultLanguage()
	}
	for _, l := range langs {
		if l != nil && l.GetCode() != "" {
			return "", l.GetCode()
		}
	}
	return "", ""
}

func formatName(f enginev1.PCMFormat) string {
	switch f {
	case enginev1.PCMFormat_PCM_S16LE:
		return "S16LE"
	case enginev1.PCMFormat_PCM_F32LE:
		return "F32LE"
	default:
		return fmt.Sprintf("format(%d)", f)
	}
}

func formatDesc(rate, channels uint32, f enginev1.PCMFormat) string {
	return fmt.Sprintf("%dHz/%dch/%s", rate, channels, formatName(f))
}
