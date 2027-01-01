package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// assetMarkerName is the catalog asset-install marker written by
// `voicego plugin install` at the installed asset root (internal/pluginmgr
// AssetMarkerName). It is owned by the CLI, not the bundle, and must be
// tolerated as a regular file at the bundle root. Kept local because engine
// plugin binaries must not import the CLI's internal packages; catalog_test.go
// pins the literal value.
const assetMarkerName = ".voicego-asset.json"

// VITS frame geometry and phoneme symbols validated by the legacy catalog
// scanner. The native wrapper owns the actual model validation at runtime; the
// stub build keeps the on-disk scanner and these constants for local tests.
const hopLength = 256

// Scheduler budget constants mirrored from the wrapper (ADR-0020): context
// frames must fit within 12. The stub scanner validates qualified bundles with
// the same limits.
const scheduleMaxActive = 12

type scheduleError string

func (e scheduleError) Error() string { return string(e) }

const errScheduleContext = scheduleError("split.json context_frames exceeds piper-streaming scheduler budget (12)")

func validateScheduleBudget(contextFrames int) error {
	if contextFrames < 0 || contextFrames > scheduleMaxActive {
		return errScheduleContext
	}
	return nil
}

// saneFloat rejects NaN/Inf from untrusted sidecars.
func saneFloat(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

const (
	phonemeIDPad = "_"
	phonemeIDBOS = "^"
	phonemeIDEOS = "$"
)

// catalog is the engine's cached, wire-code-keyed view of the streaming voice
// catalogue. It is built once during init from the models_path scan and is
// read-only afterwards, so Languages/Voices/hasLanguage/hasVoice are lock-free.
type catalog struct {
	languages      []*enginev1.Language
	voicesByLang   map[string][]*enginev1.Voice
	allVoices      []*enginev1.Voice
	bundlesByVoice map[string]*voiceBundle
}

// voiceBundle is one validated split streaming bundle on disk. All paths are
// absolute and all metadata is already validated. The default stub backend
// uses this metadata; the real native backend delegates scanning and model
// loading to the external wrapper, which returns the catalogue as JSON.
type voiceBundle struct {
	Name        string
	BundleDir   string
	EncoderPath string
	DecoderPath string
	TokensPath  string
	SidecarPath string
	SplitPath   string
	DataDir     string
	Language    string
	Country     string
	SampleRate  uint32
	Sidecar     *modelSidecar
	Split       *splitManifest
}

// modelSidecar is the validated subset of <voice>.onnx.json used by the stub
// catalogue scanner and wrapper JSON parsing.
type modelSidecar struct {
	Audio struct {
		SampleRate int    `json:"sample_rate"`
		Quality    string `json:"quality"`
	} `json:"audio"`
	Espeak struct {
		Voice string `json:"voice"`
	} `json:"espeak"`
	Inference struct {
		NoiseScale  float64 `json:"noise_scale"`
		LengthScale float64 `json:"length_scale"`
		NoiseW      float64 `json:"noise_w"`
	} `json:"inference"`
	PhonemeIDMap map[string][]int64 `json:"phoneme_id_map"`
	NumSymbols   int                `json:"num_symbols"`
	Language     struct {
		Code   string `json:"code"`
		Family string `json:"family"`
		Region string `json:"region"`
	} `json:"language"`
}

// splitFileRecord describes one file checksum in split.json.
type splitFileRecord struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// splitManifest is the strict split.json schema validated at scan time. Extra
// fields written by the splitter/qualifier are tolerated; required fields are
// checked explicitly in validateSplitManifest.
type splitManifest struct {
	SchemaVersion int `json:"schema_version"`
	Splitter      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Method  string `json:"method"`
	} `json:"splitter"`
	Source struct {
		Voice string          `json:"voice"`
		ONNX  splitFileRecord `json:"onnx"`
	} `json:"source"`
	Assets struct {
		Encoder splitFileRecord `json:"encoder"`
		Decoder splitFileRecord `json:"decoder"`
	} `json:"assets"`
	Model struct {
		LatentName  string  `json:"latent_name"`
		HopLength   int     `json:"hop_length"`
		SampleRate  float64 `json:"sample_rate"`
		FrameRateHz float64 `json:"frame_rate_hz"`
	} `json:"model"`
	Streaming struct {
		ContextFrames         int             `json:"context_frames"`
		ContextFramesRequired *int            `json:"context_frames_required"`
		ContextProbe          json.RawMessage `json:"context_probe"`
	} `json:"streaming"`
	Qualification struct {
		Status string          `json:"status"`
		Checks json.RawMessage `json:"checks"`
		Failed json.RawMessage `json:"failed"`
	} `json:"qualification"`
}

// scanModelsPath walks dir for piper-streaming split bundles and returns a
// deterministic name-sorted slice. The root itself is also a candidate so a
// single-bundle models_path works. Invalid candidates are skipped and logged
// with a WARN; errors are returned only for an unreadable/non-directory root.
func scanModelsPath(dir string, logger *slog.Logger) ([]voiceBundle, error) {
	if logger == nil {
		logger = slog.Default()
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: stat models_path %q: %w", ErrPluginInit, dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: models_path %q is not a directory", ErrPluginInit, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: read models_path %q: %w", ErrPluginInit, dir, err)
	}
	if b, err := loadVoiceBundle(dir); err == nil {
		return []voiceBundle{b}, nil
	} else if hasBundleMarkers(dir) {
		logger.Warn("piper-streaming: models_path looks like a bundle but is unusable",
			"dir", dir, "err", err)
	}
	var candidates []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != "espeak-ng-data" {
			candidates = append(candidates, filepath.Join(dir, e.Name()))
		}
	}
	var bundles []voiceBundle
	seen := make(map[string]struct{})
	for _, c := range candidates {
		b, err := loadVoiceBundle(c)
		if err != nil {
			// Do not warn for the root candidate when it is simply a container
			// directory of bundles; warn for subdirs and for non-empty root
			// candidate failures.
			logger.Warn("piper-streaming: skipping unusable model bundle",
				"dir", c, "err", err)
			continue
		}
		if _, dup := seen[b.Name]; dup {
			logger.Warn("piper-streaming: skipping duplicate voice bundle", "voice", b.Name, "dir", c)
			continue
		}
		seen[b.Name] = struct{}{}
		bundles = append(bundles, b)
	}
	sort.Slice(bundles, func(i, j int) bool { return bundles[i].Name < bundles[j].Name })
	return bundles, nil
}

// hasBundleMarkers reports whether dir visibly looks like a bundle, used to
// avoid log noise for container directories.
func hasBundleMarkers(dir string) bool {
	for _, name := range []string{"encoder.onnx", "decoder.onnx", "tokens.txt", "split.json", "espeak-ng-data"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// loadVoiceBundle validates one candidate directory end to end.
func loadVoiceBundle(dir string) (voiceBundle, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return voiceBundle{}, fmt.Errorf("abs: %w", err)
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return voiceBundle{}, fmt.Errorf("read dir: %w", err)
	}
	var sidecars []string
	for _, de := range entries {
		name := de.Name()
		if de.Type()&os.ModeSymlink != 0 {
			return voiceBundle{}, fmt.Errorf("symlink not allowed at bundle root: %s", name)
		}
		switch {
		case name == "espeak-ng-data":
			if !de.IsDir() {
				return voiceBundle{}, fmt.Errorf("espeak-ng-data is not a directory")
			}
		case name == "encoder.onnx" || name == "decoder.onnx" || name == "tokens.txt" || name == "split.json":
			if de.IsDir() || de.Type()&os.ModeType != 0 {
				return voiceBundle{}, fmt.Errorf("required file %s is not a regular file", name)
			}
		case name == assetMarkerName:
			if de.IsDir() || de.Type()&os.ModeType != 0 {
				return voiceBundle{}, fmt.Errorf("asset marker %s is not a regular file", name)
			}
		case strings.HasSuffix(name, ".onnx.json"):
			if de.IsDir() || de.Type()&os.ModeType != 0 {
				return voiceBundle{}, fmt.Errorf("sidecar %s is not a regular file", name)
			}
			sidecars = append(sidecars, name)
		case strings.HasSuffix(name, ".onnx"):
			return voiceBundle{}, fmt.Errorf("unexpected .onnx file %q (want encoder.onnx and decoder.onnx)", name)
		default:
			return voiceBundle{}, fmt.Errorf("unexpected entry %q at bundle root", name)
		}
	}
	if len(sidecars) != 1 {
		return voiceBundle{}, fmt.Errorf("expected exactly one *.onnx.json sidecar, got %d", len(sidecars))
	}
	// Required regular files.
	reqFiles := map[string]string{
		"encoder.onnx": filepath.Join(absDir, "encoder.onnx"),
		"decoder.onnx": filepath.Join(absDir, "decoder.onnx"),
		"tokens.txt":   filepath.Join(absDir, "tokens.txt"),
		"split.json":   filepath.Join(absDir, "split.json"),
	}
	for name, p := range reqFiles {
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() {
			return voiceBundle{}, fmt.Errorf("missing or non-regular required file %s", name)
		}
	}
	// Forbid archives inside bundles (ADR generic_tree forbidden "*.tar*").
	if err := rejectArchiveEntries(absDir); err != nil {
		return voiceBundle{}, err
	}
	// espeak-ng-data directory with required runtime data. Walk the whole tree
	// so symlinks or special files anywhere inside cannot escape the bundle.
	dataDir := filepath.Join(absDir, "espeak-ng-data")
	st, err := os.Lstat(dataDir)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return voiceBundle{}, fmt.Errorf("missing espeak-ng-data directory")
	}
	if err := filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink not allowed in espeak-ng-data: %s", strings.TrimPrefix(p, dataDir+string(filepath.Separator)))
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeType != 0 {
			return fmt.Errorf("non-regular entry in espeak-ng-data: %s", strings.TrimPrefix(p, dataDir+string(filepath.Separator)))
		}
		return nil
	}); err != nil {
		return voiceBundle{}, err
	}
	for _, f := range []string{"phondata", "phonindex", "phontab", "intonations"} {
		fst, err := os.Lstat(filepath.Join(dataDir, f))
		if err != nil || !fst.Mode().IsRegular() {
			return voiceBundle{}, fmt.Errorf("espeak-ng-data missing %s", f)
		}
	}

	sidecarName := sidecars[0]
	voice := strings.TrimSuffix(sidecarName, ".onnx.json")
	if voice == "" || strings.ContainsAny(voice, `/\`) {
		return voiceBundle{}, fmt.Errorf("invalid sidecar name %q", sidecarName)
	}
	sidecarPath := filepath.Join(absDir, sidecarName)
	sidecar, err := loadSidecar(sidecarPath)
	if err != nil {
		return voiceBundle{}, err
	}
	tokensPath := filepath.Join(absDir, "tokens.txt")
	if err := validateTokens(tokensPath, sidecar.PhonemeIDMap); err != nil {
		return voiceBundle{}, err
	}
	split, err := loadSplitManifest(filepath.Join(absDir, "split.json"), absDir, voice)
	if err != nil {
		return voiceBundle{}, err
	}
	// model sample rate must agree with the sidecar audio rate.
	if int(split.Model.SampleRate) != sidecar.Audio.SampleRate || split.Model.SampleRate != float64(sidecar.Audio.SampleRate) {
		return voiceBundle{}, fmt.Errorf("split.json model.sample_rate %v disagrees with sidecar %d", split.Model.SampleRate, sidecar.Audio.SampleRate)
	}
	if err := validateScheduleBudget(split.Streaming.ContextFrames); err != nil {
		return voiceBundle{}, err
	}

	b := voiceBundle{
		Name:        voice,
		BundleDir:   absDir,
		EncoderPath: reqFiles["encoder.onnx"],
		DecoderPath: reqFiles["decoder.onnx"],
		TokensPath:  tokensPath,
		SidecarPath: sidecarPath,
		SplitPath:   reqFiles["split.json"],
		DataDir:     dataDir,
		SampleRate:  uint32(sidecar.Audio.SampleRate),
		Sidecar:     sidecar,
		Split:       split,
	}
	b.Language, b.Country = wireLanguage(sidecar)
	if b.Language == "" {
		b.Language = langFromVoiceName(voice)
	}
	if b.Language == "" {
		return voiceBundle{}, fmt.Errorf("sidecar has no language code and voice name has no language prefix")
	}
	return b, nil
}

// rejectArchiveEntries walks dir looking for tar/tgz artifacts that should
// never be inside an installed model tree.
func rejectArchiveEntries(dir string) error {
	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".tar") || strings.Contains(name, ".tar.") || strings.HasSuffix(name, ".tgz") {
			rel, _ := filepath.Rel(dir, path)
			return fmt.Errorf("forbidden archive inside bundle: %s", rel)
		}
		return nil
	})
}

func loadSidecar(path string) (*modelSidecar, error) {
	data, err := os.ReadFile(path) //nolint:gosec // operator-controlled models_path
	if err != nil {
		return nil, fmt.Errorf("read sidecar: %w", err)
	}
	var sc modelSidecar
	if err := json.Unmarshal(data, &sc); err != nil {
		return nil, fmt.Errorf("parse sidecar: %w", err)
	}
	if sc.Audio.SampleRate <= 0 || sc.Audio.SampleRate > 384000 {
		return nil, fmt.Errorf("sidecar audio.sample_rate %d invalid", sc.Audio.SampleRate)
	}
	if !saneFloat(sc.Inference.NoiseScale) || !saneFloat(sc.Inference.LengthScale) || !saneFloat(sc.Inference.NoiseW) {
		return nil, fmt.Errorf("sidecar inference contains NaN/Inf")
	}
	if sc.Inference.NoiseScale < 0 || sc.Inference.LengthScale <= 0 || sc.Inference.NoiseW < 0 {
		return nil, fmt.Errorf("sidecar inference invalid (noise_scale>=0, length_scale>0, noise_w>=0 required)")
	}
	if strings.TrimSpace(sc.Espeak.Voice) == "" {
		return nil, fmt.Errorf("sidecar espeak.voice missing")
	}
	if len(sc.PhonemeIDMap) == 0 {
		return nil, fmt.Errorf("sidecar phoneme_id_map empty")
	}
	for sym, ids := range sc.PhonemeIDMap {
		if utf8.RuneCountInString(sym) != 1 {
			return nil, fmt.Errorf("sidecar phoneme_id_map key %q is not one rune", sym)
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("sidecar phoneme_id_map[%q] has no ID", sym)
		}
		for _, id := range ids {
			if id < 0 {
				return nil, fmt.Errorf("sidecar phoneme_id_map[%q] has negative ID", sym)
			}
		}
	}
	for _, req := range []string{phonemeIDBOS, phonemeIDPad, phonemeIDEOS} {
		if _, ok := sc.PhonemeIDMap[req]; !ok {
			return nil, fmt.Errorf("sidecar phoneme_id_map missing %q", req)
		}
	}
	return &sc, nil
}

// validateTokens parses tokens.txt (last-space delimiter, preserving a literal
// space symbol) and requires exact agreement with the sidecar phoneme map.
func validateTokens(path string, idMap map[string][]int64) error {
	f, err := os.Open(path) //nolint:gosec // operator-controlled models_path
	if err != nil {
		return fmt.Errorf("open tokens.txt: %w", err)
	}
	defer f.Close()
	seen := make(map[string]int64, len(idMap))
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSuffix(sc.Text(), "\r")
		if line == "" {
			continue
		}
		idx := strings.LastIndexByte(line, ' ')
		if idx < 0 {
			return fmt.Errorf("tokens.txt:%d malformed line", lineNo)
		}
		sym := line[:idx]
		id, err := strconv.ParseInt(line[idx+1:], 10, 64)
		if err != nil {
			return fmt.Errorf("tokens.txt:%d invalid ID: %w", lineNo, err)
		}
		if _, dup := seen[sym]; dup {
			return fmt.Errorf("tokens.txt:%d duplicate symbol %q", lineNo, sym)
		}
		seen[sym] = id
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read tokens.txt: %w", err)
	}
	if len(seen) != len(idMap) {
		return fmt.Errorf("tokens.txt has %d symbols, sidecar phoneme_id_map has %d", len(seen), len(idMap))
	}
	for sym, ids := range idMap {
		id, ok := seen[sym]
		if !ok || id != ids[0] {
			return fmt.Errorf("tokens.txt disagrees with sidecar for symbol %q", sym)
		}
	}
	return nil
}

func loadSplitManifest(path, bundleDir, voice string) (*splitManifest, error) {
	data, err := os.ReadFile(path) //nolint:gosec // operator-controlled models_path
	if err != nil {
		return nil, fmt.Errorf("read split.json: %w", err)
	}
	var m splitManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse split.json: %w", err)
	}
	if m.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported split.json schema_version %d", m.SchemaVersion)
	}
	if m.Splitter.Name != "piper-streaming-splitter" || strings.TrimSpace(m.Splitter.Version) == "" {
		return nil, fmt.Errorf("split.json splitter name/version missing")
	}
	if !isHex64(m.Source.ONNX.SHA256) {
		return nil, fmt.Errorf("split.json source.onnx.sha256 missing or invalid")
	}
	if m.Source.Voice != voice {
		return nil, fmt.Errorf("split.json source.voice %q does not match sidecar voice %q", m.Source.Voice, voice)
	}
	if m.Assets.Encoder.File != "encoder.onnx" || m.Assets.Decoder.File != "decoder.onnx" {
		return nil, fmt.Errorf("split.json asset names malformed")
	}
	for name, rec := range map[string]splitFileRecord{"encoder.onnx": m.Assets.Encoder, "decoder.onnx": m.Assets.Decoder} {
		p := filepath.Join(bundleDir, name)
		st, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", name, err)
		}
		if rec.Size != st.Size() {
			return nil, fmt.Errorf("split.json %s size %d != actual %d", name, rec.Size, st.Size())
		}
		if !isHex64(rec.SHA256) {
			return nil, fmt.Errorf("split.json %s sha256 invalid", name)
		}
		sum, err := fileSHA256(p)
		if err != nil {
			return nil, err
		}
		if sum != rec.SHA256 {
			return nil, fmt.Errorf("split.json %s sha256 mismatch", name)
		}
	}
	if m.Model.LatentName != "z" {
		return nil, fmt.Errorf("split.json model.latent_name must be \"z\"")
	}
	if m.Model.HopLength != hopLength {
		return nil, fmt.Errorf("split.json model.hop_length %d unsupported (want %d)", m.Model.HopLength, hopLength)
	}
	if m.Model.SampleRate <= 0 || !saneFloat(m.Model.SampleRate) || !saneFloat(m.Model.FrameRateHz) {
		return nil, fmt.Errorf("split.json model sample rate/frame rate invalid")
	}
	wantRate := m.Model.SampleRate / float64(hopLength)
	if math.Abs(m.Model.FrameRateHz-wantRate) > 1e-6*math.Max(1, wantRate) {
		return nil, fmt.Errorf("split.json model.frame_rate_hz %v disagrees with sample_rate/hop_length %v", m.Model.FrameRateHz, wantRate)
	}
	if m.Streaming.ContextFrames <= 0 {
		return nil, fmt.Errorf("split.json streaming.context_frames must be positive")
	}
	if m.Streaming.ContextFrames > scheduleMaxActive {
		return nil, fmt.Errorf("%w: got %d", errScheduleContext, m.Streaming.ContextFrames)
	}
	if m.Streaming.ContextFramesRequired != nil {
		req := *m.Streaming.ContextFramesRequired
		if req < 0 || req > m.Streaming.ContextFrames {
			return nil, fmt.Errorf("split.json context_frames_required %d invalid for context_frames %d", req, m.Streaming.ContextFrames)
		}
	}
	if m.Qualification.Status != "pass" {
		return nil, fmt.Errorf("split.json qualification status %q not acceptable (must be pass)", m.Qualification.Status)
	}
	if m.Streaming.ContextFramesRequired == nil {
		return nil, fmt.Errorf("split.json qualified bundle missing streaming.context_frames_required")
	}
	if err := validateContextProbe(m.Streaming.ContextProbe); err != nil {
		return nil, err
	}
	if err := validateQualificationChecks(m.Qualification.Checks, m.Qualification.Failed); err != nil {
		return nil, err
	}
	return &m, nil
}

// validateContextProbe requires a non-empty array of probe records; the
// selected context_frames_required must be backed by evaluator measurements.
func validateContextProbe(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return fmt.Errorf("qualified bundle missing streaming.context_probe")
	}
	var probes []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probes); err != nil {
		return fmt.Errorf("split.json streaming.context_probe must be an array of objects: %w", err)
	}
	if len(probes) == 0 {
		return fmt.Errorf("split.json streaming.context_probe is empty")
	}
	for i, p := range probes {
		if len(p) == 0 {
			return fmt.Errorf("split.json streaming.context_probe[%d] must be a non-empty object", i)
		}
		v, ok := p["context_frames"]
		if !ok {
			return fmt.Errorf("split.json streaming.context_probe[%d] missing context_frames", i)
		}
		if strings.TrimSpace(string(v)) == "null" {
			return fmt.Errorf("split.json streaming.context_probe[%d].context_frames must be an integer", i)
		}
		var frames int64
		if err := json.Unmarshal(v, &frames); err != nil {
			return fmt.Errorf("split.json streaming.context_probe[%d].context_frames must be an integer", i)
		}
		for _, key := range []string{"max_abs_diff", "rms_diff", "drift_samples"} {
			v, ok := p[key]
			if !ok {
				return fmt.Errorf("split.json streaming.context_probe[%d] missing %s", i, key)
			}
			if strings.TrimSpace(string(v)) == "null" {
				return fmt.Errorf("split.json streaming.context_probe[%d].%s must be a finite number", i, key)
			}
			var num float64
			if err := json.Unmarshal(v, &num); err != nil || math.IsNaN(num) || math.IsInf(num, 0) {
				return fmt.Errorf("split.json streaming.context_probe[%d].%s must be a finite number", i, key)
			}
		}
	}
	return nil
}

// requiredQualificationChecks mirrors REQUIRED_QUALIFICATION_CHECKS in the
// external piper-streaming split/qualify tooling (ADR-0020, owned by
// Ravino/voicego-engine-piper-streaming). That verifier rejects a qualified
// bundle unless every name below is present in qualification.checks with
// literal "pass": true; the Go scanner enforces the same fail-closed set.
var requiredQualificationChecks = [...]string{
	"receptive_field",
	"roundtrip",
	"long_first_pcm",
	"medium_first_pcm",
	"short_first_pcm",
	"long_total_rtf",
}

// validateQualificationChecks requires status pass to be backed by a non-empty
// checks object carrying every required ADR check with a literal boolean
// "pass": true, every other entry likewise passing, and an explicit empty
// "failed" array.
func validateQualificationChecks(raw, failed json.RawMessage) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return fmt.Errorf("qualified bundle missing qualification.checks")
	}
	var checks map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &checks); err != nil {
		return fmt.Errorf("split.json qualification.checks must map check names to objects: %w", err)
	}
	if len(checks) == 0 {
		return fmt.Errorf("split.json qualification.checks is empty")
	}
	for _, name := range requiredQualificationChecks {
		if _, ok := checks[name]; !ok {
			return fmt.Errorf("split.json qualification.checks missing required check %q", name)
		}
	}
	for name, fields := range checks {
		if len(fields) == 0 {
			return fmt.Errorf("split.json qualification.checks.%s must be a non-empty object", name)
		}
		v, ok := fields["pass"]
		if !ok {
			return fmt.Errorf("split.json qualification.checks.%s missing pass", name)
		}
		var passed bool
		if err := json.Unmarshal(v, &passed); err != nil || strings.TrimSpace(string(v)) != "true" {
			return fmt.Errorf("split.json qualification.checks.%s did not pass", name)
		}
	}
	if len(failed) == 0 || strings.TrimSpace(string(failed)) == "null" {
		return fmt.Errorf("qualified bundle missing qualification.failed (must be an empty array)")
	}
	var failedList []json.RawMessage
	if err := json.Unmarshal(failed, &failedList); err != nil {
		return fmt.Errorf("split.json qualification.failed must be an array: %w", err)
	}
	if len(failedList) != 0 {
		return fmt.Errorf("split.json qualification.failed is not empty")
	}
	return nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // operator-controlled models_path
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func wireLanguage(card *modelSidecar) (string, string) {
	code := card.Language.Code
	if code == "" {
		code = card.Language.Family
	}
	return apitypes.NormalizeLanguageTag(code), card.Language.Region
}

func langFromVoiceName(name string) string {
	idx := strings.IndexByte(name, '-')
	if idx <= 0 {
		return ""
	}
	prefix := name[:idx]
	if !strings.ContainsAny(prefix, "_") && len(prefix) > 3 {
		return ""
	}
	return apitypes.NormalizeLanguageTag(prefix)
}

// wrapperVoice mirrors one entry of the wrapper's engine_voices_json array:
// [{"name","language","region","sample_rate"}, ...] sorted by name.
type wrapperVoice struct {
	Name       string `json:"name"`
	Language   string `json:"language"`
	Region     string `json:"region"`
	SampleRate uint32 `json:"sample_rate"`
}

// newCatalogFromWrapperJSON builds the catalogue from the native wrapper's
// immutable engine_voices_json output. The wrapper already normalized the
// language tags and validated every bundle; this constructor mirrors the stub
// scan's wire-code layout.
func newCatalogFromWrapperJSON(data []byte) (*catalog, error) {
	var voices []wrapperVoice
	if err := json.Unmarshal(data, &voices); err != nil {
		return nil, fmt.Errorf("parse wrapper voices JSON: %w", err)
	}
	bundles := make([]voiceBundle, 0, len(voices))
	for i, v := range voices {
		name := strings.TrimSpace(v.Name)
		if name == "" {
			return nil, fmt.Errorf("wrapper voices JSON entry %d has empty name", i)
		}
		bundles = append(bundles, voiceBundle{
			Name:       name,
			Language:   v.Language,
			Country:    v.Region,
			SampleRate: v.SampleRate,
		})
	}
	sort.Slice(bundles, func(i, j int) bool { return bundles[i].Name < bundles[j].Name })
	return newCatalog(bundles), nil
}

func newCatalog(bundles []voiceBundle) *catalog {
	c := &catalog{
		voicesByLang:   make(map[string][]*enginev1.Voice, len(bundles)),
		allVoices:      make([]*enginev1.Voice, 0, len(bundles)),
		bundlesByVoice: make(map[string]*voiceBundle, len(bundles)),
	}
	seenLang := make(map[string]struct{}, len(bundles))
	for i := range bundles {
		bundle := bundles[i]
		lang := apitypes.NormalizeLanguageTag(bundle.Language)
		bundle.Language = lang
		v := &enginev1.Voice{
			Name:       bundle.Name,
			Language:   lang,
			Variant:    bundle.Country,
			SampleRate: bundle.SampleRate,
		}
		c.allVoices = append(c.allVoices, v)
		c.bundlesByVoice[bundle.Name] = &bundle
		if lang != "" {
			c.voicesByLang[lang] = append(c.voicesByLang[lang], v)
			if _, dup := seenLang[lang]; !dup {
				seenLang[lang] = struct{}{}
				c.languages = append(c.languages, &enginev1.Language{Code: lang, Name: bundle.Country})
			}
		}
	}
	sort.Slice(c.languages, func(i, j int) bool {
		return c.languages[i].GetCode() < c.languages[j].GetCode()
	})
	return c
}

func (c *catalog) listLanguages() []*enginev1.Language {
	if c == nil {
		return nil
	}
	return c.languages
}

func (c *catalog) listVoices(language string) []*enginev1.Voice {
	if c == nil {
		return nil
	}
	if language == "" {
		return c.allVoices
	}
	key := apitypes.NormalizeLanguageTag(language)
	return c.voicesByLang[key]
}

func (c *catalog) hasLanguage(language string) bool {
	if c == nil || language == "" {
		return false
	}
	_, ok := c.voicesByLang[apitypes.NormalizeLanguageTag(language)]
	return ok
}

func (c *catalog) hasVoice(name string) bool {
	if c == nil {
		return false
	}
	_, ok := c.bundlesByVoice[name]
	return ok
}

func (c *catalog) bundleFor(name string) *voiceBundle {
	if c == nil {
		return nil
	}
	return c.bundlesByVoice[name]
}

func resolveModelsPath(configured string) string {
	if configured != "" {
		if st, err := os.Stat(configured); err == nil && st.IsDir() {
			return configured
		}
		return ""
	}
	for _, p := range modelsPathCandidates {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	return ""
}
