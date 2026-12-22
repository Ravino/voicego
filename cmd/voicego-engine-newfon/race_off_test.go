//go:build !race

package main

// raceEnabled reports whether the test binary was built with -race. Wall-clock
// latency assertions are invalid under race instrumentation and parallel
// package tests; tests keep measuring and logging but skip the strict gate.
const raceEnabled = false
