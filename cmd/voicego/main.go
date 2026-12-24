// Command voicego is the voicego control CLI (ADR-0017 / release 2.7).
//
// It is built CGO-disabled and links no TTS or audio library: all control
// operations are file edits via internal/configedit, read-only SSIP over a
// UNIX socket via internal/ssipclient, and verified SIGHUP delivery via
// internal/ctlrt.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
	"unsafe"

	"voicego/internal/ctl"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

// CommandHandler is the registration hook for same-package command files
// (for example the plugin commands added later). Handlers receive the
// arguments after the command name and return a unified exit code.
type CommandHandler func(ctx context.Context, args []string, opts ctl.Options) int

var customCommands = map[string]CommandHandler{}

// registerCommand installs a top-level command handler. Later registrations
// for the same name replace earlier ones.
func registerCommand(name string, h CommandHandler) {
	if name == "" || h == nil {
		return
	}
	customCommands[name] = h
}

func main() {
	v := version
	if v == "" {
		v = "dev"
	}
	opts := ctl.Options{
		In:        os.Stdin,
		Out:       os.Stdout,
		Err:       os.Stderr,
		Getenv:    os.Getenv,
		Now:       time.Now,
		StdinTTY:  isTerminal(os.Stdin),
		StdoutTTY: isTerminal(os.Stdout),
		Version:   v,
	}
	os.Exit(runMain(context.Background(), os.Args[1:], opts))
}

func runMain(ctx context.Context, args []string, opts ctl.Options) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Err == nil {
		opts.Err = os.Stderr
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Version == "" {
		opts.Version = version
		if opts.Version == "" {
			opts.Version = "dev"
		}
	}
	if len(args) > 0 && args[0] == "__complete" {
		return runHiddenComplete(ctx, args[1:], opts)
	}
	rest, help, err := ctl.ParseGlobalArgs(args, &opts.Global)
	if err != nil {
		fmt.Fprintf(opts.Err, "error: %v\n", err)
		return ctl.ExitCode(err)
	}
	if help {
		writeMainUsage(opts.Out)
		return 0
	}
	if len(rest) == 0 {
		writeMainUsage(opts.Err)
		return 2
	}
	cmd, cmdArgs := rest[0], rest[1:]
	switch cmd {
	case "help":
		if len(cmdArgs) > 0 {
			switch cmdArgs[0] {
			case "ctl":
				return ctl.Run(ctx, append([]string{"--help"}, cmdArgs[1:]...), opts)
			case "completion":
				writeCompletionUsage(opts.Out)
				return 0
			case "say":
				return sayHandler(ctx, []string{"--help"}, opts)
			}
		}
		writeMainUsage(opts.Out)
		return 0
	case "version":
		return writeVersion(opts)
	case "ctl":
		return ctl.Run(ctx, cmdArgs, opts)
	case "completion":
		return runCompletion(ctx, cmdArgs, opts)
	}
	if h, ok := customCommands[cmd]; ok {
		return h(ctx, cmdArgs, opts)
	}
	fmt.Fprintf(opts.Err, "error: unknown command %q (run 'voicego help')\n", cmd)
	return 2
}

func writeVersion(opts ctl.Options) int {
	v := opts.Version
	if v == "" {
		v = "dev"
	}
	if opts.Global.JSON {
		enc := json.NewEncoder(opts.Out)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(map[string]string{"version": v}); err != nil {
			fmt.Fprintf(opts.Err, "error: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(opts.Out, "voicego %s\n", v)
	return 0
}

func writeMainUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: voicego [global-options] <command> [args]

Commands:
  say [options] [text...]   Speak text through the running daemon
  ctl <command>             Control configuration, status and the running daemon
  plugin <command>          Install and manage engine plugins
  completion <shell>        Print a shell completion script (bash, zsh, fish)
  version                   Print version
  help                      Show this help

Global options:
  --json            JSON output (where supported)
  --quiet           Suppress non-essential output
  --color=MODE      auto | always | never
  --no-color        Disable color (same as --color=never)
  --config PATH     Root config file path
  -h, --help        Show help

Run 'voicego say --help' for speaking options, 'voicego ctl help' for ctl
commands and 'voicego plugin help' for plugin commands.
Exit codes: 0 ok, 1 operational, 2 usage/policy, 3 validation, 4 runtime, 5 conflict
`)
}

// isTerminal reports whether f is a TTY using TCGETS; device-character checks
// misclassify /dev/null as interactive.
func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	var t syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	return errno == 0
}
