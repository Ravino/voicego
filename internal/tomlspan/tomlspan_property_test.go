package tomlspan

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetTableAfterArrayTableBlock(t *testing.T) {
	src := "# engines\n[[engines.engine]]\nname = \"espeak\"\nload = \"lazy\"\n\n[[include.output]]\npath = \"/a.toml\"\n"
	doc := mustParse(t, src)
	if err := doc.Set([]string{"engines", "plugin_dir"}, `"/opt/engines"`); err != nil {
		t.Fatalf("Set after array-table block: %v", err)
	}
	out := doc.String()
	if !strings.HasPrefix(out, src) {
		t.Fatalf("existing bytes rewritten:\n got %q\nwant prefix %q", out, src)
	}
	if !strings.Contains(out, "\n[engines]\nplugin_dir = \"/opt/engines\"\n") {
		t.Fatalf("new [engines] table missing: %q", out)
	}
	m := mustDecode(t, doc.Bytes())
	engines, ok := m["engines"].(map[string]any)
	if !ok {
		t.Fatalf("engines table = %#v", m["engines"])
	}
	if engines["plugin_dir"] != "/opt/engines" {
		t.Fatalf("engines.plugin_dir = %#v", engines["plugin_dir"])
	}
	list, ok := engines["engine"].([]map[string]any)
	if !ok || len(list) != 1 || list[0]["name"] != "espeak" || list[0]["load"] != "lazy" {
		t.Fatalf("array-table entries changed: %#v", engines["engine"])
	}
	if err := VerifySemantics([]byte(src), doc.Bytes(), []SemanticChange{
		{Path: "engines.plugin_dir", Kind: ChangeAdded, New: "/opt/engines"},
	}); err != nil {
		t.Fatalf("VerifySemantics: %v", err)
	}

	// Reparsing the result keeps the same semantics and text.
	reparsed := mustParse(t, out)
	if reparsed.String() != out {
		t.Fatal("reparse changed bytes")
	}
	if diff, err := SemanticDiff(doc.Bytes(), reparsed.Bytes()); err != nil || len(diff) != 0 {
		t.Fatalf("reparse semantic diff = %+v, %v", diff, err)
	}
}

func TestParsePreservesVariedDocuments(t *testing.T) {
	sources := []string{
		"# comment only\n",
		"a = 1",
		"key = 'literal'\nmultiline = \"\"\"line1\nline2\"\"\"\nlit = '''x\ny'''\narr = [1, 2, # inside\n 3]\ninline = { a = 1, b = \"x\" }\ndotted.key = true\n\n[Server]\n\"quoted.key\" = \"v\" # tail\n\n[[items]]\nname = \"a\"\n",
		"# top\r\n\r\n[transports.unix]\r\nenabled = true # keep\r\npath = \"C:\\\\sock\"\r\n\r\n# tail\r\n",
		"[a.b]\nx = 0x2a\ny = 1_000\nz = 1.5e2\n[t]\narr = [{ a = [1, 2] }, { b = \"\" }]\n",
		"\"weird key\" = \"quoted \\\"value\\\"\"\n[tbl]\n'quoted dot.key' = true\n",
	}
	for i, src := range sources {
		doc, err := Parse([]byte(src))
		if err != nil {
			t.Errorf("source %d: Parse: %v\n%s", i, err, src)
			continue
		}
		if doc.String() != src {
			t.Errorf("source %d: Parse changed bytes", i)
		}
		if diff, err := SemanticDiff([]byte(src), doc.Bytes()); err != nil || len(diff) != 0 {
			t.Errorf("source %d: semantic diff = %+v, %v", i, diff, err)
		}
		if err := VerifySemantics([]byte(src), doc.Bytes(), nil); err != nil {
			t.Errorf("source %d: VerifySemantics: %v", i, err)
		}
		for bi, blk := range doc.Blocks {
			for _, as := range blk.Assignments {
				if as.ValueStart < 0 || as.ValueEnd > len(doc.Data) || as.ValueStart >= as.ValueEnd {
					t.Errorf("source %d block %d assignment %v has invalid value span %d..%d", i, bi, as.Path, as.ValueStart, as.ValueEnd)
				}
				if as.RawValue != string(doc.Data[as.ValueStart:as.ValueEnd]) {
					t.Errorf("source %d block %d assignment %v raw value mismatch", i, bi, as.Path)
				}
				if as.LineStart < 0 || as.LineEnd > len(doc.Data) || as.LineStart >= as.LineEnd {
					t.Errorf("source %d block %d assignment %v has invalid line span %d..%d", i, bi, as.Path, as.LineStart, as.LineEnd)
				}
			}
		}
	}
}

func newlineStyleOK(out, nl string) bool {
	if nl == "\r\n" {
		return !strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\n")
	}
	return !strings.Contains(out, "\r")
}

func commentOrderOK(out string, markers []string) bool {
	pos := 0
	for _, marker := range markers {
		i := strings.Index(out[pos:], marker)
		if i < 0 {
			return false
		}
		pos += i + len(marker)
	}
	return true
}

func TestSequentialEditsPreserveCommentsAndRoundTrip(t *testing.T) {
	lines := []string{
		"# header comment",
		"[transports.unix]",
		"enabled = true # inline comment",
		"path = \"/tmp/sock\" # socket comment",
		"",
		"[server]",
		"# server comment",
		"log_level = \"info\" # level",
		"queue_size = 16",
		"",
		"[defaults]",
		"engine = \"alpha\"",
		"output_module = \"null\"",
		"",
		"[[engines.engine]]",
		"# engine list comment",
		"name = \"alpha\"",
		"enabled = true",
		"config = \"/tmp/alpha.toml\"",
		"",
		"# between comment",
		"[[engines.engine]]",
		"name = \"beta\"",
		"load = \"lazy\"",
		"",
		"# trailing comment",
	}
	markers := []string{
		"# header comment",
		"# inline comment",
		"# socket comment",
		"# server comment",
		"# level",
		"# engine list comment",
		"# between comment",
		"# trailing comment",
	}

	type editStep struct {
		name    string
		apply   func(*Document) error
		changes []SemanticChange
	}
	steps := []editStep{
		{
			name: "set existing value",
			apply: func(d *Document) error {
				return d.Set([]string{"defaults", "engine"}, `"beta"`)
			},
			changes: []SemanticChange{{Path: "defaults.engine", Kind: ChangeChanged, New: "beta"}},
		},
		{
			name: "replace integer value",
			apply: func(d *Document) error {
				return d.Set([]string{"server", "queue_size"}, "32")
			},
			changes: []SemanticChange{{Path: "server.queue_size", Kind: ChangeChanged, New: int64(32)}},
		},
		{
			name: "insert new key in table",
			apply: func(d *Document) error {
				return d.Set([]string{"server", "new_key"}, `"new"`)
			},
			changes: []SemanticChange{{Path: "server.new_key", Kind: ChangeAdded, New: "new"}},
		},
		{
			name: "unset existing key",
			apply: func(d *Document) error {
				return d.Unset([]string{"server", "queue_size"})
			},
			changes: []SemanticChange{{Path: "server.queue_size", Kind: ChangeRemoved}},
		},
		{
			name: "insert bool key",
			apply: func(d *Document) error {
				return d.Set([]string{"defaults", "new_flag"}, "true")
			},
			changes: []SemanticChange{{Path: "defaults.new_flag", Kind: ChangeAdded, New: true}},
		},
		{
			name: "add array-table key",
			apply: func(d *Document) error {
				return d.SetArrayTableKey([]string{"engines", "engine"}, "alpha", []string{"load"}, `"eager"`)
			},
			changes: []SemanticChange{{Path: "engines.engine[0].load", Kind: ChangeAdded, New: "eager"}},
		},
		{
			name: "add second array-table key",
			apply: func(d *Document) error {
				return d.SetArrayTableKey([]string{"engines", "engine"}, "beta", []string{"config"}, `"/tmp/beta.toml"`)
			},
			changes: []SemanticChange{{Path: "engines.engine[1].config", Kind: ChangeAdded, New: "/tmp/beta.toml"}},
		},
		{
			name: "unset array-table key",
			apply: func(d *Document) error {
				return d.UnsetArrayTableKey([]string{"engines", "engine"}, "beta", []string{"load"})
			},
			changes: []SemanticChange{{Path: "engines.engine[1].load", Kind: ChangeRemoved}},
		},
		{
			name: "insert include output",
			apply: func(d *Document) error {
				return d.InsertIncludeOutput("/tmp/out.toml")
			},
			changes: []SemanticChange{{Path: "include.output[0].path", Kind: ChangeAdded, New: "/tmp/out.toml"}},
		},
		{
			name: "remove include output",
			apply: func(d *Document) error {
				return d.RemoveIncludeOutput("/tmp/out.toml")
			},
			changes: []SemanticChange{{Path: "include.output[0].path", Kind: ChangeRemoved}},
		},
		{
			name: "table after array-table",
			apply: func(d *Document) error {
				return d.Set([]string{"engines", "plugin_dir"}, `"/opt/engines"`)
			},
			changes: []SemanticChange{{Path: "engines.plugin_dir", Kind: ChangeAdded, New: "/opt/engines"}},
		},
		{
			name: "remove array-table block",
			apply: func(d *Document) error {
				return d.RemoveArrayTableBlock([]string{"engines", "engine"}, "beta")
			},
			changes: []SemanticChange{
				{Path: "engines.engine[1].config", Kind: ChangeRemoved},
				{Path: "engines.engine[1].name", Kind: ChangeRemoved},
			},
		},
		{
			name: "unset key from parent table",
			apply: func(d *Document) error {
				return d.Unset([]string{"engines", "plugin_dir"})
			},
			changes: []SemanticChange{{Path: "engines.plugin_dir", Kind: ChangeRemoved}},
		},
	}

	for _, nl := range []string{"\n", "\r\n"} {
		for _, trailing := range []bool{true, false} {
			src := strings.Join(lines, nl)
			if trailing {
				src += nl
			}
			doc := mustParse(t, src)
			if doc.String() != src {
				t.Fatalf("newline=%q trailing=%v: initial parse changed bytes", nl, trailing)
			}
			for _, step := range steps {
				before := doc.Bytes()
				if err := step.apply(doc); err != nil {
					t.Fatalf("newline=%q trailing=%v step %q: %v", nl, trailing, step.name, err)
				}
				after := doc.Bytes()
				if err := VerifySemantics(before, after, step.changes); err != nil {
					t.Fatalf("newline=%q trailing=%v step %q: %v", nl, trailing, step.name, err)
				}
				out := doc.String()
				if !commentOrderOK(out, markers) {
					t.Fatalf("newline=%q trailing=%v step %q lost/reordered comments:\n%s", nl, trailing, step.name, out)
				}
				if !newlineStyleOK(out, nl) {
					t.Fatalf("newline=%q trailing=%v step %q introduced mixed line endings: %q", nl, trailing, step.name, out)
				}
			}
			m := mustDecode(t, doc.Bytes())
			defaults := m["defaults"].(map[string]any)
			if defaults["engine"] != "beta" || defaults["new_flag"] != true {
				t.Fatalf("newline=%q trailing=%v defaults = %#v", nl, trailing, defaults)
			}
			server := m["server"].(map[string]any)
			if _, ok := server["queue_size"]; ok || server["new_key"] != "new" {
				t.Fatalf("newline=%q trailing=%v server = %#v", nl, trailing, server)
			}
			engines := m["engines"].(map[string]any)
			if _, ok := engines["plugin_dir"]; ok {
				t.Fatalf("newline=%q trailing=%v engines = %#v", nl, trailing, engines)
			}
			entries := engines["engine"].([]map[string]any)
			if len(entries) != 1 || entries[0]["name"] != "alpha" || entries[0]["load"] != "eager" {
				t.Fatalf("newline=%q trailing=%v entries = %#v", nl, trailing, entries)
			}
		}
	}
}

func TestSetUnsetAndRepeatedSetRoundTripBytes(t *testing.T) {
	for _, nl := range []string{"\n", "\r\n"} {
		src := strings.Join([]string{
			"# keep header",
			"[server]",
			"log_level = \"info\" # keep inline",
			"",
			"# tail",
			"[defaults]",
			"engine = \"alpha\" # engine",
		}, nl)
		for _, trailing := range []bool{true, false} {
			text := src
			if trailing {
				text += nl
			}
			doc := mustParse(t, text)

			// Inserting then removing a new key restores the exact bytes.
			if err := doc.Set([]string{"server", "queue_size"}, "16"); err != nil {
				t.Fatal(err)
			}
			if doc.String() == text {
				t.Fatal("insert did not change the document")
			}
			if err := doc.Unset([]string{"server", "queue_size"}); err != nil {
				t.Fatal(err)
			}
			if doc.String() != text {
				t.Fatalf("insert+unset changed bytes:\n got %q\nwant %q", doc.String(), text)
			}

			// Replacing a value then restoring it restores the exact bytes.
			if err := doc.Set([]string{"defaults", "engine"}, `"beta"`); err != nil {
				t.Fatal(err)
			}
			if strings.Count(doc.String(), "engine") != strings.Count(text, "engine") {
				t.Fatalf("unexpected key count after set: %q", doc.String())
			}
			if err := doc.Set([]string{"defaults", "engine"}, `"alpha"`); err != nil {
				t.Fatal(err)
			}
			if doc.String() != text {
				t.Fatalf("set+restore changed bytes:\n got %q\nwant %q", doc.String(), text)
			}

			// Setting the same raw value repeatedly is a byte-level no-op.
			if err := doc.Set([]string{"server", "log_level"}, `"info"`); err != nil {
				t.Fatal(err)
			}
			first := doc.String()
			if first != text {
				t.Fatalf("same-value replace changed bytes: %q", first)
			}
			if err := doc.Set([]string{"server", "log_level"}, `"info"`); err != nil {
				t.Fatal(err)
			}
			if doc.String() != first {
				t.Fatalf("repeated set changed bytes: %q", doc.String())
			}
		}
	}
}

func TestVerifySemanticsDriftModes(t *testing.T) {
	if err := VerifySemantics([]byte("a = 1\n"), []byte("a = 2\n"), []SemanticChange{
		{Path: "a", Kind: ChangeAdded, New: int64(2)},
	}); err == nil {
		t.Fatal("wrong change kind not rejected")
	}
	if err := VerifySemantics([]byte("a = 1\n"), []byte("a = 2\n"), nil); err == nil {
		t.Fatal("unintended change not rejected")
	}
	if err := VerifySemantics([]byte("a = 1\n"), []byte("a = 1\n"), []SemanticChange{
		{Path: "a", Kind: ChangeChanged, New: int64(1)},
	}); err == nil {
		t.Fatal("missing intended change not rejected")
	}
	if err := VerifySemantics([]byte("a = 1\n"), []byte("b = 1\n"), []SemanticChange{
		{Path: "a", Kind: ChangeRemoved},
	}); err == nil {
		t.Fatal("rename/extra key not rejected")
	}
	if err := VerifySemantics([]byte("a = 1\n"), []byte("a = 2\n"), []SemanticChange{
		{Path: "a", Kind: ChangeChanged, New: int64(3)},
	}); err == nil {
		t.Fatal("wrong new value not rejected")
	}
	if err := VerifySemantics([]byte("a = 1\n"), []byte("a = [\n"), []SemanticChange{
		{Path: "a", Kind: ChangeChanged, New: int64(1)},
	}); err == nil {
		t.Fatal("malformed candidate not rejected")
	}

	// Intended changes may be supplied in any order.
	if err := VerifySemantics([]byte("a = 1\nb = 2\n"), []byte("a = 3\nb = 4\n"), []SemanticChange{
		{Path: "b", Kind: ChangeChanged, New: int64(4)},
		{Path: "a", Kind: ChangeChanged, New: int64(3)},
	}); err != nil {
		t.Fatalf("order-independent VerifySemantics: %v", err)
	}
}

func TestFormattingKeyPathAndValueRoundTrip(t *testing.T) {
	keys := []string{
		"plain", "A-b_9", "a.b", "a b", `quote"key`, `back\slash`,
		"line\nbreak", "tab\tkey", "ключ", "", "\x01ctrl",
	}
	for _, key := range keys {
		doc, err := Parse([]byte(FormatKey(key) + " = 1\n"))
		if err != nil {
			t.Errorf("Parse(FormatKey(%q)): %v", key, err)
			continue
		}
		if doc.String() != FormatKey(key)+" = 1\n" {
			t.Errorf("round-trip bytes changed for key %q", key)
		}
		m, err := DecodeMap(doc.Bytes())
		if err != nil {
			t.Errorf("DecodeMap(FormatKey(%q)): %v", key, err)
			continue
		}
		if len(m) != 1 || m[key] != int64(1) {
			t.Errorf("decoded key %q = %#v", key, m)
		}
		if bareKeyRE.MatchString(key) && FormatKey(key) != key {
			t.Errorf("bare key %q quoted as %q", key, FormatKey(key))
		}
	}

	path := []string{"engine", "my.engine", `a"b`, "plain_key"}
	doc := mustParse(t, FormatKeyPath(path)+" = true\n")
	m := mustDecode(t, doc.Bytes())
	var cur any = m
	for _, seg := range path {
		tbl, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("path %#v missing table at %q: %#v", path, seg, m)
		}
		cur, ok = tbl[seg]
		if !ok {
			t.Fatalf("path %#v missing segment %q: %#v", path, seg, m)
		}
	}
	if cur != true {
		t.Fatalf("path value = %#v, want true", cur)
	}

	values := []any{
		"", "text", "quote\"slash\\", "line\nbreak", "unicode ключ",
		true, false, 0, -7, int64(99), uint16(3), 1.5, float32(2.25),
		[]string{"a", `b"c`, ""},
		[]any{int64(1), "x", true},
		map[string]any{"b": int64(2), "a.key": "v"},
	}
	for _, v := range values {
		raw, err := FormatValue(v)
		if err != nil {
			t.Errorf("FormatValue(%#v): %v", v, err)
			continue
		}
		doc, err := Parse([]byte("v = " + raw + "\n"))
		if err != nil {
			t.Errorf("Parse(FormatValue(%#v) = %q): %v", v, raw, err)
			continue
		}
		if _, err := DecodeMap(doc.Bytes()); err != nil {
			t.Errorf("DecodeMap(FormatValue(%#v) = %q): %v", v, raw, err)
		}
	}

	// FormatValue rejects unsupported types and float NaN/Inf are valid TOML.
	for _, f := range []float64{math.Inf(1), math.Inf(-1)} {
		raw, err := FormatValue(f)
		if err != nil {
			t.Errorf("FormatValue(%v): %v", f, err)
		} else if _, err := DecodeMap([]byte("v = " + raw + "\n")); err != nil {
			t.Errorf("inf literal %q invalid: %v", raw, err)
		}
	}
	if _, err := FormatValue(struct{}{}); err == nil {
		t.Error("unsupported type accepted")
	}
}

func TestWriteAtomicThroughSymlinkAndModeHandling(t *testing.T) {
	base := t.TempDir()
	realPath := filepath.Join(base, "real.toml")
	linkPath := filepath.Join(base, "link.toml")
	original := []byte("a = 1 # keep comment\n")
	testWriteMode := func(path string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	testWriteMode(realPath, original, 0o640)
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}

	tgt, err := InspectTarget(linkPath)
	if err != nil {
		t.Fatalf("InspectTarget: %v", err)
	}
	if tgt.Resolved != realPath || tgt.Mode.Perm() != 0o640 || !tgt.Exists {
		t.Fatalf("target = %+v", tgt)
	}
	doc := mustParse(t, string(tgt.Data))
	if err := doc.Set([]string{"a"}, "2"); err != nil {
		t.Fatal(err)
	}
	if err := VerifySemantics(tgt.Data, doc.Bytes(), []SemanticChange{
		{Path: "a", Kind: ChangeChanged, New: int64(2)},
	}); err != nil {
		t.Fatal(err)
	}
	tmp, err := WriteTempFile(tgt.Resolved, doc.Bytes(), tgt.Mode)
	if err != nil {
		t.Fatalf("WriteTempFile: %v", err)
	}
	if fi, err := os.Lstat(tmp); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o640 {
		t.Fatalf("temp mode = %o, want 0640", fi.Mode().Perm())
	}
	if err := RenameReplace(tmp, tgt.Resolved); err != nil {
		t.Fatalf("RenameReplace: %v", err)
	}
	if fi, err := os.Lstat(linkPath); err != nil {
		t.Fatal(err)
	} else if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced by rename")
	}
	if got := string(testReadFile(t, realPath)); got != "a = 2 # keep comment\n" {
		t.Fatalf("real target = %q", got)
	}
	if fi, err := os.Stat(realPath); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o640 {
		t.Fatalf("real target mode = %o, want 0640", fi.Mode().Perm())
	}

	// A zero mode defaults to 0600.
	zeroTmp, err := WriteTempFile(realPath, []byte("b = 3\n"), 0)
	if err != nil {
		t.Fatalf("WriteTempFile zero mode: %v", err)
	}
	if fi, err := os.Lstat(zeroTmp); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("zero-mode temp = %o, want 0600", fi.Mode().Perm())
	}
	if err := os.Remove(zeroTmp); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(realPath, []byte("c = 4\n"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	if got := string(testReadFile(t, realPath)); got != "c = 4\n" {
		t.Fatalf("WriteFileAtomic content = %q", got)
	}
	if fi, err := os.Stat(realPath); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("WriteFileAtomic mode = %o, want 0600", fi.Mode().Perm())
	}
	if leftovers, err := filepath.Glob(filepath.Join(base, ".real.toml.voicego-tmp-*")); err != nil {
		t.Fatal(err)
	} else if len(leftovers) != 0 {
		t.Fatalf("WriteFileAtomic left temp files: %v", leftovers)
	}

	// Missing directories and temp files fail cleanly.
	missingDir := filepath.Join(base, "missing")
	if _, err := WriteTempFile(filepath.Join(missingDir, "x.toml"), []byte("x = 1\n"), 0o600); err == nil {
		t.Fatal("WriteTempFile in missing dir succeeded")
	}
	if err := RenameReplace(filepath.Join(base, "does-not-exist.tmp"), realPath); err == nil {
		t.Fatal("RenameReplace with missing temp succeeded")
	}
	if err := SyncDir(missingDir); err == nil {
		t.Fatal("SyncDir on missing directory succeeded")
	}

	// Unsafe modes are rejected before any write.
	if err := os.Chmod(realPath, 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectTarget(realPath); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("unsafe target err = %v", err)
	}
	if err := os.Chmod(realPath, 0o640); err != nil {
		t.Fatal(err)
	}
	// ModeString renders permission bits as four octal digits.
	if got := ModeString(0o640); got != "0640" {
		t.Fatalf("ModeString = %q", got)
	}
}

func testReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}
