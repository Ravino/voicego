package pluginmgr

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"voicego/internal/configedit"
)

// Signature domain separation prefixes (report §8.2).
const (
	IndexSignatureDomain = "voicego-plugin-index-v2\n"
	// LegacyIndexSignatureDomainV1 is frozen for shipped 2.7.x clients and is
	// never used to verify plugin-index-v2.json.
	LegacyIndexSignatureDomainV1 = "voicego-plugin-index-v1\n"
	ManifestSignatureDomain      = "voicego-plugin-manifest-v1\n"
)

// Embedded project trust key.
//
// The production voicego release signing public key is injected at build time
// via -ldflags "-X voicego/internal/pluginmgr.EmbeddedKeyID=... -X
// voicego/internal/pluginmgr.EmbeddedPublicKeyB64=..." (Makefile variables
// PLUGIN_TRUST_KEY_ID and PLUGIN_TRUST_KEY_B64). This source tree does not
// contain a private key and the placeholder is intentionally empty so that the
// default catalog cannot be verified by an unconfigured local build. Operators
// and tests override it with --trust-key FILE, VOICEGO_PLUGIN_TRUST_KEYS, or
// VOICEGO_PLUGIN_INDEX_KEY. Custom indexes (--index / VOICEGO_PLUGIN_INDEX)
// ALWAYS require an explicit trust key: embedded keys are never used for custom
// sources.
//
// These must be vars (not consts) so Go's -X linker flag can set them.
var (
	EmbeddedKeyID        = "voicego-project-placeholder"
	EmbeddedPublicKeyB64 = ""
)

// embeddedProjectKeys parses the compile-time injected project key. An unset
// or invalid key yields an empty map so DefaultKeyRing reports no trust keys
// and default catalog resolution fails with an actionable usage error.
func embeddedProjectKeys() map[string]ed25519.PublicKey {
	keys := map[string]ed25519.PublicKey{}
	raw := strings.TrimSpace(EmbeddedPublicKeyB64)
	if raw == "" {
		return keys
	}
	id := strings.TrimSpace(EmbeddedKeyID)
	if id == "" {
		id = "voicego-project"
	}
	pub, err := parsePublicKeyString(raw)
	if err != nil {
		return keys
	}
	keys[id] = pub
	return keys
}

// KeyRing maps key_id to ed25519 public keys. The wildcard id "*" accepts any
// key_id from the signature envelope (used only for explicit environment
// overrides such as VOICEGO_PLUGIN_INDEX_KEY).
type KeyRing struct {
	keys map[string]ed25519.PublicKey
}

// NewKeyRing returns an empty key ring.
func NewKeyRing() *KeyRing {
	return &KeyRing{keys: map[string]ed25519.PublicKey{}}
}

// DefaultKeyRing returns a copy of the embedded project keys.
func DefaultKeyRing() *KeyRing {
	kr := NewKeyRing()
	for id, pub := range embeddedProjectKeys() {
		kr.keys[id] = append(ed25519.PublicKey(nil), pub...)
	}
	return kr
}

// Len returns the number of trusted keys.
func (k *KeyRing) Len() int {
	if k == nil {
		return 0
	}
	return len(k.keys)
}

// Add installs a public key under keyID.
func (k *KeyRing) Add(keyID string, pub ed25519.PublicKey) error {
	if k == nil {
		return errors.New("nil key ring")
	}
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return errors.New("trust key_id is required")
	}
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("trust key %q has %d bytes, want %d", keyID, len(pub), ed25519.PublicKeySize)
	}
	if k.keys == nil {
		k.keys = map[string]ed25519.PublicKey{}
	}
	k.keys[keyID] = append(ed25519.PublicKey(nil), pub...)
	return nil
}

// Merge adds every key from other into k.
func (k *KeyRing) Merge(other *KeyRing) {
	if k == nil || other == nil {
		return
	}
	for id, pub := range other.keys {
		_ = k.Add(id, pub)
	}
}

// Clone returns a copy of the key ring.
func (k *KeyRing) Clone() *KeyRing {
	out := NewKeyRing()
	if k != nil {
		out.Merge(k)
	}
	return out
}

// SignatureEnvelope is the JSON signature file format for both catalog
// signatures (plugin-index.json.sig) and bundle manifest signatures
// (plugin.json.sig). "sig" is the documented field; "signature" is accepted as
// a compatibility alias when decoding.
type SignatureEnvelope struct {
	SchemaVersion int    `json:"schema_version,omitempty"`
	KeyID         string `json:"key_id"`
	Sig           string `json:"sig,omitempty"`
	Signature     string `json:"signature,omitempty"`
}

// ParseSignature decodes a signature file. It accepts the JSON envelope or a
// bare base64 ed25519 signature (key_id is then empty and verifies only with a
// wildcard trusted key).
func ParseSignature(data []byte) (keyID string, sig []byte, err error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return "", nil, errors.New("signature is empty")
	}
	if trimmed[0] == '{' {
		var env SignatureEnvelope
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if derr := dec.Decode(&env); derr != nil {
			return "", nil, fmt.Errorf("invalid signature JSON: %v", derr)
		}
		var extra any
		if derr := dec.Decode(&extra); derr != io.EOF {
			return "", nil, errors.New("invalid signature JSON: trailing data")
		}
		sigStr := env.Sig
		if sigStr == "" {
			sigStr = env.Signature
		}
		raw, derr := decodeBase64Flexible(sigStr)
		if derr != nil {
			return "", nil, fmt.Errorf("invalid signature encoding: %v", derr)
		}
		return strings.TrimSpace(env.KeyID), raw, nil
	}
	raw, derr := decodeBase64Flexible(string(trimmed))
	if derr != nil {
		return "", nil, fmt.Errorf("invalid signature encoding: %v", derr)
	}
	return "", raw, nil
}

// Verify checks sigBytes over domain+data against trusted keys. It returns the
// signing key_id on success. A missing/unknown key or a bad signature is an
// error; callers map it to exit 3 (invalid signatures are never downgraded by
// --allow-unsigned).
func (k *KeyRing) Verify(domain string, data, sigBytes []byte) (string, error) {
	if k == nil || len(k.keys) == 0 {
		return "", errors.New("no trusted key configured")
	}
	keyID, sig, err := ParseSignature(sigBytes)
	if err != nil {
		return "", err
	}
	if len(sig) != ed25519.SignatureSize {
		return "", fmt.Errorf("signature has %d bytes, want %d", len(sig), ed25519.SignatureSize)
	}
	var pub ed25519.PublicKey
	var ok bool
	if keyID != "" {
		pub, ok = k.keys[keyID]
		if !ok {
			pub, ok = k.keys["*"]
		}
	} else {
		pub, ok = k.keys["*"]
	}
	if !ok {
		if keyID == "" {
			return "", errors.New("signature has no key_id and no wildcard trust key is configured")
		}
		return "", fmt.Errorf("unknown signing key %q (not in trust key ring)", keyID)
	}
	msg := make([]byte, 0, len(domain)+len(data))
	msg = append(msg, domain...)
	msg = append(msg, data...)
	if !ed25519.Verify(pub, msg, sig) {
		return "", fmt.Errorf("invalid signature from key %q", keyID)
	}
	if keyID == "" {
		for id, candidate := range k.keys {
			if bytes.Equal(candidate, pub) && id != "*" {
				keyID = id
				break
			}
		}
	}
	return keyID, nil
}

// Sign produces a JSON signature envelope for fixtures and release tooling.
func Sign(domain string, data []byte, keyID string, priv ed25519.PrivateKey) []byte {
	msg := append([]byte(domain), data...)
	sig := ed25519.Sign(priv, msg)
	env := SignatureEnvelope{KeyID: keyID, Sig: base64.StdEncoding.EncodeToString(sig)}
	out, _ := json.MarshalIndent(env, "", "  ")
	return append(out, '\n')
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty base64 value")
	}
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	if raw, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	if raw, err := base64.URLEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	if raw, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	return nil, fmt.Errorf("not valid base64")
}

func parsePublicKeyString(s string) (ed25519.PublicKey, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty public key")
	}
	if strings.HasPrefix(s, "ed25519:") {
		s = strings.TrimPrefix(s, "ed25519:")
	}
	if strings.HasPrefix(s, "-----BEGIN") {
		block, _ := pem.Decode([]byte(s))
		if block == nil {
			return nil, errors.New("invalid PEM public key")
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PEM public key: %v", err)
		}
		pub, ok := key.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("PEM public key is not ed25519")
		}
		return append(ed25519.PublicKey(nil), pub...), nil
	}
	if raw, err := hex.DecodeString(s); err == nil && len(raw) == ed25519.PublicKeySize {
		return ed25519.PublicKey(raw), nil
	}
	raw, err := decodeBase64Flexible(s)
	if err != nil {
		return nil, fmt.Errorf("public key is neither hex nor base64: %v", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public key has %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

type trustKeyEntry struct {
	KeyID     string `json:"key_id"`
	PublicKey string `json:"public_key"`
	Key       string `json:"key,omitempty"`
}

func (e trustKeyEntry) public() string {
	if e.PublicKey != "" {
		return e.PublicKey
	}
	return e.Key
}

func parseTrustKeyEntries(entries []trustKeyEntry) (*KeyRing, error) {
	kr := NewKeyRing()
	for _, e := range entries {
		pub, err := parsePublicKeyString(e.public())
		if err != nil {
			return nil, fmt.Errorf("trust key %q: %v", e.KeyID, err)
		}
		if err := kr.Add(e.KeyID, pub); err != nil {
			return nil, err
		}
	}
	return kr, nil
}

// ParseTrustKeysJSON parses the three accepted trust key file forms: a single
// {"key_id","public_key"} object, {"keys":[...]}, or a JSON array of entries.
func ParseTrustKeysJSON(data []byte) (*KeyRing, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("trust key data is empty")
	}
	if trimmed[0] == '[' {
		var entries []trustKeyEntry
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, fmt.Errorf("invalid trust key JSON: %v", err)
		}
		return parseTrustKeyEntries(entries)
	}
	var wrapper struct {
		KeyID     string          `json:"key_id"`
		PublicKey string          `json:"public_key"`
		Key       string          `json:"key"`
		Keys      []trustKeyEntry `json:"keys"`
	}
	if err := json.Unmarshal(trimmed, &wrapper); err != nil {
		return nil, fmt.Errorf("invalid trust key JSON: %v", err)
	}
	if len(wrapper.Keys) > 0 {
		return parseTrustKeyEntries(wrapper.Keys)
	}
	return parseTrustKeyEntries([]trustKeyEntry{{KeyID: wrapper.KeyID, PublicKey: wrapper.PublicKey, Key: wrapper.Key}})
}

// LoadTrustKeyFile reads a trust key file (0600 recommended), rejecting
// oversized or non-regular files.
func LoadTrustKeyFile(path string) (*KeyRing, error) {
	if strings.TrimSpace(path) == "" {
		return NewKeyRing(), nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, wrapErr(configedit.ExitUsage, "trust-key", err, "read trust key file %s", path)
	}
	if !fi.Mode().IsRegular() {
		return nil, usagef("trust key %s is not a regular file", path)
	}
	if fi.Size() > 1<<20 {
		return nil, usagef("trust key %s is too large", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "trust-key", err, "read trust key file %s", path)
	}
	kr, err := ParseTrustKeysJSON(data)
	if err != nil {
		return nil, usagef("trust key file %s: %v", path, err)
	}
	if kr.Len() == 0 {
		return nil, usagef("trust key file %s contains no keys", path)
	}
	return kr, nil
}

// TrustKeysFromEnv loads explicit trust keys from VOICEGO_PLUGIN_TRUST_KEYS
// (JSON trust key data or colon-separated file paths) and
// VOICEGO_PLUGIN_INDEX_KEY (a public key, optionally key_id:key).
func TrustKeysFromEnv(getenv func(string) string) (*KeyRing, error) {
	kr := NewKeyRing()
	if getenv == nil {
		return kr, nil
	}
	if v := strings.TrimSpace(getenv("VOICEGO_PLUGIN_TRUST_KEYS")); v != "" {
		if strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
			parsed, err := ParseTrustKeysJSON([]byte(v))
			if err != nil {
				return nil, usagef("VOICEGO_PLUGIN_TRUST_KEYS: %v", err)
			}
			kr.Merge(parsed)
		} else {
			for _, p := range filepath.SplitList(v) {
				p = strings.TrimSpace(p)
				if p == "" {
					continue
				}
				parsed, err := LoadTrustKeyFile(p)
				if err != nil {
					return nil, fmt.Errorf("VOICEGO_PLUGIN_TRUST_KEYS %s: %w", p, err)
				}
				kr.Merge(parsed)
			}
		}
	}
	if v := strings.TrimSpace(getenv("VOICEGO_PLUGIN_INDEX_KEY")); v != "" {
		id := "*"
		keyStr := v
		if idx := strings.Index(v, ":"); idx > 0 && !strings.HasPrefix(v, "-----BEGIN") && !isHexString(v[:idx]) {
			id = strings.TrimSpace(v[:idx])
			keyStr = strings.TrimSpace(v[idx+1:])
		}
		pub, err := parsePublicKeyString(keyStr)
		if err != nil {
			return nil, usagef("VOICEGO_PLUGIN_INDEX_KEY: %v", err)
		}
		if err := kr.Add(id, pub); err != nil {
			return nil, usagef("VOICEGO_PLUGIN_INDEX_KEY: %v", err)
		}
	}
	return kr, nil
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
