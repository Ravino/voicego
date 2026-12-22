package failpoint

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestInactiveReturnsNil(t *testing.T) {
	t.Setenv(EnvName, "")
	if err := Hit("step.a"); err != nil {
		t.Fatalf("Hit with env unset = %v, want nil", err)
	}
}

func TestEnvErrorMatching(t *testing.T) {
	t.Setenv(EnvAction, "error")
	for _, tc := range []struct {
		env  string
		name string
		hit  bool
	}{
		{"step.a", "step.a", true},
		{" step.a , step.b ", "step.b", true},
		{"step.a", "step.b", false},
		{"*", "anything", true},
		{"", "step.a", false},
	} {
		t.Setenv(EnvName, tc.env)
		err := Hit(tc.name)
		if tc.hit {
			if !errors.Is(err, ErrTriggered) {
				t.Errorf("env=%q name=%q: err=%v, want ErrTriggered", tc.env, tc.name, err)
			}
		} else if err != nil {
			t.Errorf("env=%q name=%q: err=%v, want nil", tc.env, tc.name, err)
		}
	}
}

func TestEnvUnknownActionReturnsError(t *testing.T) {
	t.Setenv(EnvName, "step.a")
	t.Setenv(EnvAction, "explode")
	if err := Hit("step.a"); err == nil || errors.Is(err, ErrTriggered) {
		t.Fatalf("Hit with unknown action = %v, want descriptive error", err)
	}
}

func TestEnvPanic(t *testing.T) {
	t.Setenv(EnvName, "step.panic")
	t.Setenv(EnvAction, "panic")
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("Hit did not panic")
		}
	}()
	_ = Hit("step.panic")
}

func TestHookPrecedenceAndRestore(t *testing.T) {
	sentinel := errors.New("injected")
	restore := SetHook(HookFunc(func(name string) error {
		if name == "step.hook" {
			return sentinel
		}
		return nil
	}))
	defer restore()

	if err := Hit("step.hook"); !errors.Is(err, sentinel) {
		t.Fatalf("hook error = %v, want sentinel", err)
	}
	// A nil hook return falls through to the env policy.
	t.Setenv(EnvName, "step.env")
	t.Setenv(EnvAction, "error")
	if err := Hit("step.env"); !errors.Is(err, ErrTriggered) {
		t.Fatalf("fallthrough env error = %v, want ErrTriggered", err)
	}
	restore()
	if err := Hit("step.hook"); err != nil {
		t.Fatalf("after restore Hit = %v, want nil", err)
	}
}

func TestExitActionDefaultAndCustomCode(t *testing.T) {
	for _, tc := range []struct {
		envCode string
		want    int
	}{
		{"", DefaultExitCode},
		{"77", 77},
		{"bogus", DefaultExitCode},
		{"0", DefaultExitCode},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperFailpointExit$")
		cmd.Env = append(os.Environ(),
			"GO_WANT_FAILPOINT_HELPER=1",
			EnvName+"=helper.exit",
			EnvAction+"=",
			EnvExitCode+"="+tc.envCode,
		)
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("envCode=%q: err=%v, want exit error", tc.envCode, err)
		}
		if got := ee.ExitCode(); got != tc.want {
			t.Errorf("envCode=%q: exit code=%d, want %d", tc.envCode, got, tc.want)
		}
	}
}

func TestHelperFailpointExit(t *testing.T) {
	if os.Getenv("GO_WANT_FAILPOINT_HELPER") != "1" {
		return
	}
	_ = Hit("helper.exit")
	os.Exit(0)
}
