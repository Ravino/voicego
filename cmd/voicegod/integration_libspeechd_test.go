package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Real libspeechd conformance against the isolated test daemon harness: the
// stock spd-say(1) binary and a tiny C probe linked against
// -lspeechd. Both skip cleanly when the client pieces are not installed.
// SPEECHD_ADDRESS points at the harness UNIX socket and XDG_RUNTIME_DIR at a
// nonexistent directory so no production daemon, session bus or audio stack is
// ever contacted.

func toolAvailable(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func speechdClientEnv(h *integrationHarness) []string {
	return []string{
		"PATH=/usr/bin:/bin",
		"LC_ALL=C.UTF-8",
		"PYTHONDONTWRITEBYTECODE=1",
		"SPEECHD_ADDRESS=unix_socket:" + h.socketPath,
		"VGO_SLOW_MARKER=" + h.slowMarker,
		"XDG_RUNTIME_DIR=/nonexistent-voicego-libspeechd-test",
		"HOME=" + os.TempDir(),
	}
}

func runSpdSay(t *testing.T, h *integrationHarness, timeout time.Duration, stdin string, args ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "spd-say", args...)
	cmd.Env = speechdClientEnv(h)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("spd-say %v timed out\nstdout: %s\nstderr: %s", args, stdout.String(), stderr.String())
	}
	return stdout.String(), stderr.String(), err
}

func TestLibSpeechd_SpdSayConformance(t *testing.T) {
	if !toolAvailable("spd-say") {
		t.Skip("spd-say not installed")
	}
	h := speechdConformanceHarness(t, false)

	t.Run("ListOutputModules", func(t *testing.T) {
		out, errOut, err := runSpdSay(t, h, 5*time.Second, "", "-O")
		if err != nil {
			t.Fatalf("spd-say -O: %v\nstdout=%q stderr=%q", err, out, errOut)
		}
		for _, want := range []string{"silence", "slow", "error"} {
			if !strings.Contains(out, want) {
				t.Fatalf("spd-say -O output missing %q: %q (stderr=%q)", want, out, errOut)
			}
		}
	})

	t.Run("ListSynthesisVoices", func(t *testing.T) {
		out, errOut, err := runSpdSay(t, h, 5*time.Second, "", "-L")
		if err != nil {
			t.Fatalf("spd-say -L: %v\nstdout=%q stderr=%q", err, out, errOut)
		}
		if strings.TrimSpace(out+errOut) == "" {
			t.Fatalf("spd-say -L produced no output")
		}
	})

	t.Run("SayWaitAndSettings", func(t *testing.T) {
		out, errOut, err := runSpdSay(t, h, 5*time.Second, "",
			"-w", "-o", "silence", "-r", "15", "-p", "5", "-i", "3",
			"-m", "some", "-s", "-P", "message", "-N", "vgo-spd-say-test",
			"-n", "main", "hello from spd-say")
		if err != nil {
			t.Fatalf("spd-say -w settings: %v\nstdout=%q stderr=%q", err, out, errOut)
		}
	})

	t.Run("TypesAndVoices", func(t *testing.T) {
		out, errOut, err := runSpdSay(t, h, 5*time.Second, "",
			"-w", "-o", "silence", "-t", "male1", "-l", "en", "-y", "voice1", "voice flags")
		if err != nil {
			t.Fatalf("spd-say voice flags: %v\nstdout=%q stderr=%q", err, out, errOut)
		}
	})

	t.Run("PipeModeUnicode", func(t *testing.T) {
		text := "hello pipe\nПривет, мир! 😀\n"
		out, errOut, err := runSpdSay(t, h, 5*time.Second, text, "-w", "-e", "-o", "silence")
		if err != nil {
			t.Fatalf("spd-say -e: %v\nstdout=%q stderr=%q", err, out, errOut)
		}
		if out != text {
			t.Fatalf("spd-say -e stdout does not echo stdin unchanged:\ngot  %q\nwant %q", out, text)
		}
	})

	t.Run("CharAndKey", func(t *testing.T) {
		for _, args := range [][]string{
			{"-w", "-o", "silence", "-c", "x"},
			{"-w", "-o", "silence", "-k", "space"},
		} {
			out, errOut, err := runSpdSay(t, h, 5*time.Second, "", args...)
			if err != nil {
				t.Fatalf("spd-say %v: %v\nstdout=%q stderr=%q", args, err, out, errOut)
			}
		}
	})

	t.Run("ErrorEngineDoesNotHang", func(t *testing.T) {
		out, errOut, err := runSpdSay(t, h, 6*time.Second, "", "-w", "-o", "error", "failing synth")
		t.Logf("spd-say error engine: err=%v stdout=%q stderr=%q", err, out, errOut)
	})

	t.Run("StopAndCancelActive", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			flag string
		}{
			{"Stop", "-S"},
			{"Cancel", "-C"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				// Reset the slow engine's Synthesize-entry marker and wait for
				// it: this deterministically proves the utterance is in flight
				// before STOP/CANCEL is sent, instead of sleeping a fixed margin.
				if err := os.Remove(h.slowMarker); err != nil && !os.IsNotExist(err) {
					t.Fatalf("reset slow marker: %v", err)
				}
				cmd := exec.CommandContext(ctx, "spd-say", "-w", "-o", "slow", "blocked active utterance")
				cmd.Env = speechdClientEnv(h)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				var out, errOut bytes.Buffer
				cmd.Stdout = &out
				cmd.Stderr = &errOut
				if err := cmd.Start(); err != nil {
					t.Fatalf("start spd-say: %v", err)
				}
				var reaped atomic.Bool
				// Own the process group so cleanup can only ever kill this child,
				// and only while it has not already been reaped (no PID/PGID
				// reuse hazard).
				t.Cleanup(func() {
					if cmd.Process != nil && !reaped.Load() {
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					}
				})
				waitForPath(t, h.slowMarker, 4*time.Second)
				out2, errOut2, err := runSpdSay(t, h, 5*time.Second, "", tc.flag)
				if err != nil {
					t.Fatalf("spd-say %s: %v\nstdout=%q stderr=%q", tc.flag, err, out2, errOut2)
				}
				done := make(chan error, 1)
				go func() {
					werr := cmd.Wait()
					reaped.Store(true)
					done <- werr
				}()
				select {
				case werr := <-done:
					if werr != nil {
						t.Fatalf("active spd-say after %s: %v\nstdout=%q stderr=%q", tc.flag, werr, out.String(), errOut.String())
					}
				case <-time.After(6 * time.Second):
					if !reaped.Load() {
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					}
					t.Fatalf("active spd-say did not finish after %s", tc.flag)
				}
			})
		}
	})
}

func TestLibSpeechd_CProbe(t *testing.T) {
	if !toolAvailable("gcc") || !toolAvailable("pkg-config") {
		t.Skip("gcc or pkg-config not installed")
	}
	cflagsOut, err := exec.Command("pkg-config", "--cflags", "speech-dispatcher").Output()
	if err != nil {
		t.Skipf("speech-dispatcher pkg-config unavailable: %v", err)
	}
	libsOut, err := exec.Command("pkg-config", "--libs", "speech-dispatcher").Output()
	if err != nil {
		t.Skipf("speech-dispatcher libs unavailable: %v", err)
	}
	src := filepath.Join(t.TempDir(), "probe.c")
	bin := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(src, []byte(libspeechdProbeC), 0600); err != nil {
		t.Fatalf("write probe.c: %v", err)
	}
	compileArgs := append([]string{"-Wall", "-Wextra", "-Werror", "-o", bin, src}, strings.Fields(string(cflagsOut))...)
	compileArgs = append(compileArgs, strings.Fields(string(libsOut))...)
	if out, err := exec.Command("gcc", compileArgs...).CombinedOutput(); err != nil {
		t.Fatalf("compile libspeechd probe: %v\n%s", err, out)
	}

	h := speechdConformanceHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = speechdClientEnv(h)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("libspeechd probe failed (err=%v):\n%s", err, out)
	}
	for _, want := range []string{
		"LIBSPEECHD_OPEN_OK",
		"LIBSPEECHD_NOTIFY_ON_OK",
		"LIBSPEECHD_SAYF_OK",
		"LIBSPEECHD_RATE_OK",
		"LIBSPEECHD_CANCEL_OK",
		"LIBSPEECHD_DEAD_SYNC_OK",
		"LIBSPEECHD_CLOSE_OK",
	} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("libspeechd probe output missing %s:\n%s", want, out)
		}
	}
}

const libspeechdProbeC = `
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <speech-dispatcher/libspeechd.h>

static volatile int begin_count = 0;
static volatile int end_count = 0;
static volatile int cancel_count = 0;
static volatile size_t begin_id = 0;
static volatile size_t end_id = 0;

static void on_begin(size_t msg_id, size_t client_id, SPDNotificationType state) {
    (void)client_id; (void)state;
    __atomic_store_n(&begin_id, msg_id, __ATOMIC_SEQ_CST);
    __sync_fetch_and_add(&begin_count, 1);
}
static void on_end(size_t msg_id, size_t client_id, SPDNotificationType state) {
    (void)client_id; (void)state;
    __atomic_store_n(&end_id, msg_id, __ATOMIC_SEQ_CST);
    __sync_fetch_and_add(&end_count, 1);
}
static int wait_file(const char *path, int timeout_ms) {
    for (int i = 0; i < timeout_ms / 10; i++) {
        if (access(path, F_OK) == 0) {
            return 1;
        }
        usleep(10000);
    }
    return access(path, F_OK) == 0;
}
static void on_cancel(size_t msg_id, size_t client_id, SPDNotificationType state) {
    (void)msg_id; (void)client_id; (void)state;
    __sync_fetch_and_add(&cancel_count, 1);
}
static int wait_for(volatile int *counter, int want, int timeout_ms) {
    for (int i = 0; i < timeout_ms / 10; i++) {
        if (__sync_fetch_and_add(counter, 0) >= want) {
            return 1;
        }
        usleep(10000);
    }
    return __sync_fetch_and_add(counter, 0) >= want;
}
#define FAIL(...) do { fprintf(stderr, "FAIL: " __VA_ARGS__); fprintf(stderr, "\n"); fflush(stderr); return 1; } while (0)

int main(void) {
    const char *marker = getenv("VGO_SLOW_MARKER");
    if (!marker || !*marker) {
        FAIL("VGO_SLOW_MARKER not set");
    }
    char *err = NULL;
    SPDConnectionAddress *addr = spd_get_default_address(&err);
    if (!addr) {
        FAIL("spd_get_default_address: %s", err ? err : "(null)");
    }
    SPDConnection *c = spd_open2("vgo-libspeechd", "main", "unknown",
                                 SPD_MODE_THREADED, addr, 0, &err);
    if (!c) {
        FAIL("spd_open2: %s", err ? err : "(null)");
    }
    SPDConnectionAddress__free(addr);
    c->callback_begin = on_begin;
    c->callback_end = on_end;
    c->callback_cancel = on_cancel;
    printf("LIBSPEECHD_OPEN_OK\n");
    fflush(stdout);

    if (spd_set_output_module(c, "slow") != 0) {
        FAIL("spd_set_output_module slow failed");
    }
    if (spd_set_notification_on(c, SPD_BEGIN) != 0 ||
        spd_set_notification_on(c, SPD_END) != 0 ||
        spd_set_notification_on(c, SPD_CANCEL) != 0) {
        FAIL("spd_set_notification_on failed");
    }

    int msg = spd_sayf(c, SPD_MESSAGE, "hello %s %d", "libspeechd", 42);
    if (msg <= 0) {
        FAIL("spd_sayf returned %d", msg);
    }
    if (!wait_for(&begin_count, 1, 5000)) {
        FAIL("begin callback not delivered (count=%d)", __atomic_load_n(&begin_count, __ATOMIC_SEQ_CST));
    }
    if (!wait_for(&end_count, 1, 5000)) {
        FAIL("end callback not delivered (count=%d)", __atomic_load_n(&end_count, __ATOMIC_SEQ_CST));
    }
    {
        size_t bid = __atomic_load_n(&begin_id, __ATOMIC_SEQ_CST);
        size_t eid = __atomic_load_n(&end_id, __ATOMIC_SEQ_CST);
        if (bid != (size_t)msg || eid != (size_t)msg) {
            FAIL("callback ids begin=%zu end=%zu want=%d", bid, eid, msg);
        }
    }
    printf("LIBSPEECHD_SAYF_OK\n");
    printf("LIBSPEECHD_NOTIFY_ON_OK\n");
    fflush(stdout);

    if (spd_set_voice_rate(c, 25) != 0) {
        FAIL("spd_set_voice_rate failed");
    }
    if (spd_get_voice_rate(c) != 25) {
        FAIL("spd_get_voice_rate = %d want 25", spd_get_voice_rate(c));
    }
    if (spd_set_voice_pitch(c, -10) != 0 || spd_get_voice_pitch(c) != -10) {
        FAIL("pitch roundtrip failed (got %d)", spd_get_voice_pitch(c));
    }
    printf("LIBSPEECHD_RATE_OK\n");
    fflush(stdout);

    // CANCEL self: active slow utterance must cancel without begin/end.
    int before_begin = __atomic_load_n(&begin_count, __ATOMIC_SEQ_CST);
    int before_cancel = __atomic_load_n(&cancel_count, __ATOMIC_SEQ_CST);
    unlink(marker);
    int m2 = spd_say(c, SPD_TEXT, "active message to cancel");
    if (m2 <= 0) {
        FAIL("spd_say active returned %d", m2);
    }
    // Deterministic sync: wait until the stub engine entered Synthesize
    // (marker) before cancelling, instead of sleeping a fixed margin.
    if (!wait_file(marker, 4000)) {
        FAIL("slow engine start marker never appeared");
    }
    if (spd_cancel(c) != 0) {
        FAIL("spd_cancel failed");
    }
    if (!wait_for(&cancel_count, before_cancel + 1, 3000)) {
        FAIL("cancel callback not delivered");
    }
    // Deterministic completion barrier: queue a follow-up on the same
    // (client, engine, voice) triple. The dispatcher serialises it behind the
    // cancelled message, so its END proves the cancelled lifecycle is fully
    // drained; any leaked begin/end would already have bumped the counters
    // (no fixed sleep).
    {
        int before_end = __atomic_load_n(&end_count, __ATOMIC_SEQ_CST);
        int barrier = spd_say(c, SPD_TEXT, "barrier after cancel");
        if (barrier <= 0) {
            FAIL("spd_say barrier returned %d", barrier);
        }
        if (!wait_for(&end_count, before_end + 1, 6000)) {
            FAIL("barrier utterance did not end (count=%d)",
                 __atomic_load_n(&end_count, __ATOMIC_SEQ_CST));
        }
        int b = __atomic_load_n(&begin_count, __ATOMIC_SEQ_CST);
        int e = __atomic_load_n(&end_count, __ATOMIC_SEQ_CST);
        size_t bid = __atomic_load_n(&begin_id, __ATOMIC_SEQ_CST);
        size_t eid = __atomic_load_n(&end_id, __ATOMIC_SEQ_CST);
        if (b != before_begin + 1) {
            FAIL("cancelled message emitted begin (count %d -> %d)",
                 before_begin, b);
        }
        if (e != before_end + 1) {
            FAIL("cancelled message emitted end (count %d -> %d)",
                 before_end, e);
        }
        if (bid != (size_t)barrier || eid != (size_t)barrier) {
            FAIL("unexpected lifecycle ids begin=%zu end=%zu want=%d",
                 bid, eid, barrier);
        }
    }
    printf("LIBSPEECHD_CANCEL_OK\n");
    fflush(stdout);

    // Notifications off + dead engine: terminal failure must not desync the
    // synchronous GET path (spd_get_voice_rate still returns the set value).
    if (spd_set_notification_off(c, SPD_BEGIN) != 0 ||
        spd_set_notification_off(c, SPD_END) != 0 ||
        spd_set_notification_off(c, SPD_CANCEL) != 0) {
        FAIL("spd_set_notification_off failed");
    }
    if (spd_set_output_module(c, "dead") != 0) {
        FAIL("spd_set_output_module dead failed");
    }
    (void)spd_say(c, SPD_TEXT, "to dead engine");
    usleep(300000);
    int rate = spd_get_voice_rate(c);
    if (rate != 25) {
        FAIL("spd_get_voice_rate after dead engine = %d want 25", rate);
    }
    if (spd_set_output_module(c, "silence") != 0) {
        FAIL("spd_set_output_module silence failed");
    }
    int m3 = spd_say(c, SPD_NOTIFICATION, "recovered after dead engine");
    if (m3 <= 0) {
        FAIL("spd_say after dead engine returned %d", m3);
    }
    printf("LIBSPEECHD_DEAD_SYNC_OK\n");
    fflush(stdout);

    spd_close(c);
    printf("LIBSPEECHD_CLOSE_OK\n");
    fflush(stdout);
    return 0;
}
`
