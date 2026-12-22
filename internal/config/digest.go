package config

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
)

// InputKind classifies one digest input file (ADR-0017 report §7.1).
type InputKind string

const (
	// InputRoot is the root voicego.toml.
	InputRoot InputKind = "root"
	// InputDropIn is a considered engines.d/*.toml drop-in (merged or shadowed).
	InputDropIn InputKind = "dropin"
	// InputOutput is a loaded [[include.output]] endpoint config file.
	InputOutput InputKind = "output"
	// InputEngineConfig is a configured [[engines.engine]].config file.
	InputEngineConfig InputKind = "engine_config"
)

// InputFile is one file contributing to the effective config digest. Path is
// the normalized resolved path used as the digest sort key and identity;
// LogicalPath is the path as configured. SHA256 is the lowercase hex digest of
// the effective bytes, or "missing" when the file could not be read.
type InputFile struct {
	Path        string
	LogicalPath string
	Kind        InputKind
	SHA256      string
	Missing     bool
}

// inputCollector accumulates digest inputs, deduplicating by resolved path
// (a readable occurrence wins over a missing one).
type inputCollector struct {
	byPath map[string]InputFile
}

func newInputCollector() *inputCollector {
	return &inputCollector{byPath: make(map[string]InputFile)}
}

func (c *inputCollector) add(kind InputKind, logical, resolved string, data []byte, missing bool) {
	if c == nil {
		return
	}
	if resolved == "" {
		resolved = normalizeOverlayPath(logical)
	}
	if resolved == "" {
		return
	}
	sum := "missing"
	if !missing {
		h := sha256.Sum256(data)
		sum = hex.EncodeToString(h[:])
	}
	f := InputFile{
		Path:        resolved,
		LogicalPath: logical,
		Kind:        kind,
		SHA256:      sum,
		Missing:     missing,
	}
	if prev, ok := c.byPath[resolved]; ok {
		if prev.Missing && !missing {
			c.byPath[resolved] = f
		}
		return
	}
	c.byPath[resolved] = f
}

func (c *inputCollector) files() []InputFile {
	if c == nil || len(c.byPath) == 0 {
		return nil
	}
	out := make([]InputFile, 0, len(c.byPath))
	for _, f := range c.byPath {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// DigestInputs computes the effective config digest from loaded's collected
// inputs:
//
//	config_digest = "sha256:" || hex(sha256(
//	    "voicego-config-digest-v1\n" ||
//	    for each input sorted by resolved path:
//	        resolved_path || 0x00 || sha256_hex_or_"missing" || "\n"))
//
// Inputs are the root config, every parsed engines.d drop-in (including
// shadowed ones), every [[include.output]] file, and every configured engine
// config file (unreadable/missing files contribute the marker "missing"). A
// nil loaded returns "".
func DigestInputs(loaded *Loaded) string {
	if loaded == nil {
		return ""
	}
	inputs := make([]InputFile, len(loaded.Inputs))
	copy(inputs, loaded.Inputs)
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].Path < inputs[j].Path })
	h := sha256.New()
	h.Write([]byte("voicego-config-digest-v1\n"))
	for _, in := range inputs {
		h.Write([]byte(in.Path))
		h.Write([]byte{0})
		h.Write([]byte(in.SHA256))
		h.Write([]byte("\n"))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Digest returns the effective config digest for loaded, or "" for a nil
// receiver. It is equivalent to DigestInputs(l).
func (l *Loaded) Digest() string {
	return DigestInputs(l)
}
