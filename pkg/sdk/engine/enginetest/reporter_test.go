package enginetest

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestErrorCollector(t *testing.T) {
	var c ErrorCollector
	if err := c.Err(); err != nil {
		t.Fatalf("empty collector Err = %v, want nil", err)
	}
	c.Errorf("first %d", 1)
	c.Fatalf("second %s", "fatal")
	msgs := c.Errors()
	if len(msgs) != 2 || msgs[0] != "first 1" || msgs[1] != "second fatal" {
		t.Fatalf("Errors = %q, want [first 1, second fatal]", msgs)
	}
	msgs[0] = "mutated"
	if got := c.Errors()[0]; got != "first 1" {
		t.Fatalf("Errors did not return a copy: got %q", got)
	}
	err := c.Err()
	if err == nil {
		t.Fatal("collector Err = nil after failures")
	}
	if !strings.Contains(err.Error(), "first 1") || !strings.Contains(err.Error(), "second fatal") {
		t.Fatalf("collector Err = %v, want both messages", err)
	}
}

func TestMergeEnv(t *testing.T) {
	base := []string{"A=1", "B=2", "C=3"}
	got := mergeEnv(base, []string{"B=override", "D=4", "MALFORMED", "=novalue", "A=again"})
	want := []string{"A=again", "B=override", "C=3", "D=4"}
	if len(got) != len(want) {
		t.Fatalf("mergeEnv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mergeEnv = %q, want %q", got, want)
		}
	}
	if base[0] != "A=1" {
		t.Fatalf("mergeEnv mutated base: %q", base)
	}
}

// Ensure checkRun joins recorded failures with context cancellation so callers
// can use errors.Is on the returned error.
func TestCheckRunErrIncludesContext(t *testing.T) {
	var c ErrorCollector
	run := newCheckRun(context.Background(), &c)
	if err := run.err(); err != nil {
		t.Fatalf("clean run err = %v, want nil", err)
	}
	run.errorf("failure")
	if err := run.err(); err == nil || !strings.Contains(err.Error(), "failure") {
		t.Fatalf("run err = %v, want failure", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	run2 := newCheckRun(ctx, &c)
	err := run2.err()
	if !errors.Is(err, ctx.Err()) {
		t.Fatalf("run err = %v, want context.Canceled", err)
	}
}
