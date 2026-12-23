package pluginmgr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"voicego/internal/configedit"
	"voicego/internal/lint"
	enginehost "voicego/internal/plugin"
	"voicego/pkg/sdk/engine/enginetest"
)

// DefaultConformanceTimeout bounds a single black-box engine conformance run.
const DefaultConformanceTimeout = 60 * time.Second

// ValidateConfigBytes validates candidate engine config bytes against the
// plugin's manifest config_schema (or generic TOML checks when schema is nil).
func ValidateConfigBytes(engine string, data []byte, schema *enginehost.PluginConfigSchema) ([]string, error) {
	diags := lint.ValidateEngineConfig(engine, data, schema)
	var errs, warnings []string
	for _, d := range diags {
		switch d.Severity {
		case lint.SeverityError:
			if d.Path != "" {
				errs = append(errs, d.Path+": "+d.Message)
			} else {
				errs = append(errs, d.Message)
			}
		case lint.SeverityWarning:
			if d.Path != "" {
				warnings = append(warnings, d.Path+": "+d.Message)
			} else {
				warnings = append(warnings, d.Message)
			}
		}
	}
	if len(errs) > 0 {
		return warnings, validationf("engine config for %s failed validation: %s", engine, strings.Join(errs, "; "))
	}
	return warnings, nil
}

// ValidateTemplate validates the staged config template bytes.
func ValidateTemplate(engine string, vb *VerifiedBundle, template []byte) ([]string, error) {
	return ValidateConfigBytes(engine, template, vb.Manifest.ConfigSchemaForHost())
}

// applyConfigOverlay returns a temporary runtime config with overlay keys
// applied on top of base. It is used only for staged conformance/preflight and
// never writes or replaces the persistent engine config. Keys are dotted TOML
// paths; overlay values override base values in the returned copy.
func applyConfigOverlay(base []byte, overlay map[string]any) ([]byte, error) {
	if len(overlay) == 0 {
		return base, nil
	}
	doc := map[string]any{}
	if len(bytes.TrimSpace(base)) > 0 {
		if _, err := toml.Decode(string(base), &doc); err != nil {
			return nil, validationf("parse runtime config overlay base: %v", err)
		}
	}
	keys := make([]string, 0, len(overlay))
	for k := range overlay {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if strings.TrimSpace(key) == "" {
			return nil, validationf("runtime config overlay key is empty")
		}
		parts := strings.Split(key, ".")
		cur := doc
		for i, part := range parts {
			if part == "" {
				return nil, validationf("runtime config overlay key %q has an empty component", key)
			}
			if i == len(parts)-1 {
				cur[part] = overlay[key]
				break
			}
			next, ok := cur[part].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[part] = next
			}
			cur = next
		}
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return nil, validationf("encode runtime config overlay: %v", err)
	}
	return buf.Bytes(), nil
}

// RunConformance runs the W6a black-box suite against a staged engine binary
// with ctx cancellation and a bounded default timeout. When skip is true the
// file preflight (binary executable + config readable) still runs, but the
// engine process is not started. configData, when non-nil, is materialized in
// a private temporary file passed through VOICEGO_PLUGIN_CONFIG.
func RunConformance(ctx context.Context, binaryPath, engine string, configData []byte, timeout time.Duration, skip bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultConformanceTimeout
	}
	base := filepath.Base(binaryPath)
	if !strings.HasPrefix(base, "voicego-engine-") {
		return runtimef("conformance failed: binary %q must be named %q", binaryPath, EngineBinaryName(engine))
	}
	cfgPath := ""
	var tmpDir string
	if configData != nil {
		var err error
		tmpDir, err = os.MkdirTemp("", "voicego-plugin-conf-")
		if err != nil {
			return wrapErr(configedit.ExitOperational, "conformance", err, "create temporary config directory")
		}
		defer os.RemoveAll(tmpDir)
		if err := os.Chmod(tmpDir, 0o700); err != nil {
			return wrapErr(configedit.ExitOperational, "conformance", err, "chmod temporary config directory")
		}
		cfgPath = filepath.Join(tmpDir, engine+".toml")
		if err := os.WriteFile(cfgPath, configData, 0o600); err != nil {
			return wrapErr(configedit.ExitOperational, "conformance", err, "write temporary config")
		}
	}
	collector := &enginetest.ErrorCollector{}
	err := enginetest.CheckBinaryContext(ctx, enginetest.CheckOptions{
		BinaryPath:     binaryPath,
		ConfigPath:     cfgPath,
		ExpectedEngine: engine,
		Timeout:        timeout,
		SkipExecution:  skip,
	}, collector)
	if err != nil {
		if skip && collector.Err() == nil {
			// File preflight failed; still a runtime precondition failure.
			return runtimef("engine preflight failed for %s: %v", engine, err)
		}
		var ce *configedit.Error
		if errors.As(err, &ce) {
			return err
		}
		return runtimef("engine conformance failed for %s: %v", engine, err)
	}
	return nil
}
