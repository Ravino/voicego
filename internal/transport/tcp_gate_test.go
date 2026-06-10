package transport

import (
	"bufio"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// acceptOne runs tr.Accept on a goroutine and returns a channel delivering
// the result, so the test can dial, then assert what Accept did (admit vs
// reject-and-keep-blocking).
type acceptOutcome struct {
	conn net.Conn
	err  error
}

func acceptOne(tr *TCPTransport) <-chan acceptOutcome {
	ch := make(chan acceptOutcome, 1)
	go func() {
		c, err := tr.Accept()
		ch <- acceptOutcome{conn: c, err: err}
	}()
	return ch
}

// TestTCP_PlainPolicy_NeverRejectsLoopback: a "never" policy must reject even
// a loopback dial. The rejected conn is closed by the transport (the client
// sees a courtesy 402 line then EOF), and Accept does NOT return it — it
// keeps blocking for the next connection.
func TestTCP_PlainPolicy_NeverRejectsLoopback(t *testing.T) {
	pol, err := NewPlainPolicy("never", nil)
	if err != nil {
		t.Fatalf("NewPlainPolicy: %v", err)
	}
	tr := NewTCP("127.0.0.1", 0, pol, nil)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	accCh := acceptOne(tr)

	client, err := net.Dial("tcp", tr.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	// The transport writes a courtesy error line and closes; the client read
	// should drain that line then hit EOF.
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	br := bufio.NewReader(client)
	line, _ := br.ReadString('\n')
	if line == "" {
		t.Error("expected a courtesy rejection line before close")
	}
	// Accept must NOT have returned an admitted conn (it loops past the
	// rejected one and keeps blocking). Give it a beat; if a conn arrives,
	// the gate failed to reject.
	select {
	case out := <-accCh:
		if out.conn != nil {
			_ = out.conn.Close()
			t.Fatal("Accept returned a conn under policy=never (gate did not reject)")
		}
	case <-time.After(200 * time.Millisecond):
		// Expected: Accept is still blocking for the next (never-arriving) conn.
	}
}

// TestTCP_PlainPolicy_LoopbackAccepts: "loopback_only" admits 127.0.0.1, and
// the admitted conn has keepalive enabled (best-effort SO_KEEPALIVE assert).
func TestTCP_PlainPolicy_LoopbackAccepts(t *testing.T) {
	pol, err := NewPlainPolicy("loopback_only", nil)
	if err != nil {
		t.Fatalf("NewPlainPolicy: %v", err)
	}
	tr := NewTCP("127.0.0.1", 0, pol, nil)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	accCh := acceptOne(tr)
	client, err := net.Dial("tcp", tr.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	select {
	case out := <-accCh:
		if out.err != nil {
			t.Fatalf("Accept: %v", out.err)
		}
		defer out.conn.Close()
		assertKeepAlive(t, out.conn)
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not admit a loopback peer")
	}
}

// assertKeepAlive best-effort checks SO_KEEPALIVE is set on the accepted
// *net.TCPConn via the raw fd. A platform that does not expose the option is
// not failed (the option type is what matters: we did call SetKeepAlive).
func assertKeepAlive(t *testing.T, conn net.Conn) {
	t.Helper()
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("accepted conn is %T, want *net.TCPConn", conn)
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		t.Logf("SyscallConn unavailable: %v (skipping SO_KEEPALIVE read)", err)
		return
	}
	var (
		val     int
		soErr   error
		ctrlErr error
	)
	ctrlErr = raw.Control(func(fd uintptr) {
		val, soErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_KEEPALIVE)
	})
	if ctrlErr != nil || soErr != nil {
		t.Logf("getsockopt SO_KEEPALIVE unavailable (ctrl=%v so=%v); skipping", ctrlErr, soErr)
		return
	}
	if val == 0 {
		t.Error("SO_KEEPALIVE not enabled on accepted conn")
	}
}

// TestTCP_PlainPolicy_AcceptUnblocksOnClose: Close while Accept is gating must
// make Accept return an error (net.ErrClosed), not hang forever.
func TestTCP_PlainPolicy_AcceptUnblocksOnClose(t *testing.T) {
	pol, _ := NewPlainPolicy("never", nil)
	tr := NewTCP("127.0.0.1", 0, pol, nil)
	if err := tr.Listen(t.Context()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	accCh := acceptOne(tr)
	_ = tr.Close()
	select {
	case out := <-accCh:
		if out.err == nil {
			t.Fatal("Accept returned nil err after Close")
		}
		if !errors.Is(out.err, net.ErrClosed) {
			t.Fatalf("Accept err = %v, want net.ErrClosed", out.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not unblock after Close")
	}
}
