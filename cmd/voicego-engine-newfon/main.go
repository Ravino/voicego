//go:build linux && newfon && cgo

// Command voicego-engine-newfon serves the Newfon speech core through VoiceGo.
package main

import (
	"flag"
	"fmt"
	"os"

	enginesdk "voicego/pkg/sdk/engine"
)

func main() {
	standalone := flag.Bool("standalone", false, "serve on loopback for local development")
	flag.Parse()
	logger := enginesdk.LoggerFromEnv(engineName)
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "voicego-engine-newfon:", err)
		os.Exit(1)
	}
	eng := &newfon{cfg: cfg}
	if cfg.UseRulex {
		eng.rulex, err = openRulex(cfg.RulexDictionary)
		if err != nil {
			fmt.Fprintln(os.Stderr, "voicego-engine-newfon:", err)
			os.Exit(1)
		}
		logger.Info("Rulex pronunciation dictionary enabled")
	}
	opts := []enginesdk.Option{enginesdk.WithLogger(logger)}
	if *standalone {
		opts = append(opts, enginesdk.WithStandalone(""))
	}
	enginesdk.Serve(enginesdk.Adapt(eng), opts...)
}
