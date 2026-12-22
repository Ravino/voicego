package tomlspan

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// SetOptions controls Set's handling of missing tables.
type SetOptions struct {
	// CreateTable permits appending a new [table] section at EOF when the
	// target's parent table does not exist. Default Set allows it.
	CreateTable bool
}

// Set replaces the value of path, or inserts it into the matching table
// block (or a new table at EOF when permitted). path is a canonical absolute
// TOML key path. Keys inside [[array-table]] entries can be addressed by
// including the entry's name as the path segment after the table path.
func (d *Document) Set(path []string, rawValue string) error {
	return d.SetWithOptions(path, rawValue, SetOptions{CreateTable: true})
}

// SetWithOptions is Set with explicit table-creation policy.
func (d *Document) SetWithOptions(path []string, rawValue string, opts SetOptions) error {
	if len(path) == 0 {
		return errors.New("tomlspan: empty path")
	}
	rawValue = strings.TrimSpace(rawValue)
	if err := validateRawValue(rawValue); err != nil {
		return err
	}

	// Named array-table entry? Find the longest array-table block path that
	// is a prefix of path and whose entry name matches path[len(block.Path)].
	if blk, keyPath, ok, err := d.resolveNamedArrayTarget(path); err != nil {
		return err
	} else if ok {
		return d.setInBlock(blk, keyPath, rawValue)
	}

	// Existing ordinary assignment.
	var matches []*Assignment
	for _, blk := range d.Blocks {
		for _, as := range blk.Assignments {
			if equalPath(as.Path, path) {
				if blk.Kind == BlockArrayTable {
					return &LayoutError{Selector: FormatKeyPath(path), Reason: "target belongs to a table array entry; address it by name"}
				}
				matches = append(matches, as)
			}
		}
	}
	if len(matches) > 1 {
		return &LayoutError{Selector: FormatKeyPath(path), Reason: "duplicate key assignments"}
	}
	if len(matches) == 1 {
		as := matches[0]
		return d.replace(as.ValueStart, as.ValueEnd, []byte(rawValue))
	}

	// Unsupported: target lives inside a dotted-key or inline-table parent.
	// Assignments in [[array-table]] blocks have full paths too, but their
	// header creates the array entry, not an implicit dotted-key table.
	for _, blk := range d.Blocks {
		if blk.Kind == BlockArrayTable {
			continue
		}
		for _, as := range blk.Assignments {
			if isStrictPrefix(as.Path, path) {
				return &LayoutError{Selector: FormatKeyPath(path), Reason: "parent is a dotted key or inline table"}
			}
		}
	}

	if len(path) == 1 {
		return d.setInBlock(d.Blocks[0], path, rawValue)
	}
	tablePath := path[:len(path)-1]
	keyPath := path[len(path)-1:]
	if d.hasArrayTablePrefix(tablePath) {
		return &LayoutError{Selector: FormatKeyPath(path), Reason: "table array path requires an entry name"}
	}
	// Find an existing ordinary table block (exactly one).
	var target *Block
	for _, blk := range d.Blocks {
		if blk.Kind == BlockTable && equalPath(blk.Path, tablePath) {
			if target != nil {
				return &LayoutError{Selector: FormatKeyPath(path), Reason: "duplicate table blocks"}
			}
			target = blk
		}
	}
	if target != nil {
		return d.setInBlock(target, keyPath, rawValue)
	}
	// A table path implicitly created by a dotted key or inline table cannot
	// receive a new explicit table or dotted sibling without changing text we
	// do not model; refuse rather than emit invalid TOML.
	for _, blk := range d.Blocks {
		if blk.Kind == BlockArrayTable {
			continue
		}
		for _, as := range blk.Assignments {
			if isStrictPrefix(tablePath, as.Path) {
				return &LayoutError{Selector: FormatKeyPath(path), Reason: "parent table is defined by a dotted key or inline table"}
			}
		}
	}
	if !opts.CreateTable {
		return ErrKeyNotFound
	}
	return d.appendTableKey(tablePath, keyPath, rawValue)
}

// SetArrayTableKey sets keyPath inside the [[tablePath]] entry whose name
// field equals name.
func (d *Document) SetArrayTableKey(tablePath []string, name string, keyPath []string, rawValue string) error {
	rawValue = strings.TrimSpace(rawValue)
	if err := validateRawValue(rawValue); err != nil {
		return err
	}
	blk, err := d.findArrayBlockByName(tablePath, name)
	if err != nil {
		return err
	}
	return d.setInBlock(blk, keyPath, rawValue)
}

// UnsetArrayTableKey removes keyPath from the named [[tablePath]] entry.
func (d *Document) UnsetArrayTableKey(tablePath []string, name string, keyPath []string) error {
	blk, err := d.findArrayBlockByName(tablePath, name)
	if err != nil {
		return err
	}
	return d.unsetInBlock(blk, keyPath)
}

// Unset removes the assignment for path (and its own line). Array-table
// entries addressed by name are supported via the same path convention as
// Set.
func (d *Document) Unset(path []string) error {
	if len(path) == 0 {
		return errors.New("tomlspan: empty path")
	}
	if blk, keyPath, ok, err := d.resolveNamedArrayTarget(path); err != nil {
		return err
	} else if ok {
		return d.unsetInBlock(blk, keyPath)
	}
	var matches []*Assignment
	for _, blk := range d.Blocks {
		if blk.Kind == BlockArrayTable {
			continue
		}
		for _, as := range blk.Assignments {
			if equalPath(as.Path, path) {
				matches = append(matches, as)
			}
		}
	}
	if len(matches) == 0 {
		// Path may target an array table entry without naming it.
		for _, blk := range d.Blocks {
			if blk.Kind == BlockArrayTable && len(path) >= len(blk.Path) && equalPath(path[:len(blk.Path)], blk.Path) {
				return &LayoutError{Selector: FormatKeyPath(path), Reason: "table array path requires an entry name"}
			}
		}
		return ErrKeyNotFound
	}
	if len(matches) > 1 {
		return &LayoutError{Selector: FormatKeyPath(path), Reason: "duplicate key assignments"}
	}
	as := matches[0]
	return d.replace(as.LineStart, as.LineEnd, nil)
}

// AppendArrayTableBlock appends a rendered [[tablePath]] stanza at EOF,
// separated from existing content by a blank line.
func (d *Document) AppendArrayTableBlock(tablePath []string, blockText string) error {
	if len(tablePath) == 0 {
		return errors.New("tomlspan: empty table path")
	}
	if blockText == "" {
		return errors.New("tomlspan: empty block text")
	}
	sub, err := Parse([]byte(blockText))
	if err != nil {
		return fmt.Errorf("tomlspan: block: %w", err)
	}
	var arrayBlocks []*Block
	for _, blk := range sub.Blocks {
		if blk.Kind == BlockRoot {
			for _, as := range blk.Assignments {
				return fmt.Errorf("tomlspan: block text has top-level assignment %s", FormatKeyPath(as.Path))
			}
			continue
		}
		if blk.Kind != BlockArrayTable || !equalPath(blk.Path, tablePath) {
			return fmt.Errorf("tomlspan: block text must contain exactly one [[%s]] stanza", FormatKeyPath(tablePath))
		}
		arrayBlocks = append(arrayBlocks, blk)
	}
	if len(arrayBlocks) != 1 {
		return fmt.Errorf("tomlspan: block text must contain exactly one [[%s]] stanza", FormatKeyPath(tablePath))
	}
	if _, err := DecodeMap([]byte(blockText)); err != nil {
		return fmt.Errorf("tomlspan: block text is not valid TOML: %w", err)
	}
	prefix := sectionPrefix(d.Data, d.Newline)
	var buf bytes.Buffer
	buf.WriteString(prefix)
	buf.WriteString(blockText)
	if len(blockText) == 0 || blockText[len(blockText)-1] != '\n' {
		buf.WriteString(d.Newline)
	} else if d.Newline == "\r\n" && !strings.HasSuffix(blockText, "\r\n") {
		// Normalise a bare LF at the block endpoint to the document newline.
		buf.Reset()
		buf.WriteString(prefix)
		buf.WriteString(strings.TrimSuffix(blockText, "\n"))
		buf.WriteString(d.Newline)
	}
	return d.replace(len(d.Data), len(d.Data), buf.Bytes())
}

// RemoveArrayTableBlock deletes the [[tablePath]] entry whose name field
// equals name. Trailing blank/comment lines immediately before the next
// header are preserved.
func (d *Document) RemoveArrayTableBlock(tablePath []string, name string) error {
	blk, err := d.findArrayBlockByName(tablePath, name)
	if err != nil {
		return err
	}
	end := blockRemovalEnd(d.Data, blk)
	return d.replace(blk.HeaderStart, end, nil)
}

// InsertIncludeOutput appends an [[include.output]] block with path. It
// returns ErrKeyExists when an entry with the exact same path is present.
func (d *Document) InsertIncludeOutput(path string) error {
	matches, err := d.includeOutputBlocks(path)
	if err != nil {
		return err
	}
	if len(matches) > 0 {
		return ErrKeyExists
	}
	block := "[[include.output]]" + d.Newline + "path = " + FormatString(path) + d.Newline
	return d.AppendArrayTableBlock([]string{"include", "output"}, block)
}

// RemoveIncludeOutput deletes every [[include.output]] block whose path
// equals path exactly.
func (d *Document) RemoveIncludeOutput(path string) error {
	removed := false
	for {
		blocks, err := d.includeOutputBlocks(path)
		if err != nil {
			return err
		}
		if len(blocks) == 0 {
			break
		}
		blk := blocks[0]
		end := blockRemovalEnd(d.Data, blk)
		if err := d.replace(blk.HeaderStart, end, nil); err != nil {
			return err
		}
		removed = true
	}
	if !removed {
		return ErrKeyNotFound
	}
	return nil
}

// ReplaceBytes replaces the whole document (used for $EDITOR results).
func (d *Document) ReplaceBytes(data []byte) error {
	doc, err := Parse(data)
	if err != nil {
		return err
	}
	d.Data = doc.Data
	d.Newline = doc.Newline
	d.Blocks = doc.Blocks
	return nil
}

// LayoutError wraps ErrUnsupportedLayout with the targeted selector and a
// human-readable reason.
type LayoutError struct {
	Selector string
	Reason   string
}

func (e *LayoutError) Error() string {
	if e.Selector == "" {
		return "tomlspan: unsupported TOML layout: " + e.Reason
	}
	return fmt.Sprintf("tomlspan: unsupported TOML layout for %s: %s", e.Selector, e.Reason)
}

func (e *LayoutError) Unwrap() error { return ErrUnsupportedLayout }

func (d *Document) setInBlock(blk *Block, keyPath []string, rawValue string) error {
	if len(keyPath) == 0 {
		return errors.New("tomlspan: empty key path")
	}
	for _, as := range blk.Assignments {
		if equalPath(as.RelPath, keyPath) {
			return d.replace(as.ValueStart, as.ValueEnd, []byte(rawValue))
		}
		if isStrictPrefix(as.RelPath, keyPath) {
			return &LayoutError{Selector: FormatKeyPath(append(append([]string{}, blk.Path...), keyPath...)), Reason: "parent is a dotted key or inline table"}
		}
	}
	insertAt := insertionPoint(d.Data, blk)
	line := FormatKeyPath(keyPath) + " = " + rawValue
	var buf bytes.Buffer
	if insertAt > 0 && d.Data[insertAt-1] != '\n' {
		buf.WriteString(d.Newline)
	}
	buf.WriteString(line)
	buf.WriteString(d.Newline)
	return d.replace(insertAt, insertAt, buf.Bytes())
}

func (d *Document) unsetInBlock(blk *Block, keyPath []string) error {
	var match *Assignment
	for _, as := range blk.Assignments {
		if equalPath(as.RelPath, keyPath) {
			if match != nil {
				return &LayoutError{Selector: FormatKeyPath(keyPath), Reason: "duplicate key assignments"}
			}
			match = as
		}
	}
	if match == nil {
		return ErrKeyNotFound
	}
	return d.replace(match.LineStart, match.LineEnd, nil)
}

func (d *Document) appendTableKey(tablePath, keyPath []string, rawValue string) error {
	prefix := sectionPrefix(d.Data, d.Newline)
	var buf bytes.Buffer
	buf.WriteString(prefix)
	buf.WriteString("[" + FormatKeyPath(tablePath) + "]" + d.Newline)
	buf.WriteString(FormatKeyPath(keyPath) + " = " + rawValue + d.Newline)
	return d.replace(len(d.Data), len(d.Data), buf.Bytes())
}

func (d *Document) replace(start, end int, repl []byte) error {
	if start < 0 || end < start || end > len(d.Data) {
		return fmt.Errorf("tomlspan: invalid span %d..%d", start, end)
	}
	next := make([]byte, 0, len(d.Data)-(end-start)+len(repl))
	next = append(next, d.Data[:start]...)
	next = append(next, repl...)
	next = append(next, d.Data[end:]...)
	doc, err := Parse(next)
	if err != nil {
		return err
	}
	d.Data = doc.Data
	d.Newline = doc.Newline
	d.Blocks = doc.Blocks
	return nil
}

func insertionPoint(data []byte, blk *Block) int {
	if len(blk.Assignments) > 0 {
		maxEnd := blk.Assignments[0].LineEnd
		for _, as := range blk.Assignments[1:] {
			if as.LineEnd > maxEnd {
				maxEnd = as.LineEnd
			}
		}
		return maxEnd
	}
	if blk.Kind == BlockRoot {
		return blk.ContentEnd
	}
	return blk.ContentStart
}

func sectionPrefix(data []byte, nl string) string {
	if len(data) == 0 {
		return ""
	}
	var b strings.Builder
	if data[len(data)-1] != '\n' {
		b.WriteString(nl)
	}
	// Check whether the content already ends with a blank line.
	effective := data
	if b.Len() > 0 {
		effective = append(append([]byte(nil), data...), []byte(nl)...)
	}
	if !bytes.HasSuffix(effective, []byte(nl+nl)) {
		b.WriteString(nl)
	}
	return b.String()
}

func (d *Document) resolveNamedArrayTarget(path []string) (*Block, []string, bool, error) {
	bestLen := -1
	var best *Block
	var bestKey []string
	for _, blk := range d.Blocks {
		if blk.Kind != BlockArrayTable || len(blk.Path) == 0 {
			continue
		}
		if len(path) < len(blk.Path)+2 {
			continue
		}
		if !equalPath(path[:len(blk.Path)], blk.Path) {
			continue
		}
		name, ok, err := blockFieldString(blk, "name")
		if err != nil {
			return nil, nil, false, err
		}
		if !ok || name != path[len(blk.Path)] {
			continue
		}
		if len(blk.Path) > bestLen {
			bestLen = len(blk.Path)
			best = blk
			bestKey = path[len(blk.Path)+1:]
		}
	}
	if best == nil {
		return nil, nil, false, nil
	}
	if len(bestKey) == 0 {
		return nil, nil, false, nil
	}
	if d.hasArrayTablePrefix(path[:len(path)-1]) && bestKey[0] == "name" {
		// allow setting other fields; name replacement is decided by callers
	}
	return best, bestKey, true, nil
}

func (d *Document) hasArrayTablePrefix(path []string) bool {
	for _, blk := range d.Blocks {
		if blk.Kind == BlockArrayTable && len(blk.Path) <= len(path) && equalPath(blk.Path, path[:len(blk.Path)]) {
			return true
		}
	}
	return false
}

func (d *Document) findArrayBlockByName(tablePath []string, name string) (*Block, error) {
	var match *Block
	for _, blk := range d.Blocks {
		if blk.Kind != BlockArrayTable || !equalPath(blk.Path, tablePath) {
			continue
		}
		got, ok, err := blockFieldString(blk, "name")
		if err != nil {
			return nil, err
		}
		if !ok || got != name {
			continue
		}
		if match != nil {
			return nil, &LayoutError{Selector: FormatKeyPath(tablePath) + "[" + name + "]", Reason: "duplicate table array entry name"}
		}
		match = blk
	}
	if match == nil {
		return nil, ErrKeyNotFound
	}
	return match, nil
}

func (d *Document) includeOutputBlocks(path string) ([]*Block, error) {
	var out []*Block
	for _, blk := range d.Blocks {
		if blk.Kind != BlockArrayTable || !equalPath(blk.Path, []string{"include", "output"}) {
			continue
		}
		got, ok, err := blockFieldString(blk, "path")
		if err != nil {
			return nil, err
		}
		if ok && got == path {
			out = append(out, blk)
		}
	}
	return out, nil
}

func blockFieldString(blk *Block, field string) (string, bool, error) {
	for _, as := range blk.Assignments {
		if len(as.RelPath) == 1 && as.RelPath[0] == field {
			m, err := DecodeMap([]byte(field + " = " + as.RawValue))
			if err != nil {
				return "", false, fmt.Errorf("tomlspan: decode %s in %s block: %w", field, FormatKeyPath(blk.Path), err)
			}
			s, ok := m[field].(string)
			return s, ok, nil
		}
	}
	return "", false, nil
}

func blockRemovalEnd(data []byte, blk *Block) int {
	p := blk.ContentEnd
	for p > blk.ContentStart {
		lineEnd := p
		if lineEnd > 0 && data[lineEnd-1] == '\n' {
			lineEnd--
			if lineEnd > 0 && data[lineEnd-1] == '\r' {
				lineEnd--
			}
		}
		lineStart := bytes.LastIndexByte(data[:lineEnd], '\n') + 1
		if lineStart < blk.ContentStart {
			break
		}
		content := bytes.TrimSpace(data[lineStart:lineEnd])
		if len(content) == 0 || content[0] == '#' {
			p = lineStart
			continue
		}
		break
	}
	return p
}

func equalPath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isStrictPrefix(prefix, path []string) bool {
	if len(prefix) >= len(path) {
		return false
	}
	return equalPath(prefix, path[:len(prefix)])
}

func validateRawValue(raw string) error {
	if raw == "" {
		return errors.New("tomlspan: empty value")
	}
	if _, err := DecodeMap([]byte("v = " + raw + "\n")); err != nil {
		return fmt.Errorf("tomlspan: invalid TOML value %q: %w", raw, err)
	}
	return nil
}

var bareKeyRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// FormatKey renders a key segment: bare when it matches [A-Za-z0-9_-]+,
// otherwise a TOML basic-quoted string.
func FormatKey(key string) string {
	if bareKeyRE.MatchString(key) {
		return key
	}
	return FormatString(key)
}

// FormatKeyPath renders a dotted key path with quote-aware segments.
func FormatKeyPath(path []string) string {
	parts := make([]string, len(path))
	for i, seg := range path {
		parts[i] = FormatKey(seg)
	}
	return strings.Join(parts, ".")
}

// FormatString renders s as a TOML basic string with minimal TOML-compatible
// escaping.
func FormatString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// FormatValue encodes a supported Go value as a canonical TOML literal.
func FormatValue(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return FormatString(x), nil
	case bool:
		if x {
			return "true", nil
		}
		return "false", nil
	case int:
		return strconv.FormatInt(int64(x), 10), nil
	case int8:
		return strconv.FormatInt(int64(x), 10), nil
	case int16:
		return strconv.FormatInt(int64(x), 10), nil
	case int32:
		return strconv.FormatInt(int64(x), 10), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float32:
		return formatFloat(float64(x), 32), nil
	case float64:
		return formatFloat(x, 64), nil
	case []string:
		parts := make([]string, len(x))
		for i, s := range x {
			parts[i] = FormatString(s)
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			s, err := FormatValue(e)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			s, err := FormatValue(x[k])
			if err != nil {
				return "", err
			}
			parts[i] = FormatKey(k) + " = " + s
		}
		return "{ " + strings.Join(parts, ", ") + " }", nil
	default:
		return "", fmt.Errorf("tomlspan: unsupported value type %T", v)
	}
}

func formatFloat(f float64, bits int) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(f, 'g', -1, bits)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}
