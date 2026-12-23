package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"voicego/internal/configedit"
	"voicego/internal/ctl"
	"voicego/internal/pluginmgr"
)

func init() {
	registerCommand("plugin", pluginHandler)
	registerCompletionNode("plugin", pluginCompletionNode)
}

// Plugin parser flag specs. Completion builds its plugin flag list from these
// same variables so parser and completion flags cannot drift.
var (
	pluginSearchSpec = pluginAddSpec(pluginFlagSpec{
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
	})
	pluginListSpec = pluginAddSpec(pluginFlagSpec{
		"installed": false, "available": false, "offline": false,
		"index": true, "trust-key": true, "allow-unsigned": false,
	})
	pluginInfoSpec = pluginAddSpec(pluginFlagSpec{
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
	})
	pluginInstallSpec = pluginAddSpec(pluginFlagSpec{
		"file": true, "version": true, "variant": true, "no-check": false,
		"no-reload": false, "dry-run": false, "yes": false, "force": false,
		"model": true, "all-models": false, "no-models": false,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"wait": true, "no-wait": false,
	})
	pluginUpdateSpec = pluginAddSpec(pluginFlagSpec{
		"all": false, "check": false, "version": true, "variant": true,
		"no-check": false, "no-reload": false, "dry-run": false, "yes": false,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"wait": true, "no-wait": false,
	})
	pluginRemoveSpec = pluginAddSpec(pluginFlagSpec{
		"purge": false, "force": false, "yes": false, "dry-run": false,
		"no-reload": false, "wait": true, "no-wait": false,
	})
	pluginRollbackSpec = pluginAddSpec(pluginFlagSpec{
		"no-check": false, "no-reload": false, "dry-run": false, "yes": false,
		"wait": true, "no-wait": false,
	})
)

// pluginFlagSpec maps long plugin flags to whether they take a value.
type pluginFlagSpec map[string]bool

type pluginFlags struct {
	positionals []string
	values      map[string]string
	seen        map[string]bool
	multi       map[string][]string
}

func (p *pluginFlags) bool(name string) bool {
	if p == nil {
		return false
	}
	return p.values[name] == "true"
}

func (p *pluginFlags) str(name string) string {
	if p == nil {
		return ""
	}
	return p.values[name]
}

func (p *pluginFlags) has(name string) bool {
	return p != nil && p.seen[name]
}

func (p *pluginFlags) strs(name string) []string {
	if p == nil {
		return nil
	}
	return append([]string(nil), p.multi[name]...)
}

func pluginUsagef(format string, args ...any) error {
	return &configedit.Error{Code: configedit.ExitUsage, Op: "plugin usage", Msg: fmt.Sprintf(format, args...)}
}

func pluginGlobalSpec() pluginFlagSpec {
	return pluginFlagSpec{
		"json": false, "quiet": false, "color": true, "no-color": false,
		"config": true, "help": false,
	}
}

func pluginAddSpec(extra pluginFlagSpec) pluginFlagSpec {
	out := pluginGlobalSpec()
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func parsePluginBoolFlag(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	}
	return false, fmt.Errorf("invalid boolean")
}

func parsePluginArgs(args []string, spec pluginFlagSpec) (*pluginFlags, error) {
	p := &pluginFlags{values: map[string]string{}, seen: map[string]bool{}, multi: map[string][]string{}}
	end := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if end || a == "" || a == "-" || !strings.HasPrefix(a, "-") {
			p.positionals = append(p.positionals, a)
			continue
		}
		if a == "--" {
			end = true
			continue
		}
		if a == "-h" {
			a = "--help"
		}
		if !strings.HasPrefix(a, "--") {
			return nil, pluginUsagef("unknown flag %s", a)
		}
		name := strings.TrimPrefix(a, "--")
		inline := ""
		hasInline := false
		if idx := strings.IndexByte(name, '='); idx >= 0 {
			inline = name[idx+1:]
			name = name[:idx]
			hasInline = true
		}
		takesValue, known := spec[name]
		if !known {
			return nil, pluginUsagef("unknown flag --%s", name)
		}
		if takesValue {
			val := inline
			if !hasInline {
				if i+1 >= len(args) {
					return nil, pluginUsagef("flag --%s requires a value", name)
				}
				i++
				val = args[i]
			}
			p.values[name] = val
			p.seen[name] = true
			if name == "model" {
				p.multi[name] = append(p.multi[name], val)
			}
			continue
		}
		if hasInline {
			b, err := parsePluginBoolFlag(inline)
			if err != nil {
				return nil, pluginUsagef("flag --%s does not take value %q", name, inline)
			}
			if b {
				p.values[name] = "true"
			} else {
				p.values[name] = "false"
			}
		} else {
			p.values[name] = "true"
		}
		p.seen[name] = true
	}
	return p, nil
}

// splitPluginInvocation parses leading global flags before the verb. Global
// flags are also accepted after the verb by each command parser.
func splitPluginInvocation(args []string, opts *ctl.Options) (verb string, rest []string, help bool, err error) {
	for len(args) > 0 {
		a := args[0]
		if a == "--" {
			args = args[1:]
			break
		}
		if a == "-h" || a == "--help" {
			return "", nil, true, nil
		}
		if !strings.HasPrefix(a, "--") {
			return a, args[1:], false, nil
		}
		p, perr := parsePluginArgs([]string{a}, pluginGlobalSpec())
		if perr != nil {
			// The flag may take a value in the following argument.
			name := strings.TrimPrefix(a, "--")
			base := name
			if idx := strings.IndexByte(base, '='); idx >= 0 {
				base = base[:idx]
			}
			if (base == "color" || base == "config") && len(args) > 1 && !strings.Contains(a, "=") {
				p, perr = parsePluginArgs(args[:2], pluginGlobalSpec())
				if perr == nil {
					args = args[2:]
					if aerr := applyPluginGlobals(p, opts); aerr != nil {
						return "", nil, false, aerr
					}
					continue
				}
			}
			return "", nil, false, perr
		}
		args = args[1:]
		if aerr := applyPluginGlobals(p, opts); aerr != nil {
			return "", nil, false, aerr
		}
	}
	if len(args) == 0 {
		return "", nil, false, nil
	}
	if args[0] == "-h" || args[0] == "--help" {
		return "", nil, true, nil
	}
	return args[0], args[1:], false, nil
}

func applyPluginGlobals(p *pluginFlags, opts *ctl.Options) error {
	if p.has("json") {
		opts.Global.JSON = p.bool("json")
	}
	if p.has("quiet") {
		opts.Global.Quiet = p.bool("quiet")
	}
	if p.has("no-color") {
		if p.bool("no-color") {
			opts.Global.Color = "never"
		} else {
			opts.Global.Color = "auto"
		}
	}
	if p.has("color") {
		switch v := strings.ToLower(strings.TrimSpace(p.str("color"))); v {
		case "auto", "always", "never":
			opts.Global.Color = v
		default:
			return pluginUsagef("invalid --color value %q (want auto, never or always)", p.str("color"))
		}
	}
	if p.has("config") {
		opts.Global.ConfigPath = p.str("config")
	}
	return nil
}

type pluginCLI struct {
	ctx  context.Context
	opts ctl.Options
}

func (c *pluginCLI) out() io.Writer    { return c.opts.Out }
func (c *pluginCLI) errOut() io.Writer { return c.opts.Err }

func (c *pluginCLI) useColor() bool {
	if c.opts.Global.JSON {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(c.opts.Global.Color)) {
	case "always":
		return true
	case "never", "off", "false":
		return false
	}
	if c.opts.Getenv != nil {
		if v := strings.TrimSpace(c.opts.Getenv("NO_COLOR")); v != "" {
			return false
		}
	}
	return c.opts.StdoutTTY
}

// sanitizeTerminalText escapes control characters, Unicode format controls
// (including bidi overrides/isolates) and invalid UTF-8 bytes so untrusted
// catalog, manifest and error text cannot inject terminal escape sequences,
// clear the screen, rewrite the title, spoof rendered text or forge output
// lines. Printable UTF-8 passes through unchanged.
func sanitizeTerminalText(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\\x%02x", s[i])
			i++
			continue
		}
		switch {
		case r == '\n':
			b.WriteString("\\n")
		case r == '\r':
			b.WriteString("\\r")
		case r == '\t':
			b.WriteString("\\t")
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", r)
		case r >= 0x80 && r <= 0x9f:
			fmt.Fprintf(&b, "\\u%04x", r)
		case unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

func sanitizeTerminalArgs(args []any) []any {
	for i, a := range args {
		if v, ok := a.(string); ok {
			args[i] = sanitizeTerminalText(v)
		}
	}
	return args
}

func (c *pluginCLI) printf(format string, args ...any) {
	fmt.Fprintf(c.out(), format, sanitizeTerminalArgs(args)...)
}

func (c *pluginCLI) eprintf(format string, args ...any) {
	fmt.Fprintf(c.errOut(), format, sanitizeTerminalArgs(args)...)
}

func (c *pluginCLI) style(code, text string) string {
	text = sanitizeTerminalText(text)
	if text == "" || !c.useColor() {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// pluginStateLabel renders installed-state status consistently for search and
// list text output, matching the JSON installed/managed/status semantics.
func pluginStateLabel(installed, managed bool, version, status string) string {
	if !installed {
		return status
	}
	label := "installed"
	if version != "" {
		label += " " + version
	}
	if !managed {
		return label + " (unmanaged)"
	}
	if status != "" && status != "active" {
		label += " (" + status + ")"
	}
	return label
}

func (c *pluginCLI) writeJSON(v any) error {
	enc := json.NewEncoder(c.opts.Out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return &configedit.Error{Code: configedit.ExitOperational, Op: "plugin output", Msg: "encode JSON output", Err: err}
	}
	return nil
}

func (c *pluginCLI) reportError(err error) int {
	if err == nil {
		return configedit.ExitOK
	}
	var se *pluginSilentExit
	if errors.As(err, &se) {
		return se.Code
	}
	code := pluginExitCode(err)
	var ce *configedit.Error
	if errors.As(err, &ce) {
		for _, d := range ce.Diagnostics {
			if !c.opts.Global.Quiet {
				fmt.Fprintf(c.errOut(), "%s\n", c.style("33", "warning: "+d.Message))
			}
		}
	}
	if !c.opts.Global.Quiet {
		fmt.Fprintf(c.errOut(), "%s\n", c.style("31", "error: "+err.Error()))
	}
	return code
}

func (c *pluginCLI) confirm(prompt string, yes bool) bool {
	if yes {
		return true
	}
	if !c.opts.StdinTTY || !c.opts.StdoutTTY {
		return true
	}
	promptOut := c.opts.Out
	if c.opts.Global.JSON {
		promptOut = c.opts.Err
	}
	fmt.Fprintf(promptOut, "%s [y/N] ", sanitizeTerminalText(prompt))
	line, ok := pluginReadLine(c.opts.In)
	if !ok {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

func pluginReadLine(in io.Reader) (string, bool) {
	if in == nil {
		return "", false
	}
	var b strings.Builder
	buf := make([]byte, 1)
	anyRead := false
	for {
		n, err := in.Read(buf)
		if n > 0 {
			anyRead = true
			if buf[0] == '\n' {
				return strings.TrimRight(b.String(), "\r"), true
			}
			b.WriteByte(buf[0])
			if b.Len() > 64<<10 {
				return b.String(), true
			}
		}
		if err != nil {
			return b.String(), anyRead
		}
		if n == 0 {
			return b.String(), anyRead
		}
	}
}

func (c *pluginCLI) checkEUID() error {
	if c.opts.SetEUID {
		if c.opts.EUID == 0 {
			return &configedit.Error{Code: configedit.ExitUsage, Op: "euid", Msg: "refusing to run plugin commands as root"}
		}
		return nil
	}
	return configedit.CheckPluginEUID()
}

func pluginHostVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "2.7.0"
	}
	if _, err := pluginmgr.ParseSemVer(v); err != nil {
		// Development builds report "dev"; plugin compatibility checks need a
		// semantic host version.
		return "2.7.0"
	}
	return v
}

func (c *pluginCLI) parseWait(p *pluginFlags) (time.Duration, bool, error) {
	noWait := p.bool("no-wait")
	if p.has("wait") && noWait {
		return 0, false, pluginUsagef("--wait and --no-wait are mutually exclusive")
	}
	if !p.has("wait") {
		return 0, noWait, nil
	}
	raw := strings.TrimSpace(p.str("wait"))
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, false, pluginUsagef("invalid --wait duration %q: %v", raw, err)
	}
	if d <= 0 {
		return 0, false, pluginUsagef("--wait duration must be positive (got %s)", raw)
	}
	return d, false, nil
}

func (c *pluginCLI) manager(p *pluginFlags) (*pluginmgr.Manager, error) {
	wait, noWait, werr := c.parseWait(p)
	if werr != nil {
		return nil, werr
	}
	version := pluginHostVersion(c.opts.Version)
	m, err := pluginmgr.New(pluginmgr.Options{
		RootPath:      c.opts.Global.ConfigPath,
		Getenv:        c.opts.Getenv,
		Now:           c.opts.Now,
		Version:       version,
		Offline:       p.bool("offline"),
		TrustKeyPath:  p.str("trust-key"),
		AllowUnsigned: p.bool("allow-unsigned"),
		CatalogURL:    p.str("index"),
		Variant:       p.str("variant"),
		NoCheck:       p.bool("no-check"),
		EUID:          c.opts.EUID,
		SetEUID:       c.opts.SetEUID,
		ProcRoot:      c.opts.ProcRoot,
		Signaler:      c.opts.Signaler,
		SelfPID:       c.opts.SelfPID,
		Wait:          wait,
		NoWait:        noWait,
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// pluginHandler is the top-level `voicego plugin` command.
func pluginHandler(ctx context.Context, args []string, opts ctl.Options) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.In == nil {
		opts.In = strings.NewReader("")
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Err == nil {
		opts.Err = os.Stderr
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Global.Color == "" {
		opts.Global.Color = "auto"
	}
	c := &pluginCLI{ctx: ctx, opts: opts}
	verb, rest, help, err := splitPluginInvocation(args, &c.opts)
	if err != nil {
		return c.reportError(err)
	}
	if help {
		c.writeUsage(c.out())
		return 0
	}
	if verb == "" {
		c.writeUsage(c.errOut())
		return configedit.ExitUsage
	}
	if verb == "help" {
		c.writeUsage(c.out())
		return 0
	}
	if err := c.checkEUID(); err != nil {
		return c.reportError(err)
	}
	switch verb {
	case "search":
		return c.reportError(c.cmdSearch(rest))
	case "list":
		return c.reportError(c.cmdList(rest))
	case "info":
		return c.reportError(c.cmdInfo(rest))
	case "install":
		return c.reportError(c.cmdInstall(rest))
	case "update":
		return c.cmdUpdate(rest)
	case "remove", "uninstall":
		return c.reportError(c.cmdRemove(rest))
	case "rollback":
		return c.reportError(c.cmdRollback(rest))
	default:
		return c.reportError(pluginUsagef("unknown plugin command %q (run 'voicego plugin help')", verb))
	}
}

func (c *pluginCLI) writeUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: voicego plugin <command> [args] [global-options]

Commands:
  search [query]                  Search the signed plugin catalog
  list [--installed] [--available] List installed and available plugins
  info <name>                     Show plugin metadata, config and requirements
  install <name>[@version]        Install a plugin from the catalog
  install --file <bundle.tar.gz>  Install a signed local bundle
  update [<name>...] [--all]      Update installed plugins (or --check)
  remove <name> [--purge]         Remove an installed plugin (alias: uninstall)
  rollback <name>                 Switch back to the previous version
  help                            Show this help

Options:
  --index URL|PATH                Override catalog source (requires --trust-key)
  --trust-key FILE                Trusted ed25519 catalog/publisher public key
  --allow-unsigned                Permit unsigned catalogs/bundles explicitly
  --variant NAME                  Artifact variant (default: auto)
  --offline                       Use verified offline caches only
  --no-check                      Skip engine conformance checks
  --dry-run                       Show planned changes without applying them
  --check                         Update: report available updates only
  --version V                     Select a catalog version
  --no-reload                     Skip notifying a running daemon
  --wait DURATION                 Reload wait budget (default 10s)
  --no-wait                       Request reload without waiting for outcome
  --purge                         Remove also deletes the engine config
  --force                         Force confirmation of destructive changes
  --yes                           Confirm destructive prompts
  --json                          JSON output
  --quiet                         Suppress non-essential output
  --color=MODE                    auto | always | never
  --config PATH                   Root config file path
  -h, --help                      Show help

Run 'voicego ctl help' for configuration commands.
Exit codes: 0 ok, 1 operational, 2 usage/policy, 3 validation, 4 runtime, 5 conflict
`)
}

func (c *pluginCLI) cmdSearch(args []string) error {
	p, err := parsePluginArgs(args, pluginSearchSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin search [query] [--offline] [--index URL|PATH] [--trust-key FILE] [--allow-unsigned] [--json]")
		return nil
	}
	if len(p.positionals) > 1 {
		return pluginUsagef("usage: voicego plugin search [query] [--offline] [--json]")
	}
	query := ""
	if len(p.positionals) == 1 {
		query = p.positionals[0]
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := m.Search(c.ctx, pluginmgr.SearchOptions{Query: query, Offline: p.bool("offline")})
	if err != nil {
		return err
	}
	if c.opts.Global.JSON {
		return c.writeJSON(res)
	}
	c.printCatalogNotices(res.Catalog)
	if len(res.Plugins) == 0 {
		fmt.Fprintln(c.out(), "No plugins found.")
		return nil
	}
	for _, e := range res.Plugins {
		status := pluginStateLabel(e.Installed, e.Managed, e.InstalledVersion, e.Status)
		if e.Installed && e.UpgradeAvailable {
			status += " (update " + e.LatestVersion + " available)"
		}
		name := e.DisplayName
		if name == "" {
			name = e.Engine
		}
		c.printf("%s\t%s\t%s\t%s\n", e.Engine, name, e.LatestVersion, status)
	}
	return nil
}

func (c *pluginCLI) cmdList(args []string) error {
	p, err := parsePluginArgs(args, pluginListSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin list [--installed] [--available] [--offline] [--json]")
		return nil
	}
	if len(p.positionals) > 0 {
		return pluginUsagef("usage: voicego plugin list [--installed] [--available] [--offline] [--json]")
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := m.List(c.ctx, pluginmgr.ListOptions{
		Installed: p.bool("installed"), Available: p.bool("available"), Offline: p.bool("offline"),
	})
	if err != nil {
		return err
	}
	if c.opts.Global.JSON {
		return c.writeJSON(res)
	}
	c.printCatalogNotices(res.Catalog)
	for _, w := range res.Warnings {
		if !c.opts.Global.Quiet {
			c.printf("warning: %s\n", w)
		}
	}
	if len(res.Plugins) == 0 {
		fmt.Fprintln(c.out(), "No plugins.")
		return nil
	}
	for _, pl := range res.Plugins {
		ver := pl.ActiveVersion
		if ver == "" {
			ver = pl.Version
		}
		name := pl.DisplayName
		if name == "" {
			name = pl.Engine
		}
		status := pluginStateLabel(pl.Installed, pl.Managed, ver, pl.Status)
		line := fmt.Sprintf("%s\t%s\t%s\t%s", sanitizeTerminalText(pl.Engine), sanitizeTerminalText(name), sanitizeTerminalText(ver), sanitizeTerminalText(status))
		if pl.AvailableVersion != "" && pl.UpgradeAvailable {
			line += "\tupdate " + sanitizeTerminalText(pl.AvailableVersion) + " available"
		}
		if pl.RestartPending {
			line += "\trestart pending"
		}
		fmt.Fprintln(c.out(), line)
	}
	return nil
}

func (c *pluginCLI) cmdInfo(args []string) error {
	p, err := parsePluginArgs(args, pluginInfoSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin info <name> [--offline] [--json]")
		return nil
	}
	if len(p.positionals) != 1 {
		return pluginUsagef("usage: voicego plugin info <name> [--offline] [--json]")
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := m.Info(c.ctx, p.positionals[0], pluginmgr.InfoOptions{Offline: p.bool("offline")})
	if err != nil {
		return err
	}
	if c.opts.Global.JSON {
		return c.writeJSON(res)
	}
	c.printInfo(res)
	return nil
}

func (c *pluginCLI) cmdInstall(args []string) error {
	p, err := parsePluginArgs(args, pluginInstallSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin install <name>[@version] [--file PATH] [--model ID]... [--all-models] [--no-models] [--index URL|PATH] [--trust-key FILE] [--allow-unsigned] [--variant NAME] [--no-check] [--no-reload] [--wait D] [--dry-run] [--yes] [--offline] [--json]")
		return nil
	}
	if len(p.positionals) > 1 {
		return pluginUsagef("usage: voicego plugin install <name>[@version] [--file PATH]")
	}
	name := ""
	if len(p.positionals) == 1 {
		name = p.positionals[0]
	}
	version := p.str("version")
	if idx := strings.LastIndex(name, "@"); idx > 0 {
		if version != "" && version != name[idx+1:] {
			return pluginUsagef("conflicting versions %q and --version %s", name[idx+1:], version)
		}
		version = name[idx+1:]
		name = name[:idx]
		if name == "" || version == "" {
			return pluginUsagef("invalid plugin specifier")
		}
	}
	file := p.str("file")
	if file != "" && name != "" {
		return pluginUsagef("install accepts either a plugin name or --file PATH, not both")
	}
	if file == "" && name == "" {
		return pluginUsagef("usage: voicego plugin install <name>[@version] [--file PATH]")
	}
	if file == "" && version != "" {
		if _, err := pluginmgr.ParseSemVer(version); err != nil {
			return pluginUsagef("invalid version %q: %v", version, err)
		}
	}
	allowUnsigned := p.bool("allow-unsigned")
	dryRun := p.bool("dry-run")
	yes := p.bool("yes") || p.bool("force")
	if allowUnsigned && !dryRun && !yes {
		if c.opts.StdinTTY && c.opts.StdoutTTY {
			if !c.confirm("Install with unsigned verification allowed?", false) {
				fmt.Fprintln(c.out(), "aborted")
				return &pluginSilentExit{Code: configedit.ExitOperational}
			}
		}
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	interactive := c.opts.StdinTTY && c.opts.StdoutTTY && !c.opts.Global.JSON
	req := pluginmgr.InstallRequest{
		Name: name, File: file, Version: version,
		NoReload: p.bool("no-reload"), AllowUnsigned: allowUnsigned,
		DryRun: dryRun, DisableCheck: p.bool("no-check"),
		Models: p.strs("model"), AllModels: p.bool("all-models"), NoModels: p.bool("no-models"),
		Yes: yes, Interactive: interactive,
	}
	if interactive && !dryRun {
		req.ConfirmModels = func(plan *pluginmgr.InstallModelPlan) error {
			c.printModelPlan(plan)
			if yes || len(plan.SelectedIDs) == 0 {
				return nil
			}
			if !c.confirm("Download and install the selected models and accept their licenses?", false) {
				fmt.Fprintln(c.out(), "aborted")
				return &pluginSilentExit{Code: configedit.ExitOperational}
			}
			return nil
		}
	}
	res, err := m.Install(c.ctx, req)
	if err != nil {
		return err
	}
	return c.emitOperation(res)
}

func (c *pluginCLI) cmdUpdate(args []string) int {
	p, err := parsePluginArgs(args, pluginUpdateSpec)
	if err != nil {
		return c.reportError(err)
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return c.reportError(err)
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin update [<name>...] [--all] [--check] [--version V] [--index URL|PATH] [--trust-key FILE] [--no-reload] [--json]")
		return 0
	}
	names := append([]string(nil), p.positionals...)
	if p.bool("all") {
		if len(names) > 0 {
			return c.reportError(pluginUsagef("usage: voicego plugin update [<name>...] [--all]"))
		}
	}
	if !p.bool("all") && len(names) == 0 {
		return c.reportError(pluginUsagef("usage: voicego plugin update [<name>...] [--all] [--check]"))
	}
	if p.has("version") && (p.bool("all") || len(names) > 1) {
		return c.reportError(pluginUsagef("--version requires a single plugin name"))
	}
	m, err := c.manager(p)
	if err != nil {
		return c.reportError(err)
	}
	if p.bool("all") {
		paths, perr := pluginMgrPaths(m)
		if perr != nil {
			return c.reportError(perr)
		}
		ledgerNames, lerr := pluginmgr.ListLedgerNames(paths)
		if lerr != nil {
			return c.reportError(lerr)
		}
		names = ledgerNames
	}
	batch := &UpdateBatchResult{Action: "update", Results: []*pluginmgr.OperationResult{}}
	exit := 0
	for _, name := range names {
		res, uerr := m.Update(c.ctx, pluginmgr.UpdateRequest{
			Name: name, Version: p.str("version"), Check: p.bool("check"),
			DryRun: p.bool("dry-run"), NoReload: p.bool("no-reload"),
			DisableCheck: p.bool("no-check"),
		})
		if uerr != nil {
			code := pluginmgr.ExitCode(uerr)
			batch.Failed = append(batch.Failed, UpdateFailure{Name: name, Error: uerr.Error(), ExitCode: code})
			if exit == 0 {
				exit = code
			}
			continue
		}
		batch.Results = append(batch.Results, res)
		if res.Changed {
			batch.Changed++
		}
		if res.Reload != nil && res.Reload.ExitCode != 0 && exit == 0 {
			exit = res.Reload.ExitCode
		}
	}
	if c.opts.Global.JSON {
		if werr := c.writeJSON(batch); werr != nil {
			return c.reportError(werr)
		}
		return exit
	}
	if len(names) == 0 {
		fmt.Fprintln(c.out(), "No installed plugins to update.")
	}
	for _, res := range batch.Results {
		c.printOperation(res)
	}
	for _, f := range batch.Failed {
		if !c.opts.Global.Quiet {
			fmt.Fprintf(c.errOut(), "%s\n", c.style("31", "error: "+f.Name+": "+f.Error))
		}
	}
	return exit
}

// UpdateFailure records one per-plugin update error in a batch result.
type UpdateFailure struct {
	Name     string `json:"name"`
	Error    string `json:"error"`
	ExitCode int    `json:"exit_code"`
}

// UpdateBatchResult is the JSON schema of `voicego plugin update`.
type UpdateBatchResult struct {
	Action  string                       `json:"action"`
	Changed int                          `json:"changed"`
	Results []*pluginmgr.OperationResult `json:"results"`
	Failed  []UpdateFailure              `json:"failed,omitempty"`
}

func pluginMgrPaths(m *pluginmgr.Manager) (configedit.Paths, error) {
	if m == nil {
		return configedit.Paths{}, errors.New("nil manager")
	}
	return m.Paths, nil
}

func (c *pluginCLI) cmdRemove(args []string) error {
	p, err := parsePluginArgs(args, pluginRemoveSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin remove <name> [--purge] [--force] [--no-reload] [--dry-run] [--yes] [--json]")
		return nil
	}
	if len(p.positionals) != 1 {
		return pluginUsagef("usage: voicego plugin remove <name> [--purge] [--no-reload] [--json]")
	}
	name := p.positionals[0]
	purge := p.bool("purge")
	force := p.bool("force")
	yes := p.bool("yes") || force
	dryRun := p.bool("dry-run")
	if purge && !dryRun && !yes {
		if c.opts.StdinTTY && c.opts.StdoutTTY {
			if !c.confirm(fmt.Sprintf("Remove plugin %q and delete its engine config?", name), false) {
				fmt.Fprintln(c.out(), "aborted")
				return &pluginSilentExit{Code: configedit.ExitOperational}
			}
		} else {
			return pluginUsagef("--yes or --force is required for --purge in non-interactive mode")
		}
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := m.Remove(c.ctx, pluginmgr.RemoveRequest{
		Name: name, Purge: purge, Force: force, DryRun: dryRun, NoReload: p.bool("no-reload"),
	})
	if err != nil {
		return err
	}
	return c.emitOperation(res)
}

func (c *pluginCLI) cmdRollback(args []string) error {
	p, err := parsePluginArgs(args, pluginRollbackSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin rollback <name> [--no-check] [--no-reload] [--dry-run] [--json]")
		return nil
	}
	if len(p.positionals) != 1 {
		return pluginUsagef("usage: voicego plugin rollback <name> [--no-check] [--no-reload] [--json]")
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := m.Rollback(c.ctx, pluginmgr.RollbackRequest{
		Name: p.positionals[0], DryRun: p.bool("dry-run"),
		NoReload: p.bool("no-reload"), DisableCheck: p.bool("no-check"),
	})
	if err != nil {
		return err
	}
	return c.emitOperation(res)
}

// pluginSilentExit carries an exit code after output was already rendered.
type pluginSilentExit struct{ Code int }

func (e *pluginSilentExit) Error() string { return "exit " + strconv.Itoa(e.Code) }

func pluginExitCode(err error) int {
	if err == nil {
		return configedit.ExitOK
	}
	var se *pluginSilentExit
	if errors.As(err, &se) {
		return se.Code
	}
	return pluginmgr.ExitCode(err)
}

func (c *pluginCLI) emitOperation(res *pluginmgr.OperationResult) error {
	if c.opts.Global.JSON {
		if err := c.writeJSON(res); err != nil {
			return err
		}
		if res.Reload != nil && res.Reload.ExitCode != 0 {
			return &pluginSilentExit{Code: res.Reload.ExitCode}
		}
		return nil
	}
	c.printOperation(res)
	if res.Reload != nil && res.Reload.ExitCode != 0 {
		return &pluginSilentExit{Code: res.Reload.ExitCode}
	}
	return nil
}

func (c *pluginCLI) printOperation(res *pluginmgr.OperationResult) {
	if res == nil {
		return
	}
	if !c.opts.Global.Quiet || res.Message != "" {
		msg := res.Message
		if msg == "" {
			msg = res.Action + " " + res.Engine
			if res.Version != "" {
				msg += " " + res.Version
			}
		}
		c.printf("%s\n", msg)
	}
	for _, ev := range res.Recovery {
		if !c.opts.Global.Quiet {
			c.printf("recovery: %s\n", ev.Detail)
		}
	}
	if res.Plan != nil && res.DryRun {
		pl := res.Plan
		if pl.VersionDir != "" {
			c.printf("  version_dir: %s\n", pl.VersionDir)
		}
		if pl.SymlinkTarget != "" {
			c.printf("  symlink_target: %s\n", pl.SymlinkTarget)
		}
		if pl.DropInPath != "" {
			action := "write"
			if pl.RemoveDropIn {
				action = "remove"
			}
			c.printf("  drop-in (%s): %s\n", action, pl.DropInPath)
		}
		if pl.ConfigPath != "" {
			action := "keep"
			if pl.RemoveConfig {
				action = "delete"
			} else if pl.ConfigSeed {
				action = "seed"
			}
			c.printf("  config (%s): %s\n", action, pl.ConfigPath)
		}
		if pl.TrashDir != "" {
			c.printf("  trash_dir: %s\n", pl.TrashDir)
		}
		if pl.Models != nil {
			c.printModelPlan(pl.Models)
		}
	}
	if !res.DryRun && len(res.Models) > 0 {
		if res.ModelsPath != "" {
			c.printf("Models path: %s\n", sanitizeTerminalText(res.ModelsPath))
		}
		fmt.Fprintln(c.out(), "Models:")
		for _, im := range res.Models {
			state := "installed"
			if im.AlreadyInstalled {
				state = "already installed"
			} else if im.Changed {
				state = "downloaded"
			}
			line := fmt.Sprintf("  %s", sanitizeTerminalText(im.ID))
			if im.DisplayName != "" {
				line += " — " + sanitizeTerminalText(im.DisplayName)
			}
			if im.Size > 0 {
				line += fmt.Sprintf(" (%s)", pluginHumanBytes(im.Size))
			}
			if im.Recommended {
				line += " [recommended]"
			}
			line += " [" + state + "]"
			c.printf("%s\n", line)
			if im.License != "" || im.LicenseURL != "" {
				lic := sanitizeTerminalText(im.License)
				if im.LicenseURL != "" {
					if lic != "" {
						lic += " — "
					}
					lic += sanitizeTerminalText(im.LicenseURL)
				}
				c.printf("    license: %s\n", lic)
			}
			if im.Path != "" {
				c.printf("    path: %s\n", sanitizeTerminalText(im.Path))
			}
		}
	}
	if res.Reload != nil && !res.DryRun && res.Action != "up-to-date" && !res.Available {
		switch {
		case res.Reload.Attempted:
			if res.Reload.Error != "" {
				if !c.opts.Global.Quiet {
					c.eprintf("error: reload: %s\n", res.Reload.Error)
				}
			} else {
				if res.Reload.Reason != "" {
					c.printf("reload: %s\n", res.Reload.Reason)
				}
				if res.Reload.Result != nil && res.Reload.Result.Record != nil && !c.opts.Global.Quiet {
					for _, d := range res.Reload.Result.Record.Errors {
						c.eprintf("error: reload rejected: %s\n", d.Message)
					}
					for _, d := range res.Reload.Result.Record.Warnings {
						c.eprintf("warning: reload: %s\n", d.Message)
					}
				}
			}
		case res.Reload.Skipped && res.Reload.Reason != "":
			if !c.opts.Global.Quiet {
				c.printf("reload skipped: %s\n", res.Reload.Reason)
			}
		}
	}
	for _, w := range res.Warnings {
		if !c.opts.Global.Quiet {
			c.printf("warning: %s\n", w)
		}
	}
}

func (c *pluginCLI) printCatalogNotices(cs *pluginmgr.CatalogStatus) {
	if cs == nil || c.opts.Global.Quiet {
		return
	}
	if cs.FromCache {
		fmt.Fprintln(c.out(), "catalog: offline cache")
	}
	if cs.Unsigned {
		fmt.Fprintln(c.out(), "warning: catalog is unsigned")
	}
	for _, w := range cs.Warnings {
		c.printf("warning: %s\n", w)
	}
}

func pluginHumanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	const unit = 1024
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (c *pluginCLI) printModelPlan(plan *pluginmgr.InstallModelPlan) {
	if plan == nil {
		return
	}
	if plan.ModelsPath != "" {
		c.printf("Models path: %s\n", sanitizeTerminalText(plan.ModelsPath))
	}
	if len(plan.Models) == 0 {
		return
	}
	fmt.Fprintln(c.out(), "Models:")
	for _, m := range plan.Models {
		line := "  " + sanitizeTerminalText(m.ID)
		if m.DisplayName != "" {
			line += " — " + sanitizeTerminalText(m.DisplayName)
		}
		if m.Size > 0 {
			line += fmt.Sprintf(" (%s)", pluginHumanBytes(m.Size))
		}
		var flags []string
		if m.Recommended {
			flags = append(flags, "recommended")
		}
		if m.Selected {
			flags = append(flags, "selected")
		}
		if m.Status != "" {
			flags = append(flags, m.Status)
		}
		if len(flags) > 0 {
			line += " [" + strings.Join(flags, ", ") + "]"
		}
		c.printf("%s\n", line)
		if m.License != "" || m.LicenseURL != "" {
			lic := sanitizeTerminalText(m.License)
			if m.LicenseURL != "" {
				if lic != "" {
					lic += " — "
				}
				lic += sanitizeTerminalText(m.LicenseURL)
			}
			c.printf("    license: %s\n", lic)
		}
		if m.Destination != "" {
			c.printf("    destination: %s\n", sanitizeTerminalText(m.Destination))
		}
	}
	if len(plan.SelectedIDs) > 0 {
		line := fmt.Sprintf("Selected models: %s", strings.Join(plan.SelectedIDs, ", "))
		if plan.TotalBytes > 0 {
			line += fmt.Sprintf(" (%s)", pluginHumanBytes(plan.TotalBytes))
		}
		c.printf("%s\n", sanitizeTerminalText(line))
	} else if plan.NoModels {
		fmt.Fprintln(c.out(), "Models: skipped (--no-models)")
	}
}

func (c *pluginCLI) printInfo(res *pluginmgr.InfoResult) {
	if res == nil {
		return
	}
	c.printf("Engine: %s\n", res.Engine)
	if res.DisplayName != "" {
		c.printf("Name: %s\n", res.DisplayName)
	}
	if res.Description != "" {
		c.printf("Description: %s\n", res.Description)
	}
	if res.Publisher != "" {
		c.printf("Publisher: %s\n", res.Publisher)
	}
	if res.Version != "" {
		c.printf("Version: %s\n", res.Version)
	}
	if res.ActiveVersion != "" {
		c.printf("Active version: %s\n", res.ActiveVersion)
	}
	if res.PreviousVersion != "" {
		c.printf("Previous version: %s\n", res.PreviousVersion)
	}
	c.printf("Status: %s\n", res.Status)
	if res.Installed {
		fmt.Fprintln(c.out(), "Installed: yes")
	} else {
		fmt.Fprintln(c.out(), "Installed: no")
	}
	if res.Managed {
		fmt.Fprintln(c.out(), "Managed: yes")
	}
	if res.Signed {
		c.printf("Signature: signed (%s)\n", res.KeyID)
	} else if res.Installed {
		fmt.Fprintln(c.out(), "Signature: unsigned")
	}
	if len(res.Tags) > 0 {
		c.printf("Tags: %s\n", strings.Join(res.Tags, ", "))
	}
	if res.Config != nil {
		c.printf("Governing config: %s\n", res.Config.Governing)
		if res.Config.EnabledSet {
			fmt.Fprintf(c.out(), "Enabled: %v\n", res.Config.Enabled)
		}
		if res.Config.DropInPath != "" {
			c.printf("Drop-in: %s (exists=%v managed=%v)\n", res.Config.DropInPath, res.Config.DropInExists, res.Config.DropInManaged)
		}
		if res.Config.ConfigPath != "" {
			c.printf("Config: %s (exists=%v)\n", res.Config.ConfigPath, res.Config.ConfigExists)
		}
	}
	if res.RestartPending {
		fmt.Fprintln(c.out(), "Restart pending: yes (running daemon config digest differs)")
	}
	if res.Manifest != nil {
		c.printf("Manifest: schema=%d version=%s files=%d verified=%v\n", res.Manifest.SchemaVersion, res.Manifest.PluginVersion, res.Manifest.FileCount, res.Manifest.Verified)
		if res.Manifest.ConfigTemplate != "" {
			c.printf("Config template: %s\n", res.Manifest.ConfigTemplate)
		}
	}
	if res.ConfigSchema != nil {
		fmt.Fprintf(c.out(), "Config schema: version=%d fields=%d\n", res.ConfigSchema.Schema, len(res.ConfigSchema.Fields))
		for _, f := range res.ConfigSchema.Fields {
			opt := ""
			if f.Required {
				opt = " (required)"
			}
			desc := ""
			if f.Description != "" {
				desc = " — " + f.Description
			}
			c.printf("  %s: %s%s%s\n", f.Key, f.Type, opt, desc)
		}
	}
	if res.Voices != nil && len(res.Voices.Items) > 0 {
		names := make([]string, 0, len(res.Voices.Items))
		for _, v := range res.Voices.Items {
			s := v.Name
			if v.Language != "" {
				s += " [" + v.Language + "]"
			}
			if len(v.Requires) > 0 {
				s += " (requires " + strings.Join(v.Requires, ", ") + ")"
			}
			names = append(names, sanitizeTerminalText(s))
		}
		sort.Strings(names)
		c.printf("Declared voices: %s\n", strings.Join(names, ", "))
	}
	if res.Requirements != nil && len(res.Requirements.Requirements) > 0 {
		fmt.Fprintln(c.out(), "Requirements:")
		for _, rq := range res.Requirements.Requirements {
			status := "missing"
			if rq.Satisfied {
				status = "satisfied"
			} else if rq.Optional {
				status = "optional, not satisfied"
			}
			if rq.Detail != "" {
				status += ": " + rq.Detail
			}
			line := fmt.Sprintf("  %s (%s): %s", rq.ID, rq.Kind, status)
			if rq.PackageHint != "" {
				line += " [package hint: " + rq.PackageHint + "]"
			}
			c.printf("%s\n", line)
		}
	}
	if len(res.Models) > 0 || res.ModelsPath != "" {
		if res.ModelsPath != "" {
			c.printf("Models path: %s\n", sanitizeTerminalText(res.ModelsPath))
		}
		if len(res.Models) > 0 {
			fmt.Fprintln(c.out(), "Models:")
			for _, im := range res.Models {
				line := fmt.Sprintf("  %s", sanitizeTerminalText(im.ID))
				if im.DisplayName != "" {
					line += " — " + sanitizeTerminalText(im.DisplayName)
				}
				if im.Size > 0 {
					line += fmt.Sprintf(" (%s)", pluginHumanBytes(im.Size))
				}
				// Flags: recommended, status, managed/installed.
				var flags []string
				if im.Recommended {
					flags = append(flags, "recommended")
				}
				if im.Status != "" {
					flags = append(flags, im.Status)
				}
				if im.Managed {
					flags = append(flags, "managed")
				}
				if im.Modified {
					flags = append(flags, "modified")
				}
				if len(flags) > 0 {
					line += " [" + strings.Join(flags, ", ") + "]"
				}
				c.printf("%s\n", line)
				if im.License != "" || im.LicenseURL != "" {
					lic := sanitizeTerminalText(im.License)
					if im.LicenseURL != "" {
						if lic != "" {
							lic += " — "
						}
						lic += sanitizeTerminalText(im.LicenseURL)
					}
					c.printf("    license: %s\n", lic)
				}
				if im.Destination != "" {
					c.printf("    destination: %s\n", sanitizeTerminalText(im.Destination))
				}
			}
		}
	}
	if len(res.Licenses) > 0 {
		for _, lic := range res.Licenses {
			c.printf("License file: %s\n", lic.Path)
		}
	}
	if res.Catalog != nil {
		c.printf("Catalog: %s", res.Catalog.Key)
		if res.Catalog.LatestCompatible != "" {
			c.printf(" latest compatible %s", res.Catalog.LatestCompatible)
		}
		fmt.Fprintln(c.out())
	}
	if res.Warnings != nil {
		for _, w := range res.Warnings {
			if !c.opts.Global.Quiet {
				c.printf("warning: %s\n", w)
			}
		}
	}
	if res.Broken {
		for _, r := range res.BrokenReasons {
			c.printf("broken: %s\n", r)
		}
	}
}
