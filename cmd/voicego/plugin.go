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
	"voicego/internal/hostcompat"
	"voicego/internal/pluginmgr"
)

func init() {
	registerCommand("plugin", pluginHandler)
	registerCompletionNode("plugin", pluginCompletionNode)
	for name, presentation := range map[string]pluginCompletionPresentation{
		"language":    {description: "Filter or select assets by language", kind: pluginCompletionString},
		"voice":       {description: "Filter or select assets by voice", kind: pluginCompletionString},
		"query":       {description: "Match plugins, assets and voices by text", kind: pluginCompletionString},
		"compatible":  {description: "Show only host-compatible plugins or assets", kind: pluginCompletionBool},
		"assets":      {description: "Show per-asset detail rows", kind: pluginCompletionBool},
		"recommended": {description: "Select only recommended assets", kind: pluginCompletionBool},
	} {
		pluginCompletionPresentations[name] = presentation
	}
}

// Plugin parser flag specs. Completion builds its plugin flag list from these
// same variables so parser and completion flags cannot drift.
var (
	pluginSearchSpec = pluginAddSpec(pluginFlagSpec{
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"kind": true, "language": true, "voice": true, "query": true,
		"compatible": false, "assets": false,
	})
	pluginListSpec = pluginAddSpec(pluginFlagSpec{
		"installed": false, "available": false, "offline": false,
		"index": true, "trust-key": true, "allow-unsigned": false,
		"kind": true, "language": true, "voice": true, "query": true,
		"compatible": false, "assets": false,
	})
	pluginInfoSpec = pluginAddSpec(pluginFlagSpec{
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
	})
	pluginInstallSpec = pluginAddSpec(pluginFlagSpec{
		"file": true, "version": true, "variant": true, "no-check": false,
		"no-reload": false, "dry-run": false, "yes": false, "force": false,
		"asset": true, "all-assets": false, "no-assets": false,
		"asset-kind": true, "install-option": true,
		"recommended": false, "language": true, "voice": true,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"wait": true, "no-wait": false,
	})
	pluginUpdateSpec = pluginAddSpec(pluginFlagSpec{
		"all": false, "check": false, "version": true, "variant": true,
		"no-check": false, "no-reload": false, "dry-run": false, "yes": false,
		"asset": true, "all-assets": false, "no-assets": false,
		"asset-kind": true, "install-option": true, "refresh-assets": false,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"wait": true, "no-wait": false,
	})
	pluginRemoveSpec = pluginAddSpec(pluginFlagSpec{
		"purge": false, "force": false, "yes": false, "dry-run": false,
		"asset": true, "all-assets": false, "no-assets": false,
		"asset-kind": true, "install-option": true,
		"no-reload": false, "wait": true, "no-wait": false,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
	})
	pluginAssetListSpec = pluginAddSpec(pluginFlagSpec{
		"kind": true, "installed": false, "offline": false,
		"index": true, "trust-key": true, "allow-unsigned": false,
		"compatible": false, "recommended": false,
		"language": true, "voice": true, "query": true,
	})
	pluginAssetInstallSpec = pluginAddSpec(pluginFlagSpec{
		"all": false, "all-of-kind": false, "kind": true, "install-option": true,
		"recommended": false, "language": true, "voice": true,
		"dry-run": false, "yes": false, "force": false,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"no-reload": false, "wait": true, "no-wait": false,
	})
	pluginAssetUpdateSpec = pluginAddSpec(pluginFlagSpec{
		"all": false, "check": false, "dry-run": false, "yes": false, "force": false,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"no-reload": false, "wait": true, "no-wait": false,
	})
	pluginAssetRemoveSpec = pluginAddSpec(pluginFlagSpec{
		"cascade": false, "force": false, "dry-run": false, "yes": false,
		"offline": false, "index": true, "trust-key": true, "allow-unsigned": false,
		"no-reload": false, "wait": true, "no-wait": false,
	})
	pluginAssetVerifySpec = pluginAddSpec(pluginFlagSpec{})
	pluginRollbackSpec    = pluginAddSpec(pluginFlagSpec{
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
			if name == "asset" || name == "install-option" {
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
	ctx      context.Context
	opts     ctl.Options
	progress *downloadProgressRenderer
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
	c.progress.beforePrint()
	fmt.Fprintf(c.out(), format, sanitizeTerminalArgs(args)...)
}

func (c *pluginCLI) eprintf(format string, args ...any) {
	c.progress.beforePrint()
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

func (c *pluginCLI) confirmRecommended(prompt string) bool {
	if !c.opts.StdinTTY || !c.opts.StdoutTTY || c.opts.Global.JSON {
		return true
	}
	fmt.Fprintf(c.opts.Out, "%s [Y/n] ", sanitizeTerminalText(prompt))
	line, ok := pluginReadLine(c.opts.In)
	if !ok {
		return true
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "" {
		return true
	}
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
		return "2.8.5"
	}
	if _, err := pluginmgr.ParseSemVer(v); err != nil {
		// Development builds report "dev"; plugin compatibility checks need a
		// semantic host version.
		return "2.8.5"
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
		Progress:      c.downloadProgressCallback(),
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
	case "asset":
		return c.reportError(c.cmdAsset(rest))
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
  asset <subcommand> <engine>     Manage plugin assets (list|install|update|remove|verify)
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
  --purge                         Remove plugin and managed assets; runtime config is kept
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

func pluginVoiceLabels(voices *pluginmgr.ManifestVoices) []string {
	if voices == nil {
		return nil
	}
	out := make([]string, 0, len(voices.Items))
	for _, v := range voices.Items {
		s := v.Name
		if v.Language != "" {
			s += " [" + v.Language + "]"
		}
		out = append(out, s)
	}
	return out
}

func pluginAssetLabels(assets []pluginmgr.AssetView, count int) (string, int) {
	n := count
	if len(assets) > n {
		n = len(assets)
	}
	if n == 0 {
		return "", 0
	}
	labels := make([]string, 0, len(assets))
	for _, av := range assets {
		label := av.DisplayName
		if label == "" {
			label = av.ID
		}
		if av.Language != "" {
			label += " [" + av.Language + "]"
		}
		labels = append(labels, sanitizeTerminalText(label))
	}
	return strings.Join(labels, ", "), n
}

func (c *pluginCLI) printPluginMetaDetails(description string, voices *pluginmgr.ManifestVoices, assets []pluginmgr.AssetView, assetCount int, license, licenseURL, licenseClass, sourceURL, sourceRevision, buildRecipe string, size int64, hostReq *hostcompat.HostRequirements, compatible, compatibilityKnown bool, unmet []hostcompat.Rejection, showAssets bool) {
	if description != "" {
		c.printf("  description: %s\n", sanitizeTerminalText(description))
	}
	if labels := pluginVoiceLabels(voices); len(labels) > 0 {
		for i := range labels {
			labels[i] = sanitizeTerminalText(labels[i])
		}
		c.printf("  voices (%d): %s\n", len(labels), strings.Join(labels, ", "))
	}
	if labels, n := pluginAssetLabels(assets, assetCount); n > 0 {
		line := fmt.Sprintf("  assets (%d)", n)
		if labels != "" {
			line += ": " + labels
		}
		c.printf("%s\n", line)
	}
	if license != "" || licenseURL != "" || licenseClass != "" {
		lic := sanitizeTerminalText(license)
		if licenseURL != "" {
			if lic != "" {
				lic += " — "
			}
			lic += sanitizeTerminalText(licenseURL)
		}
		if licenseClass != "" {
			if lic != "" {
				lic += " "
			}
			lic += "[" + sanitizeTerminalText(licenseClass) + "]"
		}
		c.printf("  license: %s\n", lic)
	}
	if sourceURL != "" || sourceRevision != "" || buildRecipe != "" {
		src := sanitizeTerminalText(sourceURL)
		if sourceRevision != "" {
			if src != "" {
				src += " @ "
			}
			src += sanitizeTerminalText(sourceRevision)
		}
		if buildRecipe != "" {
			if src != "" {
				src += " (" + sanitizeTerminalText(buildRecipe) + ")"
			} else {
				src = sanitizeTerminalText(buildRecipe)
			}
		}
		c.printf("  source: %s\n", src)
	}
	if size > 0 {
		c.printf("  size: %s\n", pluginHumanBytes(size))
	}
	if !compatibilityKnown {
		c.printf("  host requirements: unknown\n")
		c.printf("  compatible: unknown\n")
	} else if hostReq != nil || len(unmet) > 0 || compatible {
		c.printf("  host requirements: %s\n", sanitizeTerminalText(pluginHostReqSummary(hostReq)))
		if compatible {
			c.printf("  compatible: yes\n")
		} else if reason := pluginRejectionReasons(unmet); reason != "" {
			c.printf("  compatible: no (unmet: %s)\n", sanitizeTerminalText(reason))
		} else {
			c.printf("  compatible: no\n")
		}
	}
	if showAssets {
		for _, av := range assets {
			c.printAssetView(av, "")
		}
	}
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
		fmt.Fprintln(c.out(), "usage: voicego plugin search [query] [--kind K] [--language LANG] [--voice NAME] [--compatible] [--assets] [--offline] [--index URL|PATH] [--trust-key FILE] [--allow-unsigned] [--json]")
		return nil
	}
	if len(p.positionals) > 1 {
		return pluginUsagef("usage: voicego plugin search [query] [--kind K] [--language LANG] [--voice NAME] [--compatible] [--assets] [--offline] [--json]")
	}
	query := ""
	if len(p.positionals) == 1 {
		query = p.positionals[0]
	}
	if q := p.str("query"); q != "" {
		if query != "" && query != q {
			return pluginUsagef("query specified both as an argument and with --query")
		}
		query = q
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := m.Search(c.ctx, pluginmgr.SearchOptions{
		Query: query, Offline: p.bool("offline"),
		Kind: p.str("kind"), Language: p.str("language"), Voice: p.str("voice"),
		Compatible: p.bool("compatible"), Assets: p.bool("assets"),
	})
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
	showAssets := p.bool("assets")
	for _, e := range res.Plugins {
		status := pluginStateLabel(e.Installed, e.Managed, e.InstalledVersion, e.Status)
		if e.Installed && e.UpgradeAvailable {
			status += " (update " + e.LatestVersion + " available)"
		}
		name := e.DisplayName
		if name == "" {
			name = e.Engine
		}
		c.printf("%s\t%s\t%s\t%s\n", sanitizeTerminalText(e.Engine), sanitizeTerminalText(name), sanitizeTerminalText(e.LatestVersion), sanitizeTerminalText(status))
		c.printPluginMetaDetails(e.Description, e.Voices, e.Assets, e.AssetCount,
			e.License, e.LicenseURL, e.LicenseClass, e.SourceURL, e.SourceRevision, e.BuildRecipe,
			e.Size, e.HostRequirements, e.Compatible, e.CompatibilityKnown, e.Unmet, showAssets)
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
		fmt.Fprintln(c.out(), "usage: voicego plugin list [--installed] [--available] [--offline] [--query TEXT] [--kind K] [--language LANG] [--voice NAME] [--compatible] [--assets] [--json]")
		return nil
	}
	if len(p.positionals) > 0 {
		return pluginUsagef("usage: voicego plugin list [--installed] [--available] [--offline] [--query TEXT] [--kind K] [--language LANG] [--voice NAME] [--compatible] [--assets] [--json]")
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := m.List(c.ctx, pluginmgr.ListOptions{
		Installed: p.bool("installed"), Available: p.bool("available"), Offline: p.bool("offline"),
		Query: p.str("query"), Kind: p.str("kind"), Language: p.str("language"), Voice: p.str("voice"),
		Compatible: p.bool("compatible"), Assets: p.bool("assets"),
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
	showAssets := p.bool("assets")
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
		c.printPluginMetaDetails(pl.Description, pl.Voices, pl.Assets, pl.AssetCount,
			pl.License, pl.LicenseURL, pl.LicenseClass, pl.SourceURL, pl.SourceRevision, pl.BuildRecipe,
			pl.Size, pl.HostRequirements, pl.Compatible, pl.CompatibilityKnown, pl.Unmet, showAssets)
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
		fmt.Fprintln(c.out(), "usage: voicego plugin install <name>[@version] [--file PATH] [--asset ID]... [--all-assets] [--asset-kind K] [--recommended] [--language LANG] [--voice NAME] [--install-option k=v]... [--no-assets] [--index URL|PATH] [--trust-key FILE] [--allow-unsigned] [--variant NAME] [--no-check] [--no-reload] [--wait D] [--dry-run] [--yes] [--force] [--offline] [--json]")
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
	assetOpts, oerr := parsePluginInstallOptions(p.strs("install-option"))
	if oerr != nil {
		return oerr
	}
	interactive := c.opts.StdinTTY && c.opts.StdoutTTY && !c.opts.Global.JSON
	req := pluginmgr.InstallRequest{
		Name: name, File: file, Version: version,
		NoReload: p.bool("no-reload"), AllowUnsigned: allowUnsigned,
		DryRun: dryRun, DisableCheck: p.bool("no-check"),
		Assets: p.strs("asset"), AllAssets: p.bool("all-assets"),
		NoAssets: p.bool("no-assets"), AssetKind: p.str("asset-kind"),
		AssetOptions: assetOpts,
		Language:     p.str("language"), Voice: p.str("voice"), Recommended: p.bool("recommended"),
		Offline: p.bool("offline"), Force: p.bool("force"),
		Yes: yes, Interactive: interactive,
	}
	explicitSelection := len(req.Assets) > 0 || req.AllAssets || req.AssetKind != "" ||
		len(req.AssetOptions) > 0 || req.Language != "" || req.Voice != "" || req.Recommended
	declinedRecommended := false
	if interactive && !dryRun && !yes && !req.NoAssets && !explicitSelection {
		preview := req
		preview.DryRun, preview.Yes, preview.Interactive = true, true, false
		plan, perr := m.Install(c.ctx, preview)
		if perr != nil {
			return perr
		}
		assets, seeds, skipped, host := installPlanAssets(plan)
		if len(assets) > 0 {
			printPlanWarnings(c, plan)
			c.printf("Asset plan for %s\n", plan.Engine)
			if host != nil {
				c.printf("Host: %s\n", host.Describe())
			}
			c.printAssetActions(assets, true)
			if plan.Plan != nil {
				if plan.Plan.ConfigSeed {
					c.printf("Plugin config: would create %s from the plugin template\n", plan.Plan.ConfigPath)
				} else if plan.Plan.ConfigPath != "" {
					c.printf("Plugin config: keep existing %s\n", plan.Plan.ConfigPath)
				}
			}
			c.printAssetSeeds(seeds, skipped)
			if plan.Plan != nil && plan.Plan.ConfigSeed {
				c.printf("runtime config: new template plus absent-key seeds\n")
			} else {
				c.printf("runtime config: existing values untouched except absent-key seeds\n")
			}
			if c.confirmRecommended("Install recommended assets?") {
				req.Yes = true
			} else {
				req.NoAssets = true
				declinedRecommended = true
			}
		}
	}
	res, err := m.Install(c.ctx, req)
	if err != nil {
		return err
	}
	emitErr := c.emitOperation(res)
	if declinedRecommended && !c.opts.Global.JSON {
		engine := res.Engine
		if engine == "" {
			engine = name
		}
		c.printf("Recommended assets were not installed. Run: voicego plugin asset install %s --recommended\n", sanitizeTerminalText(engine))
	}
	return emitErr
}

func printPlanWarnings(c *pluginCLI, res *pluginmgr.OperationResult) {
	if c == nil || res == nil {
		return
	}
	seen := map[string]bool{}
	for _, w := range res.Warnings {
		w = strings.TrimSpace(w)
		if w == "" || seen[w] {
			continue
		}
		seen[w] = true
		c.printf("warning: %s\n", w)
	}
}

// installPlanAssets extracts asset action and seed views from a dry-run
// operation result (install or update).
func installPlanAssets(res *pluginmgr.OperationResult) ([]pluginmgr.AssetActionView, []pluginmgr.AssetSeedView, []pluginmgr.AssetSeedView, *hostcompat.HostProfile) {
	if res == nil {
		return nil, nil, nil, nil
	}
	if res.Plan != nil {
		if len(res.Plan.Assets) > 0 || len(res.Plan.AssetSeeds) > 0 || len(res.Plan.AssetSkipped) > 0 {
			return res.Plan.Assets, res.Plan.AssetSeeds, res.Plan.AssetSkipped, res.Plan.Host
		}
	}
	return res.Assets, res.AssetSeeds, res.AssetSkipped, res.Host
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
		fmt.Fprintln(c.out(), "usage: voicego plugin update [<name>...] [--all] [--check] [--version V] [--refresh-assets [--asset ID]... [--all-assets] [--asset-kind K] [--install-option k=v]... [--no-assets]] [--index URL|PATH] [--trust-key FILE] [--allow-unsigned] [--offline] [--no-reload] [--dry-run] [--yes] [--json]")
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
	assetOpts, oerr := parsePluginInstallOptions(p.strs("install-option"))
	if oerr != nil {
		return c.reportError(oerr)
	}
	yes := p.bool("yes") || p.bool("force")
	if p.bool("refresh-assets") && len(p.positionals) > 1 && (len(p.strs("asset")) > 0 || p.bool("all-assets") || p.str("asset-kind") != "") {
		return c.reportError(pluginUsagef("asset selection for plugin update requires a single plugin name"))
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
	interactive := c.opts.StdinTTY && c.opts.StdoutTTY && !c.opts.Global.JSON
	for _, name := range names {
		ureq := pluginmgr.UpdateRequest{
			Name: name, Version: p.str("version"), Check: p.bool("check"),
			DryRun: p.bool("dry-run"), NoReload: p.bool("no-reload"),
			DisableCheck: p.bool("no-check"),
			Assets:       p.strs("asset"), AllAssets: p.bool("all-assets"),
			NoAssets: p.bool("no-assets"), AssetKind: p.str("asset-kind"),
			AssetOptions: assetOpts, RefreshAssets: p.bool("refresh-assets"),
			Offline: p.bool("offline"), AllowUnsigned: p.bool("allow-unsigned"),
			Yes: yes, Force: p.bool("force"), Interactive: interactive,
		}
		if interactive && ureq.RefreshAssets && !ureq.DryRun && !ureq.Check && !yes && len(ureq.Assets) == 0 {
			preview := ureq
			preview.DryRun, preview.Yes, preview.Interactive = true, true, false
			plan, perr := m.Update(c.ctx, preview)
			if perr != nil {
				code := pluginmgr.ExitCode(perr)
				batch.Failed = append(batch.Failed, UpdateFailure{Name: name, Error: perr.Error(), ExitCode: code})
				if exit == 0 {
					exit = code
				}
				continue
			}
			assets, seeds, skipped, host := installPlanAssets(plan)
			if len(assets) > 0 {
				printPlanWarnings(c, plan)
				c.printf("Asset refresh plan for %s\n", plan.Engine)
				if host != nil {
					c.printf("Host: %s\n", host.Describe())
				}
				c.printAssetActions(assets, true)
				c.printAssetSeeds(seeds, skipped)
				c.printf("runtime config: existing values untouched\n")
				if !c.confirm("Refresh the selected assets?", false) {
					fmt.Fprintln(c.out(), "aborted")
					return configedit.ExitOperational
				}
			}
			ureq.Yes = true
		}
		res, uerr := m.Update(c.ctx, ureq)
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
		fmt.Fprintln(c.out(), "usage: voicego plugin remove <name> [--purge [--asset ID]... [--all-assets] [--asset-kind K] [--no-assets] [--force]] [--offline] [--allow-unsigned] [--no-reload] [--dry-run] [--yes] [--json]")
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
	if len(p.strs("install-option")) > 0 {
		return pluginUsagef("--install-option is not valid with plugin remove; use plugin asset install or update")
	}
	if !purge && (len(p.strs("asset")) > 0 || p.bool("all-assets") || p.str("asset-kind") != "" || p.bool("no-assets")) {
		return pluginUsagef("asset selection options require --purge; plain plugin remove keeps installed assets")
	}
	if len(p.strs("asset")) > 0 && (p.bool("all-assets") || p.str("asset-kind") != "") {
		return pluginUsagef("--asset cannot be combined with --all-assets or --asset-kind")
	}
	if p.bool("all-assets") && p.str("asset-kind") != "" {
		return pluginUsagef("--all-assets cannot be combined with --asset-kind")
	}
	if p.bool("no-assets") && (len(p.strs("asset")) > 0 || p.bool("all-assets") || p.str("asset-kind") != "") {
		return pluginUsagef("--no-assets cannot be combined with asset selection options")
	}
	if purge && !dryRun && !yes {
		if c.opts.StdinTTY && c.opts.StdoutTTY {
			if !c.confirm(fmt.Sprintf("Remove plugin %q and purge its managed assets and plugin state?", name), false) {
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
		Assets: p.strs("asset"), AllAssets: p.bool("all-assets"),
		NoAssets: p.bool("no-assets"), AssetKind: p.str("asset-kind"),
		Offline: p.bool("offline"), AllowUnsigned: p.bool("allow-unsigned"),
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
		if pl.Host != nil {
			c.printf("  host: %s\n", pl.Host.Describe())
		}
		if len(pl.Assets) > 0 {
			c.printAssetActions(pl.Assets, true)
		}
		if len(pl.AssetSeeds) > 0 || len(pl.AssetSkipped) > 0 {
			c.printAssetSeeds(pl.AssetSeeds, pl.AssetSkipped)
		}
		if len(pl.Assets) > 0 || len(pl.AssetSeeds) > 0 || len(pl.AssetSkipped) > 0 {
			c.printf("runtime config: existing values untouched (only absent-key seeds above)\n")
		}
	}
	if !res.DryRun && len(res.Assets) > 0 {
		if res.Host != nil {
			c.printf("Host: %s\n", res.Host.Describe())
		}
		c.printAssetActions(res.Assets, false)
	}
	if !res.DryRun && (len(res.AssetSeeds) > 0 || len(res.AssetSkipped) > 0) {
		c.printAssetSeeds(res.AssetSeeds, res.AssetSkipped)
		if len(res.Assets) == 0 {
			c.printf("runtime config: existing values untouched (only absent-key seeds above)\n")
		}
	}
	if res.DryRun && res.Plan == nil && (len(res.Assets) > 0 || len(res.AssetSeeds) > 0) {
		if res.Host != nil {
			c.printf("Host: %s\n", res.Host.Describe())
		}
		c.printAssetActions(res.Assets, true)
		c.printAssetSeeds(res.AssetSeeds, res.AssetSkipped)
	}
	if !res.DryRun && len(res.Assets) > 0 {
		c.printf("runtime config: existing values untouched (only absent-key seeds above)\n")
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

func parsePluginInstallOptions(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, item := range raw {
		idx := strings.IndexByte(item, '=')
		if idx <= 0 {
			return nil, pluginUsagef("invalid --install-option %q: expected key=value", item)
		}
		key := strings.TrimSpace(item[:idx])
		if key == "" {
			return nil, pluginUsagef("invalid --install-option %q: empty key", item)
		}
		if _, dup := out[key]; dup {
			return nil, pluginUsagef("duplicate --install-option %q", key)
		}
		out[key] = item[idx+1:]
	}
	return out, nil
}

func pluginHostReqSummary(req *hostcompat.HostRequirements) string {
	if req == nil {
		return "unknown"
	}
	parts := []string{"os=" + req.OS, "arch=" + req.Arch}
	if req.Libc != nil {
		parts = append(parts, "libc="+req.Libc.Type+">="+req.Libc.MinVersion)
	}
	if req.GLIBCXXMax != nil {
		parts = append(parts, "glibcxx>="+*req.GLIBCXXMax)
	}
	if req.KernelMin != "" {
		parts = append(parts, "kernel>="+req.KernelMin)
	}
	if len(req.BundledLibs) > 0 {
		parts = append(parts, "bundled_libs="+strings.Join(req.BundledLibs, ","))
	}
	return strings.Join(parts, " ")
}

func pluginRejectionReasons(rejections []hostcompat.Rejection) string {
	var parts []string
	for _, rej := range rejections {
		if len(rej.Unmet) == 0 {
			continue
		}
		reason := strings.Join(rej.Unmet, ", ")
		if rej.Variant != "" {
			reason = rej.Variant + ": " + reason
		}
		parts = append(parts, reason)
	}
	return strings.Join(parts, "; ")
}

func (c *pluginCLI) printAssetView(v pluginmgr.AssetView, action string) {
	line := "  " + sanitizeTerminalText(v.ID)
	if v.DisplayName != "" {
		line += " — " + sanitizeTerminalText(v.DisplayName)
	}
	var flags []string
	if v.Kind != "" {
		flags = append(flags, sanitizeTerminalText(v.Kind))
	}
	if v.AssetVersion != "" {
		flags = append(flags, sanitizeTerminalText(v.AssetVersion))
	}
	if action != "" {
		flags = append(flags, sanitizeTerminalText(action))
	}
	if v.State != "" {
		flags = append(flags, sanitizeTerminalText(v.State))
	}
	if v.Recommended {
		flags = append(flags, "recommended")
	}
	if v.Size > 0 {
		flags = append(flags, pluginHumanBytes(v.Size))
	}
	if len(flags) > 0 {
		line += " [" + strings.Join(flags, ", ") + "]"
	}
	c.printf("%s\n", line)
	if v.Description != "" {
		c.printf("    description: %s\n", sanitizeTerminalText(v.Description))
	}
	if v.Engine != "" {
		c.printf("    engine: %s\n", sanitizeTerminalText(v.Engine))
	}
	if v.Language != "" {
		c.printf("    language: %s\n", sanitizeTerminalText(v.Language))
	}
	if v.Voice != "" {
		c.printf("    voice: %s\n", sanitizeTerminalText(v.Voice))
	}
	if v.PluginVersion != "" {
		c.printf("    plugin version: %s\n", sanitizeTerminalText(v.PluginVersion))
	}
	if v.Destination != "" {
		c.printf("    destination: %s\n", v.Destination)
	}
	if v.InstallPath != "" {
		c.printf("    install_path: %s\n", v.InstallPath)
	}
	if v.RuntimeKey != "" {
		c.printf("    runtime_key: %s\n", v.RuntimeKey)
	}
	if v.License != "" || v.LicenseURL != "" || v.LicenseClass != "" {
		lic := sanitizeTerminalText(v.License)
		if v.LicenseURL != "" {
			if lic != "" {
				lic += " — "
			}
			lic += sanitizeTerminalText(v.LicenseURL)
		}
		if v.LicenseClass != "" {
			if lic != "" {
				lic += " "
			}
			lic += "[" + sanitizeTerminalText(v.LicenseClass) + "]"
		}
		c.printf("    license: %s\n", lic)
	}
	if v.SourceURL != "" || v.SourceRevision != "" || v.BuildRecipe != "" {
		src := sanitizeTerminalText(v.SourceURL)
		if v.SourceRevision != "" {
			if src != "" {
				src += " @ "
			}
			src += sanitizeTerminalText(v.SourceRevision)
		}
		if v.BuildRecipe != "" {
			if src != "" {
				src += " (" + sanitizeTerminalText(v.BuildRecipe) + ")"
			} else {
				src = sanitizeTerminalText(v.BuildRecipe)
			}
		}
		c.printf("    source: %s\n", src)
	}
	if len(v.Requires) > 0 {
		c.printf("    requires: %s\n", strings.Join(v.Requires, ", "))
	}
	c.printf("    host requirements: %s\n", sanitizeTerminalText(pluginHostReqSummary(v.HostRequirements)))
	if v.Compatible {
		c.printf("    compatible: yes\n")
	} else if reason := pluginRejectionReasons(v.Unmet); reason != "" {
		c.printf("    compatible: no (unmet: %s)\n", sanitizeTerminalText(reason))
	} else {
		c.printf("    compatible: no\n")
	}
	if len(v.InstallOptions) > 0 {
		keys := make([]string, 0, len(v.InstallOptions))
		for k := range v.InstallOptions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, sanitizeTerminalText(k)+"="+sanitizeTerminalText(fmt.Sprint(v.InstallOptions[k])))
		}
		c.printf("    install options: %s\n", strings.Join(parts, ", "))
	}
	if v.Chosen != nil {
		ch := v.Chosen
		art := fmt.Sprintf("%s/%s", sanitizeTerminalText(ch.OS), sanitizeTerminalText(ch.Arch))
		if ch.Variant != "" {
			art += " " + sanitizeTerminalText(ch.Variant)
		}
		if ch.Format != "" {
			art += " " + sanitizeTerminalText(ch.Format)
		}
		if ch.SHA256 != "" {
			sum := ch.SHA256
			if len(sum) > 12 {
				sum = sum[:12]
			}
			art += " " + sum
		}
		c.printf("    chosen: %s\n", art)
		if ch.HostRequirements != nil {
			c.printf("    chosen host requirements: %s\n", sanitizeTerminalText(pluginHostReqSummary(ch.HostRequirements)))
		}
	}
	for _, rej := range v.Rejected {
		if rej.Selected {
			continue
		}
		reason := "not selected"
		if len(rej.Unmet) > 0 {
			reason = strings.Join(rej.Unmet, "; ")
		}
		c.printf("    rejected: %s (%s)\n", sanitizeTerminalText(rej.Variant), sanitizeTerminalText(reason))
	}
	if v.CacheState != "" {
		cached := "not cached"
		if v.Cached {
			cached = "cached"
		}
		c.printf("    cache: %s (%s)\n", cached, sanitizeTerminalText(v.CacheState))
	}
	if v.Message != "" {
		c.printf("    %s\n", sanitizeTerminalText(v.Message))
	}
	for _, w := range v.Warnings {
		c.printf("    warning: %s\n", sanitizeTerminalText(w))
	}
}

func (c *pluginCLI) printAssetActions(actions []pluginmgr.AssetActionView, dry bool) {
	if len(actions) == 0 {
		return
	}
	if dry {
		fmt.Fprintln(c.out(), "Asset plan:")
	} else {
		fmt.Fprintln(c.out(), "Assets:")
	}
	for _, a := range actions {
		c.printAssetView(a.AssetView, a.Action)
	}
}

func (c *pluginCLI) printAssetSeeds(seeds, skipped []pluginmgr.AssetSeedView) {
	if len(seeds) > 0 {
		fmt.Fprintln(c.out(), "Seeds applied (one-time, absent keys only):")
		for _, sd := range seeds {
			reason := ""
			if sd.Reason != "" {
				reason = " (" + sanitizeTerminalText(sd.Reason) + ")"
			}
			c.printf("  %s = %v%s\n", sd.RuntimeKey, sd.Value, reason)
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintln(c.out(), "Seeds skipped:")
		for _, sd := range skipped {
			reason := ""
			if sd.Reason != "" {
				reason = " (" + sanitizeTerminalText(sd.Reason) + ")"
			}
			c.printf("  %s = %v%s\n", sd.RuntimeKey, sd.Value, reason)
		}
	}
}

func (c *pluginCLI) emitAssetResult(res *pluginmgr.AssetResult) error {
	if c.opts.Global.JSON {
		if err := c.writeJSON(res); err != nil {
			return err
		}
		if res.Reload != nil && res.Reload.ExitCode != 0 {
			return &pluginSilentExit{Code: res.Reload.ExitCode}
		}
		return nil
	}
	if !c.opts.Global.Quiet || res.Message != "" {
		msg := res.Message
		if msg == "" {
			msg = res.Action + " " + res.Engine
		}
		c.printf("%s\n", msg)
	}
	c.printf("Host: %s\n", res.Host.Describe())
	c.printAssetActions(res.Assets, res.DryRun)
	c.printAssetSeeds(res.Seeds, res.SeedsSkipped)
	if res.DryRun {
		c.printf("runtime config: unchanged (dry run; seeds listed above are applied only on install when keys are absent)\n")
	} else {
		c.printf("runtime config: existing values untouched (only absent-key seeds above)\n")
	}
	for _, w := range res.Warnings {
		if !c.opts.Global.Quiet {
			c.printf("warning: %s\n", w)
		}
	}
	if res.Reload != nil && !res.DryRun && res.Action != "up-to-date" {
		if res.Reload.Attempted {
			if res.Reload.Error != "" && !c.opts.Global.Quiet {
				c.eprintf("error: reload: %s\n", res.Reload.Error)
			} else {
				if res.Reload.Reason != "" {
					c.printf("reload: %s\n", res.Reload.Reason)
				}
			}
		} else if res.Reload.Skipped && res.Reload.Reason != "" && !c.opts.Global.Quiet {
			c.printf("reload skipped: %s\n", res.Reload.Reason)
		}
	}
	if res.Reload != nil && res.Reload.ExitCode != 0 {
		return &pluginSilentExit{Code: res.Reload.ExitCode}
	}
	return nil
}

func (c *pluginCLI) assetHelp() {
	fmt.Fprint(c.out(), `Usage: voicego plugin asset <subcommand> <engine> [args]

Subcommands:
  list    [engine] [--kind K] [--installed] [--compatible] [--recommended] [--language LANG] [--voice NAME] [--query TEXT] [--offline]
  install [engine] <id...|--all|--kind K|--kind K --all-of-kind|--recommended|--language LANG|--voice NAME> [--install-option k=v]... [--dry-run] [--yes]
  update  <engine> [id...] [--all] [--check] [--dry-run]
  remove  <engine> <id...> [--cascade] [--force] [--dry-run] [--yes]
  verify  <engine> [id...]

Asset commands manage only install-time asset trees, the asset ledger and
one-time absent-key config seeds. They never edit existing runtime config;
use 'voicego ctl' for runtime settings.
`)
}

func (c *pluginCLI) cmdAsset(args []string) error {
	if len(args) == 0 {
		c.assetHelp()
		return pluginUsagef("plugin asset requires a subcommand")
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		c.assetHelp()
		return nil
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.cmdAssetList(rest)
	case "install":
		return c.cmdAssetInstall(rest)
	case "update":
		return c.cmdAssetUpdate(rest)
	case "remove":
		return c.cmdAssetRemove(rest)
	case "verify":
		return c.cmdAssetVerify(rest)
	default:
		return pluginUsagef("unknown plugin asset command %q", sub)
	}
}

func (c *pluginCLI) cmdAssetList(args []string) error {
	p, err := parsePluginArgs(args, pluginAssetListSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin asset list [engine] [--kind K] [--installed] [--compatible] [--recommended] [--language LANG] [--voice NAME] [--query TEXT] [--offline] [--json]")
		return nil
	}
	if len(p.positionals) > 1 {
		return pluginUsagef("usage: voicego plugin asset list [engine] [--kind K] [--installed] [--compatible] [--recommended] [--language LANG] [--voice NAME] [--query TEXT]")
	}
	engine := ""
	if len(p.positionals) == 1 {
		engine = p.positionals[0]
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, err := pluginmgr.ListAssets(c.ctx, m, pluginmgr.AssetListRequest{
		Engine: engine, Kind: p.str("kind"),
		InstalledOnly: p.bool("installed"), Offline: p.bool("offline"),
		CompatibleOnly: p.bool("compatible"), RecommendedOnly: p.bool("recommended"),
		Language: p.str("language"), Voice: p.str("voice"), Query: p.str("query"),
		AllowUnsigned: p.bool("allow-unsigned"),
	})
	if err != nil {
		return err
	}
	if c.opts.Global.JSON {
		return c.writeJSON(res)
	}
	c.printf("Host: %s\n", res.Host.Describe())
	if len(res.Assets) == 0 {
		fmt.Fprintln(c.out(), "No assets.")
		return nil
	}
	fmt.Fprintln(c.out(), "Assets:")
	for _, v := range res.Assets {
		c.printAssetView(v, "")
	}
	return nil
}

func (c *pluginCLI) assetSelectionNeedsConfirm(what string, ids []string, dry, yes bool) (bool, error) {
	if dry || yes || len(ids) > 0 {
		return false, nil
	}
	if !c.opts.StdinTTY || !c.opts.StdoutTTY || c.opts.Global.JSON {
		return false, pluginUsagef("non-interactive asset %s selection requires explicit ids or --yes", what)
	}
	return true, nil
}

func (c *pluginCLI) cmdAssetInstall(args []string) error {
	p, err := parsePluginArgs(args, pluginAssetInstallSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin asset install [engine] <id...|--all|--kind K|--kind K --all-of-kind|--recommended|--language LANG|--voice NAME> [--install-option k=v]... [--dry-run] [--yes] [--offline] [--json]")
		return nil
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	all := p.bool("all")
	kind := p.str("kind")
	allOfKind := p.bool("all-of-kind")
	language := p.str("language")
	voice := p.str("voice")
	recommended := p.bool("recommended")
	selectorActive := all || allOfKind || kind != "" || language != "" || voice != "" || recommended
	positionals := p.positionals
	if len(positionals) == 0 {
		return pluginUsagef("asset install requires asset ids, --all, --kind K, --language, --voice, or --recommended")
	}
	engine := ""
	ids := positionals
	if selectorActive {
		engine, ids = positionals[0], positionals[1:]
	} else if len(positionals) > 1 {
		if names, lerr := pluginmgr.ListLedgerNames(m.Paths); lerr == nil {
			for _, name := range names {
				if name == positionals[0] {
					engine, ids = positionals[0], positionals[1:]
					break
				}
			}
		}
	}
	if len(ids) > 0 && (all || allOfKind || kind != "" || language != "" || voice != "" || recommended) {
		return pluginUsagef("explicit asset ids cannot be combined with --all, --kind, selectors or --recommended")
	}
	if all && (allOfKind || kind != "") {
		return pluginUsagef("--all cannot be combined with --kind or --all-of-kind")
	}
	if allOfKind && kind == "" {
		return pluginUsagef("--all-of-kind requires --kind")
	}
	if recommended && (all || allOfKind) {
		return pluginUsagef("recommended selection cannot be combined with --all or --all-of-kind")
	}
	if len(ids) == 0 && !all && !allOfKind && kind == "" && language == "" && voice == "" && !recommended {
		return pluginUsagef("asset install requires asset ids, --all, --kind K, --language, --voice, or --recommended")
	}
	opts, oerr := parsePluginInstallOptions(p.strs("install-option"))
	if oerr != nil {
		return oerr
	}
	dry := p.bool("dry-run")
	yes := p.bool("yes") || p.bool("force")
	needConfirm, cerr := c.assetSelectionNeedsConfirm("install", ids, dry, yes)
	if cerr != nil {
		return cerr
	}
	req := pluginmgr.AssetInstallRequest{
		Engine: engine, Assets: ids, All: all, AllOfKind: allOfKind, Kind: kind,
		RecommendedOnly: recommended, Language: language, Voice: voice,
		InstallOptions: opts, DryRun: dry, Yes: yes || len(ids) > 0,
		Offline: p.bool("offline"), AllowUnsigned: p.bool("allow-unsigned"),
		NoReload: p.bool("no-reload"), Force: p.bool("force"),
	}
	if dry || yes || len(ids) > 0 {
		res, ierr := pluginmgr.InstallAssets(c.ctx, m, req)
		if ierr != nil {
			return ierr
		}
		return c.emitAssetResult(res)
	}
	planReq := req
	planReq.DryRun = true
	plan, perr := pluginmgr.InstallAssets(c.ctx, m, planReq)
	if perr != nil {
		return perr
	}
	planEngine := plan.Engine
	if planEngine == "" {
		planEngine = engine
	}
	if !c.opts.Global.JSON {
		c.printf("Asset install plan for %s\n", sanitizeTerminalText(planEngine))
		c.printf("Host: %s\n", plan.Host.Describe())
		c.printAssetActions(plan.Assets, true)
		c.printAssetSeeds(plan.Seeds, plan.SeedsSkipped)
		c.printf("runtime config: existing values untouched except absent-key seeds\n")
	}
	if needConfirm {
		if !c.confirm("Install the selected assets?", false) {
			fmt.Fprintln(c.out(), "aborted")
			return &pluginSilentExit{Code: configedit.ExitOperational}
		}
		req.Yes = true
	}
	res, ierr := pluginmgr.InstallAssets(c.ctx, m, req)
	if ierr != nil {
		return ierr
	}
	return c.emitAssetResult(res)
}

func (c *pluginCLI) cmdAssetUpdate(args []string) error {
	p, err := parsePluginArgs(args, pluginAssetUpdateSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin asset update <engine> [id...] [--all] [--check] [--dry-run] [--yes] [--offline] [--json]")
		return nil
	}
	if len(p.positionals) < 1 {
		return pluginUsagef("usage: voicego plugin asset update <engine> [id...] [--all] [--check]")
	}
	engine, ids := p.positionals[0], p.positionals[1:]
	all := p.bool("all")
	if all && len(ids) > 0 {
		return pluginUsagef("explicit asset ids cannot be combined with --all")
	}
	if !all && len(ids) == 0 {
		return pluginUsagef("asset update requires asset ids or --all")
	}
	dry := p.bool("dry-run") || p.bool("check")
	yes := p.bool("yes") || p.bool("force")
	needConfirm, cerr := c.assetSelectionNeedsConfirm("update", ids, dry, yes)
	if cerr != nil {
		return cerr
	}
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	confirmed := false
	if needConfirm {
		if !c.confirm("Update the selected assets?", false) {
			fmt.Fprintln(c.out(), "aborted")
			return &pluginSilentExit{Code: configedit.ExitOperational}
		}
		confirmed = true
	}
	req := pluginmgr.AssetUpdateRequest{
		Engine: engine, Assets: ids, All: all, Check: p.bool("check"), DryRun: dry,
		Yes: yes || confirmed || len(ids) > 0, Offline: p.bool("offline"),
		AllowUnsigned: p.bool("allow-unsigned"), NoReload: p.bool("no-reload"),
		Force: p.bool("force"),
	}
	res, ierr := pluginmgr.UpdateAssets(c.ctx, m, req)
	if ierr != nil {
		return ierr
	}
	return c.emitAssetResult(res)
}

func (c *pluginCLI) cmdAssetRemove(args []string) error {
	p, err := parsePluginArgs(args, pluginAssetRemoveSpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin asset remove <engine> <id...> [--cascade] [--force] [--dry-run] [--yes] [--offline] [--json]")
		return nil
	}
	if len(p.positionals) < 2 {
		return pluginUsagef("usage: voicego plugin asset remove <engine> <id...>")
	}
	engine, ids := p.positionals[0], p.positionals[1:]
	dry := p.bool("dry-run")
	yes := p.bool("yes") || p.bool("force")
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, ierr := pluginmgr.RemoveAssets(c.ctx, m, pluginmgr.AssetRemoveRequest{
		Engine: engine, Assets: ids, Cascade: p.bool("cascade"), Force: p.bool("force"),
		DryRun: dry, Yes: yes || len(ids) > 0, Offline: p.bool("offline"),
		AllowUnsigned: p.bool("allow-unsigned"), NoReload: p.bool("no-reload"),
	})
	if ierr != nil {
		return ierr
	}
	return c.emitAssetResult(res)
}

func (c *pluginCLI) cmdAssetVerify(args []string) error {
	p, err := parsePluginArgs(args, pluginAssetVerifySpec)
	if err != nil {
		return err
	}
	if err := applyPluginGlobals(p, &c.opts); err != nil {
		return err
	}
	if p.bool("help") {
		fmt.Fprintln(c.out(), "usage: voicego plugin asset verify <engine> [id...] [--json]")
		return nil
	}
	if len(p.positionals) < 1 {
		return pluginUsagef("usage: voicego plugin asset verify <engine> [id...]")
	}
	engine, ids := p.positionals[0], p.positionals[1:]
	m, err := c.manager(p)
	if err != nil {
		return err
	}
	res, ierr := pluginmgr.VerifyAssets(c.ctx, m, pluginmgr.AssetVerifyRequest{Engine: engine, Assets: ids})
	if ierr != nil {
		return ierr
	}
	if c.opts.Global.JSON {
		if werr := c.writeJSON(res); werr != nil {
			return werr
		}
	} else {
		c.printf("Host: %s\n", res.Host.Describe())
		if len(res.Assets) == 0 {
			fmt.Fprintln(c.out(), "No assets installed.")
		}
		for _, v := range res.Assets {
			line := fmt.Sprintf("  %s\t%s\t%s", sanitizeTerminalText(v.ID), sanitizeTerminalText(v.State), sanitizeTerminalText(v.Path))
			c.printf("%s\n", line)
			if v.Message != "" {
				c.printf("    %s\n", v.Message)
			}
		}
	}
	if !res.OK {
		return &pluginSilentExit{Code: configedit.ExitConflict}
	}
	return nil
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
	available := ""
	if res.Catalog != nil {
		if res.Catalog.Selected != nil && res.Catalog.Selected.PluginVersion != "" {
			available = res.Catalog.Selected.PluginVersion
		} else if res.Catalog.LatestCompatible != "" {
			available = res.Catalog.LatestCompatible
		} else if len(res.Catalog.Versions) > 0 {
			available = res.Catalog.Versions[0].Version
		}
	}
	if available == "" {
		available = "none"
	}
	c.printf("Available: %s\n", sanitizeTerminalText(available))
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
		fmt.Fprintln(c.out(), "Voices:")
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
	if res.Host != nil {
		c.printf("Host: %s\n", res.Host.Describe())
	}
	if !res.CompatibilityKnown {
		c.printf("Host requirements: unknown\n")
		c.printf("Compatible: unknown\n")
	} else if res.HostRequirements != nil || len(res.Unmet) > 0 || res.Compatible {
		c.printf("Host requirements: %s\n", sanitizeTerminalText(pluginHostReqSummary(res.HostRequirements)))
		if res.Compatible {
			c.printf("Compatible: yes\n")
		} else if reason := pluginRejectionReasons(res.Unmet); reason != "" {
			c.printf("Compatible: no (unmet: %s)\n", sanitizeTerminalText(reason))
		} else {
			c.printf("Compatible: no\n")
		}
	}
	if len(res.Assets) > 0 {
		fmt.Fprintln(c.out(), "Assets:")
		for _, av := range res.Assets {
			c.printAssetView(av, "")
		}
	} else if res.AssetCount == 0 && res.Catalog != nil {
		fmt.Fprintln(c.out(), "Assets: none")
	}
	if res.License != "" || res.LicenseURL != "" || res.LicenseClass != "" ||
		res.SourceURL != "" || res.SourceRevision != "" || res.BuildRecipe != "" || res.Size > 0 {
		fmt.Fprintln(c.out(), "License & provenance:")
		if res.License != "" || res.LicenseURL != "" || res.LicenseClass != "" {
			lic := sanitizeTerminalText(res.License)
			if res.LicenseURL != "" {
				if lic != "" {
					lic += " — "
				}
				lic += sanitizeTerminalText(res.LicenseURL)
			}
			if res.LicenseClass != "" {
				if lic != "" {
					lic += " "
				}
				lic += "[" + sanitizeTerminalText(res.LicenseClass) + "]"
			}
			c.printf("  License: %s\n", lic)
		}
		if res.SourceURL != "" || res.SourceRevision != "" || res.BuildRecipe != "" {
			src := sanitizeTerminalText(res.SourceURL)
			if res.SourceRevision != "" {
				if src != "" {
					src += " @ "
				}
				src += sanitizeTerminalText(res.SourceRevision)
			}
			if res.BuildRecipe != "" {
				if src != "" {
					src += " (" + sanitizeTerminalText(res.BuildRecipe) + ")"
				} else {
					src = sanitizeTerminalText(res.BuildRecipe)
				}
			}
			c.printf("  Source: %s\n", src)
		}
		if res.Size > 0 {
			c.printf("  Size: %s\n", pluginHumanBytes(res.Size))
		}
	}
	if len(res.Licenses) > 0 {
		for _, lic := range res.Licenses {
			c.printf("License file: %s\n", lic.Path)
		}
	}
	if len(res.Rejected) > 0 || len(res.Unmet) > 0 {
		fmt.Fprintln(c.out(), "Rejected artifacts:")
		printed := map[string]bool{}
		for _, group := range [][]hostcompat.Rejection{res.Unmet, res.Rejected} {
			for _, rej := range group {
				if rej.Selected {
					continue
				}
				reason := "not selected"
				if len(rej.Unmet) > 0 {
					reason = strings.Join(rej.Unmet, "; ")
				}
				key := rej.Variant + "\x00" + reason
				if printed[key] {
					continue
				}
				printed[key] = true
				c.printf("  %s: %s\n", sanitizeTerminalText(rej.Variant), sanitizeTerminalText(reason))
			}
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
