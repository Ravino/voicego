package main

import (
	"context"
	"sort"

	"voicego/internal/complete"
	"voicego/internal/ctl"
)

type pluginCompletionKind int

const (
	pluginCompletionBool pluginCompletionKind = iota
	pluginCompletionString
	pluginCompletionFile
	pluginCompletionColor
)

type pluginCompletionPresentation struct {
	description string
	kind        pluginCompletionKind
}

// pluginCompletionPresentations supplies summaries and value sources for the
// flags in the plugin parser specs. A test asserts a bijection with every
// pluginFlagSpec key.
var pluginCompletionPresentations = map[string]pluginCompletionPresentation{
	"json":           {description: "Emit JSON output", kind: pluginCompletionBool},
	"quiet":          {description: "Suppress non-essential text output", kind: pluginCompletionBool},
	"color":          {description: "Colorize output: auto, always or never", kind: pluginCompletionColor},
	"no-color":       {description: "Disable color output (same as --color=never)", kind: pluginCompletionBool},
	"config":         {description: "Root config file path", kind: pluginCompletionFile},
	"help":           {description: "Show help", kind: pluginCompletionBool},
	"offline":        {description: "Use verified offline caches only", kind: pluginCompletionBool},
	"index":          {description: "Override catalog source (URL or path)", kind: pluginCompletionString},
	"trust-key":      {description: "Trusted catalog/publisher public key file", kind: pluginCompletionFile},
	"allow-unsigned": {description: "Permit unsigned catalogs or bundles", kind: pluginCompletionBool},
	"installed":      {description: "Show only installed plugins", kind: pluginCompletionBool},
	"available":      {description: "Show only available plugins", kind: pluginCompletionBool},
	"file":           {description: "Local plugin bundle file", kind: pluginCompletionFile},
	"version":        {description: "Catalog version or version constraint", kind: pluginCompletionString},
	"variant":        {description: "Artifact variant", kind: pluginCompletionString},
	"no-check":       {description: "Skip engine conformance checks", kind: pluginCompletionBool},
	"no-reload":      {description: "Skip notifying a running daemon", kind: pluginCompletionBool},
	"dry-run":        {description: "Show planned changes without applying them", kind: pluginCompletionBool},
	"asset":          {description: "Install or update a catalog asset (repeatable)", kind: pluginCompletionString},
	"all-assets":     {description: "Install or update all catalog assets", kind: pluginCompletionBool},
	"no-assets":      {description: "Skip catalog asset install or update", kind: pluginCompletionBool},
	"asset-kind":     {description: "Limit assets to one plugin-declared kind", kind: pluginCompletionString},
	"install-option": {description: "Set a data-only asset install option key=value", kind: pluginCompletionString},
	"refresh-assets": {description: "Refresh catalog assets for the plugin", kind: pluginCompletionBool},
	"kind":           {description: "Limit assets to one plugin-declared kind", kind: pluginCompletionString},
	"all-of-kind":    {description: "Select every asset of the given kind", kind: pluginCompletionBool},
	"cascade":        {description: "Also remove assets that depend on this asset", kind: pluginCompletionBool},
	"yes":            {description: "Confirm destructive prompts", kind: pluginCompletionBool},
	"force":          {description: "Force confirmation of destructive changes", kind: pluginCompletionBool},
	"wait":           {description: "Reload wait timeout (duration)", kind: pluginCompletionString},
	"no-wait":        {description: "Do not wait for reload outcome", kind: pluginCompletionBool},
	"all":            {description: "Update all installed plugins", kind: pluginCompletionBool},
	"check":          {description: "Report available updates only", kind: pluginCompletionBool},
	"purge":          {description: "Also delete the engine config", kind: pluginCompletionBool},
}

func pluginCompletionFlags(spec pluginFlagSpec) []complete.Flag {
	keys := make([]string, 0, len(spec))
	for k := range spec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	flags := make([]complete.Flag, 0, len(keys))
	for _, name := range keys {
		p := pluginCompletionPresentations[name]
		f := complete.Flag{
			Name:        name,
			Description: p.description,
			TakesValue:  spec[name],
		}
		if name == "help" {
			f.Short = "h"
		}
		if name == "config" {
			f.GlobalConfig = true
		}
		if f.TakesValue {
			switch p.kind {
			case pluginCompletionColor:
				f.Value = &complete.Value{Candidates: []complete.Candidate{
					{Value: "auto"}, {Value: "always"}, {Value: "never"},
				}}
			case pluginCompletionFile:
				f.Value = &complete.Value{File: true}
			default:
				f.Value = &complete.Value{}
			}
		}
		flags = append(flags, f)
	}
	return flags
}

func pluginCompletionNamesProvider(opts ctl.Options) complete.Provider {
	return func(ctx context.Context, call complete.Call) complete.Result {
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return complete.Result{}
		}
		names := ctl.CompletionEngineNames(ctx, opts, call.ConfigPath)
		cands := make([]complete.Candidate, 0, len(names))
		for _, name := range names {
			cands = append(cands, complete.Candidate{
				Value:       name,
				Description: "Installed plugin or configured engine",
			})
		}
		return complete.Result{Candidates: cands}
	}
}

func pluginCompletionNode(opts ctl.Options) *complete.Node {
	names := pluginCompletionNamesProvider(opts)
	positional := func(name, description string, min, max int, value complete.Value) complete.Positional {
		return complete.Positional{Name: name, Description: description, Min: min, Max: max, Value: value}
	}
	return &complete.Node{
		Name:        "plugin",
		Description: "Install and manage engine plugins",
		Flags:       pluginCompletionFlags(pluginGlobalSpec()),
		Children: []*complete.Node{
			{
				Name:        "search",
				Description: "Search the signed plugin catalog",
				Flags:       pluginCompletionFlags(pluginSearchSpec),
				Positionals: []complete.Positional{
					positional("query", "Catalog search query", 0, 1, complete.Value{}),
				},
			},
			{
				Name:        "list",
				Description: "List installed and available plugins",
				Flags:       pluginCompletionFlags(pluginListSpec),
			},
			{
				Name:        "info",
				Description: "Show plugin metadata, config and requirements",
				Flags:       pluginCompletionFlags(pluginInfoSpec),
				Positionals: []complete.Positional{
					positional("name", "Plugin name", 1, 1, complete.Value{Provider: names}),
				},
			},
			{
				Name:        "install",
				Description: "Install a plugin from the catalog or a local bundle",
				Flags:       pluginCompletionFlags(pluginInstallSpec),
				Positionals: []complete.Positional{
					positional("name", "Plugin name or name@version", 0, 1, complete.Value{}),
				},
			},
			{
				Name:        "update",
				Description: "Update installed plugins",
				Flags:       pluginCompletionFlags(pluginUpdateSpec),
				Positionals: []complete.Positional{
					positional("name", "Installed plugin name", 0, -1, complete.Value{Provider: names}),
				},
			},
			{
				Name:             "remove",
				Aliases:          []string{"uninstall"},
				AdvertiseAliases: true,
				Description:      "Remove an installed plugin",
				Flags:            pluginCompletionFlags(pluginRemoveSpec),
				Positionals: []complete.Positional{
					positional("name", "Installed plugin name", 1, 1, complete.Value{Provider: names}),
				},
			},
			{
				Name:        "rollback",
				Description: "Switch an installed plugin to its previous version",
				Flags:       pluginCompletionFlags(pluginRollbackSpec),
				Positionals: []complete.Positional{
					positional("name", "Installed plugin name", 1, 1, complete.Value{Provider: names}),
				},
			},
			{
				Name:        "asset",
				Description: "Manage catalog assets for an installed plugin",
				Flags:       pluginCompletionFlags(pluginGlobalSpec()),
				Children: []*complete.Node{
					{
						Name:        "list",
						Description: "List catalog assets for a plugin",
						Flags:       pluginCompletionFlags(pluginAssetListSpec),
						Positionals: []complete.Positional{
							positional("name", "Installed plugin name", 1, 1, complete.Value{Provider: names}),
						},
					},
					{
						Name:        "install",
						Description: "Install catalog assets for a plugin",
						Flags:       pluginCompletionFlags(pluginAssetInstallSpec),
						Positionals: []complete.Positional{
							positional("name", "Installed plugin name", 1, 1, complete.Value{Provider: names}),
							positional("asset", "Catalog asset id", 0, -1, complete.Value{}),
						},
					},
					{
						Name:        "update",
						Description: "Update installed catalog assets",
						Flags:       pluginCompletionFlags(pluginAssetUpdateSpec),
						Positionals: []complete.Positional{
							positional("name", "Installed plugin name", 1, 1, complete.Value{Provider: names}),
							positional("asset", "Catalog asset id", 0, -1, complete.Value{}),
						},
					},
					{
						Name:        "remove",
						Description: "Remove installed catalog assets",
						Flags:       pluginCompletionFlags(pluginAssetRemoveSpec),
						Positionals: []complete.Positional{
							positional("name", "Installed plugin name", 1, 1, complete.Value{Provider: names}),
							positional("asset", "Installed asset id", 0, -1, complete.Value{}),
						},
					},
					{
						Name:        "verify",
						Description: "Verify installed asset trees and digests",
						Flags:       pluginCompletionFlags(pluginAssetVerifySpec),
						Positionals: []complete.Positional{
							positional("name", "Installed plugin name", 1, 1, complete.Value{Provider: names}),
							positional("asset", "Installed asset id", 0, -1, complete.Value{}),
						},
					},
					{
						Name:        "help",
						Description: "Show asset command help",
					},
				},
			},
			{
				Name:        "help",
				Description: "Show plugin help",
			},
		},
	}
}
