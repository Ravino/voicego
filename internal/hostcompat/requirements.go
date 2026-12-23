package hostcompat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// LibcRequirement is the libc constraint of a native artifact.
type LibcRequirement struct {
	Type       string `json:"type"`
	MinVersion string `json:"min_version"`
}

// HostRequirements is the mandatory per-artifact host contract in schema-2
// catalogs. Data artifacts use os:"any", arch:"any" and no libc constraint.
type HostRequirements struct {
	OS          string           `json:"os"`
	Arch        string           `json:"arch"`
	Libc        *LibcRequirement `json:"libc,omitempty"`
	GLIBCXXMax  *string          `json:"glibcxx_max"`
	KernelMin   string           `json:"kernel_min,omitempty"`
	BundledLibs []string         `json:"bundled_libs,omitempty"`

	fields map[string]bool
}

// MarshalJSON renders the strict host_requirements wire shape. Data
// artifacts (os/arch "any") emit only os and arch; native artifacts always
// emit glibcxx_max (null when unused) and bundled_libs (an array).
func (r HostRequirements) MarshalJSON() ([]byte, error) {
	type wire struct {
		OS          string           `json:"os"`
		Arch        string           `json:"arch"`
		Libc        *LibcRequirement `json:"libc,omitempty"`
		GLIBCXXMax  **string         `json:"glibcxx_max,omitempty"`
		KernelMin   string           `json:"kernel_min,omitempty"`
		BundledLibs *[]string        `json:"bundled_libs,omitempty"`
	}
	w := wire{OS: r.OS, Arch: r.Arch, Libc: r.Libc, KernelMin: r.KernelMin}
	if !(r.OS == "any" && r.Arch == "any") {
		w.GLIBCXXMax = &r.GLIBCXXMax
		libs := r.BundledLibs
		if libs == nil {
			libs = []string{}
		}
		w.BundledLibs = &libs
	}
	return json.Marshal(w)
}

// UnmarshalJSON enforces the strict host_requirements wire contract and
// records field presence so required null/empty defaults are not confused
// with omitted fields.
func (r *HostRequirements) UnmarshalJSON(data []byte) error {
	raw := struct {
		OS          string           `json:"os"`
		Arch        string           `json:"arch"`
		Libc        *LibcRequirement `json:"libc,omitempty"`
		GLIBCXXMax  *string          `json:"glibcxx_max"`
		KernelMin   string           `json:"kernel_min,omitempty"`
		BundledLibs []string         `json:"bundled_libs,omitempty"`
	}{}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return validationf("host_requirements: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return validationf("host_requirements: trailing data")
	} else if !errors.Is(err, io.EOF) {
		return validationf("host_requirements: invalid trailing data: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return validationf("host_requirements: %v", err)
	}
	*r = HostRequirements{
		OS: raw.OS, Arch: raw.Arch, Libc: raw.Libc,
		GLIBCXXMax: raw.GLIBCXXMax, KernelMin: raw.KernelMin,
		BundledLibs: raw.BundledLibs, fields: map[string]bool{},
	}
	for k := range fields {
		r.fields[k] = true
	}
	return ValidateHostRequirements(*r)
}

var (
	sonameRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	reqVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+(?:\.[0-9]+)?$`)
)

// ParseHostRequirements strictly decodes host_requirements. Unknown fields,
// unknown OS/arch/libc types and malformed versions fail closed.
func ParseHostRequirements(raw []byte) (HostRequirements, error) {
	var req HostRequirements
	if len(bytes.TrimSpace(raw)) == 0 {
		return req, validationf("host_requirements is required")
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		if errors.Is(err, ErrInvalidRequirements) {
			return req, err
		}
		return req, validationf("host_requirements: %v", err)
	}
	if err := ValidateHostRequirements(req); err != nil {
		return req, err
	}
	return req, nil
}

// ValidateHostRequirements checks a decoded requirement value.
func ValidateHostRequirements(req HostRequirements) error {
	if req.OS == "" {
		return validationf("host_requirements.os is required")
	}
	switch req.OS {
	case "linux", "any":
	default:
		return validationf("host_requirements.os %q is unsupported (want linux or any)", req.OS)
	}
	if req.Arch == "" {
		return validationf("host_requirements.arch is required")
	}
	switch req.Arch {
	case "amd64", "arm64", "any":
	default:
		return validationf("host_requirements.arch %q is unsupported (want amd64, arm64 or any)", req.Arch)
	}
	if (req.OS == "any") != (req.Arch == "any") {
		return validationf("host_requirements os/arch must both be any or both name a platform")
	}
	if req.OS == "any" {
		extra := false
		if req.fields != nil {
			for k := range req.fields {
				if k != "os" && k != "arch" {
					extra = true
				}
			}
		} else if req.Libc != nil || req.GLIBCXXMax != nil || req.KernelMin != "" || req.BundledLibs != nil {
			extra = true
		}
		if extra {
			return validationf("host_requirements: data artifact with os/arch any may declare only os and arch")
		}
	} else {
		if req.fields != nil {
			if !req.fields["glibcxx_max"] {
				return validationf("host_requirements.glibcxx_max is required for native artifacts (use null when host libstdc++ is unused)")
			}
			if !req.fields["bundled_libs"] {
				return validationf("host_requirements.bundled_libs is required for native artifacts (use [] when none are bundled)")
			}
		} else {
			// Struct literals have no field-presence map. Fail closed: a native
			// requirement must explicitly carry both mandatory fields rather
			// than silently omitting them. Callers that need an explicit null
			// glibcxx_max must decode through ParseHostRequirements.
			if req.GLIBCXXMax == nil {
				return validationf("host_requirements.glibcxx_max is required for native artifacts (use null when host libstdc++ is unused)")
			}
			if req.BundledLibs == nil {
				return validationf("host_requirements.bundled_libs is required for native artifacts (use [] when none are bundled)")
			}
		}
	}
	if req.Libc != nil {
		switch req.Libc.Type {
		case "glibc", "musl":
		default:
			return validationf("host_requirements.libc.type %q is unsupported (want glibc or musl)", req.Libc.Type)
		}
		if req.Libc.Type == "musl" && req.GLIBCXXMax != nil && strings.TrimSpace(*req.GLIBCXXMax) != "" {
			return validationf("host_requirements: musl artifact must not declare glibcxx_max")
		}
		if !reqVersionRE.MatchString(req.Libc.MinVersion) {
			return validationf("host_requirements.libc.min_version %q is invalid", req.Libc.MinVersion)
		}
		if _, err := ParseVersion(req.Libc.MinVersion); err != nil {
			return validationf("host_requirements.libc.min_version: %v", err)
		}
	}
	if req.GLIBCXXMax != nil && strings.TrimSpace(*req.GLIBCXXMax) != "" {
		if !reqVersionRE.MatchString(*req.GLIBCXXMax) {
			return validationf("host_requirements.glibcxx_max %q is invalid", *req.GLIBCXXMax)
		}
		if _, err := ParseVersion(*req.GLIBCXXMax); err != nil {
			return validationf("host_requirements.glibcxx_max: %v", err)
		}
	}
	if req.KernelMin != "" {
		if !reqVersionRE.MatchString(req.KernelMin) {
			return validationf("host_requirements.kernel_min %q is invalid", req.KernelMin)
		}
		if _, err := ParseVersion(req.KernelMin); err != nil {
			return validationf("host_requirements.kernel_min: %v", err)
		}
	}
	seen := map[string]bool{}
	for _, lib := range req.BundledLibs {
		if !sonameRE.MatchString(lib) || strings.Contains(lib, "..") {
			return validationf("host_requirements.bundled_libs contains invalid library name %q", lib)
		}
		if seen[lib] {
			return validationf("host_requirements.bundled_libs contains duplicate %q", lib)
		}
		if strings.HasPrefix(lib, "libc.so") || strings.HasPrefix(lib, "ld-linux") || strings.HasPrefix(lib, "ld-musl") {
			return validationf("host_requirements.bundled_libs must not bundle host glibc (%q)", lib)
		}
		seen[lib] = true
	}
	return nil
}

func (r HostRequirements) IsData() bool { return r.OS == "any" && r.Arch == "any" }

// ErrInvalidRequirements marks typed fail-closed host-requirement errors.
var ErrInvalidRequirements = errors.New("invalid host requirements")

// ValidationError is a typed host-requirements validation failure.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }
func (e *ValidationError) Unwrap() error { return ErrInvalidRequirements }

func validationf(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}
