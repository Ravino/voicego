package transport

import (
	"net"
	"testing"
)

func TestPlainPolicy_Allow(t *testing.T) {
	mustPolicy := func(mode string, subnets []string) PlainPolicy {
		p, err := NewPlainPolicy(mode, subnets)
		if err != nil {
			t.Fatalf("NewPlainPolicy(%q): %v", mode, err)
		}
		return p
	}

	loopback4 := net.ParseIP("127.0.0.1")
	loopback6 := net.ParseIP("::1")
	publicIP := net.ParseIP("8.8.8.8")
	inSubnet := net.ParseIP("10.1.2.3")
	outSubnet := net.ParseIP("172.16.0.1")

	cases := []struct {
		name   string
		policy PlainPolicy
		ip     net.IP
		want   bool
	}{
		{"never rejects loopback", mustPolicy("never", nil), loopback4, false},
		{"never rejects public", mustPolicy("never", nil), publicIP, false},

		{"loopback_only accepts 127.0.0.1", mustPolicy("loopback_only", nil), loopback4, true},
		{"loopback_only accepts ::1", mustPolicy("loopback_only", nil), loopback6, true},
		{"loopback_only rejects public", mustPolicy("loopback_only", nil), publicIP, false},
		{"loopback_only rejects nil", mustPolicy("loopback_only", nil), nil, false},

		{"subnets accepts in-CIDR", mustPolicy("subnets", []string{"10.0.0.0/8"}), inSubnet, true},
		{"subnets rejects out-CIDR", mustPolicy("subnets", []string{"10.0.0.0/8"}), outSubnet, false},
		{"subnets rejects nil", mustPolicy("subnets", []string{"10.0.0.0/8"}), nil, false},

		{"always accepts public", mustPolicy("always", nil), publicIP, true},
		{"always accepts nil", mustPolicy("always", nil), nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.policy.Allow(tc.ip); got != tc.want {
				t.Fatalf("Allow(%v) = %v, want %v", tc.ip, got, tc.want)
			}
		})
	}
}

func TestNewPlainPolicy_BadCIDR(t *testing.T) {
	if _, err := NewPlainPolicy("subnets", []string{"nonsense"}); err == nil {
		t.Fatal("NewPlainPolicy: want error for bad CIDR")
	}
}

func TestNewPlainPolicy_BadMode(t *testing.T) {
	if _, err := NewPlainPolicy("occasionally", nil); err == nil {
		t.Fatal("NewPlainPolicy: want error for bad mode")
	}
}

func TestPlainMode_String(t *testing.T) {
	cases := map[PlainMode]string{
		PlainNever:        "never",
		PlainLoopbackOnly: "loopback_only",
		PlainSubnets:      "subnets",
		PlainAlways:       "always",
	}
	for m, want := range cases {
		if got := m.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", m, got, want)
		}
	}
}

// fakeAddrConn is a net.Conn whose RemoteAddr is test-controlled, so the
// policy gate and identity seam can be exercised without a real dial.
type fakeAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c fakeAddrConn) RemoteAddr() net.Addr { return c.remote }

func TestClientIdentity(t *testing.T) {
	tcp := fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 5000}}
	if got := ClientIdentity(tcp); got != "203.0.113.7" {
		t.Errorf("ClientIdentity(tcp) = %q, want 203.0.113.7", got)
	}
	// A UNIX peer has no IP-bearing remote addr; identity collapses to the
	// shared unix key.
	unix := fakeAddrConn{remote: &net.UnixAddr{Name: "@", Net: "unix"}}
	if got := ClientIdentity(unix); got != unixIdentity {
		t.Errorf("ClientIdentity(unix) = %q, want %q", got, unixIdentity)
	}
}

func TestPeerIP(t *testing.T) {
	tcp := fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}}
	if ip := peerIP(tcp); ip == nil || !ip.IsLoopback() {
		t.Errorf("peerIP(tcp loopback) = %v, want loopback", ip)
	}
	unix := fakeAddrConn{remote: &net.UnixAddr{Name: "@", Net: "unix"}}
	if ip := peerIP(unix); ip != nil {
		t.Errorf("peerIP(unix) = %v, want nil", ip)
	}
}
