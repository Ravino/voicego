// Command smoke_runtime_check validates runtime.json generation/reload state.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
)

type lastReload struct {
	Generation int    `json:"generation"`
	Outcome    string `json:"outcome"`
}

type engineState struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type runtimeDoc struct {
	Generation int           `json:"generation"`
	LastReload *lastReload   `json:"last_reload"`
	Engines    []engineState `json:"engines"`
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "smoke_runtime_check: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	file := flag.String("file", "", "runtime.json path")
	generation := flag.Int("generation", -1, "expected root generation (negative skips)")
	expectReload := flag.Bool("expect-reload", false, "require a terminal last_reload record")
	engine := flag.String("engine", "", "optional engine whose state must match -state")
	state := flag.String("state", "READY", "expected engine state when -engine is set")
	flag.Parse()
	if *file == "" {
		fail("missing -file")
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		fail("read %s: %v", *file, err)
	}
	var doc runtimeDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		fail("parse %s: %v", *file, err)
	}
	if *generation >= 0 && doc.Generation != *generation {
		fail("generation = %d, want %d", doc.Generation, *generation)
	}
	if *expectReload {
		if doc.LastReload == nil {
			fail("last_reload is null")
		}
		if doc.LastReload.Generation != doc.Generation {
			fail("last_reload generation = %d, root generation = %d", doc.LastReload.Generation, doc.Generation)
		}
		if doc.LastReload.Outcome != "accepted" && doc.LastReload.Outcome != "accepted_with_warnings" {
			fail("last_reload outcome = %q", doc.LastReload.Outcome)
		}
	}
	if *engine != "" {
		for _, e := range doc.Engines {
			if e.Name == *engine {
				if !strings.EqualFold(e.State, *state) {
					fail("engine %s state = %q, want %s", *engine, e.State, *state)
				}
				fmt.Printf("RUNTIME_OK generation=%d reload=%v engine=%s state=%s\n",
					doc.Generation, doc.LastReload != nil, *engine, e.State)
				return
			}
		}
		fail("engine %s not present in runtime.json", *engine)
	}
	fmt.Printf("RUNTIME_OK generation=%d reload=%v engines=%d\n",
		doc.Generation, doc.LastReload != nil, len(doc.Engines))
}
