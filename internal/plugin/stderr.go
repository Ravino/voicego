package enginehost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// maxStderrLineBytes bounds the amount of an engine stderr line retained and
// forwarded into host slog. Longer lines are truncated (with a suffix) while
// the remainder is drained so the child never blocks on a full pipe.
const maxStderrLineBytes = 4096

const stderrTruncationSuffix = "...(truncated)"

var (
	// textLevelRE matches slog text-handler "level=DEBUG|INFO|WARN|ERROR".
	textLevelRE = regexp.MustCompile(`(?:^|\s)level=([A-Za-z]+)`)
	// hclogLevelRE matches hclog text lines such as "2026-... [WARN] ...".
	hclogLevelRE = regexp.MustCompile(`(?i)\[(TRACE|DEBUG|INFO|WARN|ERROR)\]`)
)

// relayStderr reads newline-delimited stderr output from an engine plugin and
// forwards each line to logger at the line's parsed severity. The caller is
// expected to pass a logger already attributed with engine=<name>. It always
// drains r to EOF (never stops early) and flushes any trailing partial line,
// so a chatty or crashing plugin cannot block on the stderr pipe. Each emitted
// message is bounded to maxStderrLineBytes.
func relayStderr(r io.Reader, logger *slog.Logger) {
	if r == nil {
		return
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	br := bufio.NewReaderSize(r, maxStderrLineBytes)
	line := make([]byte, 0, maxStderrLineBytes)
	truncated := false

	appendBounded := func(p []byte) {
		if len(p) == 0 {
			return
		}
		remaining := maxStderrLineBytes - len(line)
		if remaining <= 0 {
			truncated = true
			return
		}
		if len(p) > remaining {
			line = append(line, p[:remaining]...)
			truncated = true
			return
		}
		line = append(line, p...)
	}

	flush := func() {
		if len(line) == 0 && !truncated {
			return
		}
		msg := string(line)
		if truncated {
			keep := maxStderrLineBytes - len(stderrTruncationSuffix)
			if keep < 0 {
				keep = 0
			}
			if len(msg) > keep {
				msg = msg[:keep]
			}
			msg += stderrTruncationSuffix
		}
		line = line[:0]
		truncated = false
		if msg == "" {
			return
		}
		level, text, attrs := parseStderrLine(msg)
		logger.Log(context.Background(), level, text, attrs...)
	}

	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			hasNewline := frag[len(frag)-1] == '\n'
			content := frag
			if hasNewline {
				content = content[:len(content)-1]
				if len(content) > 0 && content[len(content)-1] == '\r' {
					content = content[:len(content)-1]
				}
			}
			appendBounded(content)
			if hasNewline {
				flush()
			}
		}
		switch {
		case err == nil:
			continue
		case errors.Is(err, bufio.ErrBufferFull):
			// Line longer than the reader buffer: keep draining fragments.
			continue
		case errors.Is(err, io.EOF):
			flush()
			return
		default:
			flush()
			return
		}
	}
}

// parseStderrLine recognises the three line formats engine plugins emit:
//
//  1. JSON slog/hclog objects (level/@level, msg/message/@message);
//  2. slog text handler lines (level=DEBUG|INFO|WARN|ERROR with key=value
//     pairs, msg extracted and the remaining attrs forwarded);
//  3. hclog text lines ([DEBUG] / [INFO] / [WARN] / [ERROR]).
//
// Anything else is treated as an ambiguous free-form line: Error when it
// contains error/fatal/panic, otherwise Info. A malformed slog text line
// still gets its level recognised via textLevelRE and is forwarded verbatim.
func parseStderrLine(line string) (slog.Level, string, []any) {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "{") {
		if level, msg, attrs, ok := parseJSONStderrLine(trimmed); ok {
			if msg == "" {
				msg = line
			}
			return level, msg, attrs
		}
	}
	if level, msg, attrs, ok := parseSlogTextLine(line); ok {
		if msg == "" {
			msg = line
		}
		return level, msg, attrs
	}
	if m := textLevelRE.FindStringSubmatch(line); m != nil {
		if level, ok := parseLevelToken(m[1]); ok {
			return level, line, nil
		}
	}
	if m := hclogLevelRE.FindStringSubmatch(line); m != nil {
		if level, ok := parseLevelToken(m[1]); ok {
			return level, line, nil
		}
	}
	lower := strings.ToLower(line)
	if strings.Contains(lower, "error") || strings.Contains(lower, "fatal") || strings.Contains(lower, "panic") {
		return slog.LevelError, line, nil
	}
	return slog.LevelInfo, line, nil
}

// parseSlogTextLine parses a log/slog TextHandler line:
//
//	time=... level=DEBUG msg="engine synthesize start" component=espeak-ng n=42
//
// A line is accepted as slog text when it starts with a well-formed key=value
// pair and carries both a valid "level" and a "msg" token. "time", "level" and
// "msg" are consumed; all other well-formed pairs become attrs in line order
// (stable). Keys and values may be strconv.Quote-quoted (with Go escapes);
// bare values parse as bool/int64/uint64/float64 when unambiguous and remain
// strings otherwise. Malformed tokens are skipped so one bad fragment does not
// discard the rest of the line; an unterminated quote ends parsing.
func parseSlogTextLine(line string) (slog.Level, string, []any, bool) {
	s := strings.TrimSpace(line)
	if s == "" {
		return 0, "", nil, false
	}
	var (
		level     slog.Level
		haveLevel bool
		msg       string
		haveMsg   bool
		attrs     []any
	)
	i := 0
	first := true
	for i < len(s) {
		for i < len(s) && isTextSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		tokenStart := i
		key, next, ok := parseTextKey(s, i)
		if !ok {
			if first {
				return 0, "", nil, false
			}
			i = skipTextToken(s, tokenStart)
			continue
		}
		first = false
		i = next
		val, next, vok := parseTextValue(s, i)
		if !vok {
			i = next
			continue
		}
		i = next
		switch key {
		case "level":
			if lv, ok := parseLevelToken(textValueString(val)); ok {
				level = lv
				haveLevel = true
			}
		case "msg":
			msg = textValueString(val)
			haveMsg = true
		case "time":
			// Timestamp is dropped; the host log record carries its own time.
		default:
			attrs = append(attrs, key, val)
		}
	}
	if !haveLevel || !haveMsg {
		return 0, "", nil, false
	}
	return level, msg, attrs, true
}

func isTextSpace(b byte) bool {
	return b == ' ' || b == '\t'
}

// scanTextQuoted returns the index just past the closing quote of a
// Go-quoted string starting at start, or -1 if it is unterminated.
func scanTextQuoted(s string, start int) int {
	if start >= len(s) || s[start] != '"' {
		return -1
	}
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++ // skip the escaped byte; encoded digits never contain a quote
		case '"':
			return i + 1
		}
	}
	return -1
}

// parseTextKey parses a bare or quoted key followed by "=".
func parseTextKey(s string, i int) (string, int, bool) {
	if i >= len(s) {
		return "", i, false
	}
	if s[i] == '"' {
		end := scanTextQuoted(s, i)
		if end < 0 || end >= len(s) || s[end] != '=' {
			return "", i, false
		}
		key, err := strconv.Unquote(s[i:end])
		if err != nil || key == "" {
			return "", i, false
		}
		return key, end + 1, true
	}
	start := i
	for i < len(s) && !isTextSpace(s[i]) && s[i] != '=' && s[i] != '"' {
		i++
	}
	if i == start || i >= len(s) || s[i] != '=' {
		return "", start, false
	}
	return s[start:i], i + 1, true
}

// parseTextValue parses a quoted string (Go escapes) or a bare token value.
func parseTextValue(s string, i int) (any, int, bool) {
	if i >= len(s) || isTextSpace(s[i]) {
		return nil, i, false
	}
	if s[i] == '"' {
		end := scanTextQuoted(s, i)
		if end < 0 {
			return nil, len(s), false
		}
		val, err := strconv.Unquote(s[i:end])
		if err != nil {
			return nil, end, false
		}
		return val, end, true
	}
	start := i
	for i < len(s) && !isTextSpace(s[i]) {
		i++
	}
	tok := s[start:i]
	if strings.ContainsRune(tok, '"') {
		return nil, i, false
	}
	return parseBareTextValue(tok), i, true
}

// parseBareTextValue converts an unquoted slog text value to its typed form.
// Unambiguous numbers and booleans are typed; everything else (durations,
// timestamps, versions, free text) stays a string.
func parseBareTextValue(tok string) any {
	switch tok {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
		return n
	}
	if n, err := strconv.ParseUint(tok, 10, 64); err == nil {
		return n
	}
	if strings.ContainsAny(tok, ".eE") || tok == "NaN" || tok == "+Inf" || tok == "-Inf" {
		if f, err := strconv.ParseFloat(tok, 64); err == nil {
			return f
		}
	}
	return tok
}

func textValueString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// skipTextToken advances past a malformed token without crossing a quoted
// string; an unterminated quote consumes the rest of the line.
func skipTextToken(s string, i int) int {
	if i >= len(s) {
		return i
	}
	if s[i] == '"' {
		end := scanTextQuoted(s, i)
		if end < 0 {
			return len(s)
		}
		i = end
		for i < len(s) && !isTextSpace(s[i]) {
			i++
		}
		return i
	}
	for i < len(s) && !isTextSpace(s[i]) {
		i++
	}
	return i
}

func parseJSONStderrLine(line string) (slog.Level, string, []any, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return 0, "", nil, false
	}
	levelRaw, ok := obj["level"]
	if !ok {
		levelRaw, ok = obj["@level"]
	}
	if !ok {
		return 0, "", nil, false
	}
	var levelStr string
	if err := json.Unmarshal(levelRaw, &levelStr); err != nil {
		return 0, "", nil, false
	}
	level, ok := parseLevelToken(levelStr)
	if !ok {
		return 0, "", nil, false
	}

	msg := ""
	for _, key := range []string{"msg", "message", "@message"} {
		if raw, exists := obj[key]; exists {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				msg = s
				break
			}
		}
	}

	skip := map[string]bool{
		"level": true, "@level": true,
		"msg": true, "message": true, "@message": true,
		"time": true, "timestamp": true, "@timestamp": true,
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		if !skip[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	attrs := make([]any, 0, len(keys)*2)
	for _, k := range keys {
		var v any
		if err := json.Unmarshal(obj[k], &v); err != nil {
			continue
		}
		attrs = append(attrs, k, v)
	}
	return level, msg, attrs, true
}

func parseLevelToken(tok string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case "trace", "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error", "fatal", "panic", "critical":
		return slog.LevelError, true
	default:
		return 0, false
	}
}
