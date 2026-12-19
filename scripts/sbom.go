//go:build ignore

// sbom.go is the dependency-free generator behind scripts/gen_sbom.sh.
//
// It emits a deterministic CycloneDX 1.5 JSON SBOM for the voicego module and
// its Go module build list. Inputs are the standard `go` command only:
//
//   - `go list -m -json all`  — module build list (path, version, sum, go ver)
//   - `go mod edit -json`    — go/toolchain directives and direct requires
//
// Determinism: components are sorted by module path (then version), the root
// component version defaults to "0.0.0-devel" (override with
// VOICEGO_SBOM_VERSION), and no timestamps, host paths, or random identifiers
// are included. Running it twice on the same tree/toolchain yields
// byte-identical output.
//
// The file is ignored by normal Go builds (`//go:build ignore`) and is run as
// `go run scripts/sbom.go` by scripts/gen_sbom.sh. It must stay gofmt-clean
// (the Makefile fmt-check scans every .go file, including ignored ones).
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
)

type goListModule struct {
	Path      string
	Version   string
	Main      bool
	Indirect  bool
	GoVersion string
	Sum       string
	Replace   *struct {
		Path    string
		Version string
	}
}

type goModEdit struct {
	Module struct {
		Path string
	}
	Go        string
	Toolchain string
	Require   []struct {
		Path     string
		Version  string
		Indirect bool
	}
	Replace []struct {
		Old struct {
			Path    string
			Version string
		}
		New struct {
			Path    string
			Version string
		}
	}
}

type property struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type component struct {
	Type       string     `json:"type"`
	BOMRef     string     `json:"bom-ref"`
	Name       string     `json:"name"`
	Version    string     `json:"version,omitempty"`
	PURL       string     `json:"purl,omitempty"`
	Properties []property `json:"properties,omitempty"`
}

type dependency struct {
	Ref       string   `json:"ref"`
	DependsOn []string `json:"dependsOn,omitempty"`
}

type metadata struct {
	Component  component  `json:"component"`
	Properties []property `json:"properties,omitempty"`
	Tools      []struct {
		Vendor string `json:"vendor,omitempty"`
		Name   string `json:"name,omitempty"`
	} `json:"tools,omitempty"`
}

type bom struct {
	BOMFormat    string       `json:"bomFormat"`
	SpecVersion  string       `json:"specVersion"`
	Version      int          `json:"version"`
	Metadata     metadata     `json:"metadata"`
	Components   []component  `json:"components"`
	Dependencies []dependency `json:"dependencies"`
}

func runGo(goBin string, args ...string) ([]byte, error) {
	cmd := exec.Command(goBin, args...)
	cmd.Env = os.Environ()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %v: %s", goBin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func decodeModules(data []byte) ([]goListModule, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var mods []goListModule
	for dec.More() {
		var m goListModule
		if err := dec.Decode(&m); err != nil {
			return nil, err
		}
		mods = append(mods, m)
	}
	return mods, nil
}

func purlFor(path, version string) string {
	p := "pkg:golang/" + path
	if version != "" {
		p += "@" + version
	}
	return p
}

func main() {
	goBin := os.Getenv("GO")
	if goBin == "" {
		goBin = "go"
	}

	listOut, err := runGo(goBin, "list", "-m", "-json", "all")
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen_sbom:", err)
		os.Exit(1)
	}
	mods, err := decodeModules(listOut)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen_sbom: parse go list -m -json all:", err)
		os.Exit(1)
	}

	editOut, err := runGo(goBin, "mod", "edit", "-json")
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen_sbom:", err)
		os.Exit(1)
	}
	var modFile goModEdit
	if err := json.Unmarshal(editOut, &modFile); err != nil {
		fmt.Fprintln(os.Stderr, "gen_sbom: parse go mod edit -json:", err)
		os.Exit(1)
	}

	mainPath := modFile.Module.Path
	if mainPath == "" {
		mainPath = "voicego"
	}
	rootVersion := os.Getenv("VOICEGO_SBOM_VERSION")
	if rootVersion == "" {
		rootVersion = "0.0.0-devel"
	}

	// Direct dependencies are the non-indirect entries in go.mod's require
	// blocks; go list -m all reports the transitive build list.
	direct := make(map[string]bool, len(modFile.Require))
	for _, r := range modFile.Require {
		if !r.Indirect {
			direct[r.Path] = true
		}
	}
	replaces := make(map[string]string)
	for _, r := range modFile.Replace {
		old := r.Old.Path
		if r.Old.Version != "" {
			old += "@" + r.Old.Version
		}
		replaces[old] = r.New.Path + "@" + r.New.Version
	}

	sort.Slice(mods, func(i, j int) bool {
		if mods[i].Path != mods[j].Path {
			return mods[i].Path < mods[j].Path
		}
		return mods[i].Version < mods[j].Version
	})

	rootRef := purlFor(mainPath, "")
	root := component{
		Type:    "application",
		BOMRef:  rootRef,
		Name:    mainPath,
		Version: rootVersion,
		PURL:    rootRef,
	}

	components := make([]component, 0, len(mods))
	var directRefs []string
	for _, m := range mods {
		if m.Main || m.Path == mainPath {
			continue
		}
		version := m.Version
		if m.Replace != nil {
			// Record the effective replacement module as the component, with
			// the original module path preserved in a property.
			if m.Replace.Path != "" {
				version = m.Replace.Version
			}
		}
		ref := purlFor(m.Path, version)
		props := []property{
			{Name: "go:direct", Value: fmt.Sprintf("%t", direct[m.Path])},
		}
		if m.GoVersion != "" {
			props = append(props, property{Name: "go:go_version", Value: m.GoVersion})
		}
		if m.Sum != "" {
			props = append(props, property{Name: "go:sum", Value: m.Sum})
		}
		if r, ok := replaces[m.Path+"@"+m.Version]; ok {
			props = append(props, property{Name: "go:replace", Value: r})
		}
		components = append(components, component{
			Type:       "library",
			BOMRef:     ref,
			Name:       m.Path,
			Version:    version,
			PURL:       ref,
			Properties: props,
		})
		if direct[m.Path] {
			directRefs = append(directRefs, ref)
		}
	}
	sort.Strings(directRefs)

	rootProps := []property{
		{Name: "go:go_directive", Value: modFile.Go},
		{Name: "go:runtime_version", Value: runtime.Version()},
	}
	if modFile.Toolchain != "" {
		rootProps = append(rootProps, property{Name: "go:module_toolchain", Value: modFile.Toolchain})
	}

	deps := []dependency{{Ref: rootRef, DependsOn: directRefs}}

	doc := bom{
		BOMFormat:   "CycloneDX",
		SpecVersion: "1.5",
		Version:     1,
		Metadata: metadata{
			Component:  root,
			Properties: rootProps,
			Tools: []struct {
				Vendor string `json:"vendor,omitempty"`
				Name   string `json:"name,omitempty"`
			}{
				{Vendor: "voicego", Name: "scripts/gen_sbom.sh"},
			},
		},
		Components:   components,
		Dependencies: deps,
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		fmt.Fprintln(os.Stderr, "gen_sbom: encode:", err)
		os.Exit(1)
	}
}
