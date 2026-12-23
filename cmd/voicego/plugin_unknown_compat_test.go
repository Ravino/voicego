package main

import (
	"encoding/json"
	"strings"
	"testing"

	"voicego/internal/pluginmgr"
)

func TestPluginLocalOnlyCompatibilityUnknown(t *testing.T) {
	e := newPluginTestEnv(t)
	bundle, _ := e.bundle(pluginBundleSpec{Engine: "beta", Version: "1.2.0", Sign: true})
	code, out, errOut := e.run("install", "--file", bundle, "--trust-key", e.trustKeyPath,
		"--no-check", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("install local bundle = code %d out %q err %q", code, out, errOut)
	}

	// Info JSON carries explicit unknown compatibility.
	code, out, errOut = e.run("info", "beta", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("info beta json = code %d out %q err %q", code, out, errOut)
	}
	if !strings.Contains(out, `"compatibility_known": false`) || !strings.Contains(out, `"compatible": false`) {
		t.Fatalf("info json missing unknown compatibility fields:\n%s", out)
	}
	var info pluginmgr.InfoResult
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		t.Fatalf("info JSON: %v\n%s", err, out)
	}
	if info.CompatibilityKnown || info.Compatible || info.HostRequirements != nil {
		t.Fatalf("info compatibility = known %v compatible %v req %+v, want unknown",
			info.CompatibilityKnown, info.Compatible, info.HostRequirements)
	}

	// Info text reports unknown instead of "missing"/"yes".
	code, out, errOut = e.run("info", "beta")
	if code != 0 || errOut != "" {
		t.Fatalf("info beta text = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{"Host requirements: unknown\n", "Compatible: unknown\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("info text missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"Host requirements: missing", "Compatible: yes"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("info text contains misleading %q:\n%s", unwanted, out)
		}
	}

	// List JSON carries explicit unknown compatibility.
	code, out, errOut = e.run("list", "--installed", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("list installed json = code %d out %q err %q", code, out, errOut)
	}
	if !strings.Contains(out, `"compatibility_known": false`) || !strings.Contains(out, `"compatible": false`) {
		t.Fatalf("list json missing unknown compatibility fields:\n%s", out)
	}
	var list pluginmgr.ListResult
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("list JSON: %v\n%s", err, out)
	}
	found := false
	for _, pl := range list.Plugins {
		if pl.Engine != "beta" {
			continue
		}
		found = true
		if pl.CompatibilityKnown || pl.Compatible || pl.HostRequirements != nil {
			t.Fatalf("list beta compatibility = known %v compatible %v req %+v, want unknown",
				pl.CompatibilityKnown, pl.Compatible, pl.HostRequirements)
		}
	}
	if !found {
		t.Fatalf("list missing local beta: %+v", list.Plugins)
	}

	// List text reports unknown rather than "missing"/"yes".
	code, out, errOut = e.run("list", "--installed")
	if code != 0 || errOut != "" {
		t.Fatalf("list installed text = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{"host requirements: unknown", "compatible: unknown"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list text missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"host requirements: missing", "compatible: yes"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("list text contains misleading %q:\n%s", unwanted, out)
		}
	}

	// --compatible excludes plugins whose compatibility is unknown.
	code, out, errOut = e.run("list", "--installed", "--compatible", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("list compatible json = code %d out %q err %q", code, out, errOut)
	}
	var filtered pluginmgr.ListResult
	if err := json.Unmarshal([]byte(out), &filtered); err != nil {
		t.Fatalf("list compatible JSON: %v\n%s", err, out)
	}
	for _, pl := range filtered.Plugins {
		if pl.Engine == "beta" {
			t.Fatalf("--compatible included unknown-compatibility beta: %+v", pl)
		}
	}
}
