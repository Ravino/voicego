package complete

import (
	"embed"
	"fmt"
	"sort"
)

//go:embed scripts/voicego.bash scripts/voicego.zsh scripts/voicego.fish
var scriptFS embed.FS

var scriptFiles = map[string]string{
	"bash": "scripts/voicego.bash",
	"zsh":  "scripts/voicego.zsh",
	"fish": "scripts/voicego.fish",
}

// Shells returns the supported shell names in sorted order.
func Shells() []string {
	out := make([]string, 0, len(scriptFiles))
	for name := range scriptFiles {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Script returns the embedded completion script for shell.
func Script(shell string) (string, bool) {
	path, ok := scriptFiles[shell]
	if !ok {
		return "", false
	}
	b, err := scriptFS.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("embedded completion script %s: %v", path, err))
	}
	return string(b), true
}
