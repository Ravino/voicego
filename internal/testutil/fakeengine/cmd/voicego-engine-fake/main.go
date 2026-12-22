// Command voicego-engine-fake is the test-only fake engine plugin fixture
// (ADR-0017 §11). It is built by internal/testutil for harness tests and is not
// part of release artifacts. See internal/testutil/fakeengine for its config
// schema and modes.
package main

import (
	"flag"
	"fmt"
	"os"

	"voicego/internal/testutil/fakeengine"
	enginesdk "voicego/pkg/sdk/engine"
)

func main() {
	standalone := flag.Bool("standalone", false, "dev-only: serve locally without the magic-cookie gate")
	flag.Parse()

	logger := enginesdk.LoggerFromEnv("fake")
	var opts []enginesdk.Option
	if *standalone {
		opts = append(opts, enginesdk.WithStandalone(""))
	}
	if err := fakeengine.Run(logger, opts...); err != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-fake: %v\n", err)
		os.Exit(1)
	}
}
