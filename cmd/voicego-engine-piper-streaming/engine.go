package main

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	ssmlpkg "voicego/pkg/api/ssml"
	enginesdk "voicego/pkg/sdk/engine"
)

// engineName MUST equal the <name> in the binary voicego-engine-<name>.
const engineName = "piper-streaming"

// pluginVersion is the semver of this plugin binary.
const pluginVersion = "1.0.1"

// shutdownWait bounds how long Shutdown waits for the serializer goroutine.
const shutdownWait = 5 * time.Second

// queuePurgeWindow mirrors the piper plugin's live-tail width on dequeue.
const queuePurgeWindow int64 = 2

type piperEngine struct {
	logger  *slog.Logger
	backend backend
	cfg     *parsedConfig

	libVersion       string
	catalog          *catalog
	resolvedModelDir string

	mu  sync.Mutex
	lru *lazyVoiceCache

	cancelMu  sync.Mutex
	activeCmd *synthCmd

	cmdCh          chan *synthCmd
	quitCh         chan struct{}
	serializerDone chan struct{}

	closed  atomic.Bool
	started atomic.Bool

	latestEpoch atomic.Int64
	warner      unsupportedKnobWarner
}

type synthCmd struct {
	ctx   context.Context
	req   *enginev1.SynthRequest
	sink  enginesdk.Sink
	done  chan error
	trace *traceCtx
	epoch int64
}

var _ enginesdk.Engine = (*piperEngine)(nil)

func newEngine(cfg *parsedConfig, logger *slog.Logger) *piperEngine {
	if logger == nil {
		logger = slog.Default()
	}
	if defaultBackendCtor == nil {
		panic("piper-streaming: no backend constructor registered (build tag misconfiguration)")
	}
	return &piperEngine{
		logger:         logger,
		backend:        defaultBackendCtor(logger),
		cfg:            cfg,
		libVersion:     "unknown",
		lru:            newLazyVoiceCache(defaultVoiceLRUCap),
		cmdCh:          make(chan *synthCmd),
		quitCh:         make(chan struct{}),
		serializerDone: make(chan struct{}),
	}
}

func (e *piperEngine) init() error {
	dir := resolveModelsPath(e.cfg.modelsPath)
	if dir == "" {
		if e.cfg.modelsPath != "" {
			return fmt.Errorf("%w: configured models_path %q does not exist or is not a directory",
				ErrPluginInit, e.cfg.modelsPath)
		}
		return fmt.Errorf("%w: models_path not set and no candidate exists (tried: %v)",
			ErrPluginInit, modelsPathCandidates)
	}
	bundles, err := scanModelsPath(dir, e.logger)
	if err != nil {
		return err
	}
	if len(bundles) == 0 {
		return fmt.Errorf("%w: no usable split streaming bundles under %q (need encoder.onnx, decoder.onnx, tokens.txt, one *.onnx.json, split.json, espeak-ng-data/)",
			ErrPluginInit, dir)
	}
	e.resolvedModelDir = dir
	e.catalog = newCatalog(bundles)
	if v := e.backend.version(); v != "" {
		e.libVersion = v
	}
	if e.cfg.defaultVoice != "" && !e.catalog.hasVoice(e.cfg.defaultVoice) {
		return fmt.Errorf("%w: default_voice %q not in catalogue from models_path %q",
			ErrPluginInit, e.cfg.defaultVoice, dir)
	}
	e.logger.Info("piper-streaming: catalogue ready",
		"models_path", dir, "bundles", len(bundles),
		"languages", len(e.catalog.listLanguages()),
		"num_threads", e.cfg.numThreads, "load", e.cfg.load)
	e.warnSuboptimalConfig()
	e.preloadVoices()
	go e.serializerLoop()
	e.started.Store(true)
	return nil
}

func (e *piperEngine) preloadVoices() {
	if e.cfg.load != "eager" && len(e.cfg.preloadVoices) == 0 {
		return
	}
	var want []string
	if len(e.cfg.preloadVoices) > 0 {
		want = append(want, e.cfg.preloadVoices...)
	} else if e.cfg.preloadDefault {
		if e.cfg.defaultVoice != "" {
			want = []string{e.cfg.defaultVoice}
		} else if all := e.catalog.listVoices(""); len(all) > 0 {
			want = []string{all[0].GetName()}
		}
	}
	if len(want) == 0 {
		return
	}
	e.logger.Info("piper-streaming: preloading voices", "voices", want, "count", len(want))
	for _, name := range want {
		bundle := e.catalog.bundleFor(name)
		if bundle == nil {
			e.logger.Warn("piper-streaming: preload skip — voice not in catalogue", "voice", name)
			continue
		}
		t0 := time.Now()
		_, err := e.lru.getOrOpenLocked(name, func() (handle, error) {
			return e.backend.open(e.openSpecFor(bundle))
		})
		if err != nil {
			e.logger.Warn("piper-streaming: preload failed — voice will lazy-load on first SPEAK",
				"voice", name, "err", err, "load_dur", time.Since(t0))
			continue
		}
		e.logger.Info("piper-streaming: preloaded voice", "voice", name, "load_dur", time.Since(t0))
	}
}

func (e *piperEngine) openSpecFor(b *voiceBundle) openSpec {
	return openSpec{
		VoiceName:   b.Name,
		EncoderPath: b.EncoderPath,
		DecoderPath: b.DecoderPath,
		TokensPath:  b.TokensPath,
		SidecarPath: b.SidecarPath,
		SplitPath:   b.SplitPath,
		DataDir:     b.DataDir,
		NumThreads:  e.cfg.numThreads,
		Sidecar:     b.Sidecar,
		Split:       b.Split,
	}
}

func (e *piperEngine) warnSuboptimalConfig() {
	numCPU := runtime.NumCPU()
	if e.cfg.numThreads < numCPU/2 {
		e.logger.Warn("piper-streaming: num_threads underutilises CPU",
			"num_threads", e.cfg.numThreads, "num_cpu", numCPU, "default", defaultNumThreads)
	}
}

func (e *piperEngine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  pluginVersion,
		LibraryVersion: e.libVersion,
		Caps: &enginev1.Capabilities{
			SupportsCancel:       true,
			SupportsIndexMarks:   false,
			SupportsSsml:         false,
			SupportsProgress:     false,
			ReentrantSynthesis:   false,
			SharingMode:          enginev1.SharingMode_SHARING_SHARED,
			SupportsPunctuation:  false,
			SupportsCapLetRecogn: false,
			SupportsPitchRange:   false,
			SupportsVoiceType:    false,
			SupportsSpelling:     false,
		},
		DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:       e.cfg.defaultVoice,
		DefaultLanguage:    e.cfg.defaultLanguage,
		DefaultPunctuation: "",
	}, nil
}

func (e *piperEngine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return e.catalog.listLanguages(), nil
}

func (e *piperEngine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	return e.catalog.listVoices(language), nil
}

func (e *piperEngine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	voice := req.GetVoice()
	lang := req.GetLanguage()
	if voice == "" && lang == "" {
		if len(e.catalog.listVoices("")) == 0 {
			return &enginev1.ValidationResult{
				Valid:   false,
				Detail:  fmt.Sprintf("piper-streaming: empty voice catalogue (models_path=%q)", e.resolvedModelDir),
				Missing: []string{"piper-streaming split model bundles"},
			}, nil
		}
		return &enginev1.ValidationResult{Valid: true}, nil
	}
	var missing []string
	if lang != "" && !e.catalog.hasLanguage(lang) {
		missing = append(missing, "language "+lang)
	}
	if voice != "" && !e.catalog.hasVoice(voice) {
		missing = append(missing, "voice "+voice)
	}
	if len(missing) > 0 {
		return &enginev1.ValidationResult{
			Valid:   false,
			Detail:  fmt.Sprintf("piper-streaming: not in catalogue: voice=%q language=%q", voice, lang),
			Missing: missing,
		}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *piperEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if e.closed.Load() {
		return ErrClosed
	}
	e.logger.Debug("piper-streaming: received SynthRequest",
		"voice", req.GetVoice(), "lang", req.GetLanguage(),
		"text_len", len(req.GetText()), "ssml_flag", req.GetSsml())
	if tracePiperTextEnabled {
		e.logger.Debug("piper-streaming: raw text bytes received",
			"voice", req.GetVoice(), "text", req.GetText())
	}
	tr := newTraceCtx(req.GetText(), req.GetVoice())
	tr.stage(e.logger, "synth_enter")
	epoch := e.latestEpoch.Add(1)
	cmd := &synthCmd{ctx: ctx, req: req, sink: sink, done: make(chan error, 1), trace: tr, epoch: epoch}
	// Enqueue waits on backpressure and shutdown, not ctx: an already-cancelled
	// ctx must still reach the serializer so serveCmd's cold-load grace can
	// decide whether to honour the cancel or run to completion (mirrors the
	// piper plugin's 2026-06-07 cold-load fix). The wait loop below observes
	// ctx promptly and drains cmd.done in the background.
	select {
	case e.cmdCh <- cmd:
		tr.stage(e.logger, "cmd_enqueued")
	case <-e.quitCh:
		return ErrClosed
	}
	select {
	case err := <-cmd.done:
		return err
	case <-ctx.Done():
		go func() { <-cmd.done }()
		return ctx.Err()
	}
}

func (e *piperEngine) Cancel(_ context.Context, utteranceID string) (bool, error) {
	if utteranceID == "" {
		return false, nil
	}
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	cmd := e.activeCmd
	if cmd == nil || cmd.req.GetUtteranceId() != utteranceID {
		return false, nil
	}
	if cmd.ctx.Err() != nil {
		e.activeCmd = nil
		return false, nil
	}
	e.activeCmd = nil
	return true, nil
}

func (e *piperEngine) Shutdown(_ context.Context) error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(e.quitCh)
	exited := true
	if e.started.Load() {
		select {
		case <-e.serializerDone:
		case <-time.After(shutdownWait):
			e.logger.Warn("piper-streaming: serializer did not exit within deadline", "deadline", shutdownWait)
			exited = false
		}
	}
	if !exited {
		// The serializer is still blocked in generate/WritePCM holding e.mu
		// (for example a stalled sink); do not block shutdown forever waiting
		// for that lock. The process teardown reclaims native sessions.
		return nil
	}
	e.mu.Lock()
	e.lru.closeAllLocked()
	e.mu.Unlock()
	return nil
}

func (e *piperEngine) serializerLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(e.serializerDone)
	for {
		select {
		case cmd := <-e.cmdCh:
			if cmd.epoch < e.latestEpoch.Load()-queuePurgeWindow {
				cmd.trace.stage(e.logger, "serializer_purge_stale")
				cmd.done <- ErrSuperseded
				continue
			}
			e.serveCmd(cmd)
		case <-e.quitCh:
			e.drainCmdCh()
			return
		}
	}
}

func (e *piperEngine) serveCmd(cmd *synthCmd) {
	cmd.trace.stage(e.logger, "serializer_dequeue")
	cleanText := cmd.req.GetText()
	if cmd.req.GetSsml() {
		cleanText = ssmlpkg.Strip(cleanText)
	}
	cleanText = sanitizeForStreaming(cleanText)
	cleanText = streamingKindText(cleanText, int32(cmd.req.GetKind()))
	cmd.trace.stage(e.logger, "sanitize_done")
	e.warner.warnRequestParams(e.logger, cmd.req.GetPunctuation(), cmd.req.GetCapLetRecogn(),
		cmd.req.GetPitchRange(), cmd.req.GetVoiceType(), cmd.req.GetSpelling())

	e.mu.Lock()
	defer e.mu.Unlock()
	e.armCancel(cmd)
	defer e.disarmCancel(cmd)

	voice := cmd.req.GetVoice()
	if voice == "" {
		if lang := cmd.req.GetLanguage(); lang != "" {
			if vs := e.catalog.listVoices(lang); len(vs) > 0 {
				voice = vs[0].GetName()
			}
		}
	}
	if voice == "" {
		voice = e.cfg.defaultVoice
	}
	if voice == "" {
		all := e.catalog.listVoices("")
		if len(all) == 0 {
			cmd.done <- fmt.Errorf("%w: catalogue empty", ErrModelNotFound)
			return
		}
		voice = all[0].GetName()
	}
	hit := e.lru.isResidentLocked(voice)
	if hit && cmd.ctx.Err() != nil {
		cmd.done <- cmd.ctx.Err()
		return
	}
	e.logger.Debug("piper-streaming: setVoice → native", "name", voice)
	bundle := e.catalog.bundleFor(voice)
	if bundle == nil {
		cmd.done <- fmt.Errorf("%w: %s", ErrModelNotFound, voice)
		return
	}
	var loadDur time.Duration
	h, err := e.lru.getOrOpenLocked(voice, func() (handle, error) {
		t0 := time.Now()
		h, err := e.backend.open(e.openSpecFor(bundle))
		loadDur = time.Since(t0)
		return h, err
	})
	if err != nil {
		cmd.done <- err
		return
	}
	if hit {
		cmd.trace.stage(e.logger, "lru_hit")
	} else {
		cmd.trace.stageDur(e.logger, "lru_miss_model_load_done", loadDur)
	}

	np := mapParams(cmd.req.GetRate(), cmd.req.GetPitch(), cmd.req.GetVolume())
	e.warner.warnIfSeen(e.logger, np)

	synthCtx := cmd.ctx
	coldLoad := !hit
	if coldLoad {
		graceCtx, graceCancel := context.WithTimeout(context.WithoutCancel(cmd.ctx), coldLoadGrace)
		defer graceCancel()
		synthCtx = graceCtx
	}
	rate := h.sampleRate()
	gain := np.Gain
	var emitErr error
	firstCallbackSeen := false
	firstWriteSeen := false
	cmd.trace.stage(e.logger, "generate_start")

	gerr := h.generate(synthCtx, cleanText, np.Speed, func(samples []float32) bool {
		if !firstCallbackSeen {
			firstCallbackSeen = true
			cmd.trace.stageBytes(e.logger, "first_pcm_callback", len(samples)*4)
		}
		if coldLoad && cmd.ctx.Err() != nil && e.latestEpoch.Load() != cmd.epoch {
			emitErr = ErrSuperseded
			return false
		}
		if err := synthCtx.Err(); err != nil {
			emitErr = err
			return false
		}
		sliceN := emitSliceSamples(rate)
		for off := 0; off < len(samples); off += sliceN {
			if coldLoad && cmd.ctx.Err() != nil && e.latestEpoch.Load() != cmd.epoch {
				emitErr = ErrSuperseded
				return false
			}
			if err := synthCtx.Err(); err != nil {
				emitErr = err
				return false
			}
			end := off + sliceN
			if end > len(samples) {
				end = len(samples)
			}
			pcm := float32ToS16LEGain(samples[off:end], gain)
			if err := cmd.sink.WritePCM(pcm, rate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				emitErr = err
				return false
			}
			if !firstWriteSeen {
				firstWriteSeen = true
				cmd.trace.stageBytes(e.logger, "first_write_pcm", len(pcm))
			}
		}
		return true
	})
	switch {
	case emitErr != nil:
		cmd.done <- emitErr
	case gerr != nil:
		cmd.done <- gerr
	default:
		cmd.done <- nil
	}
}

func (e *piperEngine) armCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	e.activeCmd = cmd
	e.cancelMu.Unlock()
}

func (e *piperEngine) disarmCancel(cmd *synthCmd) {
	e.cancelMu.Lock()
	if e.activeCmd == cmd {
		e.activeCmd = nil
	}
	e.cancelMu.Unlock()
}

func (e *piperEngine) drainCmdCh() {
	for {
		select {
		case cmd := <-e.cmdCh:
			cmd.done <- ErrClosed
		default:
			return
		}
	}
}

func float32ToS16LE(samples []float32) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		switch {
		case s > 1:
			s = 1
		case s < -1:
			s = -1
		}
		v := int16(s * 32767)
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

func float32ToS16LEGain(samples []float32, gain float32) []byte {
	if gain == 1.0 {
		return float32ToS16LE(samples)
	}
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		s *= gain
		switch {
		case s > 1:
			s = 1
		case s < -1:
			s = -1
		}
		v := int16(s * 32767)
		out[2*i] = byte(v)
		out[2*i+1] = byte(v >> 8)
	}
	return out
}

type lazyVoiceCache struct {
	cap     int
	order   *list.List
	entries map[string]*cacheEntry
}

type cacheEntry struct {
	name string
	h    handle
	elem *list.Element
}

func newLazyVoiceCache(cap int) *lazyVoiceCache {
	if cap < 1 {
		cap = 1
	}
	return &lazyVoiceCache{cap: cap, order: list.New(), entries: make(map[string]*cacheEntry)}
}

func (c *lazyVoiceCache) isResidentLocked(name string) bool {
	_, ok := c.entries[name]
	return ok
}

func (c *lazyVoiceCache) getOrOpenLocked(name string, open func() (handle, error)) (handle, error) {
	if ent, ok := c.entries[name]; ok {
		c.order.MoveToFront(ent.elem)
		return ent.h, nil
	}
	h, err := open()
	if err != nil {
		return nil, err
	}
	ent := &cacheEntry{name: name, h: h}
	ent.elem = c.order.PushFront(ent)
	c.entries[name] = ent
	for c.order.Len() > c.cap {
		back := c.order.Back()
		if back == nil {
			break
		}
		old := back.Value.(*cacheEntry)
		c.order.Remove(back)
		delete(c.entries, old.name)
		old.h.close()
	}
	return h, nil
}

func (c *lazyVoiceCache) closeAllLocked() {
	for el := c.order.Front(); el != nil; el = c.order.Front() {
		ent := el.Value.(*cacheEntry)
		c.order.Remove(el)
		delete(c.entries, ent.name)
		ent.h.close()
	}
}
