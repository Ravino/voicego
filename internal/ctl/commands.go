package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"voicego/internal/config"
	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/ssipclient"
)

// ParseGlobalArgs consumes leading global flags (--json, --quiet, --color,
// --no-color, --config, --help) before the command name and returns the
// remaining arguments. help=true means --help/-h was seen before a command.
func ParseGlobalArgs(args []string, g *Global) (rest []string, help bool, err error) {
	if g == nil {
		return nil, false, usagef("nil global options")
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return args[i+1:], false, nil
		}
		if a == "-h" || a == "--help" {
			return args[i+1:], true, nil
		}
		if !strings.HasPrefix(a, "--") {
			return args[i:], false, nil
		}
		name := strings.TrimPrefix(a, "--")
		inline := ""
		hasInline := false
		if idx := strings.IndexByte(name, '='); idx >= 0 {
			inline = name[idx+1:]
			name = name[:idx]
			hasInline = true
		}
		valueOf := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			if i+1 >= len(args) {
				return "", usagef("flag --%s requires a value", name)
			}
			i++
			return args[i], nil
		}
		switch name {
		case "json", "quiet", "no-color":
			val := true
			if hasInline {
				b, perr := parseBoolFlag(inline)
				if perr != nil {
					return nil, false, usagef("flag --%s does not take value %q", name, inline)
				}
				val = b
			}
			switch name {
			case "json":
				g.JSON = val
			case "quiet":
				g.Quiet = val
			case "no-color":
				if val {
					g.Color = "never"
				} else {
					g.Color = "auto"
				}
			}
		case "color":
			val, verr := valueOf()
			if verr != nil {
				return nil, false, verr
			}
			if err := setColorValue(g, val); err != nil {
				return nil, false, err
			}
		case "config":
			val, verr := valueOf()
			if verr != nil {
				return nil, false, verr
			}
			g.ConfigPath = val
		default:
			return nil, false, usagef("unknown flag --%s", name)
		}
	}
	return nil, false, nil
}

func parseBoolFlag(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	}
	return false, fmt.Errorf("invalid boolean")
}

func setColorValue(g *Global, val string) error {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "auto", "always", "never":
		g.Color = strings.ToLower(strings.TrimSpace(val))
		return nil
	}
	return usagef("invalid --color value %q (want auto, never or always)", val)
}

// ExitCode maps err to the unified voicego ctl exit code (0-5).
func ExitCode(err error) int { return exitCodeOf(err) }

// addGlobalFlags contributes global flags to a per-command flag spec.
func addGlobalFlags(spec flagSpec, allowConfig bool) flagSpec {
	out := flagSpec{
		"json":     false,
		"quiet":    false,
		"color":    true,
		"no-color": false,
		"help":     false,
	}
	for k, v := range spec {
		out[k] = v
	}
	if allowConfig {
		out["config"] = true
	}
	return out
}

func (r *runner) parseVerb(args []string, spec flagSpec, aliases aliasMap, allowConfig bool) (*parsedFlags, error) {
	p, err := parseArgs(args, addGlobalFlags(spec, allowConfig), aliases)
	if err != nil {
		return nil, err
	}
	if p.has("json") {
		r.opts.Global.JSON = p.bool("json")
	}
	if p.has("quiet") {
		r.opts.Global.Quiet = p.bool("quiet")
	}
	if p.has("no-color") {
		if p.bool("no-color") {
			r.opts.Global.Color = "never"
		} else {
			r.opts.Global.Color = "auto"
		}
	}
	if p.has("color") {
		if err := setColorValue(&r.opts.Global, p.str("color")); err != nil {
			return nil, err
		}
	}
	if allowConfig && p.has("config") {
		r.opts.Global.ConfigPath = p.str("config")
	}
	r.style.enabled = r.useColor()
	return p, nil
}

func (r *runner) helpRequested(p *parsedFlags, synopsis string) bool {
	if p != nil && p.bool("help") {
		fmt.Fprintln(r.opts.Out, synopsis)
		return true
	}
	return false
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "output", Msg: "encode JSON output", Err: err}
	}
	return nil
}

func (r *runner) emitJSON(v any) error {
	return writeJSON(r.opts.Out, v)
}

// Run executes one voicego ctl invocation (the arguments after "ctl") and
// returns the unified exit code.
func Run(ctx context.Context, args []string, opts Options) int {
	r := newRunner(opts)
	if ctx == nil {
		ctx = context.Background()
	}
	err := r.dispatch(ctx, args)
	return r.reportError(err)
}

func (r *runner) reportError(err error) int {
	if err == nil {
		return configedit.ExitOK
	}
	var se *silentExit
	if errors.As(err, &se) {
		return se.Code
	}
	var ce *configedit.Error
	if errors.As(err, &ce) {
		for _, d := range ce.Diagnostics {
			writeDiagnostic(r, d)
		}
	}
	if !r.opts.Global.Quiet {
		fmt.Fprintf(r.opts.Err, "%s\n", r.style.err("error: "+err.Error()))
	}
	return exitCodeOf(err)
}

// Flag specs for each ctl parser. The handlers pass these variables to
// parseVerb; shell completion builds its flag presentation from the same
// variables so parser and completion flags cannot drift.
var (
	ctlDispatchSpec = flagSpec{}
	ctlConsoleSpec  = flagSpec{}
	ctlShowSpec     = flagSpec{"live": false, "section": true}
	ctlGetSpec      = flagSpec{}
	ctlSetSpec      = flagSpec{
		"deep":          false,
		"reload":        false,
		"wait":          true,
		"dry-run":       false,
		"create":        false,
		"allow-new-key": false,
	}
	ctlUnsetSpec = flagSpec{
		"deep":    false,
		"reload":  false,
		"wait":    true,
		"dry-run": false,
	}
	ctlValidateSpec   = flagSpec{"deep": false}
	ctlDiffSpec       = flagSpec{}
	ctlEditSpec       = flagSpec{"yes": false}
	ctlEngineListSpec = flagSpec{}
	ctlEngineAddSpec  = flagSpec{
		"load":          true,
		"validate":      true,
		"config":        true,
		"output-module": true,
		"enabled":       false,
	}
	ctlEngineToggleSpec = flagSpec{"yes": false}
	ctlEngineRemoveSpec = flagSpec{"yes": false}
	ctlEndpointListSpec = flagSpec{}
	ctlEndpointShowSpec = flagSpec{}
	ctlEndpointSetSpec  = flagSpec{
		"deep":          false,
		"reload":        false,
		"wait":          true,
		"dry-run":       false,
		"create":        false,
		"allow-new-key": false,
	}
	ctlEndpointAddSpec = flagSpec{
		"kind":  true,
		"path":  true,
		"force": false,
		"yes":   false,
	}
	ctlEndpointRemoveSpec = flagSpec{
		"delete-file":   false,
		"force-default": true,
		"yes":           false,
	}
	ctlVoicesSpec  = flagSpec{}
	ctlStatusSpec  = flagSpec{"require-live": false}
	ctlReloadSpec  = flagSpec{"wait": true, "no-wait": false}
	ctlBackupsSpec = flagSpec{}
	ctlRevertSpec  = flagSpec{
		"force":   false,
		"dry-run": false,
		"yes":     false,
	}
)

// showSections lists the accepted ctl show sections and --section values.
var showSections = []string{
	"all", "server", "ssip", "mtls", "transports", "defaults", "engines",
	"endpoints", "include", "runtime", "live", "voices", "status",
}

func (r *runner) dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return r.cmdConsole(ctx, nil)
	}
	verb := args[0]
	rest := args[1:]
	// A leading --help/-h before the verb is a general ctl help request.
	if verb == "-h" || verb == "--help" {
		r.writeCtlUsage()
		return nil
	}
	if strings.HasPrefix(verb, "-") {
		p, err := r.parseVerb(args, ctlDispatchSpec, nil, true)
		if err != nil {
			return err
		}
		if p.bool("help") {
			r.writeCtlUsage()
			return nil
		}
		if len(p.positionals) == 0 {
			return r.cmdConsole(ctx, nil)
		}
		return r.dispatch(ctx, p.positionals)
	}
	switch verb {
	case "help":
		r.writeCtlUsage()
		return nil
	case "console":
		return r.cmdConsole(ctx, rest)
	case "show":
		return r.cmdShow(ctx, rest)
	case "get":
		return r.cmdGet(ctx, rest)
	case "set":
		return r.cmdSet(ctx, rest)
	case "unset":
		return r.cmdUnset(ctx, rest)
	case "validate":
		return r.cmdValidate(ctx, rest)
	case "diff":
		return r.cmdDiff(ctx, rest)
	case "edit":
		return r.cmdEdit(ctx, rest)
	case "engine":
		return r.cmdEngine(ctx, rest)
	case "endpoint":
		return r.cmdEndpoint(ctx, rest)
	case "voices":
		return r.cmdVoices(ctx, rest)
	case "status":
		return r.cmdStatus(ctx, rest)
	case "reload":
		return r.cmdReload(ctx, rest)
	case "backups":
		return r.cmdBackups(ctx, rest)
	case "revert":
		return r.cmdRevert(ctx, rest)
	default:
		return usagef("unknown command %q (run 'voicego ctl help')", verb)
	}
}

func showSectionValid(section string) bool {
	for _, s := range showSections {
		if s == section {
			return true
		}
	}
	return false
}

func (r *runner) writeCtlUsage() {
	fmt.Fprint(r.opts.Out, `Usage: voicego ctl [console|command] [options]

Commands:
  console                                 Interactive draft/edit console (TTY)
  show [section|all|--live] [--json]      Show merged config, runtime and live values
  get <selector> [--json]                 Get one value
  set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]
  unset <selector> [--deep] [--reload] [--dry-run]
  validate [--deep] [--json]              Validate config files
  diff [--json]                           Show pending config vs running daemon
  edit <selector> [--yes]                 Edit the file holding a selector
  engine list|add|enable|disable|remove   Manage engine stanzas
  endpoint list|show|set|add|remove       Manage output endpoints
  voices [engine] [--json]                Query live SSIP voices (read-only)
  status [--require-live] [--json]        Merged files/runtime/live status
  reload [--config PATH] [--wait D] [--no-wait] [--json]
  backups [--json]                        List config backups
  revert [<id>] [--force] [--dry-run]     Revert a config backup
  version                                 Print version

Global options: --json --quiet --color=auto|always|never --no-color --config PATH --help
Exit codes: 0 ok, 1 operational, 2 usage/policy, 3 validation, 4 runtime, 5 conflict
`)
}

func (r *runner) resolveView(ctx context.Context, draft *configedit.Draft) (*view, error) {
	t, err := r.resolveTarget()
	if err != nil {
		return nil, err
	}
	return r.newView(t, draft)
}

// requireLoaded returns the loaded config or a validation error carrying
// diagnostics when the files are invalid.
func (r *runner) requireLoaded(ctx context.Context, v *view) (*config.Loaded, error) {
	loaded, err := v.load(ctx)
	if err == nil {
		return loaded, nil
	}
	if v.svc != nil {
		diags := v.svc.Validate(ctx, nil, configedit.ValidateOptions{})
		if hasErrorSeverity(diags) {
			return nil, &configedit.Error{
				Code:        configedit.ExitValidation,
				Op:          "load",
				Msg:         fmt.Sprintf("config %s is invalid", v.t.Path),
				Diagnostics: diags,
			}
		}
	}
	return nil, err
}

func (r *runner) loadView(ctx context.Context, draft *configedit.Draft) (*view, *config.Loaded, error) {
	v, err := r.resolveView(ctx, draft)
	if err != nil {
		return nil, nil, err
	}
	loaded, err := r.requireLoaded(ctx, v)
	if err != nil {
		return nil, nil, err
	}
	return v, loaded, nil
}

func (r *runner) doReload(ctx context.Context, t target, wait time.Duration, noWait bool) (*ctlrt.ReloadResult, error) {
	return ctlrt.Reload(ctx, ctlrt.ReloadOptions{
		RuntimePath:      t.RuntimePath,
		TargetConfigPath: t.Path,
		EUID:             r.opts.EUID,
		ProcRoot:         r.opts.ProcRoot,
		Signaler:         r.opts.Signaler,
		SelfPID:          r.opts.SelfPID,
		Wait:             wait,
		NoWait:           noWait,
	})
}

func parseWaitFlag(raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, usagef("invalid --wait duration %q: %v", raw, err)
	}
	if d <= 0 {
		return 0, usagef("--wait duration must be positive (got %s)", raw)
	}
	return d, nil
}

// ---------------------------------------------------------------- show/get

func (r *runner) cmdShow(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlShowSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl show [section|all|--live] [--json]") {
		return nil
	}
	if len(p.positionals) > 1 {
		return usagef("usage: voicego ctl show [section|all|--live] [--json]")
	}
	section := ""
	if p.has("section") {
		section = strings.TrimSpace(p.str("section"))
	}
	if len(p.positionals) == 1 {
		if section != "" {
			return usagef("section given both as argument and --section")
		}
		section = p.positionals[0]
	}
	if p.bool("live") {
		if len(p.positionals) == 1 && p.positionals[0] != "live" {
			return usagef("--live cannot be combined with section %q", p.positionals[0])
		}
		section = "live"
	}
	// Validate section before querying anything.
	if section != "" && !showSectionValid(section) {
		return usagef("unknown show section %q (valid: %s)", section, strings.Join(showSections, ", "))
	}

	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	st := r.runtimeState(v.t)
	env := newValueEnv(v, loaded, st)
	switch section {
	case "live", "voices":
		snap, err := v.liveSnapshotStrict(ctx, loaded, st, ssipclient.Options{})
		if err != nil {
			return err
		}
		env.live = snap
	case "", "all", "status":
		snap, reason := v.liveSnapshot(ctx, loaded, st, ssipclient.Options{})
		env.live = snap
		env.liveReasonString = reason
	}
	vals, err := env.showSection(ctx, section)
	if err != nil {
		return err
	}
	if vals == nil {
		vals = []FieldValue{}
	}
	if r.opts.Global.JSON {
		return r.emitJSON(vals)
	}
	for _, fv := range vals {
		r.writeFieldValue(fv, true)
	}
	return nil
}

func (r *runner) writeFieldValue(fv FieldValue, quoteStrings bool) {
	line := fmt.Sprintf("%s = %s", fv.Selector, formatValue(fv.Value, quoteStrings))
	meta := []string{}
	if fv.Source != "" {
		meta = append(meta, "source: "+fv.Source)
	}
	if fv.ReloadClass != "" {
		meta = append(meta, "reload: "+fv.ReloadClass)
	}
	if fv.Description != "" {
		meta = append(meta, fv.Description)
	}
	if fv.Modified {
		meta = append(meta, "modified")
	}
	if fv.Path != "" {
		meta = append(meta, "path: "+fv.Path)
	}
	if len(meta) > 0 {
		line += " (" + strings.Join(meta, "; ") + ")"
	}
	fmt.Fprintln(r.opts.Out, line)
}

func selectorFirstSegment(raw string) (string, error) {
	sel, err := configedit.ParseSelector(raw)
	if err != nil {
		return "", err
	}
	if len(sel.Segments) == 0 {
		return "", validationf("empty selector")
	}
	return sel.Segments[0], nil
}

func (r *runner) cmdGet(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlGetSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl get <selector> [--json]") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: voicego ctl get <selector> [--json]")
	}
	raw := p.positionals[0]
	first, err := selectorFirstSegment(raw)
	if err != nil {
		return err
	}
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	st := r.runtimeState(v.t)
	env := newValueEnv(v, loaded, st)
	switch first {
	case "live", "voices":
		snap, err := v.liveSnapshotStrict(ctx, loaded, st, ssipclient.Options{})
		if err != nil {
			return err
		}
		env.live = snap
	case "status":
		snap, reason := v.liveSnapshot(ctx, loaded, st, ssipclient.Options{})
		env.live = snap
		env.liveReasonString = reason
	}
	fv, err := env.fieldValue(ctx, raw)
	if err != nil {
		return err
	}
	if r.opts.Global.JSON {
		return r.emitJSON(fv)
	}
	fmt.Fprintln(r.opts.Out, formatValue(fv.Value, false))
	return nil
}

// ---------------------------------------------------------------- set/unset

// MutationError is the JSON-safe description of a post-write reload failure.
type MutationError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// MutationResult is the stable JSON output of set/unset/engine/endpoint/edit.
type MutationResult struct {
	ConfigPath      string              `json:"config_path"`
	ConfigSource    string              `json:"config_source,omitempty"`
	Command         string              `json:"command"`
	DryRun          bool                `json:"dry_run,omitempty"`
	BackupID        string              `json:"backup_id,omitempty"`
	Summary         []string            `json:"summary,omitempty"`
	Warnings        []string            `json:"warnings,omitempty"`
	RestartRequired bool                `json:"restart_required,omitempty"`
	Files           []string            `json:"files"`
	Diff            string              `json:"diff,omitempty"`
	Reload          *ctlrt.ReloadResult `json:"reload,omitempty"`
	ReloadError     *MutationError      `json:"reload_error,omitempty"`
	Message         string              `json:"message,omitempty"`
}

func (r *runner) cmdSet(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlSetSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]") {
		return nil
	}
	if len(p.positionals) != 2 {
		return usagef("usage: voicego ctl set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]")
	}
	selector, value := p.positionals[0], p.positionals[1]
	wait, err := r.waitFromFlags(p, p.bool("reload"))
	if err != nil {
		return err
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	opts := configedit.ApplyOptions{
		Deep:     p.bool("deep"),
		DryRun:   p.bool("dry-run"),
		ActorUID: r.opts.EUID,
		Command:  "set " + selector,
	}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Selector:    selector,
		Op:          configedit.OpSet,
		Value:       value,
		Create:      p.bool("create"),
		AllowNewKey: p.bool("allow-new-key"),
	}}, opts, wait, p.bool("reload"))
	return r.finishMutation(res, err)
}

func (r *runner) cmdUnset(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlUnsetSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl unset <selector> [--deep] [--reload [--wait D]] [--dry-run]") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: voicego ctl unset <selector> [--deep] [--reload [--wait D]] [--dry-run]")
	}
	selector := p.positionals[0]
	wait, err := r.waitFromFlags(p, p.bool("reload"))
	if err != nil {
		return err
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	opts := configedit.ApplyOptions{
		Deep:     p.bool("deep"),
		DryRun:   p.bool("dry-run"),
		ActorUID: r.opts.EUID,
		Command:  "unset " + selector,
	}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Selector: selector,
		Op:       configedit.OpUnset,
	}}, opts, wait, p.bool("reload"))
	return r.finishMutation(res, err)
}

func (r *runner) waitFromFlags(p *parsedFlags, reload bool) (time.Duration, error) {
	wait := ctlrt.DefaultWait
	if p.has("wait") {
		if !reload {
			return 0, usagef("--wait requires --reload")
		}
		d, err := parseWaitFlag(p.str("wait"))
		if err != nil {
			return 0, err
		}
		wait = d
	}
	return wait, nil
}

func (r *runner) applyEdits(ctx context.Context, t target, svc *configedit.Service, edits []configedit.Edit, opts configedit.ApplyOptions, wait time.Duration, reload bool) (*MutationResult, error) {
	cs, err := svc.Plan(ctx, edits)
	if err != nil {
		return nil, err
	}
	return r.applyChangeSet(ctx, t, svc, cs, opts, wait, reload)
}

func (r *runner) applyChangeSet(ctx context.Context, t target, svc *configedit.Service, cs *configedit.ChangeSet, opts configedit.ApplyOptions, wait time.Duration, reload bool) (*MutationResult, error) {
	res := &MutationResult{
		ConfigPath:   t.Path,
		ConfigSource: t.Source,
		Command:      opts.Command,
		DryRun:       opts.DryRun,
		Files:        []string{},
	}
	if cs != nil {
		res.Summary = append(res.Summary, cs.Summary...)
		res.Warnings = append(res.Warnings, cs.Warnings...)
		res.RestartRequired = cs.RestartRequired
		res.Files = changeSetFiles(cs)
		res.Diff = changeSetDiff(cs)
	}
	backupID, err := svc.Apply(ctx, cs, opts)
	if err != nil {
		return nil, err
	}
	res.BackupID = backupID
	if opts.DryRun {
		res.Message = "dry run: no changes written"
		return res, nil
	}
	if reload {
		rr, rerr := r.doReload(ctx, t, wait, false)
		if rerr != nil {
			res.ReloadError = &MutationError{Code: exitCodeOf(rerr), Message: rerr.Error()}
			return res, rerr
		}
		res.Reload = rr
	}
	return res, nil
}

func (r *runner) finishMutation(res *MutationResult, err error) error {
	if res != nil {
		if werr := r.writeMutation(res); werr != nil {
			return werr
		}
	}
	if err != nil {
		if res != nil && res.ReloadError != nil {
			if r.opts.Global.JSON {
				return &silentExit{Code: res.ReloadError.Code}
			}
			return err
		}
		return err
	}
	if res != nil {
		if res.Reload != nil {
			if code := res.Reload.ExitCode(); code != configedit.ExitOK {
				return &silentExit{Code: code}
			}
		}
		if res.ReloadError != nil {
			return &silentExit{Code: res.ReloadError.Code}
		}
	}
	return nil
}

func (r *runner) writeMutation(res *MutationResult) error {
	if res == nil {
		return nil
	}
	if r.opts.Global.JSON {
		return r.emitJSON(res)
	}
	for _, warn := range res.Warnings {
		fmt.Fprintln(r.opts.Err, r.style.warn("warning: "+warn))
	}
	if res.Reload != nil && res.Reload.Record != nil {
		for _, d := range res.Reload.Record.Warnings {
			writeDiagnostic(r, configedit.Diagnostic{Severity: configedit.SeverityWarning, Path: d.Path, Message: d.Message})
		}
	}
	if r.opts.Global.Quiet {
		if res.ReloadError != nil {
			return &silentExit{Code: res.ReloadError.Code}
		}
		if res.Reload != nil && res.Reload.ExitCode() != configedit.ExitOK {
			return &silentExit{Code: res.Reload.ExitCode()}
		}
		return nil
	}
	w := r.opts.Out
	fmt.Fprintf(w, "config: %s (source: %s)\n", res.ConfigPath, res.ConfigSource)
	if res.DryRun {
		fmt.Fprintln(w, "dry run: no changes written")
	}
	for _, s := range res.Summary {
		fmt.Fprintln(w, s)
	}
	if res.BackupID != "" {
		fmt.Fprintf(w, "backup: %s\n", res.BackupID)
	}
	for _, f := range res.Files {
		fmt.Fprintf(w, "file: %s\n", f)
	}
	if res.Diff != "" {
		fmt.Fprint(w, res.Diff)
		if !strings.HasSuffix(res.Diff, "\n") {
			fmt.Fprintln(w)
		}
	}
	if res.RestartRequired {
		fmt.Fprintln(w, "restart required: this change includes restart-class keys or files")
	}
	if res.Message != "" && !res.DryRun {
		fmt.Fprintln(w, res.Message)
	}
	if res.Reload != nil {
		r.printReloadPlain(res.Reload)
	}
	return nil
}

// ---------------------------------------------------------------- validate

// ValidateReport is the stable ctl validate JSON schema.
type ValidateReport struct {
	Valid        bool                    `json:"valid"`
	ConfigPath   string                  `json:"config_path"`
	ConfigSource string                  `json:"config_source,omitempty"`
	Digest       string                  `json:"digest,omitempty"`
	Summary      string                  `json:"summary"`
	Diagnostics  []configedit.Diagnostic `json:"diagnostics"`
}

func (r *runner) cmdValidate(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlValidateSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl validate [--deep] [--json]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl validate [--deep] [--json]")
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	diags := v.svc.Validate(ctx, nil, configedit.ValidateOptions{Deep: p.bool("deep")})
	if diags == nil {
		diags = []configedit.Diagnostic{}
	}
	valid := !hasErrorSeverity(diags)
	rep := ValidateReport{
		Valid:        valid,
		ConfigPath:   v.t.Path,
		ConfigSource: v.t.Source,
		Summary:      summarizeDiagnostics(diags, valid),
		Diagnostics:  diags,
	}
	if loaded, lerr := v.load(ctx); lerr == nil {
		rep.Digest = config.DigestInputs(loaded)
	} else if valid {
		if d, derr := v.svc.Digest(ctx); derr == nil {
			rep.Digest = d
		}
	}
	if r.opts.Global.JSON {
		if err := r.emitJSON(rep); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(r.opts.Out, "config: %s (source: %s)\n", rep.ConfigPath, rep.ConfigSource)
		if rep.Digest != "" {
			fmt.Fprintf(r.opts.Out, "digest: %s\n", rep.Digest)
		}
		fmt.Fprintf(r.opts.Out, "validation: %s\n", rep.Summary)
		for _, d := range diags {
			writeDiagnostic(r, d)
		}
	}
	if !valid {
		return &silentExit{Code: configedit.ExitValidation}
	}
	return nil
}

// ---------------------------------------------------------------- diff

// DiffReport is the stable ctl diff JSON schema.
type DiffReport struct {
	ConfigPath          string                  `json:"config_path"`
	ConfigSource        string                  `json:"config_source,omitempty"`
	Valid               bool                    `json:"valid"`
	Summary             string                  `json:"summary,omitempty"`
	Diagnostics         []configedit.Diagnostic `json:"diagnostics,omitempty"`
	ConfigDigest        string                  `json:"config_digest,omitempty"`
	RuntimeVerified     bool                    `json:"runtime_verified"`
	RuntimeConfigPath   string                  `json:"runtime_config_path,omitempty"`
	RuntimeConfigDigest string                  `json:"runtime_config_digest,omitempty"`
	PendingChanges      bool                    `json:"pending_changes"`
	PendingNote         string                  `json:"pending_note,omitempty"`
	ConfigMismatch      bool                    `json:"config_mismatch,omitempty"`
	MismatchNote        string                  `json:"mismatch_note,omitempty"`
	PreviousConfigNote  string                  `json:"previous_config_note,omitempty"`
	LastReload          *ctlrt.ReloadRecord     `json:"last_reload,omitempty"`
	Message             string                  `json:"message,omitempty"`
}

func (r *runner) cmdDiff(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlDiffSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl diff [--json]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl diff [--json]")
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	loaded, _ := v.load(ctx)
	st := r.runtimeState(v.t)
	rep, err := v.buildStatusReport(ctx, loaded, st, nil, "")
	if err != nil {
		return err
	}
	dr := &DiffReport{
		ConfigPath:         rep.ConfigPath,
		ConfigSource:       rep.ConfigSource,
		Valid:              rep.Files.Valid,
		Summary:            rep.Files.Summary,
		Diagnostics:        rep.Files.Diagnostics,
		ConfigDigest:       rep.Files.Digest,
		RuntimeVerified:    rep.Runtime.Verified,
		ConfigMismatch:     rep.ConfigMismatch,
		MismatchNote:       rep.MismatchNote,
		PendingChanges:     rep.PendingChanges,
		PendingNote:        rep.PendingNote,
		PreviousConfigNote: rep.PreviousConfigNote,
	}
	if st.Runtime != nil {
		dr.RuntimeConfigPath = st.Runtime.ConfigPath
		dr.RuntimeConfigDigest = st.Runtime.ConfigDigest
		dr.LastReload = st.Runtime.LastReload
	}
	switch {
	case !rep.Files.Valid:
		dr.Message = "config files are invalid; fix diagnostics before reload"
	case !rep.Runtime.Verified:
		dr.Message = "no verified running daemon"
	case rep.ConfigMismatch:
		// keep mismatch note as message
		dr.Message = rep.MismatchNote
	case rep.PendingChanges:
		dr.Message = rep.PendingNote
	default:
		dr.Message = fmt.Sprintf("no pending changes: config digest matches running daemon (%s)", rep.Files.Digest)
	}
	if r.opts.Global.JSON {
		if err := r.emitJSON(dr); err != nil {
			return err
		}
	} else {
		w := r.opts.Out
		fmt.Fprintf(w, "config: %s (source: %s)\n", dr.ConfigPath, dr.ConfigSource)
		if dr.Valid {
			fmt.Fprintf(w, "files: valid (%s)\n", dr.ConfigDigest)
		} else {
			fmt.Fprintf(w, "files: invalid (%s)\n", dr.Summary)
			for _, d := range dr.Diagnostics {
				writeDiagnostic(r, d)
			}
		}
		if dr.RuntimeVerified {
			fmt.Fprintf(w, "runtime: verified (config %s, digest %s)\n", dr.RuntimeConfigPath, dr.RuntimeConfigDigest)
		} else {
			fmt.Fprintf(w, "runtime: not verified (%s)\n", rep.Runtime.State)
		}
		if dr.ConfigMismatch {
			fmt.Fprintf(w, "config mismatch: %s\n", dr.MismatchNote)
		}
		if dr.PendingChanges {
			fmt.Fprintf(w, "pending changes: %s\n", dr.PendingNote)
		}
		if dr.PreviousConfigNote != "" {
			fmt.Fprintln(w, dr.PreviousConfigNote)
		}
		if dr.Message != "" {
			fmt.Fprintln(w, dr.Message)
		}
		if dr.LastReload != nil {
			fmt.Fprintf(w, "last reload: %s (generation %d)\n", dr.LastReload.Outcome, dr.LastReload.Generation)
		}
	}
	if !dr.Valid {
		return &silentExit{Code: configedit.ExitValidation}
	}
	return nil
}

// ---------------------------------------------------------------- edit

func (r *runner) cmdEdit(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEditSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl edit <selector> [--yes]") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: voicego ctl edit <selector> [--yes]")
	}
	selector := p.positionals[0]
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	filePath, err := editPathForSelector(v, loaded, selector)
	if err != nil {
		return err
	}
	if !readableRegular(filePath) {
		return validationf("file %s for selector %q does not exist or is not readable", filePath, selector)
	}
	editor, err := r.editorCommand()
	if err != nil {
		return err
	}
	orig, _, _, err := v.readFile(filePath)
	if err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: fmt.Sprintf("read %s", filePath), Err: err}
	}
	tmpDir := v.t.Paths.TmpDir()
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "create temp dir", Err: err}
	}
	tmp, err := os.CreateTemp(tmpDir, "voicego-ctl-edit-*.toml")
	if err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "create temp file", Err: err}
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(orig); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "write temp file", Err: err}
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "close temp file", Err: err}
	}
	if err := r.runEditor(ctx, editor, tmpPath); err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: fmt.Sprintf("editor failed; edited copy kept at %s", tmpPath), Err: err}
	}
	newData, rerr := os.ReadFile(tmpPath)
	if rerr != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: fmt.Sprintf("read edited copy at %s", tmpPath), Err: rerr}
	}
	if string(newData) == string(orig) {
		os.Remove(tmpPath)
		if !r.opts.Global.Quiet && !r.opts.Global.JSON {
			fmt.Fprintln(r.opts.Out, "no changes")
		}
		if r.opts.Global.JSON {
			return r.emitJSON(&MutationResult{ConfigPath: v.t.Path, ConfigSource: v.t.Source, Command: "edit " + selector, Files: []string{}, Message: "no changes"})
		}
		return nil
	}
	cs, perr := v.svc.Plan(ctx, []configedit.Edit{{
		Op:          configedit.OpReplaceFile,
		Path:        filePath,
		Content:     newData,
		AllowNewKey: true,
	}})
	if perr != nil {
		return keepTempError(perr, tmpPath)
	}
	// Fast validation before asking the operator to confirm.
	diags := v.svc.Validate(ctx, cs, configedit.ValidateOptions{})
	if hasErrorSeverity(diags) {
		return &configedit.Error{
			Code:        configedit.ExitValidation,
			Op:          "edit",
			Msg:         fmt.Sprintf("edited content failed validation; edited copy kept at %s", tmpPath),
			Diagnostics: diags,
		}
	}
	diff := changeSetDiff(cs)
	if !p.bool("yes") {
		if !(r.opts.StdinTTY && r.opts.StdoutTTY) {
			os.Remove(tmpPath)
			return usagef("--yes is required to apply editor changes in non-interactive mode")
		}
		fmt.Fprint(r.opts.Out, diff)
		if !r.confirm(fmt.Sprintf("Apply changes to %s?", filePath), false) {
			os.Remove(tmpPath)
			fmt.Fprintln(r.opts.Out, "aborted")
			return &silentExit{Code: configedit.ExitOperational}
		}
	}
	opts := configedit.ApplyOptions{
		ActorUID: r.opts.EUID,
		Command:  "edit " + selector,
	}
	res := &MutationResult{
		ConfigPath:      v.t.Path,
		ConfigSource:    v.t.Source,
		Command:         opts.Command,
		Summary:         append([]string(nil), cs.Summary...),
		Warnings:        append([]string(nil), cs.Warnings...),
		RestartRequired: cs.RestartRequired,
		Files:           changeSetFiles(cs),
		Diff:            diff,
	}
	backupID, aerr := v.svc.Apply(ctx, cs, opts)
	if aerr != nil {
		return keepTempError(aerr, tmpPath)
	}
	os.Remove(tmpPath)
	res.BackupID = backupID
	if r.opts.Global.JSON {
		return r.emitJSON(res)
	}
	for _, warn := range res.Warnings {
		fmt.Fprintln(r.opts.Err, r.style.warn("warning: "+warn))
	}
	if !r.opts.Global.Quiet {
		w := r.opts.Out
		fmt.Fprintf(w, "config: %s (source: %s)\n", res.ConfigPath, res.ConfigSource)
		for _, s := range res.Summary {
			fmt.Fprintln(w, s)
		}
		if res.BackupID != "" {
			fmt.Fprintf(w, "backup: %s\n", res.BackupID)
		}
		for _, f := range res.Files {
			fmt.Fprintf(w, "file: %s\n", f)
		}
		if res.Diff != "" {
			fmt.Fprint(w, res.Diff)
			if !strings.HasSuffix(res.Diff, "\n") {
				fmt.Fprintln(w)
			}
		}
		if res.RestartRequired {
			fmt.Fprintln(w, "restart required: this change includes restart-class keys or files")
		}
	}
	return nil
}

func keepTempError(err error, tmpPath string) error {
	if err == nil {
		return nil
	}
	var ce *configedit.Error
	if errors.As(err, &ce) {
		ce.Msg = strings.TrimSpace(ce.Msg + fmt.Sprintf("; edited copy kept at %s", tmpPath))
		return ce
	}
	return &configedit.Error{
		Code: exitCodeOf(err),
		Op:   "edit",
		Msg:  fmt.Sprintf("%v; edited copy kept at %s", err, tmpPath),
		Err:  err,
	}
}

func (r *runner) editorCommand() (string, error) {
	editor := strings.TrimSpace(r.opts.Getenv("VISUAL"))
	if editor == "" {
		editor = strings.TrimSpace(r.opts.Getenv("EDITOR"))
	}
	if editor == "" {
		return "", usagef("neither VISUAL nor EDITOR is set; cannot launch an editor")
	}
	low := strings.ToLower(editor)
	for _, bad := range []string{"clipboard", "xclip", "xsel", "wl-copy", "wl-paste", "pbcopy", "pbpaste", "xdotool", "copyq"} {
		if strings.Contains(low, bad) {
			return "", usagef("refusing clipboard or GUI helper editor %q; set VISUAL or EDITOR to a terminal editor", editor)
		}
	}
	return editor, nil
}

func (r *runner) runEditor(ctx context.Context, editor, path string) error {
	if r.opts.RunEditor != nil {
		return r.opts.RunEditor(ctx, editor, path)
	}
	parts, err := splitEditorCommand(editor)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return usagef("empty editor command")
	}
	args := append(append([]string(nil), parts[1:]...), path)
	cmd := exec.CommandContext(ctx, parts[0], args...)
	cmd.Stdin = r.opts.In
	cmd.Stdout = r.opts.Out
	cmd.Stderr = r.opts.Err
	return cmd.Run()
}

func splitEditorCommand(s string) ([]string, error) {
	var out []string
	var b strings.Builder
	inSingle, inDouble, esc := false, false, false
	flush := func() {
		if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
	}
	for _, c := range s {
		switch {
		case esc:
			b.WriteRune(c)
			esc = false
		case c == '\\' && !inSingle:
			esc = true
		case c == '\'' && !inDouble:
			inSingle = !inSingle
		case c == '"' && !inSingle:
			inDouble = !inDouble
		case (c == ' ' || c == '\t') && !inSingle && !inDouble:
			flush()
		default:
			b.WriteRune(c)
		}
	}
	if esc || inSingle || inDouble {
		return nil, usagef("unterminated quote in editor command %q", s)
	}
	flush()
	return out, nil
}

// editPathForSelector maps a ctl selector to the config file that holds it
// (§3.1 selector ownership).
func editPathForSelector(v *view, loaded *config.Loaded, raw string) (string, error) {
	sel, err := configedit.ParseSelector(raw)
	if err != nil {
		return "", err
	}
	segs := sel.Segments
	if len(segs) == 0 {
		return "", validationf("empty selector")
	}
	switch segs[0] {
	case "live", "voices", "status":
		return "", validationf("selector %q is read-only live/status data, not a config file", raw)
	}
	if segs[0] == "include" && len(segs) >= 2 && segs[1] == "output" {
		return "", validationf("selector %q is managed with 'voicego ctl endpoint', not 'ctl edit'", raw)
	}
	if segs[0] == "engines" && len(segs) >= 2 && segs[1] == "engine" {
		if len(segs) < 4 {
			return v.t.Path, nil
		}
		field := segs[len(segs)-1]
		if field == "name" {
			return "", validationf("engine name is read-only; use engine remove/add to change engines")
		}
		name := strings.Join(segs[2:len(segs)-1], ".")
		en, ok := findEngineSpec(loaded, name)
		if !ok {
			// Fall back to a root write; the planner will report unknown engine.
			return v.t.Path, nil
		}
		return engineEntryPath(v, en), nil
	}
	if segs[0] == "engines" {
		return v.t.Path, nil
	}
	if segs[0] == "engine" {
		if len(segs) < 3 {
			return "", validationf("engine selector must name an engine and a key: engine.<name>.<key>")
		}
		name, en, keySegs := matchEngineName(loaded, segs[1:len(segs)-1])
		_ = keySegs
		if name == "" {
			return "", validationf("unknown engine in selector %q", raw)
		}
		if strings.TrimSpace(en.Config) == "" {
			return "", validationf("engine %q has no config file configured", name)
		}
		p, err := filepath.Abs(en.Config)
		if err != nil {
			return "", &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: fmt.Sprintf("resolve engine %q config path", name), Err: err}
		}
		return filepath.Clean(p), nil
	}
	if segs[0] == "endpoint" {
		if len(segs) < 2 {
			return "", validationf("endpoint selector must name an endpoint: endpoint.<id>.<key>")
		}
		infos := v.endpointInfos(loaded)
		bestID, bestLen := "", 0
		for _, info := range infos {
			parts := strings.Split(info.ID, ".")
			if len(parts) <= bestLen || len(parts) > len(segs)-1 {
				continue
			}
			if pathEqual(parts, segs[1:1+len(parts)]) {
				bestID = info.ID
				bestLen = len(parts)
			}
		}
		if bestID == "" {
			return "", validationf("unknown endpoint in selector %q", raw)
		}
		for _, info := range infos {
			if info.ID == bestID {
				if info.ResolvedPath == "" {
					return "", validationf("endpoint %q has no config file path", bestID)
				}
				return info.ResolvedPath, nil
			}
		}
		return "", validationf("unknown endpoint in selector %q", raw)
	}
	switch segs[0] {
	case "server", "ssip", "mtls", "transports", "defaults", "include":
		return v.t.Path, nil
	default:
		return "", validationf("unknown selector section %q in %q", segs[0], raw)
	}
}

func matchEngineName(loaded *config.Loaded, nameSegs []string) (string, config.EngineV2Spec, []string) {
	bestName := ""
	bestSpec := config.EngineV2Spec{}
	bestLen := 0
	for _, en := range loaded.Root.Engines.Engine {
		parts := strings.Split(en.Name, ".")
		if len(parts) == 0 || len(parts) > len(nameSegs) || len(parts) <= bestLen {
			continue
		}
		if pathEqual(parts, nameSegs[:len(parts)]) {
			bestName = en.Name
			bestSpec = en
			bestLen = len(parts)
		}
	}
	if bestName == "" {
		return "", config.EngineV2Spec{}, nil
	}
	return bestName, bestSpec, nameSegs[bestLen:]
}

// ---------------------------------------------------------------- engine

func (r *runner) cmdEngine(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("usage: voicego ctl engine list|add|enable|disable|remove ...")
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(r.opts.Out, "usage: voicego ctl engine list|add|enable|disable|remove ...")
		return nil
	}
	switch args[0] {
	case "list":
		return r.cmdEngineList(ctx, args[1:])
	case "add":
		return r.cmdEngineAdd(ctx, args[1:])
	case "enable":
		return r.cmdEngineToggle(ctx, "enable", args[1:])
	case "disable":
		return r.cmdEngineToggle(ctx, "disable", args[1:])
	case "remove":
		return r.cmdEngineRemove(ctx, args[1:])
	default:
		return usagef("unknown engine subcommand %q (want list, add, enable, disable or remove)", args[0])
	}
}

// EngineListReport is the stable ctl engine list JSON schema.
type EngineListReport struct {
	ConfigPath   string                  `json:"config_path"`
	ConfigSource string                  `json:"config_source,omitempty"`
	Engines      []configedit.EngineInfo `json:"engines"`
	Live         *ssipclient.Snapshot    `json:"live,omitempty"`
	LiveReason   string                  `json:"live_reason,omitempty"`
}

func (r *runner) cmdEngineList(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEngineListSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl engine list [--json]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl engine list [--json]")
	}
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	rep := EngineListReport{
		ConfigPath:   v.t.Path,
		ConfigSource: v.t.Source,
		Engines:      v.engineInfos(loaded),
	}
	if rep.Engines == nil {
		rep.Engines = []configedit.EngineInfo{}
	}
	st := r.runtimeState(v.t)
	snap, reason := v.liveSnapshot(ctx, loaded, st, ssipclient.Options{NoDefaults: true})
	rep.Live = snap
	rep.LiveReason = reason
	if r.opts.Global.JSON {
		return r.emitJSON(rep)
	}
	if !r.opts.Global.Quiet {
		w := r.opts.Out
		fmt.Fprintf(w, "config: %s (source: %s)\n", rep.ConfigPath, rep.ConfigSource)
		if len(rep.Engines) == 0 {
			fmt.Fprintln(w, "engines: none")
		}
		for _, en := range rep.Engines {
			state := "disabled"
			if en.Enabled {
				state = "enabled"
			}
			fmt.Fprintf(w, "engine %s: %s, source=%s, load=%s, validate=%s", en.Name, state, en.Source, en.Load, en.Validate)
			if en.Config != "" {
				fmt.Fprintf(w, ", config=%s", en.Config)
			}
			if en.OutputModule != "" {
				fmt.Fprintf(w, ", output_module=%s", en.OutputModule)
			}
			if en.SourcePath != "" {
				fmt.Fprintf(w, ", path=%s", en.SourcePath)
			}
			fmt.Fprintln(w)
		}
		if snap != nil {
			for _, le := range snap.Engines {
				fmt.Fprintf(w, "live engine %s: enabled=%t default=%t\n", le.Name, le.Enabled, le.Default)
			}
		}
	}
	return nil
}

func (r *runner) cmdEngineAdd(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEngineAddSpec, map[string]string{"output_module": "output-module"}, false)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl engine add <name> [--load eager|lazy] [--validate strict|warn] [--config PATH] [--output-module MOD] [--enabled]") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: voicego ctl engine add <name> [--load eager|lazy] [--validate strict|warn] [--config PATH] [--output-module MOD] [--enabled]")
	}
	name := p.positionals[0]
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	var warnings []string
	for _, en := range loaded.Root.Engines.Engine {
		if en.Name != name {
			continue
		}
		if !en.DropIn {
			return conflictf("engine %q already exists in the root config", name)
		}
		warnings = append(warnings, fmt.Sprintf("root stanza for engine %q shadows drop-in %s", name, en.SourcePath))
	}
	spec := &configedit.EngineSpec{
		Name:         name,
		Load:         p.str("load"),
		Validate:     p.str("validate"),
		Config:       p.str("config"),
		OutputModule: p.str("output-module"),
	}
	if p.has("enabled") {
		b := p.bool("enabled")
		spec.Enabled = &b
	}
	opts := configedit.ApplyOptions{ActorUID: r.opts.EUID, Command: "engine add " + name}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Op:     configedit.OpAddEngine,
		Engine: spec,
	}}, opts, 0, false)
	if res != nil && len(warnings) > 0 {
		res.Warnings = append(warnings, res.Warnings...)
	}
	return r.finishMutation(res, err)
}

func (r *runner) cmdEngineToggle(ctx context.Context, action string, args []string) error {
	p, err := r.parseVerb(args, ctlEngineToggleSpec, nil, true)
	if err != nil {
		return err
	}
	syn := fmt.Sprintf("usage: voicego ctl engine %s <name>", action)
	if r.helpRequested(p, syn) {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("%s", syn)
	}
	name := p.positionals[0]
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	en, ok := findEngineSpec(loaded, name)
	if !ok {
		return validationf("unknown engine %q", name)
	}
	if en.DropIn {
		return conflictf("engine %q is defined only in drop-in %s; root stanza required (hints: 'voicego ctl engine add %s ...' or 'voicego plugin remove %s')", name, en.SourcePath, name, name)
	}
	op := configedit.OpEnableEngine
	if action == "disable" {
		op = configedit.OpDisableEngine
	}
	if action == "enable" && en.Enabled && en.EnabledSet {
		// Still plan; planner may report no change or rewrite idempotently.
	}
	opts := configedit.ApplyOptions{ActorUID: r.opts.EUID, Command: action + " " + name}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Op:     op,
		Engine: &configedit.EngineSpec{Name: name},
	}}, opts, 0, false)
	return r.finishMutation(res, err)
}

func (r *runner) cmdEngineRemove(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEngineRemoveSpec, nil, true)
	if err != nil {
		return err
	}
	syn := "usage: voicego ctl engine remove <name> [--yes]"
	if r.helpRequested(p, syn) {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("%s", syn)
	}
	name := p.positionals[0]
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	en, ok := findEngineSpec(loaded, name)
	if !ok {
		return validationf("unknown engine %q", name)
	}
	if en.DropIn {
		return conflictf("engine %q is defined only in drop-in %s; root stanza required (hints: 'voicego ctl engine add %s ...' or 'voicego plugin remove %s')", name, en.SourcePath, name, name)
	}
	if p.bool("yes") || !(r.opts.StdinTTY && r.opts.StdoutTTY) {
		// accepted explicitly or non-interactive
	} else if !r.confirm(fmt.Sprintf("Remove engine %q from the root config?", name), false) {
		fmt.Fprintln(r.opts.Out, "aborted")
		return &silentExit{Code: configedit.ExitOperational}
	}
	opts := configedit.ApplyOptions{ActorUID: r.opts.EUID, Command: "engine remove " + name}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Op:     configedit.OpRemoveEngine,
		Engine: &configedit.EngineSpec{Name: name},
	}}, opts, 0, false)
	return r.finishMutation(res, err)
}

// ---------------------------------------------------------------- endpoint

func (r *runner) cmdEndpoint(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("usage: voicego ctl endpoint list|show|set|add|remove ...")
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(r.opts.Out, "usage: voicego ctl endpoint list|show|set|add|remove ...")
		return nil
	}
	switch args[0] {
	case "list":
		return r.cmdEndpointList(ctx, args[1:])
	case "show":
		return r.cmdEndpointShow(ctx, args[1:])
	case "set":
		return r.cmdEndpointSet(ctx, args[1:])
	case "add":
		return r.cmdEndpointAdd(ctx, args[1:])
	case "remove":
		return r.cmdEndpointRemove(ctx, args[1:])
	default:
		return usagef("unknown endpoint subcommand %q (want list, show, set, add or remove)", args[0])
	}
}

// EndpointListReport is the stable ctl endpoint list JSON schema.
type EndpointListReport struct {
	ConfigPath   string                    `json:"config_path"`
	ConfigSource string                    `json:"config_source,omitempty"`
	Endpoints    []configedit.EndpointInfo `json:"endpoints"`
}

func (r *runner) cmdEndpointList(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEndpointListSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl endpoint list [--json]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl endpoint list [--json]")
	}
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	rep := EndpointListReport{
		ConfigPath:   v.t.Path,
		ConfigSource: v.t.Source,
		Endpoints:    v.endpointInfos(loaded),
	}
	if rep.Endpoints == nil {
		rep.Endpoints = []configedit.EndpointInfo{}
	}
	if r.opts.Global.JSON {
		return r.emitJSON(rep)
	}
	if !r.opts.Global.Quiet {
		w := r.opts.Out
		fmt.Fprintf(w, "config: %s (source: %s)\n", rep.ConfigPath, rep.ConfigSource)
		if len(rep.Endpoints) == 0 {
			fmt.Fprintln(w, "endpoints: none")
		}
		for _, ep := range rep.Endpoints {
			flags := []string{}
			if ep.DefaultOutputModule {
				flags = append(flags, "default")
			}
			if len(ep.EngineOverrides) > 0 {
				flags = append(flags, "override:"+strings.Join(ep.EngineOverrides, ","))
			}
			line := fmt.Sprintf("endpoint %s: kind=%s, file=%s", ep.ID, ep.Kind, ep.Path)
			if len(flags) > 0 {
				line += ", " + strings.Join(flags, ", ")
			}
			fmt.Fprintln(w, line)
		}
	}
	return nil
}

func (r *runner) findEndpointInfo(v *view, loaded *config.Loaded, id string) (configedit.EndpointInfo, error) {
	infos := v.endpointInfos(loaded)
	ids := make([]string, 0, len(infos))
	for _, info := range infos {
		if info.ID == id {
			return info, nil
		}
		ids = append(ids, info.ID)
	}
	sort.Strings(ids)
	return configedit.EndpointInfo{}, validationf("unknown endpoint id %q (known: %s)", id, strings.Join(ids, ", "))
}

// EndpointShowReport is the stable ctl endpoint show JSON schema.
type EndpointShowReport struct {
	ConfigPath      string                  `json:"config_path"`
	ConfigSource    string                  `json:"config_source,omitempty"`
	Endpoint        configedit.EndpointInfo `json:"endpoint"`
	RestartRequired bool                    `json:"restart_required"`
	Note            string                  `json:"note,omitempty"`
}

func (r *runner) cmdEndpointShow(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEndpointShowSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl endpoint show <id> [--json]") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: voicego ctl endpoint show <id> [--json]")
	}
	id := p.positionals[0]
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	ep, err := r.findEndpointInfo(v, loaded, id)
	if err != nil {
		return err
	}
	rep := EndpointShowReport{
		ConfigPath:      v.t.Path,
		ConfigSource:    v.t.Source,
		Endpoint:        ep,
		RestartRequired: true,
		Note:            "endpoint changes are restart-required",
	}
	if r.opts.Global.JSON {
		return r.emitJSON(rep)
	}
	if !r.opts.Global.Quiet {
		w := r.opts.Out
		fmt.Fprintf(w, "endpoint: %s\n", ep.ID)
		fmt.Fprintf(w, "kind: %s\n", ep.Kind)
		fmt.Fprintf(w, "file: %s (resolved: %s, exists: %t)\n", ep.Path, ep.ResolvedPath, ep.Exists)
		fmt.Fprintf(w, "default: %t\n", ep.DefaultOutputModule)
		if len(ep.EngineOverrides) > 0 {
			fmt.Fprintf(w, "engine overrides: %s\n", strings.Join(ep.EngineOverrides, ", "))
		}
		fmt.Fprintln(w, "restart required: true")
		keys := make([]string, 0, len(ep.Keys))
		for k := range ep.Keys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			r.writeFieldValue(FieldValue{
				Selector: fmt.Sprintf("endpoint.%s.%s", ep.ID, k),
				Value:    ep.Keys[k],
				Source:   "file",
				Path:     ep.ResolvedPath,
			}, true)
		}
	}
	return nil
}

func (r *runner) cmdEndpointSet(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEndpointSetSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl endpoint set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]") {
		return nil
	}
	if len(p.positionals) != 2 {
		return usagef("usage: voicego ctl endpoint set <selector> <value> [--deep] [--reload [--wait D]] [--dry-run]")
	}
	selector, value := p.positionals[0], p.positionals[1]
	if !strings.HasPrefix(selector, "endpoint.") {
		selector = "endpoint." + selector
	}
	wait, err := r.waitFromFlags(p, p.bool("reload"))
	if err != nil {
		return err
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	opts := configedit.ApplyOptions{
		Deep:     p.bool("deep"),
		DryRun:   p.bool("dry-run"),
		ActorUID: r.opts.EUID,
		Command:  "endpoint set " + selector,
	}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Selector:    selector,
		Op:          configedit.OpSet,
		Value:       value,
		Create:      p.bool("create"),
		AllowNewKey: p.bool("allow-new-key"),
	}}, opts, wait, p.bool("reload"))
	return r.finishMutation(res, err)
}

func (r *runner) cmdEndpointAdd(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEndpointAddSpec, nil, true)
	if err != nil {
		return err
	}
	syn := "usage: voicego ctl endpoint add <id> --kind K --path F [--force] [--yes]"
	if r.helpRequested(p, syn) {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("%s", syn)
	}
	id := p.positionals[0]
	kind := strings.TrimSpace(p.str("kind"))
	path := strings.TrimSpace(p.str("path"))
	if kind == "" || path == "" {
		return usagef("%s", syn)
	}
	force := p.bool("force")
	if force && !p.bool("yes") && r.opts.StdinTTY && r.opts.StdoutTTY {
		if !r.confirm(fmt.Sprintf("Replace existing file %s for endpoint %q?", path, id), false) {
			fmt.Fprintln(r.opts.Out, "aborted")
			return &silentExit{Code: configedit.ExitOperational}
		}
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	opts := configedit.ApplyOptions{ActorUID: r.opts.EUID, Command: "endpoint add " + id}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Op:       configedit.OpAddEndpoint,
		Endpoint: &configedit.EndpointSpec{ID: id, Kind: kind},
		Path:     path,
		Force:    force,
	}}, opts, 0, false)
	return r.finishMutation(res, err)
}

func (r *runner) cmdEndpointRemove(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlEndpointRemoveSpec, nil, true)
	if err != nil {
		return err
	}
	syn := "usage: voicego ctl endpoint remove <id> [--delete-file] [--force-default NEW] [--yes]"
	if r.helpRequested(p, syn) {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("%s", syn)
	}
	id := p.positionals[0]
	deleteFile := p.bool("delete-file")
	forceDefault := p.str("force-default")
	if p.has("force-default") && strings.TrimSpace(forceDefault) == "" {
		return usagef("--force-default requires a new endpoint id")
	}
	if !p.bool("yes") && r.opts.StdinTTY && r.opts.StdoutTTY {
		q := fmt.Sprintf("Remove endpoint %q from include.output?", id)
		if deleteFile {
			q = fmt.Sprintf("Remove endpoint %q and delete its config file?", id)
		}
		if !r.confirm(q, false) {
			fmt.Fprintln(r.opts.Out, "aborted")
			return &silentExit{Code: configedit.ExitOperational}
		}
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	opts := configedit.ApplyOptions{ActorUID: r.opts.EUID, Command: "endpoint remove " + id}
	res, err := r.applyEdits(ctx, v.t, v.svc, []configedit.Edit{{
		Op:           configedit.OpRemoveEndpoint,
		Endpoint:     &configedit.EndpointSpec{ID: id},
		DeleteFile:   deleteFile,
		ForceDefault: forceDefault,
	}}, opts, 0, false)
	return r.finishMutation(res, err)
}

// ---------------------------------------------------------------- voices

func (r *runner) cmdVoices(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlVoicesSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl voices [engine] [--json]") {
		return nil
	}
	if len(p.positionals) > 1 {
		return usagef("usage: voicego ctl voices [engine] [--json]")
	}
	engine := ""
	if len(p.positionals) == 1 {
		engine = p.positionals[0]
	}
	v, loaded, err := r.loadView(ctx, nil)
	if err != nil {
		return err
	}
	st := r.runtimeState(v.t)
	socket, reason := v.liveSocket(loaded, st)
	if socket == "" {
		return runtimef("%s", reason)
	}
	snap, err := ssipclient.New(socket).Voices(ctx, engine)
	if err != nil {
		return err
	}
	if r.opts.Global.JSON {
		if err := r.emitJSON(snap); err != nil {
			return err
		}
	} else if !r.opts.Global.Quiet {
		w := r.opts.Out
		fmt.Fprintf(w, "source: live (%s)\n", socket)
		if engine != "" {
			fmt.Fprintf(w, "engine: %s\n", engine)
		}
		fmt.Fprintln(w, "languages:")
		for _, l := range snap.Languages {
			fmt.Fprintf(w, "  %s\t%s\n", l.Code, l.Name)
		}
		fmt.Fprintln(w, "voices:")
		for _, vo := range snap.Voices {
			fmt.Fprintf(w, "  %s\t%s\n", vo.Name, vo.Gender)
		}
		fmt.Fprintln(w, "synthesis voices:")
		for _, sv := range snap.SynthesisVoices {
			fmt.Fprintf(w, "  %s\t%s\t%s\n", sv.Name, sv.Language, sv.Variant)
		}
		if len(snap.Errors) > 0 {
			keys := make([]string, 0, len(snap.Errors))
			for k := range snap.Errors {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(r.opts.Err, "%s\n", r.style.err(fmt.Sprintf("live error %s: %s", k, snap.Errors[k])))
			}
		}
	}
	if len(snap.Errors) > 0 {
		return &silentExit{Code: configedit.ExitValidation}
	}
	return nil
}

// ---------------------------------------------------------------- status

func (r *runner) cmdStatus(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlStatusSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl status [--require-live] [--json]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl status [--require-live] [--json]")
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	loaded, _ := v.load(ctx)
	st := r.runtimeState(v.t)
	snap, reason := v.liveSnapshot(ctx, loaded, st, ssipclient.Options{})
	rep, err := v.buildStatusReport(ctx, loaded, st, snap, reason)
	if err != nil {
		return err
	}
	if r.opts.Global.JSON {
		if err := r.emitJSON(rep); err != nil {
			return err
		}
	} else if r.opts.Global.Quiet {
		// quiet still reports nothing on stdout
	} else {
		r.writeStatusPlain(rep)
	}
	code := configedit.ExitOK
	if !rep.Files.Valid {
		code = configedit.ExitValidation
	} else if p.bool("require-live") && !rep.Live.Available {
		code = configedit.ExitRuntime
		if !r.opts.Global.JSON {
			fmt.Fprintf(r.opts.Err, "%s\n", r.style.err(fmt.Sprintf("error: live SSIP required (--require-live) but unavailable: %s", rep.Live.Reason)))
		}
	}
	if code != configedit.ExitOK {
		return &silentExit{Code: code}
	}
	return nil
}

// ---------------------------------------------------------------- reload

func (r *runner) cmdReload(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlReloadSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl reload [--config PATH] [--wait D] [--no-wait] [--json]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl reload [--config PATH] [--wait D] [--no-wait] [--json]")
	}
	if p.has("wait") && p.bool("no-wait") {
		return usagef("--wait and --no-wait are mutually exclusive")
	}
	wait := ctlrt.DefaultWait
	if p.has("wait") {
		d, derr := parseWaitFlag(p.str("wait"))
		if derr != nil {
			return derr
		}
		wait = d
	}
	t, err := r.resolveTarget()
	if err != nil {
		return err
	}
	res, err := r.doReload(ctx, t, wait, p.bool("no-wait"))
	if err != nil {
		return err
	}
	if r.opts.Global.JSON {
		if err := r.emitJSON(res); err != nil {
			return err
		}
	} else if !r.opts.Global.Quiet {
		r.printReloadPlain(res)
	}
	if code := res.ExitCode(); code != configedit.ExitOK {
		return &silentExit{Code: code}
	}
	return nil
}

func (r *runner) printReloadPlain(res *ctlrt.ReloadResult) {
	if res == nil {
		return
	}
	w := r.opts.Out
	if !res.Waited || res.Outcome == ctlrt.ReloadRequested {
		fmt.Fprintln(w, "reload requested; check `voicego ctl status`")
		return
	}
	gen := res.BaselineGen
	if res.Record != nil {
		gen = res.Record.Generation
	}
	fmt.Fprintf(w, "reload %s (pid %d, generation %d)\n", res.Outcome, res.PID, gen)
	rec := res.Record
	if rec == nil {
		return
	}
	if len(rec.Changed) > 0 {
		fmt.Fprintf(w, "changed: %s\n", strings.Join(rec.Changed, ", "))
	}
	for _, d := range rec.Warnings {
		writeDiagnostic(r, configedit.Diagnostic{Severity: configedit.SeverityWarning, Path: d.Path, Message: d.Message})
	}
	for _, d := range rec.Errors {
		writeDiagnostic(r, configedit.Diagnostic{Severity: configedit.SeverityError, Path: d.Path, Message: d.Message})
	}
	for _, p := range rec.RestartRequired {
		fmt.Fprintf(w, "restart-required: %s\n", p)
	}
	for _, p := range rec.RestartRequiredFiles {
		fmt.Fprintf(w, "restart-required-file: %s\n", p)
	}
	if rec.MTLS.Outcome != "" {
		if rec.MTLS.Error != "" {
			fmt.Fprintf(w, "mtls: %s (%s)\n", rec.MTLS.Outcome, rec.MTLS.Error)
		} else {
			fmt.Fprintf(w, "mtls: %s\n", rec.MTLS.Outcome)
		}
	}
}

// ---------------------------------------------------------------- backups/revert

// BackupsReport is the stable ctl backups JSON schema.
type BackupsReport struct {
	Backups []configedit.BackupInfo `json:"backups"`
}

func (r *runner) cmdBackups(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlBackupsSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl backups [--json]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl backups [--json]")
	}
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	backups, err := v.svc.Backups(ctx)
	if err != nil {
		return err
	}
	if backups == nil {
		backups = []configedit.BackupInfo{}
	}
	if r.opts.Global.JSON {
		return r.emitJSON(BackupsReport{Backups: backups})
	}
	if r.opts.Global.Quiet {
		return nil
	}
	w := r.opts.Out
	if len(backups) == 0 {
		fmt.Fprintln(w, "no backups")
		return nil
	}
	for _, b := range backups {
		fmt.Fprintf(w, "backup %s: %s", b.ID, b.CreatedAt.UTC().Format(time.RFC3339))
		if b.Command != "" {
			fmt.Fprintf(w, " command=%q", b.Command)
		}
		if len(b.Entries) > 0 {
			fmt.Fprintf(w, " files=%d", len(b.Entries))
		}
		fmt.Fprintln(w)
		for _, e := range b.Entries {
			p := e.LogicalPath
			if p == "" {
				p = e.ResolvedPath
			}
			fmt.Fprintf(w, "  file: %s (existed=%t)\n", p, e.Existed)
		}
	}
	return nil
}

// RevertResult is the stable ctl revert JSON schema.
type RevertResult struct {
	ConfigPath   string   `json:"config_path"`
	ConfigSource string   `json:"config_source,omitempty"`
	BackupID     string   `json:"backup_id,omitempty"`
	NewBackupID  string   `json:"new_backup_id,omitempty"`
	DryRun       bool     `json:"dry_run,omitempty"`
	Force        bool     `json:"force,omitempty"`
	Files        []string `json:"files"`
	Diff         string   `json:"diff,omitempty"`
	Message      string   `json:"message,omitempty"`
}

func (r *runner) cmdRevert(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlRevertSpec, nil, true)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl revert [<id>] [--force] [--dry-run] [--yes]") {
		return nil
	}
	if len(p.positionals) > 1 {
		return usagef("usage: voicego ctl revert [<id>] [--force] [--dry-run] [--yes]")
	}
	id := ""
	if len(p.positionals) == 1 {
		id = p.positionals[0]
	}
	force := p.bool("force")
	dryRun := p.bool("dry-run")
	v, err := r.resolveView(ctx, nil)
	if err != nil {
		return err
	}
	backups, _ := v.svc.Backups(ctx)
	var target *configedit.BackupInfo
	if id == "" {
		if len(backups) > 0 {
			target = &backups[0]
		}
	} else {
		for i := range backups {
			if backups[i].ID == id {
				target = &backups[i]
				break
			}
		}
	}
	if !dryRun && !p.bool("yes") && r.opts.StdinTTY && r.opts.StdoutTTY {
		banner := id
		if banner == "" && target != nil {
			banner = target.ID
		}
		if banner == "" {
			banner = "latest"
		}
		verb := "Revert config backup %s?"
		if force {
			verb = "Force-revert config backup %s?"
		}
		if !r.confirm(fmt.Sprintf(verb, banner), false) {
			fmt.Fprintln(r.opts.Out, "aborted")
			return &silentExit{Code: configedit.ExitOperational}
		}
	}
	opts := configedit.ApplyOptions{
		Force:    force,
		DryRun:   dryRun,
		ActorUID: r.opts.EUID,
		Command:  "revert",
	}
	restoredFrom := id
	if restoredFrom == "" && target != nil {
		restoredFrom = target.ID
	}
	res := &RevertResult{
		ConfigPath:   v.t.Path,
		ConfigSource: v.t.Source,
		BackupID:     restoredFrom,
		DryRun:       dryRun,
		Force:        force,
		Files:        []string{},
	}
	if target != nil {
		for _, e := range target.Entries {
			cp := e.LogicalPath
			if cp == "" {
				cp = e.ResolvedPath
			}
			res.Files = append(res.Files, cp)
		}
		sort.Strings(res.Files)
	}
	if dryRun {
		if target == nil {
			// Let svc.Revert produce the canonical error (no backups / unknown id).
			if _, derr := v.svc.Revert(ctx, id, opts); derr != nil {
				return derr
			}
		} else {
			res.Diff = r.revertDryDiff(target)
		}
		res.Message = "dry run: no changes written"
	} else {
		newID, rerr := v.svc.Revert(ctx, id, opts)
		if rerr != nil {
			return rerr
		}
		res.NewBackupID = newID
	}
	if r.opts.Global.JSON {
		return r.emitJSON(res)
	}
	if r.opts.Global.Quiet {
		return nil
	}
	w := r.opts.Out
	fmt.Fprintf(w, "config: %s (source: %s)\n", res.ConfigPath, res.ConfigSource)
	if res.BackupID != "" {
		fmt.Fprintf(w, "reverted backup: %s\n", res.BackupID)
	}
	if res.NewBackupID != "" {
		fmt.Fprintf(w, "backup: %s\n", res.NewBackupID)
	}
	for _, f := range res.Files {
		fmt.Fprintf(w, "file: %s\n", f)
	}
	if res.Diff != "" {
		fmt.Fprint(w, res.Diff)
		if !strings.HasSuffix(res.Diff, "\n") {
			fmt.Fprintln(w)
		}
	}
	if res.DryRun {
		fmt.Fprintln(w, "dry run: no changes written")
	}
	return nil
}

// revertDryDiff renders current-on-disk vs backup-preimage per manifest entry.
func (r *runner) revertDryDiff(info *configedit.BackupInfo) string {
	if info == nil {
		return ""
	}
	var b strings.Builder
	entries := append([]configedit.JournalEntry(nil), info.Entries...)
	sort.Slice(entries, func(i, j int) bool {
		ai, aj := entries[i].LogicalPath, entries[j].LogicalPath
		if ai == "" {
			ai = entries[i].ResolvedPath
		}
		if aj == "" {
			aj = entries[j].ResolvedPath
		}
		return ai < aj
	})
	for _, e := range entries {
		display := e.LogicalPath
		if display == "" {
			display = e.ResolvedPath
		}
		var pre []byte
		if e.Existed && e.BackupFile != "" {
			bp := e.BackupFile
			if !filepath.IsAbs(bp) {
				bp = filepath.Join(info.Path, bp)
			}
			if data, err := os.ReadFile(bp); err == nil {
				pre = data
			}
		}
		var cur []byte
		if e.ResolvedPath != "" {
			if data, err := os.ReadFile(e.ResolvedPath); err == nil {
				cur = data
			} else if !errors.Is(err, fs.ErrNotExist) {
				_ = err
			}
		}
		if string(cur) == string(pre) {
			continue
		}
		b.WriteString(unifiedDiff(display, cur, pre))
	}
	return b.String()
}
