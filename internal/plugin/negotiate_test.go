package enginehost

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func newNegotiatePlugin(logBuf *bytes.Buffer) *enginePlugin {
	var wg sync.WaitGroup
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return newEnginePlugin(Discovered{Name: "eng"}, LoadLazy, "", Config{Logger: logger}, &wg)
}

func TestNegotiateVersionCompatibilityMatrix(t *testing.T) {
	t.Parallel()
	base := func() *enginev1.EngineInfo {
		return &enginev1.EngineInfo{
			Name:            "eng",
			PluginVersion:   "1.0.0",
			ProtocolVersion: enginev1.ProtocolVersion,
			ProtocolMinor:   enginev1.ProtocolMinor,
			SdkVersion:      "1.2.0",
			DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		}
	}
	accepted := []struct {
		name  string
		major uint32
		minor uint32
	}{
		{"older 1.0", 1, 0},
		{"older 1.1", 1, 1},
		{"current 1.2", 1, 2},
		{"newer additive 1.3", 1, 3},
		{"raw omitted both treated as minor 0", 0, 0},
	}
	for _, tc := range accepted {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			p := newNegotiatePlugin(&buf)
			info := base()
			info.ProtocolVersion = tc.major
			info.ProtocolMinor = tc.minor
			if err := p.negotiateVersion(info); err != nil {
				t.Fatalf("negotiateVersion(%d.%d) = %v, want nil", tc.major, tc.minor, err)
			}
			logs := buf.String()
			if !strings.Contains(logs, "effective_minor=") {
				t.Errorf("negotiation log missing effective_minor:\n%s", logs)
			}
		})
	}

	rejected := []struct {
		name    string
		mutate  func(*enginev1.EngineInfo)
		wantSub string
	}{
		{"major 0 with nonzero minor", func(i *enginev1.EngineInfo) { i.ProtocolVersion = 0; i.ProtocolMinor = 2 }, "MAJOR mismatch"},
		{"major 2", func(i *enginev1.EngineInfo) { i.ProtocolVersion = 2; i.ProtocolMinor = 0 }, "MAJOR mismatch"},
		{"major 2 minor 2", func(i *enginev1.EngineInfo) { i.ProtocolVersion = 2; i.ProtocolMinor = 2 }, "MAJOR mismatch"},
		{"name mismatch", func(i *enginev1.EngineInfo) { i.Name = "other" }, "name mismatch"},
		{"unknown default format", func(i *enginev1.EngineInfo) { i.DefaultFormat = enginev1.PCMFormat(99) }, "default_format"},
	}
	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			p := newNegotiatePlugin(&buf)
			info := base()
			tc.mutate(info)
			err := p.negotiateVersion(info)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("negotiateVersion err = %v, want containing %q", err, tc.wantSub)
			}
		})
	}

	t.Run("f32le default format accepted", func(t *testing.T) {
		var buf bytes.Buffer
		p := newNegotiatePlugin(&buf)
		info := base()
		info.DefaultFormat = enginev1.PCMFormat_PCM_F32LE
		if err := p.negotiateVersion(info); err != nil {
			t.Fatalf("F32LE default format rejected: %v", err)
		}
	})

	t.Run("invalid sdk_version warns once", func(t *testing.T) {
		var buf bytes.Buffer
		p := newNegotiatePlugin(&buf)
		info := base()
		info.SdkVersion = "not-semver"
		if err := p.negotiateVersion(info); err != nil {
			t.Fatal(err)
		}
		if err := p.negotiateVersion(info); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(buf.String(), "sdk_version is not valid semver"); got != 1 {
			t.Fatalf("invalid sdk_version warning count = %d, want 1\n%s", got, buf.String())
		}
	})

	t.Run("empty sdk_version is valid raw plugin", func(t *testing.T) {
		var buf bytes.Buffer
		p := newNegotiatePlugin(&buf)
		info := base()
		info.SdkVersion = ""
		if err := p.negotiateVersion(info); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "not valid semver") {
			t.Errorf("empty sdk_version warned:\n%s", buf.String())
		}
	})
}
