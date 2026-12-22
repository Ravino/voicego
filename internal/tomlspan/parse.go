// Package tomlspan implements a byte-preserving span editor for TOML files.
//
// The span tree produced here is only used to locate byte ranges for precise
// edits. Full TOML semantics (typing, duplicate detection, semantic
// round-trip verification) are always delegated to the BurntSushi/toml
// decoder so the editor can never silently change meaning.
package tomlspan

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ErrUnsupportedLayout is returned when a requested edit targets a construct
// the span editor deliberately does not rewrite in place (for example a key
// inside an inline table or a dotted-key-implied table).
var ErrUnsupportedLayout = errors.New("tomlspan: unsupported TOML layout")

// ErrKeyNotFound is returned by Unset/Remove operations when the target does
// not exist.
var ErrKeyNotFound = errors.New("tomlspan: key not found")

// ErrKeyExists is returned when an insertion would duplicate an existing
// block entry.
var ErrKeyExists = errors.New("tomlspan: key or block already exists")

// BlockKind classifies a TOML block.
type BlockKind int

const (
	BlockRoot BlockKind = iota
	BlockTable
	BlockArrayTable
)

func (k BlockKind) String() string {
	switch k {
	case BlockRoot:
		return "root"
	case BlockTable:
		return "table"
	case BlockArrayTable:
		return "array_table"
	default:
		return "unknown"
	}
}

// Assignment is one key = value statement. Spans are byte offsets into
// Document.Data; ValueEnd is exclusive and points just past the value token
// (not trailing whitespace or comments).
type Assignment struct {
	// RelPath is the key path as written relative to the containing block.
	RelPath []string
	// Path is the canonical absolute key path (block path + RelPath).
	Path []string
	// Block is the block containing this assignment.
	Block *Block

	KeyStart, KeyEnd     int
	ValueStart, ValueEnd int
	// LineStart and LineEnd cover the assignment's own line(s), including the
	// line terminator. LineEnd is exclusive.
	LineStart, LineEnd int

	// RawValue is the value token text.
	RawValue string
}

// Block is a TOML table block (root, [table], or [[array-table]]).
type Block struct {
	Kind BlockKind
	Path []string

	// HeaderStart is the beginning of the header's line (including leading
	// indentation); HeaderTokenEnd is right after the closing bracket(s).
	// For the root block both are 0.
	HeaderStart    int
	HeaderTokenEnd int
	// ContentStart is just after the header line terminator (0 for root).
	// ContentEnd is the start of the next header line, or len(Data).
	ContentStart int
	ContentEnd   int

	Assignments []*Assignment
}

// Document is a parsed TOML byte buffer with a span tree. Methods update the
// document in place and reparse after each edit so spans are always current.
type Document struct {
	Data    []byte
	Newline string
	Blocks  []*Block // Blocks[0] is always the root block
}

// Parse scans data into a span tree. It is deliberately tolerant of TOML
// semantic errors (those are caught by DecodeMap / round-trip verification)
// but rejects malformed lexical structure.
func Parse(data []byte) (*Document, error) {
	doc := &Document{
		Data:    append([]byte(nil), data...),
		Newline: detectNewline(data),
	}
	root := &Block{Kind: BlockRoot, ContentStart: 0, ContentEnd: len(data)}
	doc.Blocks = []*Block{root}
	current := root

	pos := 0
	for pos < len(data) {
		lineStart := pos
		p := pos
		p = skipSpacesTabs(data, p)
		if p >= len(data) {
			pos = p
			break
		}
		if data[p] == '\n' || (data[p] == '\r' && p+1 < len(data) && data[p+1] == '\n') {
			pos = consumeNewline(data, p)
			continue
		}
		if data[p] == '#' {
			pos = consumeNewline(data, skipComment(data, p))
			continue
		}
		if data[p] == '[' {
			isArray := p+1 < len(data) && data[p+1] == '['
			open := p + 1
			closeCount := 1
			if isArray {
				open = p + 2
				closeCount = 2
			}
			q := skipSpacesTabs(data, open)
			path, after, err := parseKeyPath(data, q)
			if err != nil {
				return nil, fmt.Errorf("tomlspan: line %d: table header: %w", lineNumber(data, lineStart), err)
			}
			if len(path) == 0 {
				return nil, fmt.Errorf("tomlspan: line %d: empty table header", lineNumber(data, lineStart))
			}
			q = skipSpacesTabs(data, after)
			for i := 0; i < closeCount; i++ {
				if q >= len(data) || data[q] != ']' {
					return nil, fmt.Errorf("tomlspan: line %d: malformed table header", lineNumber(data, lineStart))
				}
				q++
			}
			tokenEnd := q
			q = skipSpacesTabs(data, q)
			if q < len(data) && data[q] == '#' {
				q = skipComment(data, q)
			}
			if q < len(data) {
				if data[q] == '\n' {
					q++
				} else if data[q] == '\r' && q+1 < len(data) && data[q+1] == '\n' {
					q += 2
				} else {
					return nil, fmt.Errorf("tomlspan: line %d: unexpected characters after table header", lineNumber(data, lineStart))
				}
			}
			current.ContentEnd = lineStart
			kind := BlockTable
			if isArray {
				kind = BlockArrayTable
			}
			blk := &Block{
				Kind:           kind,
				Path:           path,
				HeaderStart:    lineStart,
				HeaderTokenEnd: tokenEnd,
				ContentStart:   q,
				ContentEnd:     len(data),
			}
			doc.Blocks = append(doc.Blocks, blk)
			current = blk
			pos = q
			continue
		}

		// key = value assignment
		keyStart := p
		relPath, afterKey, err := parseKeyPath(data, p)
		if err != nil {
			return nil, fmt.Errorf("tomlspan: line %d: key: %w", lineNumber(data, lineStart), err)
		}
		if len(relPath) == 0 {
			return nil, fmt.Errorf("tomlspan: line %d: expected key", lineNumber(data, lineStart))
		}
		keyEnd := afterKey
		q := skipSpacesTabs(data, afterKey)
		if q >= len(data) || data[q] != '=' {
			return nil, fmt.Errorf("tomlspan: line %d: expected '=' after key", lineNumber(data, lineStart))
		}
		q = skipSpacesTabs(data, q+1)
		if q >= len(data) || data[q] == '\n' || data[q] == '\r' || data[q] == '#' {
			return nil, fmt.Errorf("tomlspan: line %d: missing value", lineNumber(data, lineStart))
		}
		valueStart := q
		valueEnd, err := scanValueToken(data, q)
		if err != nil {
			return nil, fmt.Errorf("tomlspan: line %d: value: %w", lineNumber(data, lineStart), err)
		}
		valueEnd = trimTrailingSpaces(data, valueStart, valueEnd)
		if valueEnd <= valueStart {
			return nil, fmt.Errorf("tomlspan: line %d: empty value", lineNumber(data, lineStart))
		}
		// After the value only whitespace and an optional comment are legal
		// before the line terminator.
		q = skipSpacesTabs(data, valueEnd)
		if q < len(data) && data[q] == '#' {
			q = skipComment(data, q)
		}
		if q < len(data) {
			if data[q] == '\n' {
				q++
			} else if data[q] == '\r' && q+1 < len(data) && data[q+1] == '\n' {
				q += 2
			} else {
				return nil, fmt.Errorf("tomlspan: line %d: unexpected characters after value", lineNumber(data, lineStart))
			}
		}
		lineEnd := q
		fullPath := make([]string, 0, len(current.Path)+len(relPath))
		fullPath = append(fullPath, current.Path...)
		fullPath = append(fullPath, relPath...)
		as := &Assignment{
			RelPath:    append([]string(nil), relPath...),
			Path:       fullPath,
			Block:      current,
			KeyStart:   keyStart,
			KeyEnd:     keyEnd,
			ValueStart: valueStart,
			ValueEnd:   valueEnd,
			LineStart:  lineStart,
			LineEnd:    lineEnd,
			RawValue:   string(data[valueStart:valueEnd]),
		}
		current.Assignments = append(current.Assignments, as)
		pos = lineEnd
	}
	return doc, nil
}

// Bytes returns a copy of the document bytes.
func (d *Document) Bytes() []byte { return append([]byte(nil), d.Data...) }

// String returns the document text.
func (d *Document) String() string { return string(d.Data) }

func detectNewline(data []byte) string {
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			if i > 0 && data[i-1] == '\r' {
				return "\r\n"
			}
			return "\n"
		}
	}
	return "\n"
}

func lineNumber(data []byte, pos int) int {
	if pos > len(data) {
		pos = len(data)
	}
	return 1 + bytes.Count(data[:pos], []byte{'\n'})
}

func skipSpacesTabs(data []byte, pos int) int {
	for pos < len(data) && (data[pos] == ' ' || data[pos] == '\t') {
		pos++
	}
	return pos
}

func skipComment(data []byte, pos int) int {
	for pos < len(data) && data[pos] != '\n' {
		pos++
	}
	return pos
}

// consumeNewline consumes a line terminator at pos (LF or CRLF) and returns
// the next position. A bare CR is consumed as a single character.
func consumeNewline(data []byte, pos int) int {
	if pos < len(data) && data[pos] == '\r' && pos+1 < len(data) && data[pos+1] == '\n' {
		return pos + 2
	}
	if pos < len(data) && (data[pos] == '\n' || data[pos] == '\r') {
		return pos + 1
	}
	return pos
}

func trimTrailingSpaces(data []byte, start, end int) int {
	for end > start && (data[end-1] == ' ' || data[end-1] == '\t') {
		end--
	}
	return end
}

func isBareKeyChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

// parseKeyPath parses a dotted key path starting at pos. It stops at the
// first character that is not part of a key segment separator or key; the
// caller validates the expected terminator.
func parseKeyPath(data []byte, pos int) ([]string, int, error) {
	var path []string
	pos = skipSpacesTabs(data, pos)
	for {
		if pos >= len(data) {
			return path, pos, errors.New("unexpected end of input")
		}
		var seg string
		var next int
		switch data[pos] {
		case '"':
			s, end, err := parseBasicString(data, pos)
			if err != nil {
				return nil, pos, err
			}
			seg, next = s, end
		case '\'':
			s, end, err := parseLiteralString(data, pos)
			if err != nil {
				return nil, pos, err
			}
			seg, next = s, end
		default:
			start := pos
			for pos < len(data) && isBareKeyChar(data[pos]) {
				pos++
			}
			if pos == start {
				return path, pos, fmt.Errorf("invalid key character %q", data[pos])
			}
			seg, next = string(data[start:pos]), pos
		}
		path = append(path, seg)
		pos = skipSpacesTabs(data, next)
		if pos < len(data) && data[pos] == '.' {
			pos = skipSpacesTabs(data, pos+1)
			continue
		}
		return path, pos, nil
	}
}

// parseBasicString parses a single-line TOML basic string starting at the
// opening quote and returns the decoded string and the position after the
// closing quote.
func parseBasicString(data []byte, pos int) (string, int, error) {
	if pos >= len(data) || data[pos] != '"' {
		return "", pos, errors.New("expected '\"'")
	}
	var b strings.Builder
	i := pos + 1
	for i < len(data) {
		c := data[i]
		if c == '"' {
			return b.String(), i + 1, nil
		}
		if c == '\n' || c == '\r' {
			return "", i, errors.New("unterminated string")
		}
		if c == '\\' {
			r, n, err := decodeEscape(data, i)
			if err != nil {
				return "", i, err
			}
			b.WriteString(r)
			i = n
			continue
		}
		if c < 0x20 || c == 0x7f {
			return "", i, fmt.Errorf("control character 0x%02x in string", c)
		}
		b.WriteByte(c)
		i++
	}
	return "", i, errors.New("unterminated string")
}

func parseLiteralString(data []byte, pos int) (string, int, error) {
	if pos >= len(data) || data[pos] != '\'' {
		return "", pos, errors.New("expected '\\''")
	}
	i := pos + 1
	for i < len(data) {
		c := data[i]
		if c == '\'' {
			return string(data[pos+1 : i]), i + 1, nil
		}
		if c == '\n' || c == '\r' {
			return "", i, errors.New("unterminated literal string")
		}
		i++
	}
	return "", i, errors.New("unterminated literal string")
}

func decodeEscape(data []byte, pos int) (string, int, error) {
	// pos points at the backslash.
	if pos+1 >= len(data) {
		return "", pos, errors.New("truncated escape")
	}
	switch data[pos+1] {
	case 'b':
		return "\b", pos + 2, nil
	case 't':
		return "\t", pos + 2, nil
	case 'n':
		return "\n", pos + 2, nil
	case 'f':
		return "\f", pos + 2, nil
	case 'r':
		return "\r", pos + 2, nil
	case '"':
		return "\"", pos + 2, nil
	case '\\':
		return "\\", pos + 2, nil
	case 'u':
		return decodeHexRune(data, pos, 4)
	case 'U':
		return decodeHexRune(data, pos, 8)
	default:
		return "", pos, fmt.Errorf("invalid escape \\%c", data[pos+1])
	}
}

func decodeHexRune(data []byte, pos, digits int) (string, int, error) {
	start := pos + 2
	end := start + digits
	if end > len(data) {
		return "", pos, errors.New("truncated unicode escape")
	}
	var r rune
	for i := start; i < end; i++ {
		c := data[i]
		var v rune
		switch {
		case c >= '0' && c <= '9':
			v = rune(c - '0')
		case c >= 'a' && c <= 'f':
			v = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v = rune(c-'A') + 10
		default:
			return "", pos, errors.New("invalid unicode escape")
		}
		r = r*16 + v
	}
	if !utf8.ValidRune(r) {
		return "", pos, errors.New("invalid unicode scalar")
	}
	return string(r), end, nil
}

// scanValueToken finds the end (exclusive) of a value token starting at pos.
// It understands strings (including multiline), arrays and inline tables;
// a scalar token runs to the line terminator or comment.
func scanValueToken(data []byte, pos int) (int, error) {
	if pos >= len(data) {
		return pos, errors.New("unexpected end of input")
	}
	switch data[pos] {
	case '"':
		if bytes.HasPrefix(data[pos:], []byte(`"""`)) {
			return scanMultilineBasic(data, pos)
		}
		_, end, err := parseBasicString(data, pos)
		return end, err
	case '\'':
		if bytes.HasPrefix(data[pos:], []byte(`'''`)) {
			return scanMultilineLiteral(data, pos)
		}
		_, end, err := parseLiteralString(data, pos)
		return end, err
	case '[', '{':
		return scanComposite(data, pos)
	default:
		i := pos
		for i < len(data) {
			if data[i] == '\n' || data[i] == '\r' || data[i] == '#' {
				break
			}
			i++
		}
		return i, nil
	}
}

func scanMultilineBasic(data []byte, pos int) (int, error) {
	i := pos + 3
	for i < len(data) {
		if data[i] == '\\' {
			if i+1 < len(data) && data[i+1] == '\n' {
				i += 2
				continue
			}
			if i+2 < len(data) && data[i+1] == '\r' && data[i+2] == '\n' {
				i += 3
				continue
			}
			// Skip the escaped character; decodeEscape validates standard
			// escapes, but multiline strings also allow line-ending
			// backslashes handled above.
			if _, next, err := decodeEscape(data, i); err == nil {
				i = next
				continue
			}
			i += 2
			continue
		}
		if data[i] == '"' {
			run := 0
			for i+run < len(data) && data[i+run] == '"' {
				run++
			}
			if run >= 3 {
				if run > 5 {
					return 0, errors.New("too many quotes in multiline string")
				}
				return i + run, nil
			}
			i += run
			continue
		}
		i++
	}
	return 0, errors.New("unterminated multiline string")
}

func scanMultilineLiteral(data []byte, pos int) (int, error) {
	i := pos + 3
	for i < len(data) {
		if data[i] == '\'' {
			run := 0
			for i+run < len(data) && data[i+run] == '\'' {
				run++
			}
			if run >= 3 {
				if run > 5 {
					return 0, errors.New("too many quotes in multiline literal string")
				}
				return i + run, nil
			}
			i += run
			continue
		}
		i++
	}
	return 0, errors.New("unterminated multiline literal string")
}

// scanComposite scans an array or inline table (including nested values and
// comments inside arrays) and returns the position just after the matching
// closing bracket.
func scanComposite(data []byte, pos int) (int, error) {
	var stack []byte
	push := func(c byte) {
		if c == '[' {
			stack = append(stack, ']')
		} else {
			stack = append(stack, '}')
		}
	}
	push(data[pos])
	i := pos + 1
	for i < len(data) {
		c := data[i]
		switch c {
		case '"':
			if bytes.HasPrefix(data[i:], []byte(`"""`)) {
				end, err := scanMultilineBasic(data, i)
				if err != nil {
					return 0, err
				}
				i = end
				continue
			}
			_, end, err := parseBasicString(data, i)
			if err != nil {
				return 0, err
			}
			i = end
			continue
		case '\'':
			if bytes.HasPrefix(data[i:], []byte(`'''`)) {
				end, err := scanMultilineLiteral(data, i)
				if err != nil {
					return 0, err
				}
				i = end
				continue
			}
			_, end, err := parseLiteralString(data, i)
			if err != nil {
				return 0, err
			}
			i = end
			continue
		case '#':
			i = skipComment(data, i)
			continue
		case '[', '{':
			push(c)
			i++
			continue
		case ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return 0, fmt.Errorf("mismatched %q", c)
			}
			stack = stack[:len(stack)-1]
			i++
			if len(stack) == 0 {
				return i, nil
			}
			continue
		}
		i++
	}
	return 0, errors.New("unterminated array or inline table")
}
