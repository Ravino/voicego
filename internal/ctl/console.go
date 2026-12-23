package ctl

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"time"

	"voicego/internal/config"
	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/ssipclient"
)

// consoleState holds the draft-editing REPL state (report §4.6).
type consoleState struct {
	r      *runner
	ctx    context.Context
	t      target
	svc    *configedit.Service
	v      *view
	draft  *configedit.Draft
	lines  <-chan lineResult
	intCh  chan os.Signal
	intCnt int
}

type lineResult struct {
	line string
	err  error
}

// cmdConsole runs the interactive console. It requires a TTY on both stdin and
// stdout; non-TTY invocations fail with exit 2 instead of hanging.
func (r *runner) cmdConsole(ctx context.Context, args []string) error {
	p, err := r.parseVerb(args, ctlConsoleSpec, nil, false)
	if err != nil {
		return err
	}
	if r.helpRequested(p, "usage: voicego ctl [console]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: voicego ctl console")
	}
	if !r.opts.StdinTTY || !r.opts.StdoutTTY {
		return usagef("ctl console requires an interactive terminal (stdin and stdout must be TTYs); use the non-interactive ctl commands instead")
	}
	t, err := r.resolveTarget()
	if err != nil {
		return err
	}
	svc, err := r.newService(t)
	if err != nil {
		return err
	}
	draft := configedit.NewDraft(svc)
	v := &view{r: r, t: t, svc: svc, draft: draft}

	lines := make(chan lineResult, 4)
	done := make(chan struct{})
	defer close(done)
	go func() {
		sc := bufio.NewScanner(r.opts.In)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			select {
			case lines <- lineResult{line: sc.Text()}:
			case <-done:
				return
			}
		}
		if err := sc.Err(); err != nil {
			select {
			case lines <- lineResult{err: err}:
			case <-done:
				return
			}
			return
		}
		close(lines)
	}()

	intCh := make(chan os.Signal, 4)
	signal.Notify(intCh, os.Interrupt)
	defer signal.Stop(intCh)

	c := &consoleState{r: r, ctx: ctx, t: t, svc: svc, v: v, draft: draft, lines: lines, intCh: intCh}
	return c.run()
}

func (c *consoleState) promptWriter() io.Writer {
	if c.r.opts.Global.JSON {
		// Keep stdout valid JSON when prompts are interleaved with command output.
		return c.r.opts.Err
	}
	return c.r.opts.Out
}

func (c *consoleState) run() error {
	out := c.r.opts.Out
	if !c.r.opts.Global.JSON {
		fmt.Fprintln(out, "voicego ctl console (type 'help' for commands, 'quit' to exit)")
	}
	for {
		if !c.r.opts.Global.Quiet {
			fmt.Fprint(c.promptWriter(), "voicego> ")
		}
		line, ok, forceExit, lerr := c.readLine()
		if lerr != nil {
			fmt.Fprintln(c.r.opts.Err, c.r.style.err("error: "+lerr.Error()))
			return nil
		}
		if forceExit {
			if c.draft.HasChanges() {
				fmt.Fprintln(out, "unsaved draft discarded")
			}
			return nil
		}
		if !ok {
			// EOF: discard any unsaved draft and exit cleanly.
			if c.draft.HasChanges() {
				fmt.Fprintln(out, "unsaved draft discarded")
			}
			return nil
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		words, err := splitEditorCommand(line)
		if err != nil {
			c.printErr(err)
			continue
		}
		if len(words) == 0 {
			continue
		}
		quit, err := c.exec(words)
		if err != nil {
			c.printErr(err)
			continue
		}
		if quit {
			return nil
		}
	}
}

func (c *consoleState) printErr(err error) {
	if err == nil {
		return
	}
	var se *silentExit
	if asSilent(err, &se) {
		return
	}
	c.r.reportError(err)
}

func asSilent(err error, target **silentExit) bool {
	for err != nil {
		if se, ok := err.(*silentExit); ok {
			*target = se
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// readLine reads one line from the console input. It handles Ctrl-C: the first
// interrupt prints a hint and keeps reading; the second consecutive interrupt
// requests exit (forceExit=true). EOF returns ok=false.
func (c *consoleState) readLine() (line string, ok, forceExit bool, err error) {
	for {
		select {
		case lr, open := <-c.lines:
			if !open {
				return "", false, false, nil
			}
			if lr.err != nil {
				return "", false, false, lr.err
			}
			c.intCnt = 0
			return lr.line, true, false, nil
		case <-c.intCh:
			c.intCnt++
			if c.intCnt >= 2 {
				return "", false, true, nil
			}
			fmt.Fprintln(c.r.opts.Out)
			fmt.Fprintln(c.r.opts.Err, c.r.style.warn("interrupt: press Ctrl-C again or type 'quit' to exit"))
			if !c.r.opts.Global.Quiet {
				fmt.Fprint(c.promptWriter(), "voicego> ")
			}
			continue
		case <-c.ctx.Done():
			return "", false, false, c.ctx.Err()
		}
	}
}

// ask reads one answer line and returns true for y/yes. On EOF it returns
// false. It never uses the raw opts.In directly, avoiding scanner races.
func (c *consoleState) ask(prompt string) bool {
	fmt.Fprint(c.promptWriter(), prompt+" [y/N] ")
	line, ok, _, _ := c.readLine()
	if !ok {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

// exec dispatches one console command. quit=true requests console exit.
func (c *consoleState) exec(words []string) (bool, error) {
	cmd, args := words[0], words[1:]
	switch cmd {
	case "help", "?":
		c.writeHelp()
		return false, nil
	case "quit", "exit":
		if c.draft.HasChanges() {
			if !c.ask("Discard unsaved draft changes?") {
				return false, nil
			}
		}
		return true, nil
	case "show":
		return false, c.consoleShow(args)
	case "get":
		return false, c.consoleGet(args)
	case "set":
		return false, c.consoleSet(args)
	case "unset":
		return false, c.consoleUnset(args)
	case "diff":
		return false, c.consoleDiff(args)
	case "validate":
		return false, c.consoleValidate(args)
	case "save":
		return false, c.consoleSave(args)
	case "discard":
		c.draft.Discard()
		if !c.r.opts.Global.Quiet {
			fmt.Fprintln(c.r.opts.Out, "draft discarded")
		}
		return false, nil
	case "edit":
		return false, c.consoleEdit(args)
	case "engine":
		return false, c.consoleEngine(args)
	case "endpoint":
		return false, c.consoleEndpoint(args)
	case "voices":
		return false, c.consoleVoices(args)
	case "live":
		return false, c.consoleShow(append([]string{"live"}, args...))
	case "status":
		return false, c.consoleStatus(args)
	case "reload":
		return false, c.consoleReload(args)
	case "backups":
		return false, c.consoleBackups(args)
	case "revert":
		return false, c.consoleRevert(args)
	default:
		return false, usagef("unknown console command %q (type 'help')", cmd)
	}
}

func (c *consoleState) writeHelp() {
	fmt.Fprint(c.r.opts.Out, `Console commands:
  show [section|all|--live] [--json]
  get <selector> [--json]
  set <selector> <value> [--deep] [--dry-run]
  unset <selector> [--deep] [--dry-run]
  diff
  validate [--deep]
  save [--deep] [--reload [--wait D]]
  discard
  edit <selector>
  engine list|add|enable|disable|remove ...
  endpoint list|show|set|add|remove ...
  voices [engine]
  live
  status [--require-live]
  reload [--wait D] [--no-wait]
  backups
  revert [<id>] [--force] [--dry-run]
  help | quit
`)
}

func (c *consoleState) loaded() (*view, *config.Loaded, error) {
	loaded, err := c.r.requireLoaded(c.ctx, c.v)
	if err != nil {
		return nil, nil, err
	}
	return c.v, loaded, nil
}

// ---------------------------------------------------------------- reads

func (c *consoleState) consoleShow(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{"live": false, "section": true}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: show [section|all|--live] [--json]") {
		return nil
	}
	if len(p.positionals) > 1 {
		return usagef("usage: show [section|all|--live] [--json]")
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
		section = "live"
	}
	switch section {
	case "", "all", "server", "ssip", "mtls", "transports", "defaults", "engines",
		"endpoints", "include", "runtime", "live", "voices", "status":
	default:
		return usagef("unknown show section %q", section)
	}
	v, loaded, err := c.loaded()
	if err != nil {
		return err
	}
	st := c.r.runtimeState(c.t)
	env := newValueEnv(v, loaded, st)
	switch section {
	case "live", "voices":
		snap, err := v.liveSnapshotStrict(c.ctx, loaded, st, ssipclient.Options{})
		if err != nil {
			return err
		}
		env.live = snap
	case "", "all", "status":
		snap, reason := v.liveSnapshot(c.ctx, loaded, st, ssipclient.Options{})
		env.live = snap
		env.liveReasonString = reason
	}
	vals, err := env.showSection(c.ctx, section)
	if err != nil {
		return err
	}
	if vals == nil {
		vals = []FieldValue{}
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(vals)
	}
	for _, fv := range vals {
		c.r.writeFieldValue(fv, true)
	}
	return nil
}

func (c *consoleState) consoleGet(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: get <selector> [--json]") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: get <selector> [--json]")
	}
	raw := p.positionals[0]
	first, err := selectorFirstSegment(raw)
	if err != nil {
		return err
	}
	v, loaded, err := c.loaded()
	if err != nil {
		return err
	}
	st := c.r.runtimeState(c.t)
	env := newValueEnv(v, loaded, st)
	switch first {
	case "live", "voices":
		snap, err := v.liveSnapshotStrict(c.ctx, loaded, st, ssipclient.Options{})
		if err != nil {
			return err
		}
		env.live = snap
	case "status":
		snap, reason := v.liveSnapshot(c.ctx, loaded, st, ssipclient.Options{})
		env.live = snap
		env.liveReasonString = reason
	}
	fv, err := env.fieldValue(c.ctx, raw)
	if err != nil {
		return err
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(fv)
	}
	fmt.Fprintln(c.r.opts.Out, formatValue(fv.Value, false))
	return nil
}

// ---------------------------------------------------------------- draft edits

// DraftChange is the console JSON output of a staged edit.
type DraftChange struct {
	ConfigPath      string   `json:"config_path"`
	ConfigSource    string   `json:"config_source,omitempty"`
	Command         string   `json:"command"`
	Summary         []string `json:"summary,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
	RestartRequired bool     `json:"restart_required,omitempty"`
	Files           []string `json:"files"`
	Diff            string   `json:"diff,omitempty"`
	Staged          bool     `json:"staged"`
}

func (c *consoleState) stageEdits(command string, edits []configedit.Edit) error {
	cs, err := c.draft.StageEdits(c.ctx, edits)
	if err != nil {
		return err
	}
	return c.writeDraftChange(command, cs)
}

// stageEditsSelector stages edits for a selector-addressed command. When the
// edit cancels a staged draft change and the file returns to its on-disk
// contents, configedit's planner yields no file changes; drop the now-clean
// draft candidate for that selector's file so the draft reflects disk again.
func (c *consoleState) stageEditsSelector(command, selector string, edits []configedit.Edit) error {
	cs, err := c.draft.StageEdits(c.ctx, edits)
	if err != nil {
		return err
	}
	if (cs == nil || len(cs.Files) == 0) && selector != "" {
		if _, loaded, lerr := c.loaded(); lerr == nil {
			if path, perr := editPathForSelector(c.v, loaded, selector); perr == nil {
				c.draft.Reset(path)
			}
		}
	}
	return c.writeDraftChange(command, cs)
}

func (c *consoleState) writeDraftChange(command string, cs *configedit.ChangeSet) error {
	dc := &DraftChange{
		ConfigPath:   c.t.Path,
		ConfigSource: c.t.Source,
		Command:      command,
		Files:        []string{},
		Staged:       true,
	}
	if cs != nil {
		dc.Summary = append(dc.Summary, cs.Summary...)
		dc.Warnings = append(dc.Warnings, cs.Warnings...)
		dc.RestartRequired = cs.RestartRequired
		dc.Files = changeSetFiles(cs)
		dc.Diff = changeSetDiff(cs)
	}
	if len(dc.Files) == 0 {
		dc.Staged = false
		if c.r.opts.Global.JSON {
			return c.r.emitJSON(dc)
		}
		if !c.r.opts.Global.Quiet {
			fmt.Fprintln(c.r.opts.Out, "no changes")
		}
		return nil
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(dc)
	}
	for _, warn := range dc.Warnings {
		fmt.Fprintln(c.r.opts.Err, c.r.style.warn("warning: "+warn))
	}
	if !c.r.opts.Global.Quiet {
		w := c.r.opts.Out
		for _, s := range dc.Summary {
			fmt.Fprintln(w, s)
		}
		for _, f := range dc.Files {
			fmt.Fprintf(w, "file: %s\n", f)
		}
		if dc.Diff != "" {
			fmt.Fprint(w, dc.Diff)
			if !strings.HasSuffix(dc.Diff, "\n") {
				fmt.Fprintln(w)
			}
		}
		if dc.RestartRequired {
			fmt.Fprintln(w, "restart required: this change includes restart-class keys or files")
		}
		fmt.Fprintln(w, "staged in draft; run 'save' to write or 'discard' to drop")
	}
	return nil
}

func (c *consoleState) consoleSet(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{
		"deep":          false,
		"dry-run":       false,
		"create":        false,
		"allow-new-key": false,
	}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: set <selector> <value> [--deep] [--dry-run]") {
		return nil
	}
	if len(p.positionals) != 2 {
		return usagef("usage: set <selector> <value> [--deep] [--dry-run]")
	}
	selector, value := p.positionals[0], p.positionals[1]
	if p.bool("dry-run") {
		cs, err := c.draft.Plan(c.ctx, []configedit.Edit{{
			Selector: selector, Op: configedit.OpSet, Value: value,
			Create: p.bool("create"), AllowNewKey: p.bool("allow-new-key"),
		}})
		if err != nil {
			return err
		}
		if cs == nil || len(cs.Files) == 0 {
			if !c.r.opts.Global.Quiet {
				fmt.Fprintln(c.r.opts.Out, "no changes")
			}
			return nil
		}
		d := changeSetDiff(cs)
		if !c.r.opts.Global.Quiet {
			for _, s := range cs.Summary {
				fmt.Fprintln(c.r.opts.Out, s)
			}
			fmt.Fprint(c.r.opts.Out, d)
			fmt.Fprintln(c.r.opts.Out, "dry run: nothing staged")
		}
		return nil
	}
	return c.stageEditsSelector("set "+selector, selector, []configedit.Edit{{
		Selector: selector, Op: configedit.OpSet, Value: value,
		Create: p.bool("create"), AllowNewKey: p.bool("allow-new-key"),
	}})
}

func (c *consoleState) consoleUnset(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{"deep": false, "dry-run": false}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: unset <selector> [--deep] [--dry-run]") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: unset <selector> [--deep] [--dry-run]")
	}
	selector := p.positionals[0]
	if p.bool("dry-run") {
		cs, err := c.draft.Plan(c.ctx, []configedit.Edit{{Selector: selector, Op: configedit.OpUnset}})
		if err != nil {
			return err
		}
		if cs == nil || len(cs.Files) == 0 {
			if !c.r.opts.Global.Quiet {
				fmt.Fprintln(c.r.opts.Out, "no changes")
			}
			return nil
		}
		if !c.r.opts.Global.Quiet {
			for _, s := range cs.Summary {
				fmt.Fprintln(c.r.opts.Out, s)
			}
			fmt.Fprint(c.r.opts.Out, changeSetDiff(cs))
			fmt.Fprintln(c.r.opts.Out, "dry run: nothing staged")
		}
		return nil
	}
	return c.stageEditsSelector("unset "+selector, selector, []configedit.Edit{{Selector: selector, Op: configedit.OpUnset}})
}

func (c *consoleState) consoleDiff(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: diff") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: diff")
	}
	diff, err := c.draft.Diff(c.ctx)
	if err != nil {
		return err
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(map[string]any{
			"config_path":   c.t.Path,
			"config_source": c.t.Source,
			"has_changes":   c.draft.HasChanges(),
			"diff":          diff,
		})
	}
	if diff == "" {
		if !c.r.opts.Global.Quiet {
			fmt.Fprintln(c.r.opts.Out, "no changes")
		}
		return nil
	}
	fmt.Fprint(c.r.opts.Out, diff)
	if !strings.HasSuffix(diff, "\n") {
		fmt.Fprintln(c.r.opts.Out)
	}
	return nil
}

func (c *consoleState) consoleValidate(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{"deep": false}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: validate [--deep]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: validate [--deep]")
	}
	diags := c.draft.Validate(c.ctx, configedit.ValidateOptions{Deep: p.bool("deep")})
	valid := !hasErrorSeverity(diags)
	if diags == nil {
		diags = []configedit.Diagnostic{}
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(ValidateReport{
			Valid:        valid,
			ConfigPath:   c.t.Path,
			ConfigSource: c.t.Source,
			Summary:      summarizeDiagnostics(diags, valid),
			Diagnostics:  diags,
		})
	}
	if !c.r.opts.Global.Quiet {
		fmt.Fprintf(c.r.opts.Out, "config: %s (source: %s)\n", c.t.Path, c.t.Source)
		fmt.Fprintf(c.r.opts.Out, "validation: %s\n", summarizeDiagnostics(diags, valid))
	}
	for _, d := range diags {
		writeDiagnostic(c.r, d)
	}
	if !valid {
		return &silentExit{Code: configedit.ExitValidation}
	}
	return nil
}

// ConsoleSaveResult is the JSON output of console save.
type ConsoleSaveResult struct {
	ConfigPath      string              `json:"config_path"`
	ConfigSource    string              `json:"config_source,omitempty"`
	BackupID        string              `json:"backup_id,omitempty"`
	Summary         []string            `json:"summary,omitempty"`
	Files           []string            `json:"files"`
	Diff            string              `json:"diff,omitempty"`
	RestartRequired bool                `json:"restart_required,omitempty"`
	Reload          *ctlrt.ReloadResult `json:"reload,omitempty"`
	Message         string              `json:"message,omitempty"`
}

func (c *consoleState) consoleSave(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{
		"deep":   false,
		"reload": false,
		"wait":   true,
	}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: save [--deep] [--reload [--wait D]]") {
		return nil
	}
	if len(p.positionals) != 0 {
		return usagef("usage: save [--deep] [--reload [--wait D]]")
	}
	reload := p.bool("reload")
	wait := ctlrt.DefaultWait
	if p.has("wait") {
		if !reload {
			return usagef("--wait requires --reload")
		}
		d, derr := parseWaitFlag(p.str("wait"))
		if derr != nil {
			return derr
		}
		wait = d
	}
	if !c.draft.HasChanges() {
		if c.r.opts.Global.JSON {
			return c.r.emitJSON(ConsoleSaveResult{
				ConfigPath: c.t.Path, ConfigSource: c.t.Source,
				Files: []string{}, Message: "no changes to save",
			})
		}
		if !c.r.opts.Global.Quiet {
			fmt.Fprintln(c.r.opts.Out, "no changes to save")
		}
		return nil
	}
	// Capture pre-save draft summary/diff because a successful Save clears it.
	diff, _ := c.draft.Diff(c.ctx)
	changed, _ := c.draft.ChangedPaths()
	sort.Strings(changed)
	opts := configedit.ApplyOptions{
		Deep:     p.bool("deep"),
		ActorUID: c.r.opts.EUID,
		Command:  "draft save",
	}
	backupID, serr := c.draft.Save(c.ctx, opts)
	if serr != nil {
		return serr
	}
	res := &ConsoleSaveResult{
		ConfigPath:   c.t.Path,
		ConfigSource: c.t.Source,
		BackupID:     backupID,
		Files:        changed,
		Diff:         diff,
		Message:      "draft saved",
	}
	if res.Files == nil {
		res.Files = []string{}
	}
	if reload {
		rr, rerr := c.r.doReload(c.ctx, c.t, wait, false)
		if rerr != nil {
			if c.r.opts.Global.JSON {
				// Include saved state and error message; still surface the error.
				res.Message = "draft saved, reload failed: " + rerr.Error()
				if werr := c.r.emitJSON(res); werr != nil {
					return werr
				}
				return &silentExit{Code: exitCodeOf(rerr)}
			}
			// Print saved summary before the error.
			c.writeConsoleSavePlain(res)
			return rerr
		}
		res.Reload = rr
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(res)
	}
	c.writeConsoleSavePlain(res)
	return nil
}

func (c *consoleState) writeConsoleSavePlain(res *ConsoleSaveResult) {
	if c.r.opts.Global.Quiet {
		return
	}
	w := c.r.opts.Out
	if res.Message != "" {
		fmt.Fprintln(w, res.Message)
	}
	fmt.Fprintf(w, "config: %s (source: %s)\n", res.ConfigPath, res.ConfigSource)
	if res.BackupID != "" {
		fmt.Fprintf(w, "backup: %s\n", res.BackupID)
	}
	for _, f := range res.Files {
		fmt.Fprintf(w, "file: %s\n", f)
	}
	if res.Reload != nil {
		c.r.printReloadPlain(res.Reload)
	}
}

func (c *consoleState) consoleEdit(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{}, nil, false)
	if err != nil {
		return err
	}
	if c.r.helpRequested(p, "usage: edit <selector>") {
		return nil
	}
	if len(p.positionals) != 1 {
		return usagef("usage: edit <selector>")
	}
	selector := p.positionals[0]
	v, loaded, err := c.loaded()
	if err != nil {
		return err
	}
	filePath, err := editPathForSelector(v, loaded, selector)
	if err != nil {
		return err
	}
	data, _, exists, err := v.readFile(filePath)
	if err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: fmt.Sprintf("read %s", filePath), Err: err}
	}
	if !exists {
		return validationf("file %s for selector %q does not exist", filePath, selector)
	}
	editor, err := c.r.editorCommand()
	if err != nil {
		return err
	}
	tmpDir := c.t.Paths.TmpDir()
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "create temp dir", Err: err}
	}
	tmp, err := os.CreateTemp(tmpDir, "voicego-ctl-edit-*.toml")
	if err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "create temp file", Err: err}
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "write temp file", Err: err}
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: "close temp file", Err: err}
	}
	if err := c.r.runEditor(c.ctx, editor, tmpPath); err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: fmt.Sprintf("editor failed; edited copy kept at %s", tmpPath), Err: err}
	}
	newData, rerr := os.ReadFile(tmpPath)
	if rerr != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "edit", Msg: fmt.Sprintf("read edited copy at %s", tmpPath), Err: rerr}
	}
	if string(newData) == string(data) {
		os.Remove(tmpPath)
		if !c.r.opts.Global.Quiet {
			fmt.Fprintln(c.r.opts.Out, "no changes")
		}
		return nil
	}
	diags := c.draft.ValidateCandidate(c.ctx, filePath, newData, configedit.ValidateOptions{})
	if hasErrorSeverity(diags) {
		for _, d := range diags {
			writeDiagnostic(c.r, d)
		}
		if c.ask(fmt.Sprintf("Keep edited copy at %s?", tmpPath)) {
			fmt.Fprintf(c.r.opts.Out, "kept %s\n", tmpPath)
		} else {
			os.Remove(tmpPath)
		}
		return &silentExit{Code: configedit.ExitValidation}
	}
	if err := c.draft.Set(filePath, newData); err != nil {
		return err
	}
	os.Remove(tmpPath)
	diff, _ := c.draft.DiffFor(filePath)
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(DraftChange{
			ConfigPath: c.t.Path, ConfigSource: c.t.Source,
			Command: "edit " + selector, Files: []string{filePath}, Diff: diff, Staged: true,
		})
	}
	if !c.r.opts.Global.Quiet {
		w := c.r.opts.Out
		fmt.Fprintf(w, "file: %s\n", filePath)
		if diff != "" {
			fmt.Fprint(w, diff)
			if !strings.HasSuffix(diff, "\n") {
				fmt.Fprintln(w)
			}
		}
		fmt.Fprintln(w, "staged in draft; run 'save' to write or 'discard' to drop")
	}
	return nil
}

// ---------------------------------------------------------------- console engine/endpoint

func (c *consoleState) consoleEngine(args []string) error {
	if len(args) == 0 {
		return usagef("usage: engine list|add|enable|disable|remove ...")
	}
	sub, rest := args[0], args[1:]
	v, loaded, err := c.loaded()
	if err != nil {
		return err
	}
	switch sub {
	case "list":
		p, perr := c.r.parseVerb(rest, flagSpec{}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 0 {
			return usagef("usage: engine list")
		}
		infos := v.engineInfos(loaded)
		if infos == nil {
			infos = []configedit.EngineInfo{}
		}
		if c.r.opts.Global.JSON {
			return c.r.emitJSON(EngineListReport{ConfigPath: c.t.Path, ConfigSource: c.t.Source, Engines: infos})
		}
		if c.r.opts.Global.Quiet {
			return nil
		}
		if len(infos) == 0 {
			fmt.Fprintln(c.r.opts.Out, "engines: none")
		}
		for _, en := range infos {
			st := "disabled"
			if en.Enabled {
				st = "enabled"
			}
			fmt.Fprintf(c.r.opts.Out, "engine %s: %s, source=%s, load=%s, validate=%s", en.Name, st, en.Source, en.Load, en.Validate)
			if en.Config != "" {
				fmt.Fprintf(c.r.opts.Out, ", config=%s", en.Config)
			}
			fmt.Fprintln(c.r.opts.Out)
		}
		return nil
	case "add":
		p, perr := c.r.parseVerb(rest, flagSpec{
			"load": true, "validate": true, "config": true,
			"output-module": true, "enabled": false,
		}, map[string]string{"output_module": "output-module"}, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 1 {
			return usagef("usage: engine add <name> [--load eager|lazy] [--validate strict|warn] [--config PATH] [--output-module MOD] [--enabled]")
		}
		name := p.positionals[0]
		spec := &configedit.EngineSpec{
			Name: name, Load: p.str("load"), Validate: p.str("validate"),
			Config: p.str("config"), OutputModule: p.str("output-module"),
		}
		if p.has("enabled") {
			b := p.bool("enabled")
			spec.Enabled = &b
		}
		return c.stageEdits("engine add "+name, []configedit.Edit{{Op: configedit.OpAddEngine, Engine: spec}})
	case "enable", "disable":
		p, perr := c.r.parseVerb(rest, flagSpec{}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 1 {
			return usagef("usage: engine %s <name>", sub)
		}
		name := p.positionals[0]
		en, ok := findEngineSpec(loaded, name)
		if !ok {
			return validationf("unknown engine %q", name)
		}
		if en.DropIn {
			return conflictf("engine %q is defined only in drop-in %s; root stanza required", name, en.SourcePath)
		}
		op := configedit.OpEnableEngine
		if sub == "disable" {
			op = configedit.OpDisableEngine
		}
		return c.stageEdits("engine "+sub+" "+name, []configedit.Edit{{Op: op, Engine: &configedit.EngineSpec{Name: name}}})
	case "remove":
		p, perr := c.r.parseVerb(rest, flagSpec{"yes": false}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 1 {
			return usagef("usage: engine remove <name>")
		}
		name := p.positionals[0]
		en, ok := findEngineSpec(loaded, name)
		if !ok {
			return validationf("unknown engine %q", name)
		}
		if en.DropIn {
			return conflictf("engine %q is defined only in drop-in %s; root stanza required", name, en.SourcePath)
		}
		if !p.bool("yes") && !c.ask(fmt.Sprintf("Remove engine %q from the root config (staged)?", name)) {
			fmt.Fprintln(c.r.opts.Out, "aborted")
			return &silentExit{Code: configedit.ExitOperational}
		}
		return c.stageEdits("engine remove "+name, []configedit.Edit{{
			Op: configedit.OpRemoveEngine, Engine: &configedit.EngineSpec{Name: name},
		}})
	default:
		return usagef("unknown engine subcommand %q", sub)
	}
}

func (c *consoleState) consoleEndpoint(args []string) error {
	if len(args) == 0 {
		return usagef("usage: endpoint list|show|set|add|remove ...")
	}
	sub, rest := args[0], args[1:]
	v, loaded, err := c.loaded()
	if err != nil {
		return err
	}
	switch sub {
	case "list":
		p, perr := c.r.parseVerb(rest, flagSpec{}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 0 {
			return usagef("usage: endpoint list")
		}
		infos := v.endpointInfos(loaded)
		if infos == nil {
			infos = []configedit.EndpointInfo{}
		}
		if c.r.opts.Global.JSON {
			return c.r.emitJSON(EndpointListReport{ConfigPath: c.t.Path, ConfigSource: c.t.Source, Endpoints: infos})
		}
		if c.r.opts.Global.Quiet {
			return nil
		}
		if len(infos) == 0 {
			fmt.Fprintln(c.r.opts.Out, "endpoints: none")
		}
		for _, ep := range infos {
			extra := ""
			if ep.DefaultOutputModule {
				extra += ", default"
			}
			fmt.Fprintf(c.r.opts.Out, "endpoint %s: kind=%s, file=%s%s\n", ep.ID, ep.Kind, ep.Path, extra)
		}
		return nil
	case "show":
		p, perr := c.r.parseVerb(rest, flagSpec{}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 1 {
			return usagef("usage: endpoint show <id>")
		}
		ep, eerr := c.r.findEndpointInfo(v, loaded, p.positionals[0])
		if eerr != nil {
			return eerr
		}
		rep := EndpointShowReport{
			ConfigPath: c.t.Path, ConfigSource: c.t.Source, Endpoint: ep,
			RestartRequired: true, Note: "endpoint changes are restart-required",
		}
		if c.r.opts.Global.JSON {
			return c.r.emitJSON(rep)
		}
		if c.r.opts.Global.Quiet {
			return nil
		}
		w := c.r.opts.Out
		fmt.Fprintf(w, "endpoint: %s\nkind: %s\nfile: %s (resolved: %s, exists: %t)\ndefault: %t\n",
			ep.ID, ep.Kind, ep.Path, ep.ResolvedPath, ep.Exists, ep.DefaultOutputModule)
		keys := make([]string, 0, len(ep.Keys))
		for k := range ep.Keys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			c.r.writeFieldValue(FieldValue{
				Selector: fmt.Sprintf("endpoint.%s.%s", ep.ID, k), Value: ep.Keys[k],
				Source: "file", Path: ep.ResolvedPath,
			}, true)
		}
		return nil
	case "set":
		p, perr := c.r.parseVerb(rest, flagSpec{
			"deep": false, "dry-run": false, "create": false, "allow-new-key": false,
		}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 2 {
			return usagef("usage: endpoint set <selector> <value>")
		}
		selector, value := p.positionals[0], p.positionals[1]
		if !strings.HasPrefix(selector, "endpoint.") {
			selector = "endpoint." + selector
		}
		if p.bool("dry-run") {
			cs, e := c.draft.Plan(c.ctx, []configedit.Edit{{
				Selector: selector, Op: configedit.OpSet, Value: value,
				Create: p.bool("create"), AllowNewKey: p.bool("allow-new-key"),
			}})
			if e != nil {
				return e
			}
			if cs != nil && len(cs.Files) > 0 && !c.r.opts.Global.Quiet {
				for _, s := range cs.Summary {
					fmt.Fprintln(c.r.opts.Out, s)
				}
				fmt.Fprint(c.r.opts.Out, changeSetDiff(cs))
				fmt.Fprintln(c.r.opts.Out, "dry run: nothing staged")
			} else if !c.r.opts.Global.Quiet {
				fmt.Fprintln(c.r.opts.Out, "no changes")
			}
			return nil
		}
		return c.stageEditsSelector("endpoint set "+selector, selector, []configedit.Edit{{
			Selector: selector, Op: configedit.OpSet, Value: value,
			Create: p.bool("create"), AllowNewKey: p.bool("allow-new-key"),
		}})
	case "add":
		p, perr := c.r.parseVerb(rest, flagSpec{
			"kind": true, "path": true, "force": false,
		}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 1 || strings.TrimSpace(p.str("kind")) == "" || strings.TrimSpace(p.str("path")) == "" {
			return usagef("usage: endpoint add <id> --kind K --path F [--force]")
		}
		id := p.positionals[0]
		return c.stageEdits("endpoint add "+id, []configedit.Edit{{
			Op:       configedit.OpAddEndpoint,
			Endpoint: &configedit.EndpointSpec{ID: id, Kind: strings.TrimSpace(p.str("kind"))},
			Path:     strings.TrimSpace(p.str("path")),
			Force:    p.bool("force"),
		}})
	case "remove":
		p, perr := c.r.parseVerb(rest, flagSpec{
			"delete-file": false, "force-default": true,
		}, nil, false)
		if perr != nil {
			return perr
		}
		if len(p.positionals) != 1 {
			return usagef("usage: endpoint remove <id> [--delete-file] [--force-default NEW]")
		}
		id := p.positionals[0]
		return c.stageEdits("endpoint remove "+id, []configedit.Edit{{
			Op:           configedit.OpRemoveEndpoint,
			Endpoint:     &configedit.EndpointSpec{ID: id},
			DeleteFile:   p.bool("delete-file"),
			ForceDefault: p.str("force-default"),
		}})
	default:
		return usagef("unknown endpoint subcommand %q", sub)
	}
}

// ---------------------------------------------------------------- console runtime

func (c *consoleState) consoleVoices(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{}, nil, false)
	if err != nil {
		return err
	}
	if len(p.positionals) > 1 {
		return usagef("usage: voices [engine]")
	}
	engine := ""
	if len(p.positionals) == 1 {
		engine = p.positionals[0]
	}
	v, loaded, err := c.loaded()
	if err != nil {
		return err
	}
	st := c.r.runtimeState(c.t)
	socket, reason := v.liveSocket(loaded, st)
	if socket == "" {
		return runtimef("%s", reason)
	}
	snap, err := ssipclient.New(socket).Voices(c.ctx, engine)
	if err != nil {
		return err
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(snap)
	}
	if c.r.opts.Global.Quiet {
		return nil
	}
	w := c.r.opts.Out
	fmt.Fprintf(w, "source: live (%s)\n", socket)
	for _, l := range snap.Languages {
		fmt.Fprintf(w, "language %s: %s\n", l.Code, l.Name)
	}
	for _, vo := range snap.Voices {
		fmt.Fprintf(w, "voice %s: gender=%s\n", vo.Name, vo.Gender)
	}
	for _, sv := range snap.SynthesisVoices {
		fmt.Fprintf(w, "synthesis voice %s: language=%s variant=%s\n", sv.Name, sv.Language, sv.Variant)
	}
	return nil
}

func (c *consoleState) consoleStatus(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{"require-live": false}, nil, false)
	if err != nil {
		return err
	}
	if len(p.positionals) != 0 {
		return usagef("usage: status [--require-live]")
	}
	v, loaded, _ := c.loaded()
	// A draft may legitimately be invalid; requireLive check later. If load
	// fails, buildStatusReport recomputes diagnostics from the draft overlay.
	st := c.r.runtimeState(c.t)
	var snap *ssipclient.Snapshot
	var reason string
	if loaded != nil {
		snap, reason = v.liveSnapshot(c.ctx, loaded, st, ssipclient.Options{})
	}
	rep, err := v.buildStatusReport(c.ctx, loaded, st, snap, reason)
	if err != nil {
		return err
	}
	if c.r.opts.Global.JSON {
		if err := c.r.emitJSON(rep); err != nil {
			return err
		}
	} else if !c.r.opts.Global.Quiet {
		c.r.writeStatusPlain(rep)
	}
	if p.bool("require-live") && !rep.Live.Available {
		return runtimef("live SSIP required (--require-live) but unavailable: %s", rep.Live.Reason)
	}
	if !rep.Files.Valid {
		return &silentExit{Code: configedit.ExitValidation}
	}
	return nil
}

func (c *consoleState) consoleReload(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{"wait": true, "no-wait": false}, nil, false)
	if err != nil {
		return err
	}
	if len(p.positionals) != 0 {
		return usagef("usage: reload [--wait D] [--no-wait]")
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
	if c.draft.HasChanges() && !c.r.opts.Global.Quiet && !c.r.opts.Global.JSON {
		fmt.Fprintln(c.r.opts.Out, "note: unsaved draft changes are not included in reload")
	}
	res, rerr := c.r.doReload(c.ctx, c.t, wait, p.bool("no-wait"))
	if rerr != nil {
		return rerr
	}
	if c.r.opts.Global.JSON {
		if err := c.r.emitJSON(res); err != nil {
			return err
		}
	} else if !c.r.opts.Global.Quiet {
		c.r.printReloadPlain(res)
	}
	if code := res.ExitCode(); code != configedit.ExitOK {
		return &silentExit{Code: code}
	}
	return nil
}

func (c *consoleState) consoleBackups(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{}, nil, false)
	if err != nil {
		return err
	}
	if len(p.positionals) != 0 {
		return usagef("usage: backups")
	}
	backups, err := c.svc.Backups(c.ctx)
	if err != nil {
		return err
	}
	if backups == nil {
		backups = []configedit.BackupInfo{}
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(BackupsReport{Backups: backups})
	}
	if c.r.opts.Global.Quiet {
		return nil
	}
	if len(backups) == 0 {
		fmt.Fprintln(c.r.opts.Out, "no backups")
		return nil
	}
	for _, b := range backups {
		fmt.Fprintf(c.r.opts.Out, "backup %s: %s", b.ID, b.CreatedAt.UTC().Format(time.RFC3339))
		if b.Command != "" {
			fmt.Fprintf(c.r.opts.Out, " command=%q", b.Command)
		}
		fmt.Fprintln(c.r.opts.Out)
	}
	return nil
}

func (c *consoleState) consoleRevert(args []string) error {
	p, err := c.r.parseVerb(args, flagSpec{"force": false, "dry-run": false}, nil, false)
	if err != nil {
		return err
	}
	if len(p.positionals) > 1 {
		return usagef("usage: revert [<id>] [--force] [--dry-run]")
	}
	id := ""
	if len(p.positionals) == 1 {
		id = p.positionals[0]
	}
	force := p.bool("force")
	dryRun := p.bool("dry-run")
	if !dryRun {
		prompt := "Revert config backup?"
		if force {
			prompt = "Force-revert config backup?"
		}
		if !c.ask(prompt) {
			fmt.Fprintln(c.r.opts.Out, "aborted")
			return &silentExit{Code: configedit.ExitOperational}
		}
	}
	opts := configedit.ApplyOptions{
		Force: force, DryRun: dryRun, ActorUID: c.r.opts.EUID, Command: "revert",
	}
	res := &RevertResult{
		ConfigPath: c.t.Path, ConfigSource: c.t.Source,
		BackupID: id, DryRun: dryRun, Force: force, Files: []string{},
	}
	backups, _ := c.svc.Backups(c.ctx)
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
	if id == "" && target != nil {
		res.BackupID = target.ID
	}
	if dryRun {
		if target == nil {
			if _, derr := c.svc.Revert(c.ctx, id, opts); derr != nil {
				return derr
			}
		} else {
			res.Diff = c.r.revertDryDiff(target)
			for _, e := range target.Entries {
				p := e.LogicalPath
				if p == "" {
					p = e.ResolvedPath
				}
				res.Files = append(res.Files, p)
			}
			sort.Strings(res.Files)
		}
		res.Message = "dry run: no changes written"
	} else {
		newID, rerr := c.svc.Revert(c.ctx, id, opts)
		if rerr != nil {
			return rerr
		}
		res.NewBackupID = newID
	}
	if c.r.opts.Global.JSON {
		return c.r.emitJSON(res)
	}
	if c.r.opts.Global.Quiet {
		return nil
	}
	w := c.r.opts.Out
	if res.BackupID != "" {
		fmt.Fprintf(w, "reverted backup: %s\n", res.BackupID)
	}
	if res.NewBackupID != "" {
		fmt.Fprintf(w, "backup: %s\n", res.NewBackupID)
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
