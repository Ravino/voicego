package pluginmgr

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"voicego/internal/configedit"
	"voicego/internal/pluginmgr/archive"
)

// VerifiedBundle is an inspected and signature-verified plugin bundle.
type VerifiedBundle struct {
	Path           string    `json:"path,omitempty"`
	Manifest       *Manifest `json:"manifest,omitempty"`
	ManifestBytes  []byte
	ManifestSHA256 string   `json:"manifest_sha256"`
	SignatureKeyID string   `json:"key_id,omitempty"`
	Signed         bool     `json:"signed"`
	Unsigned       bool     `json:"unsigned"`
	Warnings       []string `json:"warnings,omitempty"`
	special        *archive.Special
}

// LocalTrustRing builds the trust ring for local --file bundles: embedded
// project keys plus any explicit --trust-key / environment keys.
func LocalTrustRing(trustKeyPath string, extra *KeyRing, getenv func(string) string) (*KeyRing, error) {
	kr := DefaultKeyRing()
	if extra != nil {
		kr.Merge(extra)
	}
	if strings.TrimSpace(trustKeyPath) != "" {
		fileRing, err := LoadTrustKeyFile(trustKeyPath)
		if err != nil {
			return nil, err
		}
		kr.Merge(fileRing)
	}
	envRing, err := TrustKeysFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	kr.Merge(envRing)
	return kr, nil
}

// PublisherKeyRing builds a wildcard key ring pinned to a catalog entry's
// publisher_key (a base64/hex/PEM ed25519 public key trusted via the signed
// catalog).
func PublisherKeyRing(publisherKey string) (*KeyRing, error) {
	pub, err := parsePublicKeyString(publisherKey)
	if err != nil {
		return nil, validationf("catalog publisher_key is invalid: %v", err)
	}
	kr := NewKeyRing()
	if err := kr.Add("*", ed25519.PublicKey(pub)); err != nil {
		return nil, validationf("catalog publisher_key: %v", err)
	}
	return kr, nil
}

// InspectBundle performs the safe inspection pass, verifies plugin.json.sig
// (unless an explicit --allow-unsigned policy applies and the signature is
// absent), parses and validates the manifest.
func InspectBundle(bundlePath string, ring *KeyRing, allowUnsigned bool, hostVersion string) (*VerifiedBundle, error) {
	special, err := archive.ReadSpecial(bundlePath)
	if err != nil {
		return nil, mapArchiveError(err, "inspect bundle")
	}
	keyID := ""
	signed := false
	unsigned := false
	var warnings []string
	if special.HasSignature {
		if ring == nil || ring.Len() == 0 {
			return nil, validationf("bundle has plugin.json.sig but no trusted key is configured to verify it; pass --trust-key FILE")
		}
		id, verr := ring.Verify(ManifestSignatureDomain, special.Manifest, special.Signature)
		if verr != nil {
			return nil, validationf("bundle manifest signature verification failed: %v", verr)
		}
		keyID = id
		signed = true
	} else {
		if !allowUnsigned {
			return nil, validationf("bundle is missing plugin.json.sig; pass --allow-unsigned to accept an unsigned bundle")
		}
		unsigned = true
		warnings = append(warnings, "bundle is unsigned (--allow-unsigned)")
	}
	manifest, err := ParseManifest(special.Manifest)
	if err != nil {
		return nil, err
	}
	if err := ValidateManifest(manifest, hostVersion); err != nil {
		return nil, err
	}
	warnings = append(warnings, ManifestWarnings(manifest)...)
	sum := sha256.Sum256(special.Manifest)
	return &VerifiedBundle{
		Path:           bundlePath,
		Manifest:       manifest,
		ManifestBytes:  special.Manifest,
		ManifestSHA256: hex.EncodeToString(sum[:]),
		SignatureKeyID: keyID,
		Signed:         signed,
		Unsigned:       unsigned,
		Warnings:       warnings,
		special:        special,
	}, nil
}

// ExtractTo extracts the verified bundle into destDir, checking every file
// hash/size/mode and the exact plugin.json / plugin.json.sig bytes.
func (vb *VerifiedBundle) ExtractTo(destDir string) error {
	if vb == nil || vb.Manifest == nil || vb.special == nil {
		return operationalf("bundle was not inspected")
	}
	files, err := vb.Manifest.ExpectedFiles()
	if err != nil {
		return err
	}
	special := map[string]archive.ExpectedFile{}
	specialBytes := map[string][]byte{}
	mSum := sha256.Sum256(vb.special.Manifest)
	special[archive.ManifestName] = archive.ExpectedFile{
		SHA256: hex.EncodeToString(mSum[:]),
		Size:   int64(len(vb.special.Manifest)),
		Mode:   os.FileMode(0o644),
	}
	specialBytes[archive.ManifestName] = vb.special.Manifest
	if vb.special.HasSignature {
		sSum := sha256.Sum256(vb.special.Signature)
		special[archive.SignatureName] = archive.ExpectedFile{
			SHA256: hex.EncodeToString(sSum[:]),
			Size:   int64(len(vb.special.Signature)),
			Mode:   os.FileMode(0o644),
		}
		specialBytes[archive.SignatureName] = vb.special.Signature
	}
	if err := archive.Extract(vb.Path, destDir, files, special, specialBytes); err != nil {
		return mapArchiveError(err, "extract bundle")
	}
	return nil
}

func mapArchiveError(err error, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, archive.ErrInvalid) {
		return wrapErr(configedit.ExitValidation, op, err, "")
	}
	var ce *configedit.Error
	if errors.As(err, &ce) {
		return err
	}
	return wrapErr(configedit.ExitOperational, op, err, "")
}

// EngineBinaryName returns the required engine binary name for an engine.
func EngineBinaryName(engine string) string {
	return "voicego-engine-" + engine
}

// BundleBinaryPath returns the extracted engine binary path inside a version
// directory.
func (vb *VerifiedBundle) BundleBinaryPath(versionDir string) string {
	return filepath.Join(versionDir, EngineBinaryName(vb.Manifest.Engine))
}

// TemplateRelPath returns the slash-separated config template path, if any.
func (vb *VerifiedBundle) TemplateRelPath() string {
	if vb == nil || vb.Manifest == nil || vb.Manifest.EngineDefaults == nil {
		return ""
	}
	tpl := vb.Manifest.EngineDefaults.ConfigTemplate
	if tpl == "" {
		return ""
	}
	return path.Clean(filepath.ToSlash(tpl))
}

// LicenseFiles lists non-empty license files in the manifest, sorted.
func (vb *VerifiedBundle) LicenseFiles() []string {
	if vb == nil || vb.Manifest == nil {
		return nil
	}
	var out []string
	for rel, fe := range vb.Manifest.Files {
		base := path.Base(rel)
		if (strings.HasSuffix(base, "-LICENSE.txt") || base == "LICENSE.txt") && fe.Size > 0 {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

// VerifyBundleFileDigest checks a regular file against a manifest file entry.
func VerifyBundleFileDigest(path string, fe ManifestFile) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "verify", err, "stat %s", path)
	}
	if !fi.Mode().IsRegular() {
		return validationf("%s is not a regular file", path)
	}
	if fi.Size() != fe.Size {
		return validationf("%s size mismatch (got %d, expected %d)", path, fi.Size(), fe.Size)
	}
	f, err := os.Open(path)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "verify", err, "open %s", path)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, fe.Size+1))
	if err != nil {
		return wrapErr(configedit.ExitOperational, "verify", err, "read %s", path)
	}
	if n != fe.Size {
		return validationf("%s size changed while reading (got %d, expected %d)", path, n, fe.Size)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, fe.SHA256) {
		return validationf("%s SHA-256 mismatch (got %s, expected %s)", path, got, fe.SHA256)
	}
	return nil
}
