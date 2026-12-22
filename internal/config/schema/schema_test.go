package schema_test

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"voicego/internal/config"
	"voicego/internal/config/schema"
)

// collectTOMLKeys returns leaf dotted paths from a decoded TOML map. Arrays of
// tables are flattened as table.field. Scalar list elements stay at the list
// key itself.
func collectTOMLKeys(prefix string, v any, out map[string]struct{}) {
	m, ok := v.(map[string]any)
	if !ok {
		if prefix != "" {
			out[prefix] = struct{}{}
		}
		return
	}
	for k, val := range m {
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		switch tv := val.(type) {
		case map[string]any:
			collectTOMLKeys(p, tv, out)
		case []map[string]any:
			for _, entry := range tv {
				collectTOMLKeys(p, entry, out)
			}
		case []any:
			if len(tv) > 0 {
				if _, isMap := tv[0].(map[string]any); isMap {
					for _, entry := range tv {
						collectTOMLKeys(p, entry, out)
					}
					continue
				}
			}
			out[p] = struct{}{}
		default:
			out[p] = struct{}{}
		}
	}
}

func parseTOMLKeys(t *testing.T, path string) map[string]struct{} {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var raw map[string]any
	if _, err := toml.Decode(string(data), &raw); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	keys := make(map[string]struct{})
	collectTOMLKeys("", raw, keys)
	return keys
}

func sortedDiff(have map[string]struct{}, table schema.Table) (missing, extra []string) {
	want := make(map[string]struct{}, len(table))
	for _, k := range table {
		want[k.Path] = struct{}{}
		if _, ok := have[k.Path]; !ok {
			missing = append(missing, k.Path)
		}
	}
	for p := range have {
		if _, ok := want[p]; !ok {
			extra = append(extra, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

func TestRootMetadataWellFormed(t *testing.T) {
	seen := make(map[string]struct{}, len(schema.Root))
	for _, k := range schema.Root {
		if k.Path == "" {
			t.Error("empty key path")
			continue
		}
		if _, dup := seen[k.Path]; dup {
			t.Errorf("duplicate schema path %q", k.Path)
		}
		seen[k.Path] = struct{}{}
		if k.Kind == "" {
			t.Errorf("%s: empty Kind", k.Path)
		}
		if k.Reload != schema.ReloadLive && k.Reload != schema.ReloadRestart {
			t.Errorf("%s: invalid Reload %q", k.Path, k.Reload)
		}
		if k.Target != schema.TargetRoot {
			t.Errorf("%s: Target = %q, want root", k.Path, k.Target)
		}
		if strings.TrimSpace(k.Description) == "" {
			t.Errorf("%s: empty Description", k.Path)
		}
		if k.Kind == schema.KindEnum && len(k.Enum) == 0 {
			t.Errorf("%s: enum kind without values", k.Path)
		}
		if k.Min != nil && k.Max != nil && *k.Min > *k.Max {
			t.Errorf("%s: Min %d > Max %d", k.Path, *k.Min, *k.Max)
		}
		got, ok := schema.Root.Lookup(k.Path)
		if !ok || got.Path != k.Path {
			t.Errorf("Lookup(%q) failed", k.Path)
		}
	}
}

func TestRootCoversExampleConfig(t *testing.T) {
	keys := parseTOMLKeys(t, filepath.Join("..", "..", "..", "configs", "voicego.toml.example"))
	// The example's [[engines.engine]] entry has no output_module key, but the
	// loader recognizes it; every example key must nevertheless be in Root.
	_, extra := sortedDiff(keys, schema.Root)
	if len(extra) > 0 {
		t.Errorf("schema.Root missing keys from example: %v", extra)
	}
}

// rootStructKeys reflects over config.Root's TOML tags to enumerate every
// leaf key the loader recognizes.
func rootStructKeys(t *testing.T) map[string]struct{} {
	t.Helper()
	out := make(map[string]struct{})
	var walk func(rt reflect.Type, prefix string)
	walk = func(rt reflect.Type, prefix string) {
		if rt.Kind() == reflect.Ptr {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
			if prefix != "" {
				out[prefix] = struct{}{}
			}
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("toml")
			name := strings.Split(tag, ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			p := name
			if prefix != "" {
				p = prefix + "." + name
			}
			ft := f.Type
			for ft.Kind() == reflect.Slice || ft.Kind() == reflect.Ptr {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				walk(ft, p)
			} else {
				out[p] = struct{}{}
			}
		}
	}
	walk(reflect.TypeOf(config.Root{}), "")
	return out
}

func TestRootCoversLoaderRecognizedKeys(t *testing.T) {
	keys := rootStructKeys(t)
	tableNotStruct, structNotTable := sortedDiff(keys, schema.Root)
	if len(tableNotStruct) > 0 {
		t.Errorf("schema.Root has keys not recognized by the loader: %v", tableNotStruct)
	}
	if len(structNotTable) > 0 {
		t.Errorf("schema.Root missing loader-recognized keys: %v", structNotTable)
	}
	// Sanity: the classic legacy aliases and the newer keys are present.
	for _, want := range []string{
		"server.socket", "include.speech.path", "include.output.path",
		"engines.engine.name", "engines.engine.output_module",
		"ssip.reply_code_profile", "ssip.limits.max_data_bytes",
		"transports.tcp.plain_allowed_subnets",
	} {
		if _, ok := schema.Root.Lookup(want); !ok {
			t.Errorf("schema.Root.Lookup(%q) not found", want)
		}
	}
}

func TestReloadClassification(t *testing.T) {
	for _, live := range []string{
		"defaults.engine", "defaults.params.rate", "engines.plugin_dir",
		"engines.recovery_cooldown", "engines.recovery_max_attempts",
		"engines.engine.name", "engines.engine.enabled", "engines.engine.load",
		"engines.engine.config", "engines.engine.validate", "engines.engine.output_module",
	} {
		k, ok := schema.Root.Lookup(live)
		if !ok {
			t.Errorf("missing %q", live)
			continue
		}
		if k.Reload != schema.ReloadLive {
			t.Errorf("%s reload = %q, want live", live, k.Reload)
		}
	}
	for _, restart := range []string{
		"server.log_level", "server.socket", "transports.unix.path",
		"transports.tcp.port", "ssip.limits.max_connections",
		"ssip.reply_code_profile", "mtls.server_cert", "mtls.auto_reload_on_change",
		"include.output.path", "include.speech.path",
	} {
		k, ok := schema.Root.Lookup(restart)
		if !ok {
			t.Errorf("missing %q", restart)
			continue
		}
		if k.Reload != schema.ReloadRestart {
			t.Errorf("%s reload = %q, want restart", restart, k.Reload)
		}
	}
}

func TestTableHelpers(t *testing.T) {
	if got := len(schema.Root.Paths()); got != len(schema.Root) {
		t.Errorf("Paths len = %d, want %d", got, len(schema.Root))
	}
	live := schema.Root.ByReload(schema.ReloadLive)
	if len(live) == 0 || len(live) == len(schema.Root) {
		t.Errorf("ByReload(live) = %d of %d keys", len(live), len(schema.Root))
	}
	rootOnly := schema.Root.ByTarget(schema.TargetRoot)
	if len(rootOnly) != len(schema.Root) {
		t.Errorf("ByTarget(root) = %d, want %d", len(rootOnly), len(schema.Root))
	}
	if _, ok := schema.Root.Lookup("no.such.key"); ok {
		t.Error("Lookup of unknown key returned true")
	}
}

func TestOutputHintsCoverExampleFiles(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "configs", "outputs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	if len(entries) == 0 {
		t.Fatal("no output example files")
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".toml") {
			continue
		}
		path := filepath.Join(dir, de.Name())
		keys := parseTOMLKeys(t, path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var meta struct {
			Name string `toml:"name"`
		}
		if _, err := toml.Decode(string(data), &meta); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if meta.Name == "" {
			t.Errorf("%s: no name", path)
			continue
		}
		if _, ok := schema.OutputHints[meta.Name]; !ok {
			t.Errorf("%s: kind %q has no OutputHints entry", path, meta.Name)
			continue
		}
		_, extra := sortedDiff(keys, schema.OutputTable(meta.Name))
		if len(extra) > 0 {
			t.Errorf("%s: output hints missing keys from example: %v", path, extra)
		}
	}
}

func TestOutputTableAndMetadata(t *testing.T) {
	kinds := []string{"alsa", "jack2", "null", "pipewire"}
	if got := schema.OutputKinds(); !reflect.DeepEqual(got, kinds) {
		t.Errorf("OutputKinds = %v, want %v", got, kinds)
	}
	for _, kind := range kinds {
		tbl := schema.OutputTable(kind)
		seen := make(map[string]struct{}, len(tbl))
		for _, k := range tbl {
			if _, dup := seen[k.Path]; dup {
				t.Errorf("%s: duplicate output key %q", kind, k.Path)
			}
			seen[k.Path] = struct{}{}
			if k.Target != schema.TargetOutput {
				t.Errorf("%s.%s: Target = %q", kind, k.Path, k.Target)
			}
			if k.Reload != schema.ReloadRestart {
				t.Errorf("%s.%s: Reload = %q, want restart", kind, k.Path, k.Reload)
			}
			if strings.TrimSpace(k.Description) == "" {
				t.Errorf("%s.%s: empty description", kind, k.Path)
			}
			if k.Kind == schema.KindEnum && len(k.Enum) == 0 {
				t.Errorf("%s.%s: enum without values", kind, k.Path)
			}
		}
		for _, common := range []string{"endpoint", "name"} {
			if _, ok := seen[common]; !ok {
				t.Errorf("%s: missing common key %q", kind, common)
			}
		}
	}
	// Backend-specific keys are present.
	for _, want := range []struct {
		kind string
		key  string
	}{
		{"alsa", "headroom_db"}, {"pipewire", "latency_ms"},
		{"jack2", "ports"}, {"null", "name"},
	} {
		if _, ok := schema.OutputTable(want.kind).Lookup(want.key); !ok {
			t.Errorf("OutputTable(%q) missing %q", want.kind, want.key)
		}
	}
	if tbl := schema.OutputTable("unknown-kind"); len(tbl) != len(schema.OutputCommon) {
		t.Errorf("unknown output kind table len = %d, want common %d", len(tbl), len(schema.OutputCommon))
	}
}
