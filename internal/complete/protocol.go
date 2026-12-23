package complete

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ProtocolHeaderPrefix is the fixed first-line prefix of every response.
const ProtocolHeaderPrefix = "# vgc1 "

// Encode writes a protocol response: the versioned header followed by one
// value[\tdescription] line per sanitized, sorted, deduplicated candidate.
func Encode(w io.Writer, r Result) error {
	dir := normalizeDirective(r.Directive)
	if _, err := fmt.Fprintf(w, "%s%s\n", ProtocolHeaderPrefix, dir); err != nil {
		return err
	}
	cands := finalize(r.Candidates, "")
	for _, c := range cands {
		if c.Description == "" {
			if _, err := fmt.Fprintf(w, "%s\n", c.Value); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(w, "%s\t%s\n", c.Value, c.Description); err != nil {
			return err
		}
	}
	return nil
}

// Decode parses a protocol response. It is used by tests and shell-facing
// tooling; malformed headers or candidate lines are errors.
func Decode(r io.Reader) (Result, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return Result{}, err
		}
		return Result{}, errors.New("empty completion response")
	}
	header := sc.Text()
	if !strings.HasPrefix(header, ProtocolHeaderPrefix) {
		return Result{}, fmt.Errorf("bad completion header %q", header)
	}
	dir := Directive(strings.TrimPrefix(header, ProtocolHeaderPrefix))
	if dir != DirectiveNone && dir != DirectiveFile {
		return Result{}, fmt.Errorf("unknown completion directive %q", dir)
	}
	res := Result{Directive: dir}
	for sc.Scan() {
		line := sc.Text()
		value, desc, hasTab := strings.Cut(line, "\t")
		if !SafeValue(value) {
			return Result{}, fmt.Errorf("unsafe completion value %q", value)
		}
		if hasTab && strings.ContainsAny(desc, "\t\r\n") {
			return Result{}, fmt.Errorf("multi-line completion description for %q", value)
		}
		res.Candidates = append(res.Candidates, Candidate{Value: value, Description: desc})
	}
	if err := sc.Err(); err != nil {
		return Result{}, err
	}
	return res, nil
}
