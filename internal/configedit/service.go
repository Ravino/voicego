package configedit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"voicego/internal/config/schema"
	enginehost "voicego/internal/plugin"
)

// Service is the shared plan/validate/apply transaction service (report §4.1).
type Service struct {
	RootPath string // absolute cleaned logical root config path
	Paths    Paths
	Schema   schema.Table
	IDs      IDResolver
	Now      func() time.Time

	// Optional hooks.
	Failpoint       FailpointFunc       // crash-injection hook (tests/W8a harness)
	PluginReconcile PluginReconcileFunc // plugin journal reconciler (W6b)
	ActorUID        int
}

// NewService creates a Service with resolved XDG paths, the root schema table
// and the default manifest resolver. An optional Paths argument overrides the
// environment-derived XDG paths.
func NewService(rootPath string, paths ...Paths) (*Service, error) {
	if strings.TrimSpace(rootPath) == "" {
		return nil, errf(ExitUsage, "service", "root config path is required")
	}
	abs, err := filepath.Abs(rootPath)
	if err != nil {
		return nil, wrapErr(ExitOperational, "service", err, "resolve root config path %s", rootPath)
	}
	abs = filepath.Clean(abs)
	var p Paths
	if len(paths) > 0 && !paths[0].zero() {
		p = paths[0]
		// Fill missing runtime base from environment when possible.
		if p.RuntimeBase == "" {
			if env, err := ResolvePaths(); err == nil {
				p.RuntimeBase = env.RuntimeBase
			}
		}
	} else {
		p, err = ResolvePaths()
		if err != nil {
			return nil, err
		}
	}
	s := &Service{
		RootPath: abs,
		Paths:    p,
		Schema:   schema.Root,
		Now:      time.Now,
		ActorUID: os.Geteuid(),
	}
	s.IDs = DefaultResolver{Options: enginehost.ManifestLookupOptions{
		StateHome: p.StateHome,
		DataHome:  p.DataHome,
	}}
	return s, nil
}

func (s *Service) paths() Paths {
	if s == nil {
		return Paths{}
	}
	p := s.Paths
	if p.Home == "" && p.ConfigHome == "" && p.DataHome == "" && p.StateHome == "" && p.CacheHome == "" {
		if env, err := ResolvePaths(); err == nil {
			return env
		}
		return p
	}
	if p.RuntimeBase == "" {
		if env, err := ResolvePaths(); err == nil {
			p.RuntimeBase = env.RuntimeBase
		}
	}
	return p
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) schemaTable() schema.Table {
	if s != nil && len(s.Schema) > 0 {
		return s.Schema
	}
	return schema.Root
}

func (s *Service) failpoint(step string) error {
	if s == nil || s.Failpoint == nil {
		return nil
	}
	return s.Failpoint(step)
}

func (s *Service) actorUID(optUID int) int {
	if optUID != 0 {
		return optUID
	}
	if s != nil && s.ActorUID != 0 {
		return s.ActorUID
	}
	return os.Geteuid()
}

func isSimulatedCrash(err error) bool {
	return err != nil && errors.Is(err, ErrSimulatedCrash)
}
