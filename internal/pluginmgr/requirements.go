package pluginmgr

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BurntSushi/toml"

	"voicego/internal/configedit"
)

// RequirementStatus describes one runtime requirement check result.
type RequirementStatus struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Optional    bool     `json:"optional"`
	Satisfied   bool     `json:"satisfied"`
	Path        string   `json:"path,omitempty"`
	Detail      string   `json:"detail,omitempty"`
	Hints       []string `json:"hints,omitempty"`
	PackageHint string   `json:"package_hint,omitempty"`
}

// RequirementReport is the result of a requirements preflight.
type RequirementReport struct {
	Requirements []RequirementStatus `json:"requirements"`
	Missing      []RequirementStatus `json:"missing,omitempty"`
}

// PreflightRequirements checks a manifest's runtime requirements against
// staged files and the local filesystem. It never invokes package managers.
// configData is the effective engine config (template or existing) and is
// consulted for requirement config_key paths.
func PreflightRequirements(m *Manifest, stagedDir string, configData []byte, getenv func(string) string) (*RequirementReport, error) {
	return PreflightRequirementsWithOptions(m, stagedDir, configData, getenv, PreflightOptions{})
}

// PreflightCatalogProvider describes catalog-provided assets that satisfy a
// runtime requirement. Root is the resolved binding root: the staged parent
// root during fresh plugin install (Staged == true) or the final engine data /
// requirement root for installed assets. AssetIDs are the selected or
// installed healthy asset ids bound to the requirement; a catalog descriptor
// alone never satisfies a requirement.
type PreflightCatalogProvider struct {
	Requirement string
	Root        string
	AssetIDs    []string
	Staged      bool
	// Planned marks a selected catalog asset whose final tree is not written
	// yet. Its binding root is known and explicit-config consistency is still
	// checked, but the directory itself is not required to exist yet.
	Planned bool
}

// PreflightOptions extends runtime requirement preflight with transaction-aware
// inputs such as staged model directories and catalog-provided asset roots.
type PreflightOptions struct {
	StagedModelPaths []string
	CatalogProviders map[string]PreflightCatalogProvider
}

// PreflightRequirementsWithOptions is PreflightRequirements with staged model
// directories considered satisfiable for model_dir requirements.
func PreflightRequirementsWithOptions(m *Manifest, stagedDir string, configData []byte, getenv func(string) string, opts PreflightOptions) (*RequirementReport, error) {
	rep := &RequirementReport{}
	if m == nil || m.Runtime == nil {
		return rep, nil
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := map[string]any{}
	if len(configData) > 0 {
		_, _ = toml.Decode(string(configData), &cfg)
	}
	for _, req := range m.Runtime.Requirements {
		provider, hasProvider := opts.CatalogProviders[req.ID]
		st, cerr := checkRequirement(req, stagedDir, cfg, getenv, opts.StagedModelPaths, provider, hasProvider)
		if cerr != nil {
			return nil, cerr
		}
		rep.Requirements = append(rep.Requirements, st)
		if !st.Satisfied && !req.Optional {
			rep.Missing = append(rep.Missing, st)
		}
	}
	if len(rep.Missing) > 0 {
		first := rep.Missing[0]
		hint := ""
		if len(first.Hints) > 0 {
			hint = ": " + strings.Join(first.Hints, "; ")
		}
		return rep, runtimef("runtime requirement %s is not satisfied%s", first.ID, hint)
	}
	return rep, nil
}

func checkRequirement(req Requirement, stagedDir string, cfg map[string]any, getenv func(string) string, stagedModelPaths []string, provider PreflightCatalogProvider, hasProvider bool) (RequirementStatus, error) {
	st := RequirementStatus{ID: req.ID, Kind: req.Kind, Optional: req.Optional}
	for _, pkg := range sortedPackageHints(req.SystemPackages) {
		st.Hints = append(st.Hints, pkg)
	}
	if req.HintURL != "" {
		st.Hints = append(st.Hints, "see "+req.HintURL)
	}
	if req.Kind == "model_dir" {
		st.Detail = "model directory is missing or empty"
	}
	provided := map[string]bool{}
	for _, p := range req.ProvidedBy {
		provided[p] = true
	}
	if provided["bundled"] && req.BundledPath != "" {
		p, _, perr := lstatContainedRegular(stagedDir, req.BundledPath)
		if perr != nil {
			if !errors.Is(perr, os.ErrNotExist) {
				st.Detail = "bundled_path rejected: " + perr.Error()
			}
		} else {
			st.Path = p
			st.Satisfied = true
			st.Detail = "bundled"
			return st, nil
		}
	}
	if provided["system"] && req.Kind == "library" {
		if soname := strings.TrimSpace(req.Soname); soname != "" {
			if p, ok := findSystemLibrary(soname, getenv); ok {
				st.Path = p
				st.Satisfied = true
				st.Detail = "system library"
				return st, nil
			}
		}
	}
	if hasProvider && provided["catalog"] {
		if provider.Requirement != "" && provider.Requirement != req.ID {
			return st, validationf("catalog provider requirement %q does not match %q", provider.Requirement, req.ID)
		}
		if len(provider.AssetIDs) == 0 {
			return st, validationf("catalog provider for requirement %q has no selected or installed asset ids", req.ID)
		}
		root := strings.TrimSpace(provider.Root)
		if root == "" {
			return st, validationf("catalog provider for requirement %q has an empty root", req.ID)
		}
		if req.ConfigKey != "" {
			if raw, ok := lookupConfigValue(cfg, req.ConfigKey); ok {
				if s, ok := raw.(string); ok && !configedit.SeedValueReplaceable(s) {
					expanded := filepath.Clean(expandUserPath(s, getenv))
					if expanded != filepath.Clean(root) {
						return st, validationf("binding conflict for runtime key %q: config value %q does not match catalog provider root %q", req.ConfigKey, s, root)
					}
				}
			}
		}
		okRoot := false
		switch {
		case provider.Staged:
			if fi, err := os.Lstat(root); err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
				okRoot = true
			}
		case provider.Planned:
			okRoot = true
		default:
			if fi, err := os.Stat(root); err == nil && fi.IsDir() {
				okRoot = true
			}
		}
		if okRoot {
			st.Path = root
			st.Satisfied = true
			switch {
			case provider.Staged:
				st.Detail = "staged catalog asset"
			case provider.Planned:
				st.Detail = "planned catalog asset"
			default:
				st.Detail = "catalog asset"
			}
			return st, nil
		}
	}
	if provided["user"] || provided["system"] {
		path := requirementConfigPath(req, cfg, getenv)
		st.Path = path
		if path != "" {
			if fi, err := os.Stat(path); err == nil {
				ok := fi.IsDir()
				if ok && req.Kind == "model_dir" {
					if entries, rerr := os.ReadDir(path); rerr != nil || len(entries) == 0 {
						ok = false
					}
				}
				if !ok && fi.Mode().IsRegular() && req.Kind == "library" {
					ok = true
				}
				if ok {
					st.Satisfied = true
					if req.Kind == "model_dir" {
						st.Detail = "model_directory"
					}
					return st, nil
				}
			}
			if req.Kind == "model_dir" && stagedModelWithin(path, stagedModelPaths) {
				st.Satisfied = true
				st.Detail = "staged model directory"
				return st, nil
			}
		}
	}
	if !st.Satisfied && provided["system"] && req.Default == "" && req.BundledPath == "" {
		explicitPath := false
		if req.ConfigKey != "" {
			if raw, ok := lookupConfigValue(cfg, req.ConfigKey); ok {
				if s, ok := raw.(string); ok && !configedit.SeedValueReplaceable(s) {
					explicitPath = true
				}
			}
		}
		if !explicitPath && (req.Kind == "voice_data" || req.Kind == "data_dir") {
			// Compiled-in fallback for system data (for example classic eSpeak's
			// compiled-in espeak-data directory) cannot be stat-checked from an
			// empty config; conformance verifies it in the engine context.
			st.Satisfied = true
			st.Detail = "deferred to engine default (verified by conformance)"
			return st, nil
		}
	}
	if !st.Satisfied {
		if pkgs := sortedPackageHints(req.SystemPackages); len(pkgs) > 0 {
			st.PackageHint = strings.Join(pkgs, " ")
		}
	}
	return st, nil
}

func stagedModelWithin(base string, staged []string) bool {
	base = filepath.Clean(base)
	// The configured model directory must already exist as a real directory;
	// otherwise a staged target string could mark a missing or non-directory
	// path satisfied.
	fi, err := os.Lstat(base)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false
	}
	for _, p := range staged {
		if strings.TrimSpace(p) == "" {
			continue
		}
		rel, err := filepath.Rel(base, filepath.Clean(p))
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

func sortedPackageHints(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// deterministic insertion sort (small maps)
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s: %s", k, m[k]))
	}
	return out
}

func requirementConfigPath(req Requirement, cfg map[string]any, getenv func(string) string) string {
	if req.ConfigKey != "" {
		if v, ok := lookupConfigValue(cfg, req.ConfigKey); ok {
			if s, ok := v.(string); ok && !configedit.SeedValueReplaceable(s) {
				return expandUserPath(s, getenv)
			}
		}
	}
	if req.Default != "" {
		return expandUserPath(req.Default, getenv)
	}
	if req.BundledPath != "" {
		return filepath.FromSlash(req.BundledPath)
	}
	return ""
}

func lookupConfigValue(doc map[string]any, key string) (any, bool) {
	parts := strings.Split(key, ".")
	var cur any = doc
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[p]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func expandUserPath(p string, getenv func(string) string) string {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "~/") || p == "~" {
		home := strings.TrimSpace(getenv("HOME"))
		if home == "" {
			return p
		}
		if p == "~" {
			return home
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

// regularFileTarget follows symlinks, requires a regular file and returns the
// resolved target path so system-library checks accept versioned sonames such
// as libespeak.so.1 -> libespeak.so.1.1.49 while still rejecting directories,
// devices, dangling links and loops.
func regularFileTarget(path string) (string, bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	fi, err = os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	return resolved, true
}

func findSystemLibrary(soname string, getenv func(string) string) (string, bool) {
	if filepath.IsAbs(soname) {
		return regularFileTarget(soname)
	}
	// Reject path separators in a soname; the manifest validator does not
	// model sonames, but runtime requirement entries are untrusted input.
	if strings.ContainsAny(soname, `/\`) || soname == "." || soname == ".." {
		return "", false
	}
	var dirs []string
	if ld := getenv("LD_LIBRARY_PATH"); ld != "" {
		for _, d := range filepath.SplitList(ld) {
			if d != "" {
				dirs = append(dirs, d)
			}
		}
	}
	arch := runtime.GOARCH
	multi := map[string]string{
		"amd64": "x86_64-linux-gnu",
		"arm64": "aarch64-linux-gnu",
		"386":   "i386-linux-gnu",
		"arm":   "arm-linux-gnueabihf",
	}[arch]
	dirs = append(dirs, "/usr/local/lib", "/usr/lib", "/usr/lib64", "/lib", "/lib64")
	if multi != "" {
		dirs = append(dirs, "/usr/lib/"+multi, "/lib/"+multi)
	}
	for _, d := range dirs {
		p := filepath.Join(d, soname)
		if target, ok := regularFileTarget(p); ok {
			return target, true
		}
	}
	return "", false
}
