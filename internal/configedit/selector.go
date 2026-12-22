package configedit

import (
	"regexp"
	"strings"

	"voicego/internal/tomlspan"
)

// Selector is a parsed report §3.1 selector: section ("." segment)* where a
// segment is a bare key [A-Za-z0-9_-]+ or a TOML basic-quoted string.
type Selector struct {
	Raw      string
	Segments []string
	Quoted   []bool
}

var bareSelectorRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ParseSelector parses the selector grammar. Quoted segments may contain dots
// and TOML basic-string escapes.
func ParseSelector(raw string) (Selector, error) {
	sel := Selector{Raw: raw}
	if strings.TrimSpace(raw) == "" {
		return sel, errf(ExitValidation, "selector", "empty selector")
	}
	i := 0
	for i < len(raw) {
		if raw[i] == '"' {
			start := i
			i++
			closed := false
			for i < len(raw) {
				c := raw[i]
				if c == '\\' {
					i += 2
					continue
				}
				if c == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return sel, errf(ExitValidation, "selector", "unterminated quoted segment in selector %q", raw)
			}
			token := raw[start:i]
			decoded, err := decodeQuotedKey(token)
			if err != nil {
				return sel, errf(ExitValidation, "selector", "invalid quoted segment %s in selector %q: %v", token, raw, err)
			}
			sel.Segments = append(sel.Segments, decoded)
			sel.Quoted = append(sel.Quoted, true)
		} else {
			start := i
			for i < len(raw) && raw[i] != '.' {
				i++
			}
			token := raw[start:i]
			if token == "" {
				return sel, errf(ExitValidation, "selector", "empty segment in selector %q", raw)
			}
			if strings.ContainsAny(token, `"`) {
				return sel, errf(ExitValidation, "selector", "invalid segment %q in selector %q", token, raw)
			}
			if !bareSelectorRE.MatchString(token) {
				return sel, errf(ExitValidation, "selector", "invalid bare segment %q in selector %q", token, raw)
			}
			sel.Segments = append(sel.Segments, token)
			sel.Quoted = append(sel.Quoted, false)
		}
		if i == len(raw) {
			break
		}
		if raw[i] != '.' {
			return sel, errf(ExitValidation, "selector", "unexpected %q in selector %q", raw[i], raw)
		}
		i++
		if i == len(raw) {
			return sel, errf(ExitValidation, "selector", "trailing dot in selector %q", raw)
		}
	}
	if len(sel.Segments) == 0 {
		return sel, errf(ExitValidation, "selector", "empty selector")
	}
	return sel, nil
}

func decodeQuotedKey(token string) (string, error) {
	// Decode through the canonical TOML decoder so escapes and control-character
	// validation match BurntSushi exactly.
	m, err := tomlspan.DecodeMap([]byte("k = " + token + "\n"))
	if err != nil {
		return "", err
	}
	v, ok := m["k"].(string)
	if !ok {
		return "", errf(ExitValidation, "selector", "quoted segment did not decode to a string")
	}
	return v, nil
}
