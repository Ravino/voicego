# Shell completion design — voicego v2.7.2

Status: proposed design, no implementation. No ADR: this is a local, reversible
CLI feature with no new dependency, wire contract or daemon boundary. Record it
in `docs/CLI.md` and `CHANGELOG.md`; do not change `voicegod` or any plugin ABI.

Scope inspected at HEAD `77977a4`: `cmd/voicego/main.go`, `cmd/voicego/plugin.go`,
`internal/ctl/commands.go`, `internal/ctl/options.go`, `internal/ctl/resolve.go`,
`internal/config/schema/schema.go`, `internal/pluginmgr/{views,ledger}.go`,
`Makefile`, `docs/CLI.md`.

## 1. Decision

Use a hidden `voicego __complete` subcommand that returns a small line protocol;
`voicego completion bash|zsh|fish` prints one embedded script per shell that
calls `__complete` and maps its output to the shell's native completion API.

The command grammar is declarative, split by owner:

- a pure, dependency-free engine and the three scripts live in a new
  `internal/complete` package;
- the `ctl` subtree and its read-only local providers live in
  `internal/ctl/completion.go` next to the `ctl` parsers;
- the top-level and `plugin` subtrees live in `cmd/voicego/completion*.go` next
  to `plugin.go`.

Completion never contacts the daemon, never opens SSIP, never fetches a catalog,
never spawns a plugin or engine, and never writes a file. Dynamic candidates
come only from local schema/config files and the local plugin ledger. Failure
or timeout of any provider yields no dynamic candidates; the static grammar
still completes.

## 2. User-facing contract

```
voicego completion bash|zsh|fish
```

- Exactly one shell argument (`bash`, `zsh`, `fish`, lowercase) is required.
- Success: the complete script is written to stdout, byte-for-byte identical to
  the embedded asset, LF endings, one trailing newline, no color/ANSI, no
  banner and no diagnostics. Exit 0.
- `-h`/`--help` anywhere (or `voicego help completion`, if added to the top-level
  help dispatch): usage to stdout, exit 0.
- Missing shell, extra argument, unknown flag or unknown shell: one error line
  and usage hint to stderr, empty stdout, exit 2 (the CLI's `ExitUsage`). Example:
  `error: unknown shell "pwsh" (want bash, zsh or fish)`.
- Leading global flags accepted by `runMain` (`--json`, `--quiet`, `--color`,
  `--no-color`, `--config`) do not change completion output; `completion` is a
  script printer, not a ctl operation. They are ignored, not rejected.
- A stdout write error is operational exit 1, as elsewhere in the CLI.
- `completion` is listed in `writeMainUsage`; `__complete` is hidden from all
  usage text and from itself.

Installation is deliberately not automated. Do not edit shell rc files, do not
add a `make install-completions` target, and do not change release scripts: the
scripts are already inside the binary. `docs/CLI.md` documents `source <(...)`,
`eval "$(...)"`, `| source`, and the standard persistent paths
(`~/.local/share/bash-completion/completions/voicego`,
`~/.config/fish/completions/voicego.fish`, a zsh `_voicego` in `$fpath`).
Scripts expect `voicego` on `PATH`; no environment override is added.

## 3. Hidden protocol

Scripts invoke:

```
voicego __complete --shell=<bash|zsh|fish> --current=<prefix> -- <word>...
```

- `<word>...` are complete words **before** the cursor, after the `voicego`
  program name, in command-line order. They may include empty strings, flags,
  `--` and quoted-then-dequoted tokens. The current word is passed separately so
  an empty current word, a leading `-`, or a trailing word after a `--`
  terminator is unambiguous. Words after the cursor are omitted: the script
  passes only the text before the cursor in the current word.
- `--shell` and `--current` use the inline `=` form so empty and hyphen-leading
  values survive argv parsing. The first `=` splits name and value. `--` before
  words is mandatory and ends protocol-option parsing.
- A valid invocation always exits 0 and always prints a protocol response, even
  when there are no candidates, config is missing/invalid, a provider fails, or
  an internal recover catches a panic. No stderr is written on valid
  invocations. Malformed protocol input (missing `--`, bad/missing shell) is a
  usage error: stderr, exit 2, no stdout protocol; scripts never send it.

Response on stdout:

```
# vgc1 <directive>
<value>[\t<description>]
...
```

- The first line is always the versioned header, never a candidate. `<directive>`
  is `none` or `file`. `file` means native shell path completion is also valid
  at this point; the script adds paths filtered by the current prefix alongside
  any candidates. `none` means only the listed candidates are valid.
- Every subsequent line is one candidate. The first tab separates value and
  optional description; description is omitted with no trailing tab when empty.
  Bash ignores descriptions; zsh and fish display them.
- Values are deduplicated and sorted bytewise; descriptions are the first
  candidate's description. Cap dynamic output at 256 candidates only if needed
  (current schema/config sizes are far below that); static candidates are never
  truncated.
- Values are restricted to a conservative insertion-safe set containing letters,
  digits and `.` `_` `-` `/` `:` `@` `+` `=` (flags include leading `-`).
  Candidates outside the set (whitespace, quotes, backslashes, `$`, backticks,
  glob characters, control characters) are dropped, never escaped. Generated
  grammar values already satisfy this; unusual config/plugin/voice names are
  omitted. Descriptions are sanitized to one line with no tab/CR/LF/control
  characters and bounded (about 120 runes). Paths are never generated as
  candidates; they use `file`, so spaces and shell metacharacters in paths are
  handled by the shell's own completion/quoting.
- The engine filters candidates by the current prefix. For an inline
  `--flag=value`, it matches against the value part and returns complete
  `--flag=value` tokens (see shell mapping below). Pressing Tab with current
  word exactly `--` matches flag names; a committed `--` in `<word>...` is the
  parser's terminator and disables flag suggestions.

## 4. Grammar walker

A pure walker in `internal/complete` parses `<word>...` against the node tree
and decides what the current word can be:

1. Flags are recognized only where the real parser recognizes them. This is
   intentionally stricter than "global flags everywhere": top-level before a
   command, at `ctl` before its verb, after a leaf `ctl` command, at `plugin`
   before its verb, and after a leaf `plugin` verb. `ctl engine`/`ctl endpoint`
   groups do **not** accept flags between the group and its verb (their
   dispatchers inspect `args[0]`); only their verbs do. `ctl console` does not
   accept `--config` after the word `console`. `-h`/`--help` is accepted where
   the existing dispatcher accepts it.
2. Long flags support `--flag`, `--flag=value` and `--flag value`; short `-h`
   is an alias for `--help`. Unknown flags stop useful completion (no
   suggestions) rather than guessing.
3. Global flags are inherited where accepted: `--json`, `--quiet`,
   `--color` (enum `auto|always|never`), `--no-color`, `--config` (path),
   `--help`. Already-used flags are suppressed, including flags used before
   descending into a subcommand (all current flags are single-use; last-wins
   `--config` still need not be repeated).
4. `--config` scope is contextual and must be tracked separately from the file
   path used by config-aware providers:
   - before a command, at `ctl`/`plugin` level, and after leaves that allow
     globals, `--config` is the root config path;
   - after `ctl engine add`, `--config` is that command's engine config path
     (`allowConfig=false` in `internal/ctl/commands.go:1411`), not the root;
   - the last applicable global `--config` wins, then `VOICEGO_CONFIG`, then
     runtime/user/system resolution, matching `resolveTarget`.
   Providers receive that root path; they do not parse flags themselves.
5. `--` as a committed word disables flags; subsequent words are positionals.
   Positional providers may still run. A value-taking flag consumes the next
   word even if it starts with `-`.
6. Aliases are recognized during the walk (`plugin uninstall`, engine
   `output_module`, `-h`). Canonical names are advertised; `uninstall` is also
   advertised because it is documented as a first-class spelling in the plugin
   usage.
7. Node shapes: a command node has children, flags accepted at that node, and
   positional slots (index, repeat/max, provider). A leaf with both flags and
   positionals unions both candidate sets and filters by prefix; if the current
   word starts with `-` and no terminator was seen, only flags are offered.
   Wrong arity/extra positional yields no candidates (flags still allowed).
8. No positional is treated as a file unless explicitly declared; path flags
   return `file`. Inline path values (`--config=pa`) are supported best-effort;
   separate-word values (`--config pa`) are the guaranteed form.

## 5. Command tree and dynamic scope

Static metadata covers commands, verbs, aliases, flags, show sections, flag
enums, and help/summary text. Derive enum values from existing authorities
where possible: endpoint kinds and output modules from `schema.OutputKinds()`
(`internal/config/schema/schema.go:828`), selector keys/descriptions/enums from
`schema.Root`, and all config selectors from the same metadata used by
`cfg`/`ctl`. Extract the few inline literals shared with parsers (show
sections, `--load eager|lazy`, `--validate strict|warn`) into package-level
lists used by both validation and completion.

### v1 dynamic providers (local, read-only)

- **Config selectors and keys** for `ctl get|set|unset|edit`: schema paths plus
  concrete engine/endpoint names from a best-effort read of the resolved root
  config. Validate parser restrictions in the provider (e.g. `edit` rejects
  endpoint and read-only selectors) so completion does not advertise selectors
  the command rejects.
- **Endpoint selectors** for `ctl endpoint show|set`: endpoint IDs and keys from
  `schema.OutputTable(kind)` for the loaded endpoint's kind.
- **`ctl set` value** (and `endpoint set` value): if the selector resolves to a
  schema enum or boolean, offer enum values/`true|false`; if `KindPath`, return
  `file`. Other values stay free-form.
- **Engine names**: configured engine stanzas plus installed plugin ledger names
  for `ctl engine enable|disable|remove`, `ctl engine add <name>`,
  `ctl voices <engine>`, and `ctl endpoint remove --force-default` endpoint IDs
  from loaded endpoints.
- **Installed plugin names**: ledger names for `plugin info|remove|rollback`
  and `plugin update [<name>...]`. Use `pluginmgr.ListLedgerNames` plus a
  read-only config load; do **not** call `pluginmgr.Manager.List`, catalog
  downloads, discovery that may run helpers, or any SSIP client.
- **File fallback** (`file`) for: global/command `--config` where applicable,
  `ctl engine add --config`, `ctl endpoint add --path`, `plugin install --file`,
  `plugin install/update --trust-key`. `--index` is URL-or-path and stays
  free-form. `--wait`, `--variant`, `--version`, hook names and catalog versions
  have no provider.
- **Static enums**: `ctl show` positional and `--section`; `--load`; `--validate`;
  `--kind`; `--output-module`; `--color`; `completion` shell names.

### Explicitly deferred

- Live SSIP engine/voice/language candidates. `ctl voices` and `ctl status`
  already take no language/voice positional; completing from a stopped or
  production daemon is a latency and safety liability. Engine names come from
  config+ledger instead. Revisit only behind an opt-in with a hard timeout.
- Catalog searches, available plugin names, versions, variants, and remote
  index data. They are network operations and must never run on Tab.
- Backup IDs for `ctl revert` and arbitrary unknown config keys; cheap to add
  later, not needed for the first cut.
- Completion scripts for shells beyond bash/zsh/fish; `completion <shell>` makes
  adding one additive without protocol changes.

Note: `writeCtlUsage` lists `ctl version`, but `dispatch` has no `version` case
(`internal/ctl/commands.go:225-286`). Completion must advertise only accepted
grammar; do not add `ctl version` unless the command is actually wired.

## 6. Sync with hand-rolled parsers (no big refactor)

The parsers remain authoritative. To prevent a second flag list from drifting:

1. Mechanical extraction only: move each inline `flagSpec{...}` in
   `internal/ctl/commands.go` and each `pluginFlagSpec{...}` in
   `cmd/voicego/plugin.go` into package-level variables beside the command and
   pass the variable to `parseVerb`/`parsePluginArgs`. No parsing behavior
   changes.
2. Build completion flag lists from those same variables, attaching summaries,
   value sources and aliases in a separate presentation table. A test asserts
   every parser flag key has exactly one presentation entry and vice versa.
3. Keep command/verb tables in the same package as their dispatcher. Tests
   invoke the real dispatcher with each advertised verb and with each advertised
   flag plus `--help` (which parses flags before returning), asserting no
   "unknown command/flag" error and no side effects. Tests run with an isolated
   `EUID`, config and environment.
4. `plugin.go` registers its completion node in `init()` next to
   `registerCommand`. The top-level tree merges built-in nodes plus registered
   nodes; a custom command without a completion node still appears as a bare
   name with no deeper candidates, and a test asserts every `customCommands`
   entry has a node. Future commands must register both.

Providers run only when their slot is being completed, lazily load the config
at most once per invocation, use `context` checks, and swallow every error into
empty candidates. They call read-only APIs (`config.Load`, `resolveTarget`'s
path logic, `schema`, `pluginmgr.ListLedgerNames`, `configedit` backups only if
added). No `Service` mutation, lock, reload, SSIP call or `pluginmgr.New` catalog
path is reachable from `__complete`.

`__complete` wraps generation in a local recover (or the repo's panic
containment without logging to the user) and never prints a stack trace. It
writes nothing to stderr and returns exit 0 on any generation failure.

## 7. Shell scripts

All three scripts are static embedded assets (no generated-per-invocation text,
no `eval` of candidate data, no dependency on bash-completion). They discard
the helper's stderr, treat an empty/failed response as "no candidates", and
read the header before any candidates. Candidate values are assigned directly
to shell arrays / printed as fish lines; they are never passed through
`compgen -W`, glob expansion or `eval`.

- **bash** (`complete -F _voicego_complete voicego`):
  - Reconstruct logical words from `COMP_WORDS[1..COMP_CWORD]`, collapsing the
    bash `COMP_WORDBREAKS` split for `--flag` `=` `value`; if
    `_get_comp_words_by_ref` is available it may be used, but it is not
    required. Pass committed words and the prefix before the cursor.
  - Split candidate lines at the first tab; ignore descriptions. Populate
    `COMPREPLY` with the replacement values. When the current readline word is
    the value part after a wordbreak `=`, strip the `--flag=` prefix from full
    candidates so readline keeps the text before `=`. For `file`, append
    `compgen -f -- "$prefix"` and request `compopt -o filenames` so spaces are
    quoted by readline. Suppress errors. No path globbing outside `compgen -f`.
  - Requires bash 4+; no `compgen -W` on dynamic values.
- **zsh** (`#compdef voicego`, `_voicego`):
  - Use `words`, `CURRENT`, `PREFIX`; committed args are `words[2,CURRENT-1]`.
    Pass the prefix before the cursor as `--current`.
  - Parse header/candidates; split at first tab; add candidates with
    `compadd -d displays -a values` (avoid `_describe` colon parsing). For
    `file`, call `_files`; when `PREFIX` is an inline `--flag=value`, split the
    known prefix with `compset -P '--*='` before `_files` so native paths
    complete after `=`.
  - Register with `compdef _voicego voicego`, guarded so the same file works
    both from `$fpath` and via `eval` after `compinit`; do not run `compinit`.
- **fish** (`complete -c voicego -f -a '(__voicego_complete)'`):
  - Use `commandline -opc` for committed tokens (drop the command token) and
    `commandline -ct` for the current prefix. Pass the prefix separately.
  - Print each candidate as `value<TAB>description` so fish shows descriptions
    and performs its own escaping. For `file`, invoke fish's path completion
    helper (`__fish_complete_path`) for the value prefix; for inline
    `--flag=value`, prefix returned paths with `--flag=` so the whole token is
    replaced. If the helper is unavailable in an old fish, return candidates
    only. Re-sourcing replaces the prior registration idempotently.

Bash-only behaviors (wordbreak `=`, `compopt -o filenames`) are covered by
automated tests; zsh/fish syntax and behavioral tests run when the binaries are
present and skip otherwise. Scripts should also be checked manually against
interactive completion before release.

## 8. File plan

New:

- `internal/complete/`: pure spec types, grammar walker, protocol encode/decode,
  candidate filtering/sanitization, embedded scripts and tests. No ctl/config/
  plugin imports.
- `internal/ctl/completion.go`: ctl node tree, shared enum extraction, read-only
  local providers (selectors, keys, engines, endpoints, values).
- `cmd/voicego/completion.go`: `completion` command, `__complete` handler,
  top-level tree, built-in nodes and help text.
- `cmd/voicego/completion_plugin.go`: plugin node tree and local plugin-name
  provider.
- Tests: `internal/complete/*_test.go`, `internal/ctl/completion_test.go`,
  `cmd/voicego/completion_test.go`, shell integration test (bash; zsh/fish
  optional).

Modified:

- `internal/ctl/commands.go` (flag-spec extraction; shared enum lists).
- `cmd/voicego/plugin.go` (flag-spec extraction; completion registration).
- `cmd/voicego/main.go` (dispatch `completion`/`__complete`, usage line,
  optional `help completion`).
- `docs/CLI.md` (completion section and synopsis/help references).
- `CHANGELOG.md` (v2.7.2 entry).

No changes to `go.mod`, `voicegod`, plugin API, sinks, transports, Makefile
install targets, or release scripts. No ADR.

## 9. Tests and validation metrics

Unit (pure engine):

- Every command/verb/alias/flag resolution case, including globals before and
  after commands, `ctl engine list --json` versus rejected `ctl engine --json
  list`, `--config` before/after/`engine add` local path, inline
  `--flag=value`, `--` terminator, repeated flags suppression, missing value,
  unknown flag, empty current word, prefix filtering, arity exhaustion.
- Protocol: header/directive, tab descriptions, drop unsafe values, sanitize
  descriptions, sorted/deduped output, valid invocation always exit 0 and no
  stderr, malformed invocation exit 2, panic recovery.
- Dynamic provider tests with `internal/ctl/helpers_test.go` fixtures: schema
  keys, concrete engine/endpoint names, plugin ledger names, enum/bool values,
  path directive, invalid/missing config returns empty, no mocks of filesystem
  writes, no SSIP/daemon socket touched, no catalog/network calls. Compare
  config directory/ledger hashes before and after `__complete`.
- Drift: parser-spec/presentation table bijection; every advertised verb/flag
  accepted by the real parser with `--help`; advertised set has no invalid
  entries. Add an explicit fixture list of all known verbs so a new parser verb
  missing from completion fails the test.
- CLI contract: `completion` scripts equal embedded assets and contain only the
  script; missing/unknown shell exit 2; help exit 0; `--json`/color/quiet before
  `completion` do not alter stdout; hidden command absent from help.

Shell and integration:

- `bash -n` on the emitted bash script; `zsh -n` and `fish --no-execute` when
  installed. Behavioral bash test sources the script with a stub `voicego` in a
  temporary `PATH` (protocol fixtures) and checks: flag/subcommand completion,
  `--kind=al`, `--` terminator, descriptions ignored, file fallback results and
  quoting of a path with a space, failure path silent. zsh/fish equivalents are
  conditional on binaries; at least one manual live test of all three before
  release.
- Invocation latency: benchmark `__complete` with a representative config
  (no daemon) on the local SSD. Acceptance target p95 <= 100 ms and max <= 150 ms;
  static command completion should be well under 50 ms. No goroutine or network
  syscalls, no subprocesses, no daemon socket connect. Output deterministic
  across runs.

## 10. Risks and open questions

- **Bash wordbreaks/quoting** are the main correctness risk. The safe-value
  allowlist, `=` reconstruction, native `compgen -f` fallback and bash
  behavioral tests contain it; exotic quoted prefixes remain shell-native path
  territory and are deliberately not generated by Go.
- **Parser drift for verbs** remains a review concern even with flag-spec
  sharing; tests catch advertised-but-invalid entries, not an unadvertised new
  verb. Co-locating tables and the explicit verb-list test are the mitigation.
- **Shell helper availability**: zsh requires `compinit` for `compdef` (documented
  setup) and fish uses an internal path helper; syntax/behavior tests may skip
  where shells are not installed. Interactive smoke testing is required for
  release.
- **Dynamic data is best-effort**: invalid root config, root-without-config
  policy, missing ledger or daemon-only engines/voices simply yield fewer
  candidates, never an error. Live SSIP and catalog data are intentionally out
  of scope for v2.7.2; users still get static grammar and local names.
- **No install automation** means users must source or save the script
  themselves; this is intentional to avoid touching shell configuration.
