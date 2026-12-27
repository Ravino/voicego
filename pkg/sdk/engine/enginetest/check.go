package enginetest

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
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
	// binaryStartDiagnosticsTimeout bounds how long a failed start/handshake
	// waits for the plugin process and go-plugin's asynchronous stderr relay
	// to drain before formatting stderr diagnostics. Fast-exiting plugins drain
	// in milliseconds; the bound only guards a process that refuses to exit.
	binaryStartDiagnosticsTimeout = 2 * time.Second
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
func checkClient(run *checkRun, c enginev1.EngineServiceClient, obs *observeState, expectedBinaryName string) {
	run.rep.Helper()

	var info *enginev1.EngineInfo
	var langs []*enginev1.Language
	var voices []*enginev1.Voice

	// --- GetInfo ---
	info = checkGetInfo(run, c, expectedBinaryName)

	// --- ListLanguages ---
	langs = checkLanguages(run, c)

	// --- ListVoices (+ default/catalog membership) ---
	voices = checkVoices(run, c, info, langs)

	// --- Validate ---
	checkValidate(run, c, voices)

	// --- Synthesize: normal utterance ---
	voice, lang := pickSynthVoice(info, voices, langs)
	probes := probesForLanguage(run.probeText, lang, info.GetDefaultLanguage(), langs)
	finishedID := ""
	req := &enginev1.SynthRequest{
		Text:        probes.hello,
		Voice:       voice,
		Language:    lang,
		UtteranceId: nextUtteranceID("synth"),
		Kind:        enginev1.UtteranceKind_UTTERANCE_KIND_TEXT,
	}
	if _, ok := checkSynthesize(run, c, "Synthesize", req); ok {
		finishedID = req.UtteranceId
	}

	// --- Cancel ---
	checkCancel(run, c, obs, info.GetCaps().GetSupportsCancel(), voice, lang, probes, finishedID)

	// --- Shutdown (must be last: no RPC runs after it by contract) ---
	checkShutdown(run, c)
}

// --- GetInfo ---------------------------------------------------------------

func checkGetInfo(run *checkRun, c enginev1.EngineServiceClient, expectedBinaryName string) *enginev1.EngineInfo {
	run.rep.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, rpcTimeout)
	defer cancel()
	info, err := c.GetInfo(ctx, &enginev1.Empty{})
	if err != nil {
		run.errorf("GetInfo: RPC failed: %v", err)
		return nil
	}
	if info == nil {
		run.errorf("GetInfo: returned nil EngineInfo")
		return nil
	}

	name := info.GetName()
	switch {
	case name == "":
		run.errorf("GetInfo: EngineInfo.name is empty; it must equal the voicego-engine-<name> binary suffix")
	case !isValidEngineName(name):
		run.errorf("GetInfo: EngineInfo.name = %q is invalid; names must match %s", name, engineNamePattern)
	case expectedBinaryName != "" && name != expectedBinaryName:
		run.errorf("GetInfo: EngineInfo.name = %q, but the binary suffix is %q; they must match exactly (case-sensitive)", name, expectedBinaryName)
	}

	if got := info.GetProtocolVersion(); got != enginev1.ProtocolVersion {
		run.errorf("GetInfo: protocol_version = %d, want %d (protocol MAJOR mismatch; go-plugin handshake uses the same value)", got, enginev1.ProtocolVersion)
	}
	switch minor := info.GetProtocolMinor(); {
	case minor == 0:
		run.errorf("GetInfo: protocol_minor = 0 (not reported); plugins must report a truthful nonzero minor (SDK 1.3 reports %d)", enginev1.ProtocolMinor)
	case minor > enginev1.ProtocolMinor:
		run.logf("GetInfo: plugin protocol_minor %d is newer than this kit's %d; additive compatibility is assumed and the host withholds newer fields", minor, enginev1.ProtocolMinor)
	}

	if pv := info.GetPluginVersion(); pv == "" {
		run.errorf("GetInfo: plugin_version is empty; set the plugin binary's semver string")
	} else if !isSemver(pv) {
		run.errorf("GetInfo: plugin_version = %q is not a valid semver string (e.g. 1.0.0)", pv)
	}
	// library_version is free-form and may be empty for pure-Go engines.
	if sv := info.GetSdkVersion(); sv != "" && !isSemver(sv) {
		run.errorf("GetInfo: sdk_version = %q is not a valid semver string (use the SDK or leave it empty for raw gRPC plugins)", sv)
	}
	// Empty sdk_version is valid for raw gRPC (Route A) plugins (ADR-0007 §2.3).

	caps := info.GetCaps()
	if caps == nil {
		run.errorf("GetInfo: caps is nil; set Capabilities (SharingMode and capability bits)")
	} else {
		switch caps.GetSharingMode() {
		case enginev1.SharingMode_SHARING_SHARED, enginev1.SharingMode_SHARING_PER_CLIENT:
		default:
			run.errorf("GetInfo: caps.sharing_mode = %d is not a known SharingMode (want SHARING_SHARED or SHARING_PER_CLIENT)", caps.GetSharingMode())
		}
	}

	switch info.GetDefaultFormat() {
	case enginev1.PCMFormat_PCM_S16LE, enginev1.PCMFormat_PCM_F32LE:
	default:
		run.errorf("GetInfo: default_format = %d is not a known PCMFormat (want PCM_S16LE or PCM_F32LE)", info.GetDefaultFormat())
	}

	// v1.3 (ProtocolMinor 3): default_punctuation is empty (unspecified) or a
	// canonical SSIP punctuation token.
	if dp := info.GetDefaultPunctuation(); dp != "" && !isCanonicalPunctuation(dp) {
		run.errorf("GetInfo: default_punctuation = %q; want \"\" or one of none|some|most|all", dp)
	}
	return info
}

// --- ListLanguages ---------------------------------------------------------

func checkLanguages(run *checkRun, c enginev1.EngineServiceClient) []*enginev1.Language {
	run.rep.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, rpcTimeout)
	defer cancel()
	resp, err := c.ListLanguages(ctx, &enginev1.Empty{})
	if err != nil {
		run.errorf("ListLanguages: RPC failed: %v", err)
		return nil
	}
	if resp == nil {
		run.errorf("ListLanguages: returned nil LanguageList")
		return nil
	}
	langs := resp.GetLanguages()
	if len(langs) == 0 {
		run.errorf("ListLanguages: empty language catalog; at least one BCP-47 language is required")
		return nil
	}
	seen := make(map[string]string, len(langs))
	out := make([]*enginev1.Language, 0, len(langs))
	for i, l := range langs {
		if l == nil {
			run.errorf("ListLanguages: entry %d is nil", i)
			continue
		}
		code := l.GetCode()
		if code == "" {
			run.errorf("ListLanguages: entry %d has an empty code", i)
			continue
		}
		canonical := apitypes.NormalizeLanguageTag(code)
		if !isCanonicalLanguageTag(code) {
			run.errorf("ListLanguages: entry %d code %q is not a canonical BCP-47 tag (canonical form: %q)", i, code, canonical)
			continue
		}
		if prev, dup := seen[code]; dup {
			run.errorf("ListLanguages: duplicate language code %q (already declared as %q)", code, prev)
			continue
		}
		seen[code] = code
		out = append(out, l)
	}
	return out
}

// --- ListVoices ------------------------------------------------------------

func checkVoices(run *checkRun, c enginev1.EngineServiceClient, info *enginev1.EngineInfo, langs []*enginev1.Language) []*enginev1.Voice {
	run.rep.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, rpcTimeout)
	resp, err := c.ListVoices(ctx, &enginev1.ListVoicesRequest{})
	cancel()
	if err != nil {
		run.errorf("ListVoices: RPC failed: %v", err)
		return nil
	}
	if resp == nil {
		run.errorf("ListVoices: returned nil VoiceList")
		return nil
	}
	voices := resp.GetVoices()
	if len(voices) == 0 {
		run.errorf("ListVoices: empty voice catalog; at least one voice is required")
		return nil
	}

	seenNames := make(map[string]int, len(voices))
	seenVoiceKeys := make(map[[2]string]int, len(voices))
	out := make([]*enginev1.Voice, 0, len(voices))
	for i, v := range voices {
		if v == nil {
			run.errorf("ListVoices: entry %d is nil", i)
			continue
		}
		name := v.GetName()
		if name == "" {
			run.errorf("ListVoices: entry %d has an empty name", i)
			continue
		}
		if hasSpaceOrControl(name) {
			run.errorf("ListVoices: voice %q contains whitespace or control characters (SSIP LIST SYNTHESIS_VOICES is tab-delimited)", name)
			continue
		}
		vl := v.GetLanguage()
		normLang := apitypes.NormalizeLanguageTag(vl)
		key := [2]string{normLang, name}
		if prev, dup := seenVoiceKeys[key]; dup {
			run.errorf("ListVoices: duplicate voice name %q for language %q (entries %d and %d); voice names must be unique per (canonical language, exact name)", name, normLang, prev, i)
			continue
		}
		seenVoiceKeys[key] = i
		if _, exists := seenNames[name]; !exists {
			seenNames[name] = i
		}
		switch {
		case vl == "":
			run.errorf("ListVoices: voice %q has an empty language; it must be a declared BCP-47 language", name)
		case !isCanonicalLanguageTag(vl):
			run.errorf("ListVoices: voice %q language %q is not a canonical BCP-47 tag (canonical form: %q)", name, vl, apitypes.NormalizeLanguageTag(vl))
		case !languageDeclared(langs, vl):
			run.errorf("ListVoices: voice %q language %q is not present in ListLanguages", name, vl)
		}
		if hasControl(v.GetVariant()) {
			run.errorf("ListVoices: voice %q variant %q contains tab/newline/control characters", name, v.GetVariant())
		}
		switch g := v.GetGender(); g {
		case "", "male", "female":
		default:
			run.errorf("ListVoices: voice %q gender = %q; want \"male\", \"female\" or \"\"", name, g)
		}
		out = append(out, v)
	}

	// default_voice / default_language must exist in the catalog when non-empty.
	if info != nil {
		if dv := info.GetDefaultVoice(); dv != "" {
			if _, ok := seenNames[dv]; !ok {
				run.errorf("GetInfo: default_voice = %q is not in the voice catalog (ListVoices)", dv)
			}
		}
		if dl := info.GetDefaultLanguage(); dl != "" {
			if !languageDeclared(langs, dl) {
				run.errorf("GetInfo: default_language = %q is not in the language catalog (ListLanguages)", dl)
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
		fctx, fcancel := context.WithTimeout(run.ctx, rpcTimeout)
		fresp, ferr := c.ListVoices(fctx, &enginev1.ListVoicesRequest{Language: code})
		fcancel()
		if ferr != nil {
			run.errorf("ListVoices(%q): RPC failed: %v", code, ferr)
			continue
		}
		if fresp == nil {
			run.errorf("ListVoices(%q): returned nil VoiceList", code)
			continue
		}
		for _, v := range fresp.GetVoices() {
			if v == nil {
				run.errorf("ListVoices(%q): returned a nil voice", code)
				continue
			}
			if !apitypes.MatchLanguage(v.GetLanguage(), code) {
				run.errorf("ListVoices(%q): returned voice %q with language %q, which does not match the requested language", code, v.GetName(), v.GetLanguage())
			}
		}
	}
	return out
}

// --- Validate --------------------------------------------------------------

func checkValidate(run *checkRun, c enginev1.EngineServiceClient, voices []*enginev1.Voice) {
	run.rep.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, rpcTimeout)
	res, err := c.Validate(ctx, &enginev1.ValidateRequest{})
	cancel()
	switch {
	case err != nil:
		run.errorf("Validate: overall (empty) request failed: %v", err)
	case res == nil:
		run.errorf("Validate: overall (empty) request returned nil ValidationResult")
	case !res.GetValid():
		run.errorf("Validate: overall (empty) request returned valid=false (detail=%q missing=%v); the engine must pass its own overall check", res.GetDetail(), res.GetMissing())
	}

	// A catalog voice/language pair must validate for tools calling Validate.
	for _, v := range voices {
		if v == nil {
			continue
		}
		vctx, vcancel := context.WithTimeout(run.ctx, rpcTimeout)
		vres, verr := c.Validate(vctx, &enginev1.ValidateRequest{Voice: v.GetName(), Language: v.GetLanguage()})
		vcancel()
		switch {
		case verr != nil:
			run.errorf("Validate(voice=%q, language=%q): RPC failed: %v", v.GetName(), v.GetLanguage(), verr)
		case vres == nil:
			run.errorf("Validate(voice=%q, language=%q): returned nil ValidationResult", v.GetName(), v.GetLanguage())
		case !vres.GetValid():
			run.errorf("Validate(voice=%q, language=%q): catalog voice returned valid=false (detail=%q missing=%v)", v.GetName(), v.GetLanguage(), vres.GetDetail(), vres.GetMissing())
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

func (p *streamPump) next(ctx context.Context, timeout time.Duration) (recvResult, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-p.ch:
		return r, true
	case <-timer.C:
		return recvResult{}, false
	case <-ctx.Done():
		return recvResult{err: ctx.Err()}, true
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

func checkSynthesize(run *checkRun, c enginev1.EngineServiceClient, label string, req *enginev1.SynthRequest) (synthSummary, bool) {
	run.rep.Helper()
	var sum synthSummary
	ctx, cancel := context.WithTimeout(run.ctx, synthTimeout)
	stream, err := c.Synthesize(ctx, req)
	if err != nil {
		cancel()
		run.errorf("%s: Synthesize RPC failed to start: %v", label, err)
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
		r, got := pump.next(run.ctx, wait)
		if !got {
			if first {
				run.errorf("%s: timed out after %s waiting for the first AudioChunk", label, firstChunkTimeout)
			} else {
				run.errorf("%s: timed out after %s waiting for the next AudioChunk (after %d chunk(s))", label, streamIdleTimeout, sum.chunks)
			}
			return sum, false
		}
		if r.err != nil {
			if r.err == io.EOF {
				if first {
					run.errorf("%s: stream ended with EOF before emitting any AudioChunk", label)
					return sum, false
				}
				break
			}
			if first {
				run.errorf("%s: first Recv failed before any AudioChunk: %v", label, r.err)
			} else {
				run.errorf("%s: Synthesize stream ended with error after %d chunk(s): %v (want clean EOF)", label, sum.chunks, r.err)
			}
			return sum, false
		}
		first = false
		if r.chunk == nil {
			run.errorf("%s: chunk %d is nil", label, sum.chunks+1)
			return sum, false
		}
		if !validateAudioChunk(run, label, sum.chunks+1, r.chunk, &sum) {
			ok = false
			break
		}
		sum.chunks++
	}
	if ok && sum.chunks == 0 {
		run.errorf("%s: stream ended without any chunk", label)
		ok = false
	}
	if ok && !sum.formatSeen {
		run.errorf("%s: emitted no PCM chunks for a non-empty text request (got %d event-only chunk(s))", label, sum.chunks)
		ok = false
	}
	return sum, ok
}

func validateAudioChunk(run *checkRun, label string, idx int, ch *enginev1.AudioChunk, sum *synthSummary) bool {
	run.rep.Helper()
	pcm := ch.GetPcm()

	// Event sanity applies to PCM-carrying and event-only chunks alike.
	if m := ch.GetMark(); m != nil {
		if m.GetName() == "" {
			run.errorf("%s: chunk %d: IndexMark has an empty name", label, idx)
			return false
		}
		if len(pcm) == 0 && m.GetPcmOffset() != 0 {
			run.errorf("%s: chunk %d: IndexMark pcm_offset = %d with empty pcm (want 0)", label, idx, m.GetPcmOffset())
			return false
		}
		if uint64(m.GetPcmOffset()) > uint64(len(pcm)) {
			run.errorf("%s: chunk %d: IndexMark pcm_offset = %d exceeds chunk pcm length %d", label, idx, m.GetPcmOffset(), len(pcm))
			return false
		}
	}
	if p := ch.GetProgress(); p != nil && p.GetPercent() > 100 {
		run.errorf("%s: chunk %d: Progress percent = %d (want 0..100)", label, idx, p.GetPercent())
		return false
	}

	if len(pcm) == 0 {
		// Event-only chunks may carry zero format fields and are not validated
		// against the PCM contract (ADR-0007 §2.5).
		if ch.GetMark() == nil && ch.GetProgress() == nil {
			run.errorf("%s: chunk %d: empty AudioChunk (no pcm and no event); a chunk must carry PCM, an event, or both", label, idx)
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
		run.errorf("%s: chunk %d: unknown PCM format %d (want PCM_S16LE=0 or PCM_F32LE=1)", label, idx, ch.GetFormat())
		return false
	}
	rate := ch.GetSampleRate()
	channels := ch.GetChannels()
	if channels != 1 {
		run.errorf("%s: chunk %d: channels = %d, want 1 (mono is the only v1.2 channel layout)", label, idx, channels)
		return false
	}
	if rate == 0 {
		run.errorf("%s: chunk %d: sample_rate = 0, want > 0", label, idx)
		return false
	}
	if len(pcm)%bps != 0 {
		run.errorf("%s: chunk %d: pcm length %d is not a multiple of %d bytes (%s mono frame size)", label, idx, len(pcm), bps, formatName(ch.GetFormat()))
		return false
	}

	if !sum.formatSeen {
		sum.formatSeen = true
		sum.rate, sum.channels, sum.format = rate, channels, ch.GetFormat()
	} else if rate != sum.rate || channels != sum.channels || ch.GetFormat() != sum.format {
		run.errorf("%s: chunk %d: stream format changed mid-utterance from %s to %s; one Synthesize call must use a constant (sample_rate, channels, format)",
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
func checkCancel(run *checkRun, c enginev1.EngineServiceClient, obs *observeState, supportsCancel bool, voice, lang string, probes conformanceProbes, finishedID string) {
	run.rep.Helper()

	if supportsCancel {
		// Unknown ID: must answer accepted=false without error.
		unknownID := "voicego-enginetest-unknown-utterance"
		cancelExpectFalse(run, c, unknownID, "unknown utterance id")

		// Empty ID is also unknown.
		cancelExpectFalse(run, c, "", "empty utterance id")

		// A completed utterance reused as a Cancel target must return false.
		if finishedID != "" {
			cancelExpectFalse(run, c, finishedID, "already finished utterance id")
		}
	}

	// In-flight / bounded-cancellation check.
	longID := nextUtteranceID("cancel")
	req := &enginev1.SynthRequest{
		Text:        probes.cancel,
		Voice:       voice,
		Language:    lang,
		UtteranceId: longID,
		Kind:        enginev1.UtteranceKind_UTTERANCE_KIND_TEXT,
	}
	ctx, cancel := context.WithCancel(run.ctx)
	stream, err := c.Synthesize(ctx, req)
	if err != nil {
		cancel()
		run.errorf("Cancel: long Synthesize failed to start: %v", err)
		return
	}
	pump := newStreamPump(stream)
	r, got := pump.next(run.ctx, firstChunkTimeout)
	if !got {
		cancel()
		pump.close()
		run.errorf("Cancel: long Synthesize emitted no chunk within %s, so cancellation could not be exercised", firstChunkTimeout)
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
				cancelExpectFalse(run, c, longID, "finished utterance id (fast engine)")
			}
			checkSynthesizeAfterCancel(run, c, voice, lang, probes.after)
			return
		}
		run.errorf("Cancel: long Synthesize failed before cancellation: %v", r.err)
		return
	}

	if supportsCancel {
		// Cooperative Cancel RPC on the in-flight utterance: must return a
		// result without error; accepted is advisory.
		cctx, ccancel := context.WithTimeout(run.ctx, rpcTimeout)
		res, cerr := c.Cancel(cctx, &enginev1.CancelRequest{UtteranceId: longID})
		ccancel()
		if cerr != nil {
			run.errorf("Cancel: in-flight Cancel(%q) returned error: %v", longID, cerr)
		} else if res == nil {
			run.errorf("Cancel: in-flight Cancel(%q) returned nil CancelResult", longID)
		}
	}

	// Stream-context cancellation is the guaranteed stop mechanism for all
	// engines (including those advertising supports_cancel=false).
	cancelAt := time.Now()
	cancel()
	handlerDone := true
	if obs != nil {
		if !obs.waitDone(run.ctx, longID, cancelBound) {
			handlerDone = false
			run.errorf("Cancel: Synthesize handler did not return within %s after its stream context was cancelled", cancelBound)
		}
	}
	deadline := cancelAt.Add(cancelBound)
	terminated := false
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		rr, ok := pump.next(run.ctx, rem)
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
		run.errorf("Cancel: Synthesize stream did not terminate within %s after its context was cancelled", cancelBound)
	}

	// Reusing the cancelled/finished ID must not be accepted. For black-box
	// clients the server may still be unwinding; assert only when we observed
	// handler completion (in-process).
	if supportsCancel && (obs == nil || handlerDone) {
		cancelExpectFalse(run, c, longID, "already cancelled utterance id")
	}

	checkSynthesizeAfterCancel(run, c, voice, lang, probes.after)
}

// checkSynthesizeAfterCancel verifies a Cancel (or stream cancellation) never
// disturbs a subsequent utterance.
func checkSynthesizeAfterCancel(run *checkRun, c enginev1.EngineServiceClient, voice, lang, text string) {
	run.rep.Helper()
	afterReq := &enginev1.SynthRequest{
		Text:        text,
		Voice:       voice,
		Language:    lang,
		UtteranceId: nextUtteranceID("after-cancel"),
		Kind:        enginev1.UtteranceKind_UTTERANCE_KIND_TEXT,
	}
	if _, ok := checkSynthesize(run, c, "Synthesize (after Cancel)", afterReq); !ok {
		run.errorf("Cancel: a subsequent Synthesize failed after cancellation (Cancel must never interrupt later utterances)")
	}
}

func cancelExpectFalse(run *checkRun, c enginev1.EngineServiceClient, id, what string) {
	run.rep.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, rpcTimeout)
	defer cancel()
	res, err := c.Cancel(ctx, &enginev1.CancelRequest{UtteranceId: id})
	switch {
	case err != nil:
		run.errorf("Cancel(%s, id=%q): RPC failed: %v", what, id, err)
	case res == nil:
		run.errorf("Cancel(%s, id=%q): returned nil CancelResult", what, id)
	case res.GetAccepted():
		run.errorf("Cancel(%s, id=%q): accepted = true, want false (only an in-flight utterance may be accepted)", what, id)
	}
}

// --- Shutdown --------------------------------------------------------------

func checkShutdown(run *checkRun, c enginev1.EngineServiceClient) {
	run.rep.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, shutdownTimeout)
	defer cancel()
	if _, err := c.Shutdown(ctx, &enginev1.Empty{}); err != nil {
		run.errorf("Shutdown: RPC failed: %v", err)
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
					return v.GetName(), voiceLanguage(v.GetLanguage(), info, langs)
				}
			}
		}
	}
	if len(voices) > 0 && voices[0] != nil {
		return voices[0].GetName(), voiceLanguage(voices[0].GetLanguage(), info, langs)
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

// voiceLanguage prefers the voice's declared language, falling back to the
// engine default language and the first catalog language so probe selection
// still sees the engine's language when a catalog entry omits it.
func voiceLanguage(voiceLang string, info *enginev1.EngineInfo, langs []*enginev1.Language) string {
	if voiceLang != "" {
		return voiceLang
	}
	if info != nil && info.GetDefaultLanguage() != "" {
		return info.GetDefaultLanguage()
	}
	for _, l := range langs {
		if l != nil && l.GetCode() != "" {
			return l.GetCode()
		}
	}
	return ""
}

// conformanceProbes are the three Synthesize texts used by the kit.
type conformanceProbes struct {
	hello  string
	cancel string
	after  string
}

// probesForLanguage returns the Synthesize probe phrases for an engine: an
// explicit override wins; otherwise Russian catalog languages get Cyrillic
// phrases and everything else keeps the historical English phrases. This lets
// Russian-only native frontends pass install-time conformance instead of
// requiring --no-check. The English phrases are kept byte-identical for
// compatibility with existing helpers and fixtures.
func probesForLanguage(override, lang, defaultLang string, langs []*enginev1.Language) conformanceProbes {
	if override != "" {
		return conformanceProbes{
			hello:  override,
			cancel: strings.Repeat(override+" ", 40),
			after:  override,
		}
	}
	candidates := []string{lang, defaultLang}
	for _, l := range langs {
		if l != nil {
			candidates = append(candidates, l.GetCode())
		}
	}
	for _, candidate := range candidates {
		if primaryLanguage(candidate) == "ru" {
			return conformanceProbes{
				hello:  "Проверка синтеза речи",
				cancel: strings.Repeat("проверка синтеза речи ", 40),
				after:  "Проверка после отмены",
			}
		}
	}
	return conformanceProbes{
		hello:  "voicego enginetest hello",
		cancel: strings.Repeat("voicego enginetest cancel ", 40),
		after:  "voicego enginetest after cancel",
	}
}

func primaryLanguage(tag string) string {
	tag = strings.TrimSpace(strings.ToLower(tag))
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return tag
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
