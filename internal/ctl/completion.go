package ctl

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"voicego/internal/complete"
	"voicego/internal/config"
	"voicego/internal/config/schema"
	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/pluginmgr"
)

// completionFlagKind selects how a flag value is completed. The flag list and
// takes-value bits come from the real parser specs via addGlobalFlags; this
// table only supplies presentation and value candidates.
type completionFlagType int

const (
	completionFlagBool completionFlagType = iota
	completionFlagString
	completionFlagFile
	completionFlagColor
	completionFlagShowSection
	completionFlagLoad
	completionFlagValidate
	completionFlagOutputModule
	completionFlagKind
	completionFlagEndpointID
)

type completionFlagPresentation struct {
	description string
	kind        completionFlagType
}

// completionFlagPresentations is a bijection over every flag key that can
// appear in a ctl parser flag spec (locals plus globals added by
// addGlobalFlags). A test enforces coverage.
var completionFlagPresentations = map[string]completionFlagPresentation{
	"json":          {description: "Emit JSON output", kind: completionFlagBool},
	"quiet":         {description: "Suppress non-essential text output", kind: completionFlagBool},
	"color":         {description: "Colorize output: auto, always or never", kind: completionFlagColor},
	"no-color":      {description: "Disable color output (same as --color=never)", kind: completionFlagBool},
	"config":        {description: "Root config file path", kind: completionFlagFile},
	"help":          {description: "Show help", kind: completionFlagBool},
	"live":          {description: "Include live daemon data", kind: completionFlagBool},
	"section":       {description: "Show only one config section", kind: completionFlagShowSection},
	"deep":          {description: "Validate included files and plugin configs deeply", kind: completionFlagBool},
	"reload":        {description: "Request a verified daemon reload after writing", kind: completionFlagBool},
	"wait":          {description: "Reload wait timeout (duration)", kind: completionFlagString},
	"dry-run":       {description: "Show the change without writing files", kind: completionFlagBool},
	"create":        {description: "Create missing engine or endpoint config files", kind: completionFlagBool},
	"allow-new-key": {description: "Allow keys not present in the schema", kind: completionFlagBool},
	"yes":           {description: "Confirm non-interactive changes", kind: completionFlagBool},
	"load":          {description: "Engine spawn policy: eager or lazy", kind: completionFlagLoad},
	"validate":      {description: "Validation policy: strict or warn", kind: completionFlagValidate},
	"output-module": {description: "Output endpoint module for the engine", kind: completionFlagOutputModule},
	"enabled":       {description: "Enable the engine entry", kind: completionFlagBool},
	"kind":          {description: "Output backend kind", kind: completionFlagKind},
	"path":          {description: "Path to the endpoint TOML file", kind: completionFlagFile},
	"force":         {description: "Force the operation", kind: completionFlagBool},
	"delete-file":   {description: "Delete the endpoint config file", kind: completionFlagBool},
	"force-default": {description: "New default output endpoint ID", kind: completionFlagEndpointID},
	"require-live":  {description: "Require a live SSIP connection", kind: completionFlagBool},
	"no-wait":       {description: "Do not wait for reload outcome", kind: completionFlagBool},
}

// CompletionGlobalFlags returns the global flag presentation shared by ctl,
// plugin and top-level commands. The config flag is included only when
// allowConfig is true.
func CompletionGlobalFlags(allowConfig bool) []complete.Flag {
	env := completionEnv{getenv: os.Getenv, euid: os.Geteuid()}
	return completionFlagsFromSpec(flagSpec{}, allowConfig, env, nil)
}

// completionFlagValue builds the value descriptor for one presentation kind.
func completionFlagValue(env completionEnv, p completionFlagPresentation) *complete.Value {
	switch p.kind {
	case completionFlagColor:
		return &complete.Value{Candidates: staticCompletionCandidates("auto", "always", "never")}
	case completionFlagShowSection:
		return &complete.Value{Candidates: stringCandidates(showSections)}
	case completionFlagLoad:
		vals := []string{"eager", "lazy"}
		if k, ok := schema.Root.Lookup("engines.engine.load"); ok && len(k.Enum) > 0 {
			vals = k.Enum
		}
		return &complete.Value{Candidates: stringCandidates(vals)}
	case completionFlagValidate:
		vals := []string{"strict", "warn"}
		if k, ok := schema.Root.Lookup("engines.engine.validate"); ok && len(k.Enum) > 0 {
			vals = k.Enum
		}
		return &complete.Value{Candidates: stringCandidates(vals)}
	case completionFlagOutputModule:
		return &complete.Value{Candidates: stringCandidates(schema.OutputKinds())}
	case completionFlagKind:
		return &complete.Value{Candidates: stringCandidates(schema.OutputKinds())}
	case completionFlagEndpointID:
		return &complete.Value{Provider: env.endpointIDsProvider()}
	case completionFlagFile:
		return &complete.Value{File: true}
	default:
		return &complete.Value{}
	}
}

func staticCompletionCandidates(vals ...string) []complete.Candidate {
	return stringCandidates(vals)
}

func stringCandidates(vals []string) []complete.Candidate {
	out := make([]complete.Candidate, 0, len(vals))
	for _, v := range vals {
		out = append(out, complete.Candidate{Value: v})
	}
	return out
}

// completionFlagsFromSpec builds the completion flag list from the same
// flagSpec map and allowConfig switch used by parseVerb. Every key in
// addGlobalFlags(spec, allowConfig) must have a presentation entry.
func completionFlagsFromSpec(spec flagSpec, allowConfig bool, env completionEnv, aliases map[string]string) []complete.Flag {
	combined := addGlobalFlags(spec, allowConfig)
	keys := make([]string, 0, len(combined))
	for k := range combined {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	flags := make([]complete.Flag, 0, len(keys))
	for _, name := range keys {
		p := completionFlagPresentations[name]
		f := complete.Flag{
			Name:        name,
			Description: p.description,
			TakesValue:  combined[name],
		}
		if name == "help" {
			f.Short = "h"
		}
		if name == "config" {
			if allowConfig {
				f.GlobalConfig = true
			} else {
				// ctl engine add --config is the engine config path, not
				// the root config path used to resolve values.
				f.Description = "Path to the engine config TOML file"
			}
		}
		if f.TakesValue {
			f.Value = completionFlagValue(env, p)
		}
		flags = append(flags, f)
	}
	for alias, canonical := range aliases {
		for i := range flags {
			if flags[i].Name == canonical {
				flags[i].Aliases = append(flags[i].Aliases, alias)
			}
		}
	}
	for i := range flags {
		sort.Strings(flags[i].Aliases)
	}
	return flags
}

func completionHelpFlag() complete.Flag {
	return complete.Flag{Name: "help", Short: "h", Description: "Show help"}
}

// completionEnv carries the read-only environment hooks used by dynamic
// completion providers. It never starts goroutines, subprocesses or network
// connections and never writes files.
type completionEnv struct {
	getenv   func(string) string
	euid     int
	procRoot string
}

func newCompletionEnv(opts Options) completionEnv {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	euid := opts.EUID
	if !opts.SetEUID {
		euid = os.Geteuid()
	}
	return completionEnv{getenv: getenv, euid: euid, procRoot: opts.ProcRoot}
}

func (e completionEnv) getenvValue(key string) string {
	if e.getenv == nil {
		return ""
	}
	return e.getenv(key)
}

func (e completionEnv) explicitConfig(callConfig string) string {
	if v := strings.TrimSpace(callConfig); v != "" {
		return v
	}
	return strings.TrimSpace(e.getenvValue("VOICEGO_CONFIG"))
}

// dynamicAllowed enforces the root-without-explicit-config policy shared with
// resolveTarget: EUID 0 without an explicit config yields no dynamic data.
func (e completionEnv) dynamicAllowed(callConfig string) bool {
	return e.euid != 0 || e.explicitConfig(callConfig) != ""
}

// resolveRoot mirrors resolveTarget's local config resolution order:
// explicit call --config, VOICEGO_CONFIG, verified runtime.json, user root,
// then system root. It returns the readable regular file path, or "".
func (e completionEnv) resolveRoot(callConfig string) (string, configedit.Paths, bool) {
	paths, err := configedit.ResolvePathsFromEnv(e.getenv)
	if err != nil {
		return "", configedit.Paths{}, false
	}
	explicit := e.explicitConfig(callConfig)
	if e.euid == 0 && explicit == "" {
		return "", paths, true
	}
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", paths, true
		}
		abs = filepath.Clean(abs)
		if readableRegular(abs) {
			return abs, paths, true
		}
		return "", paths, true
	}
	if st := ctlrt.ReadState(paths.RuntimeFile(), e.euid, e.procRoot); st.Present && st.Runtime != nil {
		if p := strings.TrimSpace(st.Runtime.ConfigPath); p != "" && readableRegular(p) {
			if abs, err := filepath.Abs(p); err == nil {
				return filepath.Clean(abs), paths, true
			}
		}
	}
	if p := paths.RootConfig(); readableRegular(p) {
		return filepath.Clean(p), paths, true
	}
	if p := paths.SystemRootConfig(); readableRegular(p) {
		return filepath.Clean(p), paths, true
	}
	return "", paths, true
}

// loadConfig reads and parses the resolved root config once for a provider.
func (e completionEnv) loadConfig(ctx context.Context, callConfig string) (*config.Loaded, string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, "", false
	}
	if !e.dynamicAllowed(callConfig) {
		return nil, "", false
	}
	path, _, ok := e.resolveRoot(callConfig)
	if !ok || path == "" {
		return nil, path, false
	}
	loaded, err := config.Load(ctx, path)
	if err != nil || loaded == nil || ctx.Err() != nil {
		return nil, path, false
	}
	return loaded, path, true
}

func (e completionEnv) ledgerNames(ctx context.Context, callConfig string) []string {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	if !e.dynamicAllowed(callConfig) {
		return nil
	}
	paths, err := configedit.ResolvePathsFromEnv(e.getenv)
	if err != nil {
		return nil
	}
	names, err := pluginmgr.ListLedgerNames(paths)
	if err != nil {
		return nil
	}
	return names
}

// engineNames returns configured engine names union installed plugin ledger
// names, sorted and deduplicated. Config load failures yield ledger names only.
func (e completionEnv) engineNames(ctx context.Context, callConfig string) []string {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || !e.dynamicAllowed(callConfig) {
		return nil
	}
	seen := map[string]struct{}{}
	if loaded, _, ok := e.loadConfig(ctx, callConfig); ok {
		for _, en := range loaded.Root.Engines.Engine {
			if name := strings.TrimSpace(en.Name); name != "" {
				seen[name] = struct{}{}
			}
		}
	}
	for _, name := range e.ledgerNames(ctx, callConfig) {
		if name = strings.TrimSpace(name); name != "" {
			seen[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// CompletionEngineNames returns configured engine names and installed plugin
// ledger names for local completion providers. It performs no writes, network
// or daemon access.
func CompletionEngineNames(ctx context.Context, opts Options, configPath string) []string {
	return newCompletionEnv(opts).engineNames(ctx, configPath)
}

type completionEndpoint struct {
	ID       string
	Kind     string
	Path     string
	Resolved string
}

func completionEndpoints(loaded *config.Loaded) []completionEndpoint {
	if loaded == nil {
		return nil
	}
	out := make([]completionEndpoint, 0, len(loaded.Outputs))
	for i, o := range loaded.Outputs {
		id := o.EndpointID()
		if id == "" {
			continue
		}
		ep := completionEndpoint{ID: id, Kind: o.Name}
		if i < len(loaded.Root.Include.Output) {
			ep.Path = loaded.Root.Include.Output[i].Path
		}
		if ep.Path != "" {
			if abs, err := filepath.Abs(ep.Path); err == nil {
				ep.Resolved = filepath.Clean(abs)
			} else {
				ep.Resolved = filepath.Clean(ep.Path)
			}
		}
		out = append(out, ep)
	}
	return out
}

func (e completionEnv) endpointIDsProvider() complete.Provider {
	return func(ctx context.Context, call complete.Call) complete.Result {
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return complete.Result{}
		}
		loaded, _, ok := e.loadConfig(ctx, call.ConfigPath)
		if !ok {
			return complete.Result{}
		}
		eps := completionEndpoints(loaded)
		cands := make([]complete.Candidate, 0, len(eps))
		for _, ep := range eps {
			if ctx.Err() != nil {
				return complete.Result{}
			}
			desc := "Output endpoint"
			if ep.Kind != "" {
				desc = "Output endpoint (" + ep.Kind + ")"
			}
			cands = append(cands, complete.Candidate{Value: ep.ID, Description: desc})
		}
		return complete.Result{Candidates: cands}
	}
}

func (e completionEnv) engineNamesProvider() complete.Provider {
	return func(ctx context.Context, call complete.Call) complete.Result {
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return complete.Result{}
		}
		names := e.engineNames(ctx, call.ConfigPath)
		cands := make([]complete.Candidate, 0, len(names))
		for _, name := range names {
			cands = append(cands, complete.Candidate{Value: name, Description: "Configured engine or installed plugin"})
		}
		return complete.Result{Candidates: cands}
	}
}

type selectorMode int

const (
	selectorGet selectorMode = iota
	selectorSetUnset
	selectorEdit
)

func selectorRootKeyAllowed(path string, mode selectorMode) bool {
	switch mode {
	case selectorGet:
		return true
	case selectorSetUnset:
		return !strings.HasPrefix(path, "include.")
	case selectorEdit:
		// edit allows include.speech (opens the root config) but rejects
		// include.output and endpoint selectors.
		return path != "include.output.path" && !strings.HasPrefix(path, "include.output.")
	}
	return false
}

func completionEnginePath(rootPath string, en config.EngineV2Spec) string {
	if en.DropIn {
		if en.DropInPath != "" {
			return en.DropInPath
		}
		return en.SourcePath
	}
	if rootPath != "" {
		return rootPath
	}
	return en.SourcePath
}

func (e completionEnv) selectorProvider(mode selectorMode) complete.Provider {
	return func(ctx context.Context, call complete.Call) complete.Result {
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return complete.Result{}
		}
		loaded, rootPath, ok := e.loadConfig(ctx, call.ConfigPath)
		if !ok {
			return complete.Result{}
		}
		cands := make([]complete.Candidate, 0, len(schema.Root))
		for _, k := range schema.Root {
			if ctx.Err() != nil {
				return complete.Result{}
			}
			if k.Kind == schema.KindTable || strings.HasPrefix(k.Path, "engines.engine.") {
				continue
			}
			if !selectorRootKeyAllowed(k.Path, mode) {
				continue
			}
			cands = append(cands, complete.Candidate{Value: k.Path, Description: k.Description})
		}
		for _, en := range loaded.Root.Engines.Engine {
			if ctx.Err() != nil {
				return complete.Result{}
			}
			if strings.TrimSpace(en.Name) == "" {
				continue
			}
			if mode == selectorSetUnset && en.DropIn {
				continue
			}
			if mode == selectorEdit {
				p := completionEnginePath(rootPath, en)
				if p == "" || !readableRegular(p) {
					continue
				}
			}
			fields := []string{"enabled", "load", "config", "validate", "output_module"}
			if mode == selectorGet {
				fields = append([]string{"name"}, fields...)
			}
			for _, field := range fields {
				key, ok := schema.Root.Lookup("engines.engine." + field)
				if !ok {
					continue
				}
				cands = append(cands, complete.Candidate{
					Value:       "engines.engine." + en.Name + "." + field,
					Description: key.Description,
				})
			}
		}
		if mode != selectorEdit {
			for _, ep := range completionEndpoints(loaded) {
				if ctx.Err() != nil {
					return complete.Result{}
				}
				for _, k := range schema.OutputTable(ep.Kind) {
					if k.Kind == schema.KindTable {
						continue
					}
					cands = append(cands, complete.Candidate{
						Value:       "endpoint." + ep.ID + "." + k.Path,
						Description: k.Description,
					})
				}
			}
		}
		return complete.Result{Candidates: cands}
	}
}

func (e completionEnv) endpointSelectorProvider(includeBare bool) complete.Provider {
	return func(ctx context.Context, call complete.Call) complete.Result {
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return complete.Result{}
		}
		loaded, _, ok := e.loadConfig(ctx, call.ConfigPath)
		if !ok {
			return complete.Result{}
		}
		cands := make([]complete.Candidate, 0)
		for _, ep := range completionEndpoints(loaded) {
			if ctx.Err() != nil {
				return complete.Result{}
			}
			for _, k := range schema.OutputTable(ep.Kind) {
				if k.Kind == schema.KindTable {
					continue
				}
				full := "endpoint." + ep.ID + "." + k.Path
				cands = append(cands, complete.Candidate{Value: full, Description: k.Description})
				if includeBare {
					cands = append(cands, complete.Candidate{
						Value:       ep.ID + "." + k.Path,
						Description: k.Description,
					})
				}
			}
		}
		return complete.Result{Candidates: cands}
	}
}

func (e completionEnv) selectorValueProvider(endpointSet bool) complete.Provider {
	return func(ctx context.Context, call complete.Call) complete.Result {
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil || len(call.Positionals) == 0 {
			return complete.Result{}
		}
		selector := call.Positionals[0]
		if endpointSet && !strings.HasPrefix(selector, "endpoint.") {
			selector = "endpoint." + selector
		}
		sel, err := configedit.ParseSelector(selector)
		if err != nil || len(sel.Segments) == 0 {
			return complete.Result{}
		}
		loaded, _, ok := e.loadConfig(ctx, call.ConfigPath)
		if !ok || ctx.Err() != nil {
			return complete.Result{}
		}
		key, ok := completionValueKey(loaded, sel.Segments)
		if !ok {
			return complete.Result{}
		}
		return completionValueForKey(key)
	}
}

func completionValueKey(loaded *config.Loaded, segs []string) (schema.Key, bool) {
	if loaded == nil || len(segs) == 0 {
		return schema.Key{}, false
	}
	switch segs[0] {
	case "endpoint":
		if len(segs) < 3 {
			return schema.Key{}, false
		}
		eps := completionEndpoints(loaded)
		ids := make([]string, 0, len(eps))
		kindByID := make(map[string]string, len(eps))
		for _, ep := range eps {
			ids = append(ids, ep.ID)
			kindByID[ep.ID] = ep.Kind
		}
		id, consumed, ok := matchNamePrefix(segs[1:], ids)
		if !ok {
			return schema.Key{}, false
		}
		rest := segs[1+consumed:]
		if len(rest) == 0 {
			return schema.Key{}, false
		}
		return schemaKeyForSegments(schema.OutputTable(kindByID[id]), rest)
	case "engines":
		if len(segs) >= 2 && segs[1] == "engine" {
			names := make([]string, 0, len(loaded.Root.Engines.Engine))
			for _, en := range loaded.Root.Engines.Engine {
				if en.DropIn || strings.TrimSpace(en.Name) == "" {
					continue
				}
				names = append(names, en.Name)
			}
			_, consumed, ok := matchNamePrefix(segs[2:], names)
			if !ok {
				return schema.Key{}, false
			}
			rest := segs[2+consumed:]
			if len(rest) != 1 || rest[0] == "name" {
				return schema.Key{}, false
			}
			return schema.Root.Lookup("engines.engine." + rest[0])
		}
	case "include", "live", "voices", "status", "engine":
		// include.* is rejected by set/unset, live/voices/status are
		// read-only and outside the static schema, and engine config
		// selectors have no schema-driven value enum in v1.
		return schema.Key{}, false
	}
	path := strings.Join(segs, ".")
	k, ok := schema.Root.Lookup(path)
	if !ok || k.Kind == schema.KindTable || strings.HasPrefix(k.Path, "engines.engine.") {
		return schema.Key{}, false
	}
	return k, true
}

func completionValueForKey(k schema.Key) complete.Result {
	switch k.Kind {
	case schema.KindEnum:
		return complete.Result{Candidates: stringCandidates(k.Enum)}
	case schema.KindBoolean:
		return complete.Result{Candidates: staticCompletionCandidates("true", "false")}
	case schema.KindPath:
		return complete.Result{Directive: complete.DirectiveFile}
	default:
		return complete.Result{}
	}
}

// CompletionNode builds the declarative ctl command tree used by the hidden
// __complete command. Providers are local, read-only and best-effort.
func CompletionNode(opts Options) *complete.Node {
	env := newCompletionEnv(opts)
	leaf := func(name, description string, spec flagSpec, allowConfig bool, aliases map[string]string, positionals ...complete.Positional) *complete.Node {
		return &complete.Node{
			Name:        name,
			Description: description,
			Flags:       completionFlagsFromSpec(spec, allowConfig, env, aliases),
			Positionals: positionals,
		}
	}
	pos := func(name, description string, min, max int, value complete.Value) complete.Positional {
		return complete.Positional{Name: name, Description: description, Min: min, Max: max, Value: value}
	}

	root := &complete.Node{
		Name:        "ctl",
		Description: "Manage voicego configuration and runtime state",
		Flags:       completionFlagsFromSpec(ctlDispatchSpec, true, env, nil),
		Children: []*complete.Node{
			leaf("console", "Interactive draft/edit console", ctlConsoleSpec, false, nil),
			leaf("show", "Show merged config, runtime and live values", ctlShowSpec, true, nil,
				pos("section", "Config section to show", 0, 1, complete.Value{Candidates: stringCandidates(showSections)})),
			leaf("get", "Get one config value", ctlGetSpec, true, nil,
				pos("selector", "Config selector", 1, 1, complete.Value{Provider: env.selectorProvider(selectorGet)})),
			leaf("set", "Set one config value", ctlSetSpec, true, nil,
				pos("selector", "Config selector", 1, 1, complete.Value{Provider: env.selectorProvider(selectorSetUnset)}),
				pos("value", "Value to set", 1, 1, complete.Value{Provider: env.selectorValueProvider(false)})),
			leaf("unset", "Unset one config value", ctlUnsetSpec, true, nil,
				pos("selector", "Config selector", 1, 1, complete.Value{Provider: env.selectorProvider(selectorSetUnset)})),
			leaf("validate", "Validate config files", ctlValidateSpec, true, nil),
			leaf("diff", "Show pending config versus the running daemon", ctlDiffSpec, true, nil),
			leaf("edit", "Edit the file holding a selector", ctlEditSpec, true, nil,
				pos("selector", "Config selector", 1, 1, complete.Value{Provider: env.selectorProvider(selectorEdit)})),
			{
				Name:         "engine",
				Description:  "Manage engine stanzas",
				Flags:        []complete.Flag{completionHelpFlag()},
				NoTerminator: true,
				Children: []*complete.Node{
					leaf("list", "List configured engines", ctlEngineListSpec, true, nil),
					leaf("add", "Add an engine stanza", ctlEngineAddSpec, false,
						map[string]string{"output_module": "output-module"},
						pos("name", "Engine name", 1, 1, complete.Value{Provider: env.engineNamesProvider()})),
					leaf("enable", "Enable an engine stanza", ctlEngineToggleSpec, true, nil,
						pos("name", "Engine name", 1, 1, complete.Value{Provider: env.engineNamesProvider()})),
					leaf("disable", "Disable an engine stanza", ctlEngineToggleSpec, true, nil,
						pos("name", "Engine name", 1, 1, complete.Value{Provider: env.engineNamesProvider()})),
					leaf("remove", "Remove an engine stanza", ctlEngineRemoveSpec, true, nil,
						pos("name", "Engine name", 1, 1, complete.Value{Provider: env.engineNamesProvider()})),
				},
			},
			{
				Name:         "endpoint",
				Description:  "Manage output endpoints",
				Flags:        []complete.Flag{completionHelpFlag()},
				NoTerminator: true,
				Children: []*complete.Node{
					leaf("list", "List output endpoints", ctlEndpointListSpec, true, nil),
					leaf("show", "Show one output endpoint", ctlEndpointShowSpec, true, nil,
						pos("id", "Endpoint ID", 1, 1, complete.Value{Provider: env.endpointIDsProvider()})),
					leaf("set", "Set one endpoint config value", ctlEndpointSetSpec, true, nil,
						pos("selector", "Endpoint selector", 1, 1, complete.Value{Provider: env.endpointSelectorProvider(true)}),
						pos("value", "Value to set", 1, 1, complete.Value{Provider: env.selectorValueProvider(true)})),
					leaf("add", "Add an output endpoint", ctlEndpointAddSpec, true, nil,
						pos("id", "Endpoint ID", 1, 1, complete.Value{})),
					leaf("remove", "Remove an output endpoint", ctlEndpointRemoveSpec, true, nil,
						pos("id", "Endpoint ID", 1, 1, complete.Value{Provider: env.endpointIDsProvider()})),
				},
			},
			leaf("voices", "Query live SSIP voices", ctlVoicesSpec, true, nil,
				pos("engine", "Engine name", 0, 1, complete.Value{Provider: env.engineNamesProvider()})),
			leaf("status", "Merged files, runtime and live status", ctlStatusSpec, true, nil),
			leaf("reload", "Reload the running daemon", ctlReloadSpec, true, nil),
			leaf("backups", "List config backups", ctlBackupsSpec, true, nil),
			leaf("revert", "Revert a config backup", ctlRevertSpec, true, nil,
				pos("id", "Backup ID", 0, 1, complete.Value{})),
			{
				Name:        "help",
				Description: "Show ctl help",
			},
		},
	}
	return root
}
