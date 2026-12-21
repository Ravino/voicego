package config

import (
	"errors"
	"strings"
	"testing"
	"time"

	nullsink "voicego/plugins/output/null"
)

func recoveryRoot(enginesBody string) string {
	return `
[server]
socket    = "/tmp/voicego-recovery.sock"
log_level = "info"

[defaults]
engine        = "null"
language      = "und"
voice         = "null"
output_module = "null"

` + enginesBody
}

func TestLoad_EngineRecoveryDefaults(t *testing.T) {
	root := writeRootText(t, recoveryRoot(`
[engines]
plugin_dir = "/usr/libexec/voicego"
`))
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	eng := loaded.Root.Engines
	if eng.RecoveryCooldownSet || eng.RecoveryCooldownMaxSet || eng.RecoveryMaxAttemptsSet {
		t.Fatalf("set flags = %v/%v/%v, want all false for unset keys",
			eng.RecoveryCooldownSet, eng.RecoveryCooldownMaxSet, eng.RecoveryMaxAttemptsSet)
	}
	if eng.RecoveryCooldown != DefaultRecoveryCooldown {
		t.Errorf("RecoveryCooldown = %v, want %v", eng.RecoveryCooldown, DefaultRecoveryCooldown)
	}
	if eng.RecoveryCooldownMax != DefaultRecoveryCooldownMax {
		t.Errorf("RecoveryCooldownMax = %v, want %v", eng.RecoveryCooldownMax, DefaultRecoveryCooldownMax)
	}
	if eng.RecoveryMaxAttempts != DefaultRecoveryMaxAttempts {
		t.Errorf("RecoveryMaxAttempts = %d, want %d", eng.RecoveryMaxAttempts, DefaultRecoveryMaxAttempts)
	}
}

func TestLoad_EngineRecoveryOverridesAndExplicitZero(t *testing.T) {
	root := writeRootText(t, recoveryRoot(`
[engines]
plugin_dir             = "/usr/libexec/voicego"
recovery_cooldown      = "15s"
recovery_cooldown_max  = "2m"
recovery_max_attempts  = 7
`))
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	eng := loaded.Root.Engines
	if !eng.RecoveryCooldownSet || !eng.RecoveryCooldownMaxSet || !eng.RecoveryMaxAttemptsSet {
		t.Fatal("set flags not recorded for explicit keys")
	}
	if eng.RecoveryCooldown != 15*time.Second {
		t.Errorf("RecoveryCooldown = %v, want 15s", eng.RecoveryCooldown)
	}
	if eng.RecoveryCooldownMax != 2*time.Minute {
		t.Errorf("RecoveryCooldownMax = %v, want 2m", eng.RecoveryCooldownMax)
	}
	if eng.RecoveryMaxAttempts != 7 {
		t.Errorf("RecoveryMaxAttempts = %d, want 7", eng.RecoveryMaxAttempts)
	}

	root = writeRootText(t, recoveryRoot(`
[engines]
recovery_cooldown     = "0s"
recovery_max_attempts = -1
`))
	loaded, err = Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load explicit zero/-1: %v", err)
	}
	eng = loaded.Root.Engines
	if !eng.RecoveryCooldownSet || eng.RecoveryCooldown != 0 {
		t.Errorf("RecoveryCooldown = %v set=%v, want explicit 0s", eng.RecoveryCooldown, eng.RecoveryCooldownSet)
	}
	if eng.RecoveryCooldownMaxSet || eng.RecoveryCooldownMax != DefaultRecoveryCooldownMax {
		t.Errorf("RecoveryCooldownMax = %v set=%v, want default", eng.RecoveryCooldownMax, eng.RecoveryCooldownMaxSet)
	}
	if !eng.RecoveryMaxAttemptsSet || eng.RecoveryMaxAttempts != -1 {
		t.Errorf("RecoveryMaxAttempts = %d set=%v, want explicit -1", eng.RecoveryMaxAttempts, eng.RecoveryMaxAttemptsSet)
	}
}

func TestLoad_EngineRecoveryMalformedDuration(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"malformed cooldown", "recovery_cooldown = \"soon\"", "recovery_cooldown"},
		{"empty cooldown", "recovery_cooldown = \"\"", "recovery_cooldown"},
		{"malformed max", "recovery_cooldown_max = \"bogus\"", "recovery_cooldown_max"},
		{"empty max", "recovery_cooldown_max = \"\"", "recovery_cooldown_max"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRootText(t, recoveryRoot("[engines]\n"+tc.body+"\n"))
			_, err := Load(t.Context(), root)
			if err == nil {
				t.Fatal("Load: want error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want mention of %s", err, tc.want)
			}
		})
	}
}

func validateRecoveryEngines(t *testing.T, mutate func(*EnginesSection)) error {
	t.Helper()
	loaded := loadFixtureWithEnginesV2(t)
	mutate(&loaded.Root.Engines)
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	return Validate(t.Context(), loaded, engines, sinks, nil)
}

func hasFieldError(err error, path string) bool {
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		return false
	}
	for _, f := range cfgErr.Fields {
		if f.Path == path {
			return true
		}
	}
	return false
}

func TestValidate_EngineRecoveryBounds(t *testing.T) {
	valid := []struct {
		name   string
		mutate func(*EnginesSection)
	}{
		{"defaults/direct zero struct", func(*EnginesSection) {}},
		{"cooldown 0s disables", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 0
		}},
		{"cooldown 24h", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 24*time.Hour
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, 24*time.Hour
		}},
		{"max 1s with cooldown 0s", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 0
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, time.Second
		}},
		{"max equal to cooldown", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 10*time.Second
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, 10*time.Second
		}},
		{"attempts -1", func(e *EnginesSection) {
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, -1
		}},
		{"attempts 1", func(e *EnginesSection) {
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, 1
		}},
		{"attempts 1000", func(e *EnginesSection) {
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, MaxRecoveryMaxAttempts
		}},
		{"disabled 0s still validates attempts range (ignored fields in range)", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 0
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, time.Minute
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, 2
		}},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := validateRecoveryEngines(t, tc.mutate); err != nil {
				t.Errorf("Validate rejected valid recovery config: %v", err)
			}
		})
	}

	invalid := []struct {
		name     string
		mutate   func(*EnginesSection)
		wantPath string
	}{
		{"negative cooldown", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, -time.Second
		}, "engines.recovery_cooldown"},
		{"cooldown above 24h", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 24*time.Hour+time.Second
		}, "engines.recovery_cooldown"},
		{"max below 1s", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 0
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, 500*time.Millisecond
		}, "engines.recovery_cooldown_max"},
		{"max above 24h", func(e *EnginesSection) {
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, 25*time.Hour
		}, "engines.recovery_cooldown_max"},
		{"max below cooldown", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 10*time.Second
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, 5*time.Second
		}, "engines.recovery_cooldown_max"},
		{"attempts zero explicit", func(e *EnginesSection) {
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, 0
		}, "engines.recovery_max_attempts"},
		{"attempts below -1", func(e *EnginesSection) {
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, -2
		}, "engines.recovery_max_attempts"},
		{"attempts above 1000", func(e *EnginesSection) {
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, 1001
		}, "engines.recovery_max_attempts"},
		{"disabled 0s still rejects out-of-range max", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 0
			e.RecoveryCooldownMaxSet, e.RecoveryCooldownMax = true, 500*time.Millisecond
		}, "engines.recovery_cooldown_max"},
		{"disabled 0s still rejects explicit attempts 0", func(e *EnginesSection) {
			e.RecoveryCooldownSet, e.RecoveryCooldown = true, 0
			e.RecoveryMaxAttemptsSet, e.RecoveryMaxAttempts = true, 0
		}, "engines.recovery_max_attempts"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			err := validateRecoveryEngines(t, tc.mutate)
			if err == nil {
				t.Fatal("Validate accepted invalid recovery config")
			}
			if !hasFieldError(err, tc.wantPath) {
				t.Errorf("Validate error = %v, want field path %s", err, tc.wantPath)
			}
		})
	}
}

func TestValidate_EngineRecoveryWithoutEngineEntries(t *testing.T) {
	// Global [engines] policy is validated even when no [[engines.engine]]
	// entries are present.
	loaded := loadFixture(t)
	loaded.Root.Engines = EnginesSection{
		RecoveryMaxAttemptsSet: true,
		RecoveryMaxAttempts:    0,
	}
	engines, sinks := makeRegistries(t)
	sinks["alsa"] = &nullsink.Plugin{}
	err := Validate(t.Context(), loaded, engines, sinks, nil)
	// The fixture's defaults.engine references a legacy include, so other
	// errors may coexist; only the recovery field is asserted here.
	if !hasFieldError(err, "engines.recovery_max_attempts") {
		t.Errorf("Validate error = %v, want engines.recovery_max_attempts even with no engine entries", err)
	}
}
