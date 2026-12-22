package configedit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"voicego/internal/config"
	"voicego/internal/config/schema"
	"voicego/internal/lint"
	enginehost "voicego/internal/plugin"
	"voicego/internal/tomlspan"
)

func lintSchemaPtr(md EngineMetadata) *enginehost.PluginConfigSchema {
	if md.HasSchema && md.Schema != nil {
		return md.Schema
	}
	return nil
}

// lintEngineConfig validates candidate engine config bytes against the
// metadata-resolved config_schema. Used by Plan for template preflight.
func lintEngineConfig(s *Service, name string, md EngineMetadata, data []byte) []Diagnostic {
	var out []Diagnostic
	if md.HasSchema && md.Schema == nil {
		if md.Warning != "" {
			out = append(out, Diagnostic{Severity: SeverityInfo, Message: md.Warning})
		}
		return out
	}
	return append(out, lint.ValidateEngineConfig(name, data, lintSchemaPtr(md))...)
}

func loadErrDiagnostics(rootPath string, err error) []Diagnostic {
	if err == nil {
		return nil
	}
	var ce *config.ConfigError
	if errors.As(err, &ce) {
		out := make([]Diagnostic, 0, len(ce.Fields))
		for _, f := range ce.Fields {
			msg := f.Msg
			if msg == "" {
				msg = err.Error()
			}
			out = append(out, Diagnostic{Severity: SeverityError, Path: f.Path, Message: msg})
		}
		if len(out) > 0 {
			return out
		}
	}
	return []Diagnostic{{Severity: SeverityError, Path: rootPath, Message: err.Error()}}
}

func convertConfigErr(rootPath string, err error) []Diagnostic {
	if err == nil {
		return nil
	}
	var ce *config.ConfigError
	if errors.As(err, &ce) && len(ce.Fields) > 0 {
		out := make([]Diagnostic, 0, len(ce.Fields))
		for _, f := range ce.Fields {
			out = append(out, Diagnostic{Severity: SeverityError, Path: f.Path, Message: f.Msg})
		}
		return out
	}
	if errors.Is(err, config.ErrConfigInvalid) {
		return []Diagnostic{{Severity: SeverityError, Path: rootPath, Message: err.Error()}}
	}
	return []Diagnostic{{Severity: SeverityError, Path: rootPath, Message: err.Error()}}
}

type diagKey struct {
	sev  lint.Severity
	path string
	msg  string
}

type diagSet struct {
	list []Diagnostic
	seen map[diagKey]bool
}

func (d *diagSet) add(diags ...Diagnostic) {
	if d.seen == nil {
		d.seen = make(map[diagKey]bool)
	}
	for _, x := range diags {
		if x.Severity == "" {
			x.Severity = SeverityError
		}
		k := diagKey{sev: x.Severity, path: x.Path, msg: x.Message}
		if d.seen[k] {
			continue
		}
		d.seen[k] = true
		d.list = append(d.list, x)
	}
}

// Validate runs fast static validation (and deep validation via internal/lint
// when requested) against cs's overlay (report §4.1, §5.3). A nil cs validates
// the config currently on disk.
func (s *Service) Validate(ctx context.Context, cs *ChangeSet, opts ValidateOptions) []Diagnostic {
	if s == nil {
		return []Diagnostic{{Severity: SeverityError, Message: "nil service"}}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var overlay map[string][]byte
	if cs != nil && len(cs.Overlay) > 0 {
		overlay = cs.Overlay
	}
	var ds diagSet
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	loaded, err := config.LoadWithOverlay(ctx, s.RootPath, config.Overlay(overlay))
	if err != nil {
		ds.add(loadErrDiagnostics(s.RootPath, err)...)
		return ds.list
	}

	// Root schema validation on the raw candidate root map.
	rawRoot, rawOK := candidateFileData(s.RootPath, overlay)
	var rootMap map[string]any
	if rawOK {
		m, derr := tomlspan.DecodeMap(rawRoot)
		if derr != nil {
			ds.add(Diagnostic{Severity: SeverityError, Path: s.RootPath, Message: fmt.Sprintf("parse root config: %v", derr)})
		} else {
			rootMap = m
			ds.add(validateRootSchema(s.schemaTable(), rootMap)...)
		}
	}

	// Drop-in shadow warnings and server.socket compatibility warning.
	for _, sh := range loaded.ShadowedDropIns {
		ds.add(Diagnostic{Severity: SeverityWarning, Path: s.RootPath, Message: sh.String()})
	}
	if loaded.ServerSocketIgnored {
		ds.add(Diagnostic{
			Severity: SeverityWarning,
			Path:     "server.socket",
			Message:  "both [transports.*] and legacy [server].socket are set; [transports.*] is authoritative",
		})
	}

	v2Configured := len(loaded.Root.Engines.Engine) > 0
	if v2Configured {
		if verr := config.Validate(ctx, loaded, nil, nil, logger); verr != nil {
			ds.add(convertConfigErr(s.RootPath, verr)...)
		}
	} else {
		// Legacy configs cannot be validated against nil registries.
		explicitEngines := false
		if rootMap != nil {
			if _, ok := rootMap["engines"]; ok {
				explicitEngines = true
			}
		}
		if explicitEngines {
			ds.add(Diagnostic{
				Severity: SeverityError,
				Path:     "engines",
				Message:  "zero engines configured; at least one [[engines.engine]] entry or engines.d drop-in is required",
			})
		} else {
			ds.add(Diagnostic{
				Severity: SeverityInfo,
				Path:     s.RootPath,
				Message:  "legacy config: full validation requires `voicegod -lint` (or add an [engines] section)",
			})
		}
		ds.add(validateLegacyEndpointIDs(loaded)...)
	}

	// Output endpoint hints validation (known keys only; unknown keys allowed).
	ds.add(validateEndpointHints(s.RootPath, loaded)...)

	// Engine config TOML syntax + manifest config_schema validation.
	for _, eng := range loaded.Root.Engines.Engine {
		if eng.Name == "" || eng.Config == "" {
			continue
		}
		data, ok := loaded.EngineConfigBytes[eng.Name]
		if !ok {
			// Disabled engines may legally have no config file; enabled engines
			// missing config are reported by config.Validate above.
			continue
		}
		md := s.engineMetadata(eng.Name)
		logical := loaded.EngineConfigPaths[eng.Name]
		if logical == "" {
			logical = eng.Config
		}
		for _, d := range validateEngineConfigData(eng.Name, logical, md, data) {
			ds.add(d)
		}
	}

	if opts.Deep {
		deep := lint.Run
		lctx := ctx
		var cancel context.CancelFunc
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		lctx, cancel = context.WithTimeout(ctx, timeout)
		res, lerr := deep(lctx, lint.Options{
			RootPath: s.RootPath,
			Overlay:  config.Overlay(overlay),
			Timeout:  timeout,
			Logger:   opts.Logger,
			WorkDir:  opts.WorkDir,
		})
		cancel()
		if res != nil {
			ds.add(res.Diagnostics...)
		}
		if lerr != nil && !hasFastErrorDiag(ds.list) {
			ds.add(Diagnostic{Severity: SeverityError, Path: s.RootPath, Message: lerr.Error()})
		}
	}
	return ds.list
}

func hasFastErrorDiag(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == SeverityError {
			return true
		}
	}
	return false
}

func validateEngineConfigData(name, logical string, md EngineMetadata, data []byte) []Diagnostic {
	var base []Diagnostic
	if md.HasSchema && md.Schema == nil {
		if md.Warning != "" {
			base = append(base, Diagnostic{Severity: SeverityInfo, Message: md.Warning})
		}
	} else {
		base = lint.ValidateEngineConfig(name, data, lintSchemaPtr(md))
	}
	out := make([]Diagnostic, 0, len(base))
	for _, d := range base {
		p := d.Path
		if p == "" {
			p = logical
		} else if logical != "" {
			p = logical + ":" + p
		}
		out = append(out, Diagnostic{Severity: d.Severity, Path: p, Message: d.Message})
	}
	return out
}

// candidateFileData returns candidate bytes for logical from overlay or disk.
func candidateFileData(logical string, overlay map[string][]byte) ([]byte, bool) {
	t, err := tomlspan.InspectTarget(logical)
	if err != nil {
		// Fall back to direct disk read/overlay exact key matching.
		if len(overlay) > 0 {
			if b, ok := overlay[logical]; ok {
				return append([]byte(nil), b...), true
			}
		}
		return nil, false
	}
	if len(overlay) > 0 {
		if b, ok := overlay[t.Resolved]; ok {
			return append([]byte(nil), b...), true
		}
		if b, ok := overlay[t.Logical]; ok {
			return append([]byte(nil), b...), true
		}
	}
	if t.Exists {
		return append([]byte(nil), t.Data...), true
	}
	return nil, false
}

func validateRootSchema(tbl schema.Table, root map[string]any) []Diagnostic {
	var out []Diagnostic
	for _, k := range tbl {
		if k.Target != "" && k.Target != schema.TargetRoot {
			continue
		}
		if strings.HasPrefix(k.Path, "engines.engine.") ||
			strings.HasPrefix(k.Path, "include.output.") ||
			strings.HasPrefix(k.Path, "include.speech.") {
			continue // array tables: validated by Load/Validate and stanza checks
		}
		if k.Kind == schema.KindTable {
			continue
		}
		segs := strings.Split(k.Path, ".")
		v, ok := mapGetPath(root, segs)
		if !ok {
			continue
		}
		if err := checkSchemaValue(k, v); err != nil {
			out = append(out, Diagnostic{Severity: SeverityError, Path: k.Path, Message: err.Error()})
		}
	}
	return out
}

func checkSchemaValue(k schema.Key, v any) error {
	if k.Kind == schema.KindEnum {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("value %v (%T) must be a string enum value", v, v)
		}
		matched := false
		for _, e := range k.Enum {
			if e == s || strings.EqualFold(e, s) {
				matched = true
				break
			}
		}
		if !matched && k.Path == "server.log_level" && strings.EqualFold(s, "warning") {
			matched = true
		}
		if matched {
			return nil
		}
		return fmt.Errorf("value %q not in enum [%s]", s, strings.Join(k.Enum, ", "))
	}
	_, err := coerceForKind(v, k.Kind, k.Enum, k.Min, k.Max)
	if err != nil {
		return fmt.Errorf("%v", err)
	}
	return nil
}

func validateLegacyEndpointIDs(loaded *config.Loaded) []Diagnostic {
	var out []Diagnostic
	seen := make(map[string]int)
	for i, outCfg := range loaded.Outputs {
		if outCfg.Name == "" {
			out = append(out, Diagnostic{Severity: SeverityError, Path: fmt.Sprintf("include.output[%d].name", i), Message: "must be set"})
			continue
		}
		id := outCfg.EndpointID()
		field := "endpoint"
		if outCfg.Endpoint == "" {
			field = "name"
		}
		if id == "auto" {
			out = append(out, Diagnostic{Severity: SeverityError, Path: fmt.Sprintf("include.output[%d].%s", i, field), Message: "endpoint ID must not be \"auto\""})
			continue
		}
		if !validEndpointID(id) {
			out = append(out, Diagnostic{Severity: SeverityError, Path: fmt.Sprintf("include.output[%d].%s", i, field), Message: fmt.Sprintf("invalid endpoint ID %q: must match [A-Za-z0-9][A-Za-z0-9._-]*", id)})
			continue
		}
		if prev, dup := seen[id]; dup {
			out = append(out, Diagnostic{Severity: SeverityError, Path: fmt.Sprintf("include.output[%d].%s", i, field), Message: fmt.Sprintf("duplicate endpoint ID %q (first at include.output[%d])", id, prev)})
			continue
		}
		seen[id] = i
	}
	return out
}

func validateEndpointHints(rootPath string, loaded *config.Loaded) []Diagnostic {
	var out []Diagnostic
	for i, outCfg := range loaded.Outputs {
		if i >= len(loaded.OutputBytes) {
			break
		}
		raw := loaded.OutputBytes[i]
		m, err := tomlspan.DecodeMap(raw)
		if err != nil {
			continue // Load parses output files already; syntax errors surface there
		}
		logical := outCfg.EndpointID()
		if logical == "" {
			logical = fmt.Sprintf("include.output[%d]", i)
		} else if i < len(loaded.Root.Include.Output) && loaded.Root.Include.Output[i].Path != "" {
			logical = loaded.Root.Include.Output[i].Path
		}
		hints := schema.OutputTable(outCfg.Name)
		for _, k := range hints {
			if k.Kind == schema.KindTable {
				continue
			}
			segs := strings.Split(k.Path, ".")
			v, ok := mapGetPath(m, segs)
			if !ok {
				continue
			}
			if err := checkSchemaValue(k, v); err != nil {
				out = append(out, Diagnostic{
					Severity: SeverityError,
					Path:     logical + ":" + k.Path,
					Message:  err.Error(),
				})
			}
		}
	}
	return out
}
