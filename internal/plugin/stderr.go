package enginehost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"sort"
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
//  2. slog text handler lines (level=DEBUG|INFO|WARN|ERROR);
//  3. hclog text lines ([DEBUG] / [INFO] / [WARN] / [ERROR]).
//
// Anything else is treated as an ambiguous free-form line: Error when it
// contains error/fatal/panic, otherwise Info.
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
