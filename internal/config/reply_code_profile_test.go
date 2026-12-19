package config

import (
	"strings"
	"testing"

	nullsink "voicego/plugins/output/null"
)

func TestLoad_ReplyCodeProfileDefaultAndExplicit(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	enginePath := fixture(t, "engine-null.toml")
	outputPath := fixture(t, "output-null.toml")

	t.Run("default upstream", func(t *testing.T) {
		root := writeRoot(t, enginePath, outputPath)
		loaded, err := Load(t.Context(), root)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := loaded.Root.SSIP.ReplyCodeProfile; got != ReplyCodeProfileUpstream {
			t.Fatalf("SSIP.ReplyCodeProfile = %q, want %q", got, ReplyCodeProfileUpstream)
		}
	})

	for _, profile := range []string{ReplyCodeProfileUpstream, ReplyCodeProfileLegacy} {
		t.Run("explicit "+profile, func(t *testing.T) {
			root := writeRoot(t, enginePath, outputPath, func(s string) string {
				return s + "\n[ssip]\nreply_code_profile = \"" + profile + "\"\n"
			})
			loaded, err := Load(t.Context(), root)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := loaded.Root.SSIP.ReplyCodeProfile; got != profile {
				t.Fatalf("SSIP.ReplyCodeProfile = %q, want %q", got, profile)
			}
		})
	}
}

func TestValidate_ReplyCodeProfileRejectsUnknown(t *testing.T) {
	loaded := loadFixture(t)
	loaded.Root.SSIP.ReplyCodeProfile = "bogus"
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	err := Validate(t.Context(), loaded, engines, sinks, nil)
	if err == nil {
		t.Fatal("Validate accepted unknown reply_code_profile")
	}
	if !strings.Contains(err.Error(), "ssip.reply_code_profile") {
		t.Fatalf("error %q does not name ssip.reply_code_profile", err)
	}
}
