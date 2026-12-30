// Command voicego-engine-kadet serves the Kadet Russian/Ukrainian speech
// engine through VoiceGo. See doc.go for build modes, capabilities and wire
// mapping.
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
		fmt.Fprintln(os.Stderr, "voicego-engine-kadet: config error:", err)
		os.Exit(1)
	}
	eng, err := newEngine(cfg, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "voicego-engine-kadet: init error:", err)
		os.Exit(1)
	}
	opts := []enginesdk.Option{enginesdk.WithLogger(logger)}
	if *standalone {
		opts = append(opts, enginesdk.WithStandalone(""))
	}
	enginesdk.Serve(enginesdk.Adapt(eng), opts...)
}
