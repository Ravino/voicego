package pluginmgr

import (
	"testing"
)

func TestPluginCompatibilityUnknownWithoutCatalogMetadata(t *testing.T) {
	t.Run("local_bundle_no_catalog", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.2.0", Sign: true})
		mgr := e.manager()
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
		requireNoError(t, err, "install local bundle")

		info, err := mgr.Info(t.Context(), "beta", InfoOptions{})
		requireNoError(t, err, "info beta")
		if info.CompatibilityKnown || info.Compatible || info.HostRequirements != nil || len(info.Unmet) != 0 {
			t.Fatalf("info compatibility = known %v compatible %v req %+v unmet %+v, want unknown",
				info.CompatibilityKnown, info.Compatible, info.HostRequirements, info.Unmet)
		}

		res, err := mgr.List(t.Context(), ListOptions{Installed: true})
		requireNoError(t, err, "list installed")
		var beta *PluginSummary
		for i := range res.Plugins {
			if res.Plugins[i].Engine == "beta" {
				beta = &res.Plugins[i]
				break
			}
		}
		if beta == nil {
			t.Fatalf("list missing beta: %+v", res.Plugins)
		}
		if beta.CompatibilityKnown || beta.Compatible || beta.HostRequirements != nil {
			t.Fatalf("list beta compatibility = known %v compatible %v req %+v, want unknown",
				beta.CompatibilityKnown, beta.Compatible, beta.HostRequirements)
		}

		// Unknown compatibility must not be treated as compatible by --compatible.
		res, err = mgr.List(t.Context(), ListOptions{Installed: true, Compatible: true})
		requireNoError(t, err, "list compatible")
		for _, pl := range res.Plugins {
			if pl.Engine == "beta" {
				t.Fatalf("compatible filter included unknown-compatibility beta: %+v", pl)
			}
		}
	})

	t.Run("catalog_metadata_known", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
		cat := e.simpleCatalog("beta", "1.0.0", bundle)
		idx, _, _ := e.catalog(cat, true)
		mgr := e.manager(func(o *Options) { o.CatalogURL = idx })
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "beta"})
		requireNoError(t, err, "install catalog bundle")

		info, err := mgr.Info(t.Context(), "beta", InfoOptions{})
		requireNoError(t, err, "info beta")
		if !info.CompatibilityKnown || !info.Compatible || info.HostRequirements == nil {
			t.Fatalf("info compatibility = known %v compatible %v req %+v, want known compatible",
				info.CompatibilityKnown, info.Compatible, info.HostRequirements)
		}

		res, err := mgr.List(t.Context(), ListOptions{Installed: true, Compatible: true})
		requireNoError(t, err, "list compatible")
		found := false
		for _, pl := range res.Plugins {
			if pl.Engine == "beta" {
				found = true
				if !pl.CompatibilityKnown || !pl.Compatible || pl.HostRequirements == nil {
					t.Fatalf("list beta compatibility = %+v, want known compatible", pl)
				}
			}
		}
		if !found {
			t.Fatalf("compatible filter omitted known-compatible beta: %+v", res.Plugins)
		}
	})
}
