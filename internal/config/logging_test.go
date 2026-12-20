package config

import (
	"errors"
	"testing"
)

func TestLoad_LogFileDefaults(t *testing.T) {
	root := writeRootText(t, `
[server]
socket = "/tmp/voicego-obs.sock"
`+obsDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := loaded.Root.Server
	if s.LogFile != "" {
		t.Errorf("LogFile = %q, want empty (stderr default)", s.LogFile)
	}
	if s.LogRotateMB != DefaultLogRotateMB {
		t.Errorf("LogRotateMB = %d, want %d", s.LogRotateMB, DefaultLogRotateMB)
	}
	if s.LogRotateMBSet {
		t.Error("LogRotateMBSet = true for absent key")
	}
	if s.LogRotateKeep != DefaultLogRotateKeep {
		t.Errorf("LogRotateKeep = %d, want %d", s.LogRotateKeep, DefaultLogRotateKeep)
	}
	if s.LogRotateKeepSet {
		t.Error("LogRotateKeepSet = true for absent key")
	}
}

func TestLoad_LogLevelNormalized(t *testing.T) {
	cases := map[string]string{
		"Debug":    "debug",
		"  DEBUG ": "debug",
		"Warning":  "warning",
		"Error\t":  "error",
		"":         "",
		"bogus":    "bogus",
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			root := writeRootText(t, `
[server]
socket    = "/tmp/voicego-obs.sock"
log_level = "`+in+`"
`+obsDefaults)
			loaded, err := Load(t.Context(), root)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := loaded.Root.Server.LogLevel; got != want {
				t.Errorf("Server.LogLevel = %q, want %q", got, want)
			}
		})
	}
}

func TestLoad_LogFileExplicitAndEnvExpanded(t *testing.T) {
	t.Setenv("VOICEGO_TEST_LOGDIR", "/var/log/voicego-test")
	root := writeRootText(t, `
[server]
socket          = "/tmp/voicego-obs.sock"
log_file        = "$VOICEGO_TEST_LOGDIR/voicegod.log"
log_rotate_mb   = 25
log_rotate_keep = 0
`+obsDefaults)
	loaded, err := Load(t.Context(), root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := loaded.Root.Server
	if s.LogFile != "/var/log/voicego-test/voicegod.log" {
		t.Errorf("LogFile = %q, want expanded path", s.LogFile)
	}
	if s.LogRotateMB != 25 || !s.LogRotateMBSet {
		t.Errorf("LogRotateMB = %d set=%v, want 25/true", s.LogRotateMB, s.LogRotateMBSet)
	}
	if s.LogRotateKeep != 0 || !s.LogRotateKeepSet {
		t.Errorf("LogRotateKeep = %d set=%v, want explicit 0/true", s.LogRotateKeep, s.LogRotateKeepSet)
	}
}

func TestValidate_LogRotationBounds(t *testing.T) {
	t.Run("log_rotate_mb", func(t *testing.T) {
		for _, tc := range []struct {
			val string
			ok  bool
		}{
			{"1", true},
			{"10", true},
			{"1024", true},
			{"0", false},
			{"-1", false},
			{"1025", false},
		} {
			t.Run(tc.val, func(t *testing.T) {
				err := validateObsBody(t, `
[server]
socket        = "/tmp/voicego-obs.sock"
log_rotate_mb = `+tc.val+`
`+obsDefaults)
				if tc.ok {
					if err != nil {
						t.Fatalf("Validate rejected log_rotate_mb=%s: %v", tc.val, err)
					}
					return
				}
				var cfgErr *ConfigError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("error = %v (%T), want *ConfigError", err, err)
				}
				if !hasFieldPath(cfgErr, "server.log_rotate_mb") {
					t.Errorf("missing server.log_rotate_mb in %+v", cfgErr.Fields)
				}
			})
		}
	})

	t.Run("log_rotate_keep", func(t *testing.T) {
		for _, tc := range []struct {
			val string
			ok  bool
		}{
			{"0", true},
			{"5", true},
			{"100", true},
			{"-1", false},
			{"101", false},
		} {
			t.Run(tc.val, func(t *testing.T) {
				err := validateObsBody(t, `
[server]
socket          = "/tmp/voicego-obs.sock"
log_rotate_keep = `+tc.val+`
`+obsDefaults)
				if tc.ok {
					if err != nil {
						t.Fatalf("Validate rejected log_rotate_keep=%s: %v", tc.val, err)
					}
					return
				}
				var cfgErr *ConfigError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("error = %v (%T), want *ConfigError", err, err)
				}
				if !hasFieldPath(cfgErr, "server.log_rotate_keep") {
					t.Errorf("missing server.log_rotate_keep in %+v", cfgErr.Fields)
				}
			})
		}
	})
}
