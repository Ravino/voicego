package configedit

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"voicego/internal/config"
	"voicego/internal/tomlspan"
)

// viewLoaded runs fn under the read-only lock policy (report §2.2): wait up
// to 200ms for the mutation lock and reconcile journals when acquired; if the
// lock is still busy, proceed read-only without reconciliation.
func (s *Service) viewLoaded(ctx context.Context, fn func() error) error {
	if s == nil {
		return errf(ExitOperational, "view", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return wrapErr(ExitOperational, "view", err, "context")
	}
	lock, err := s.acquireServiceLock(-1)
	if err != nil {
		if IsCode(err, ExitConflict) && strings.Contains(err.Error(), "another voicego operation is running") {
			// Read-only commands proceed without reconciliation when the lock
			// stays busy after the 200ms grace period.
			return fn()
		}
		return err
	}
	defer lock.Release()
	if _, rerr := s.reconcileLocked(ctx, true); rerr != nil {
		return rerr
	}
	return fn()
}

// Load returns the overlay-aware effective configuration view. Read-only:
// reconciles pending journals when the lock is available within 200ms.
func (s *Service) Load(ctx context.Context) (*config.Loaded, error) {
	return s.LoadWithOverlay(ctx, nil)
}

// LoadWithOverlay is Load with an explicit candidate overlay (draft previews,
// validation and show/get merging).
func (s *Service) LoadWithOverlay(ctx context.Context, overlay map[string][]byte) (*config.Loaded, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var loaded *config.Loaded
	err := s.viewLoaded(ctx, func() error {
		l, err := config.LoadWithOverlay(ctx, s.RootPath, config.Overlay(overlay))
		if err != nil {
			return &Error{Code: ExitValidation, Op: "load", Msg: err.Error(), Err: err, Paths: []string{s.RootPath}}
		}
		loaded = l
		return nil
	})
	if err != nil {
		return nil, err
	}
	return loaded, nil
}

// Digest returns the effective configuration digest of the current files.
func (s *Service) Digest(ctx context.Context) (string, error) {
	loaded, err := s.Load(ctx)
	if err != nil {
		return "", err
	}
	return config.DigestInputs(loaded), nil
}

// ListEngines returns configured engines (root and drop-in provenance) from
// the effective configuration.
func (s *Service) ListEngines(ctx context.Context) ([]EngineInfo, error) {
	loaded, err := s.Load(ctx)
	if err != nil {
		return nil, err
	}
	return s.engineInfos(loaded), nil
}

// Engines is an alias for ListEngines.
func (s *Service) Engines(ctx context.Context) ([]EngineInfo, error) {
	return s.ListEngines(ctx)
}

func (s *Service) engineInfos(loaded *config.Loaded) []EngineInfo {
	if loaded == nil {
		return nil
	}
	out := make([]EngineInfo, 0, len(loaded.Root.Engines.Engine))
	for _, e := range loaded.Root.Engines.Engine {
		info := EngineInfo{
			Name:         e.Name,
			Source:       "root",
			SourcePath:   e.SourcePath,
			DropIn:       e.DropIn,
			Enabled:      e.Enabled,
			EnabledSet:   e.EnabledSet,
			Load:         e.Load,
			Config:       e.Config,
			Validate:     e.Validate,
			OutputModule: e.OutputModule,
		}
		if e.DropIn {
			info.Source = "drop-in"
			info.SourcePath = e.DropInPath
		}
		if md := s.engineMetadata(e.Name); md.HasSchema {
			info.SchemaVersion = md.SchemaVersion
		}
		out = append(out, info)
	}
	return out
}

// ListEndpoints returns configured output endpoints in include order.
func (s *Service) ListEndpoints(ctx context.Context) ([]EndpointInfo, error) {
	loaded, err := s.Load(ctx)
	if err != nil {
		return nil, err
	}
	return s.endpointInfos(loaded)
}

// Endpoints is an alias for ListEndpoints.
func (s *Service) Endpoints(ctx context.Context) ([]EndpointInfo, error) {
	return s.ListEndpoints(ctx)
}

func (s *Service) endpointInfos(loaded *config.Loaded) ([]EndpointInfo, error) {
	if loaded == nil {
		return nil, nil
	}
	defaultOut := loaded.Root.Defaults.OutputModule
	overrides := make(map[string][]string)
	for _, e := range loaded.Root.Engines.Engine {
		if e.OutputModule != "" {
			overrides[e.OutputModule] = append(overrides[e.OutputModule], e.Name)
		}
	}
	out := make([]EndpointInfo, 0, len(loaded.Outputs))
	for i, o := range loaded.Outputs {
		id := o.EndpointID()
		info := EndpointInfo{
			ID:       id,
			Kind:     o.Name,
			Included: true,
		}
		if i < len(loaded.Root.Include.Output) {
			info.Path = loaded.Root.Include.Output[i].Path
		}
		if info.Path != "" {
			if t, err := tomlspan.InspectTarget(info.Path); err == nil {
				info.ResolvedPath = t.Resolved
				info.Exists = t.Exists
				if t.Exists {
					if m, derr := tomlspan.DecodeMap(t.Data); derr == nil {
						info.Keys = m
					}
				}
			} else {
				info.ResolvedPath = filepath.Clean(info.Path)
			}
		}
		if i < len(loaded.OutputBytes) && info.Keys == nil {
			if m, derr := tomlspan.DecodeMap(loaded.OutputBytes[i]); derr == nil {
				info.Keys = m
			}
		}
		info.DefaultOutputModule = defaultOut == id
		if names := overrides[id]; len(names) > 0 {
			info.EngineOverrides = append([]string(nil), names...)
		}
		out = append(out, info)
	}
	return out, nil
}

// ShowEndpoint returns one endpoint by ID, including its file path, decoded
// keys and references from [defaults].output_module / engine overrides.
func (s *Service) ShowEndpoint(ctx context.Context, id string) (*EndpointInfo, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errf(ExitUsage, "endpoint", "endpoint id is required")
	}
	list, err := s.ListEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == id {
			info := list[i]
			return &info, nil
		}
	}
	return nil, errf(ExitValidation, "endpoint", "unknown endpoint id %q", id)
}

// FindEndpoint returns the endpoint with the given exact ID and whether it was
// found (no error for an unknown ID).
func (s *Service) FindEndpoint(ctx context.Context, id string) (EndpointInfo, bool, error) {
	list, err := s.ListEndpoints(ctx)
	if err != nil {
		return EndpointInfo{}, false, err
	}
	for _, e := range list {
		if e.ID == id {
			return e, true, nil
		}
	}
	return EndpointInfo{}, false, nil
}

// OverlayForChanges converts a ChangeSet into a candidate overlay map keyed by
// resolved (and logical) paths. Deleted files are omitted.
func OverlayForChanges(cs *ChangeSet) map[string][]byte {
	if cs == nil {
		return nil
	}
	ov := make(map[string][]byte)
	for _, fc := range cs.Files {
		if fc.Delete || !afterExists(fc) {
			continue
		}
		data := append([]byte(nil), fc.After...)
		if fc.ResolvedPath != "" {
			ov[fc.ResolvedPath] = data
		}
		if fc.LogicalPath != "" {
			ov[fc.LogicalPath] = data
		}
	}
	for k, v := range cs.Overlay {
		ov[k] = append([]byte(nil), v...)
	}
	return ov
}

// ValidateLoaded converts a load error into diagnostics for callers that want
// the same shape as Validate.
func ValidateLoaded(rootPath string, err error) []Diagnostic {
	if err == nil {
		return nil
	}
	var ce *config.ConfigError
	if errors.As(err, &ce) {
		return loadErrDiagnostics(rootPath, err)
	}
	return []Diagnostic{{Severity: SeverityError, Path: rootPath, Message: err.Error()}}
}
