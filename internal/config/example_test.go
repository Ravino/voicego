package config_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"voicego/internal/config"
)

// ExampleLoad demonstrates the canonical config layout: a root TOML with
// [server], [defaults], and [[include.speech]] / [[include.output]] entries
// pointing at per-engine / per-output-module TOML files.
func ExampleLoad() {
	dir, err := os.MkdirTemp("", "voicego-example-*")
	if err != nil {
		fmt.Println("mkdir:", err)
		return
	}
	defer os.RemoveAll(dir)

	enginePath := filepath.Join(dir, "engine-null.toml")
	if err := os.WriteFile(enginePath, []byte(`name          = "null"
output_module = "null"
pool_size     = 1
`), 0o600); err != nil {
		fmt.Println("write engine:", err)
		return
	}

	outputPath := filepath.Join(dir, "output-null.toml")
	if err := os.WriteFile(outputPath, []byte(`name = "null"
`), 0o600); err != nil {
		fmt.Println("write output:", err)
		return
	}

	rootPath := filepath.Join(dir, "voicego.toml")
	root := `[server]
socket = "/tmp/voicego.sock"

[defaults]
engine        = "null"
output_module = "null"

[[include.speech]]
path = "` + enginePath + `"

[[include.output]]
path = "` + outputPath + `"
`
	if err := os.WriteFile(rootPath, []byte(root), 0o600); err != nil {
		fmt.Println("write root:", err)
		return
	}

	loaded, err := config.Load(context.Background(), rootPath)
	if err != nil {
		fmt.Println("load:", err)
		return
	}
	fmt.Println("socket:", loaded.Root.Server.Socket)
	fmt.Println("default engine:", loaded.Root.Defaults.Engine)
	fmt.Println("loaded engines:", len(loaded.Engines))
	fmt.Println("loaded outputs:", len(loaded.Outputs))

	// Output:
	// socket: /tmp/voicego.sock
	// default engine: null
	// loaded engines: 1
	// loaded outputs: 1
}
