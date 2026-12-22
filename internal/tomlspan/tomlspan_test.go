package tomlspan

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustDecode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	m, err := DecodeMap(data)
	if err != nil {
		t.Fatalf("DecodeMap: %v\n%s", err, data)
	}
	return m
}

func mustParse(t *testing.T, data string) *Document {
	t.Helper()
	doc, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return doc
}

func TestParseBlocksAndAssignments(t *testing.T) {
	src := "# head\r\n[server] # c\r\nlog_level = \"info\"\r\n\r\n[[engines.engine]]\r\nname = \"espeak\"\r\nenabled = true\r\n"
	doc, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Newline != "\r\n" {
		t.Fatalf("Newline = %q", doc.Newline)
	}
	if len(doc.Blocks) != 3 {
		t.Fatalf("blocks = %d, want 3", len(doc.Blocks))
	}
	if doc.Blocks[0].Kind != BlockRoot || len(doc.Blocks[0].Assignments) != 0 {
		t.Fatalf("root block = %+v", doc.Blocks[0])
	}
	if doc.Blocks[1].Kind != BlockTable || len(doc.Blocks[1].Path) != 1 || doc.Blocks[1].Path[0] != "server" {
		t.Fatalf("server block = %+v", doc.Blocks[1])
	}
	if doc.Blocks[2].Kind != BlockArrayTable || strings.Join(doc.Blocks[2].Path, ".") != "engines.engine" {
		t.Fatalf("engine block = %+v", doc.Blocks[2])
	}
	as := doc.Blocks[2].Assignments
	if len(as) != 2 || as[0].RelPath[0] != "name" || as[0].RawValue != `"espeak"` {
		t.Fatalf("assignments = %+v", as)
	}
	if doc.String() != src {
		t.Fatalf("Bytes changed on parse")
	}
}

func TestSetPreservesUntouchedTextAndComments(t *testing.T) {
	src := "# top comment\r\n\r\n[transports.unix]\r\nenabled = true # keep me\r\npath = \"/tmp/v.sock\"\r\n\r\n[defaults]\r\nengine = \"old\" # engine comment\r\noutput_module = \"null\"\r\n\r\n# trailing comment\r\n"
	doc := mustParse(t, src)
	if err := doc.Set([]string{"defaults", "engine"}, `"new"`); err != nil {
		t.Fatal(err)
	}
	out := doc.String()
	// Only the value bytes changed; every other byte is identical.
	want := strings.Replace(src, `engine = "old"`, `engine = "new"`, 1)
	if out != want {
		t.Fatalf("unexpected bytes after set:\n got %q\nwant %q", out, want)
	}
	diff, err := SemanticDiff([]byte(src), doc.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(diff) != 1 || diff[0].Path != "defaults.engine" || diff[0].Kind != ChangeChanged || diff[0].New != "new" {
		t.Fatalf("semantic diff = %+v", diff)
	}
	if err := VerifySemantics([]byte(src), doc.Bytes(), []SemanticChange{{Path: "defaults.engine", Kind: ChangeChanged, New: "new"}}); err != nil {
		t.Fatalf("VerifySemantics: %v", err)
	}
}

func TestSetInsertsIntoExistingTableAndPreservesCRLF(t *testing.T) {
	src := "# header\r\n[server]\r\nlog_level = \"info\"\r\n\r\n[defaults]\r\nengine = \"x\"\r\n"
	doc := mustParse(t, src)
	if err := doc.Set([]string{"server", "queue_size"}, "16"); err != nil {
		t.Fatal(err)
	}
	out := doc.String()
	if strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\n") {
		t.Fatalf("bare LF introduced: %q", out)
	}
	if !strings.Contains(out, "log_level = \"info\"\r\nqueue_size = 16\r\n") {
		t.Fatalf("insert not after assignment: %q", out)
	}
	// The earlier bytes and later bytes outside insertion remain untouched.
	if !strings.HasPrefix(out, "# header\r\n[server]\r\nlog_level = \"info\"\r\n") ||
		!strings.HasSuffix(out, "\r\n[defaults]\r\nengine = \"x\"\r\n") {
		t.Fatalf("unexpected result: %q", out)
	}
	if err := VerifySemantics([]byte(src), doc.Bytes(), []SemanticChange{{Path: "server.queue_size", Kind: ChangeAdded, New: int64(16)}}); err != nil {
		t.Fatalf("VerifySemantics: %v", err)
	}
}

func TestSetCreatesTableAtEOF(t *testing.T) {
	src := "[defaults]\nengine = \"x\"\n"
	doc := mustParse(t, src)
	if err := doc.Set([]string{"engines", "plugin_dir"}, `"/opt/eng"`); err != nil {
		t.Fatal(err)
	}
	out := doc.String()
	if !strings.HasPrefix(out, src) {
		t.Fatalf("existing content modified: %q", out)
	}
	if !strings.Contains(out, "\n[engines]\nplugin_dir = \"/opt/eng\"\n") {
		t.Fatalf("new table missing/format unexpected: %q", out)
	}
	m := mustDecode(t, doc.Bytes())
	if m["engines"].(map[string]any)["plugin_dir"] != "/opt/eng" {
		t.Fatalf("decoded = %#v", m)
	}

	// CreateTable=false refuses a missing table.
	doc2 := mustParse(t, src)
	err := doc2.SetWithOptions([]string{"engines", "plugin_dir"}, `"/opt/eng"`, SetOptions{CreateTable: false})
	if !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("err = %v, want ErrKeyNotFound", err)
	}
}

func TestSetRejectsDottedKeyParentAndInvalidValue(t *testing.T) {
	doc := mustParse(t, "a.b = 1\n")
	// Replacing an existing dotted assignment is a pure value span edit.
	if err := doc.Set([]string{"a", "b"}, "2"); err != nil {
		t.Fatalf("replace dotted key: %v", err)
	}
	if doc.String() != "a.b = 2\n" {
		t.Fatalf("dotted replacement = %q", doc.String())
	}
	// Adding a sibling under a dotted-key parent is unsupported layout.
	if err := doc.Set([]string{"a", "c"}, "2"); !errors.Is(err, ErrUnsupportedLayout) {
		t.Fatalf("dotted parent err = %v, want ErrUnsupportedLayout", err)
	}
	doc = mustParse(t, "[t]\na = { b = 1 }\n")
	if err := doc.Set([]string{"t", "a", "b"}, "2"); !errors.Is(err, ErrUnsupportedLayout) {
		t.Fatalf("inline table parent err = %v, want ErrUnsupportedLayout", err)
	}
	doc = mustParse(t, "[t]\na = 1\n")
	if err := doc.Set([]string{"t", "a"}, "not toml !!"); err == nil {
		t.Fatal("invalid raw value accepted")
	}
}

func TestUnsetRemovesOnlyKeyLine(t *testing.T) {
	src := "# head\n[t]\na = 1 # comment\nb = 2\n\n[u]\nc = 3\n"
	doc := mustParse(t, src)
	if err := doc.Unset([]string{"t", "a"}); err != nil {
		t.Fatal(err)
	}
	want := "# head\n[t]\nb = 2\n\n[u]\nc = 3\n"
	if doc.String() != want {
		t.Fatalf("got %q want %q", doc.String(), want)
	}
	if err := doc.Unset([]string{"t", "a"}); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("second unset err = %v", err)
	}
}

func TestArrayTableNamedAndBlockOps(t *testing.T) {
	src := "# engine list\n[[engines.engine]]\nname = \"espeak\"\nenabled = true\n\n# between\n[[engines.engine]]\nname = \"null\"\nload = \"lazy\"\n"
	doc := mustParse(t, src)
	if err := doc.SetArrayTableKey([]string{"engines", "engine"}, "null", []string{"load"}, `"eager"`); err != nil {
		t.Fatal(err)
	}
	if err := doc.SetArrayTableKey([]string{"engines", "engine"}, "espeak", []string{"config"}, `"/tmp/e.toml"`); err != nil {
		t.Fatal(err)
	}
	out := doc.String()
	if !strings.Contains(out, "name = \"null\"\nload = \"eager\"\n") {
		t.Fatalf("null stanza not updated: %q", out)
	}
	// Existing comments untouched.
	if !strings.Contains(out, "# engine list\n") || !strings.Contains(out, "# between\n") {
		t.Fatalf("comment lost: %q", out)
	}
	// New key appended after last assignment of espeak stanza, before next header.
	if !strings.Contains(out, "enabled = true\nconfig = \"/tmp/e.toml\"\n\n# between") {
		t.Fatalf("espeak insertion unexpected: %q", out)
	}
	if err := VerifySemantics([]byte(src), doc.Bytes(), []SemanticChange{
		{Path: "engines.engine[0].config", Kind: ChangeAdded, New: "/tmp/e.toml"},
		{Path: "engines.engine[1].load", Kind: ChangeChanged, New: "eager"},
	}); err != nil {
		t.Fatalf("VerifySemantics: %v", err)
	}

	if err := doc.UnsetArrayTableKey([]string{"engines", "engine"}, "espeak", []string{"enabled"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(doc.String(), "enabled = true") {
		t.Fatalf("key not removed: %q", doc.String())
	}
	if err := doc.SetArrayTableKey([]string{"engines", "engine"}, "missing", []string{"load"}, `"x"`); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("missing entry err = %v", err)
	}
}

func TestAppendAndRemoveArrayTableBlock(t *testing.T) {
	src := "[defaults]\nengine = \"espeak\"\n"
	doc := mustParse(t, src)
	stanza := "[[engines.engine]]\nname = \"espeak\"\nload = \"eager\"\n"
	if err := doc.AppendArrayTableBlock([]string{"engines", "engine"}, stanza); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(doc.String(), "\n\n"+stanza) {
		t.Fatalf("appended block format: %q", doc.String())
	}
	// Bad block text rejected.
	if err := doc.AppendArrayTableBlock([]string{"engines", "engine"}, "[[engines.engine]]\nname = \"x\"\nnot valid\n"); err == nil {
		t.Fatal("invalid stanza accepted")
	}
	err := doc.AppendArrayTableBlock([]string{"engines", "engine"}, "[engines.engine]\nname = \"x\"\n")
	if err == nil {
		t.Fatal("table header stanza accepted for array append")
	}
	if err := doc.RemoveArrayTableBlock([]string{"engines", "engine"}, "espeak"); err != nil {
		t.Fatal(err)
	}
	after := mustDecode(t, doc.Bytes())
	if strings.Contains(doc.String(), "[[engines.engine]]") || after["defaults"].(map[string]any)["engine"] != "espeak" {
		t.Fatalf("remove block result: %q", doc.String())
	}
	if _, ok := after["engines"]; ok {
		t.Fatalf("engines key still present: %#v", after)
	}
}

func TestIncludeOutputInsertRemove(t *testing.T) {
	src := "[defaults]\nengine = \"espeak\"\n\n[[include.output]]\npath = \"/a.toml\"\n"
	doc := mustParse(t, src)
	if err := doc.InsertIncludeOutput("/b.toml"); err != nil {
		t.Fatal(err)
	}
	if err := doc.InsertIncludeOutput("/b.toml"); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("dup insert err = %v", err)
	}
	doc2 := mustParse(t, doc.String())
	if err := doc2.RemoveIncludeOutput("/a.toml"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(doc2.String(), "/a.toml") || !strings.Contains(doc2.String(), "/b.toml") {
		t.Fatalf("remove include wrong: %q", doc2.String())
	}
	if err := doc2.RemoveIncludeOutput("/nope"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("missing include err = %v", err)
	}
	if err := doc2.InsertIncludeOutput(`/quoted "x".toml`); err != nil {
		t.Fatal(err)
	}
	m := mustDecode(t, doc2.Bytes())
	incs := m["include"].(map[string]any)["output"].([]map[string]any)
	if len(incs) != 2 || incs[1]["path"] != `/quoted "x".toml` {
		t.Fatalf("includes = %#v", incs)
	}
}

func TestFormatting(t *testing.T) {
	if got := FormatKey("plain-key_1"); got != "plain-key_1" {
		t.Errorf("bare key = %q", got)
	}
	if got := FormatKey("a.b"); got != `"a.b"` {
		t.Errorf("dotted key = %q", got)
	}
	if got := FormatKeyPath([]string{"engine", "my.engine", "x"}); got != `engine."my.engine".x` {
		t.Errorf("path = %q", got)
	}
	if got := FormatString("a\"b\\c\n\t\x01"); got != `"a\"b\\c\n\t\u0001"` {
		t.Errorf("string = %q", got)
	}
	cases := []any{
		true, false, int64(-42), "hi", []string{"a", "b"},
		map[string]any{"k": int64(1)},
	}
	for _, c := range cases {
		raw, err := FormatValue(c)
		if err != nil {
			t.Fatalf("FormatValue(%#v): %v", c, err)
		}
		if _, err := DecodeMap([]byte("v = " + raw + "\n")); err != nil {
			t.Fatalf("FormatValue(%#v) = %q invalid: %v", c, raw, err)
		}
	}
	if _, err := FormatValue(struct{}{}); err == nil {
		t.Error("unsupported type accepted")
	}
	if raw, err := FormatValue(map[string]any{"bad key": "x"}); err != nil {
		t.Errorf("quoted inline key rejected: %v", err)
	} else if raw != `{ "bad key" = "x" }` {
		t.Errorf("inline table = %q", raw)
	}
}

func TestVerifySemanticsRejectsDrift(t *testing.T) {
	if err := VerifySemantics([]byte("a = 1\n"), []byte("a = 2\n"), []SemanticChange{{Path: "a", Kind: ChangeChanged, New: int64(1)}}); err == nil {
		t.Fatal("value drift not rejected")
	}
	if err := VerifySemantics([]byte("a = 1\n"), []byte("a = 1\nb = 2\n"), []SemanticChange{{Path: "a", Kind: ChangeChanged, New: int64(1)}}); err == nil {
		t.Fatal("unexpected added key not rejected")
	}
	if err := VerifySemantics([]byte("a = ["), []byte("a = 1\n"), nil); err == nil {
		t.Fatal("decode error not rejected")
	}
}

func TestInspectTargetSymlinkModesAndMissing(t *testing.T) {
	base := t.TempDir()
	realPath := filepath.Join(base, "real.toml")
	if err := os.WriteFile(realPath, []byte("a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(realPath, 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link.toml")
	if err := os.Symlink(realPath, link); err != nil {
		t.Fatal(err)
	}
	tgt, err := InspectTarget(link)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.Logical != link || tgt.Resolved != realPath || !tgt.Exists || tgt.Mode.Perm() != 0o640 {
		t.Fatalf("target = %+v", tgt)
	}
	if tgt.SHA256 != SHA256Hex([]byte("a = 1\n")) {
		t.Fatalf("hash mismatch")
	}

	// Unsafe group-writable mode rejected.
	if err := os.Chmod(realPath, 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectTarget(realPath); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("unsafe mode err = %v", err)
	}
	if err := os.Chmod(realPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Directory target rejected.
	if _, err := InspectTarget(base); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("dir err = %v", err)
	}
	// Broken symlink rejected.
	broken := filepath.Join(base, "broken.toml")
	if err := os.Symlink(filepath.Join(base, "nope"), broken); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectTarget(broken); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("broken symlink err = %v", err)
	}

	// Missing target resolves parent symlink and reports Exists=false.
	dirLink := filepath.Join(base, "dirlink")
	if err := os.Symlink(base, dirLink); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dirLink, "new.toml")
	mt, err := InspectTarget(missing)
	if err != nil {
		t.Fatal(err)
	}
	if mt.Exists || mt.Resolved != filepath.Join(base, "new.toml") {
		t.Fatalf("missing target = %+v", mt)
	}
}

func TestWriteTempRenameAtomicAndSyncDir(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "cfg.toml")
	if err := os.WriteFile(target, []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	tmp, err := WriteTempFile(target, []byte("new\n"), 0o640)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Base(tmp)
	if !strings.HasPrefix(base, ".cfg.toml.voicego-tmp-") {
		t.Fatalf("temp name = %q", base)
	}
	fi, err := os.Lstat(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Fatalf("temp mode = %v", fi.Mode())
	}
	// Target unchanged before rename.
	if b, _ := os.ReadFile(target); string(b) != "old\n" {
		t.Fatalf("target changed before rename: %q", b)
	}
	if err := RenameReplace(tmp, target); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "new\n" {
		t.Fatalf("target = %q", b)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o640 {
		t.Fatalf("target mode = %v", fi.Mode())
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp still exists: %v", err)
	}
	if err := WriteFileAtomic(target, []byte("atomic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "atomic\n" {
		t.Fatalf("atomic content = %q", b)
	}
	if err := SyncDir(dir); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}
	if ModeString(0o600) != "0600" || ModeString(0o640) != "0640" {
		t.Fatalf("ModeString wrong")
	}
}
