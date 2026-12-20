package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// NormalizeListenAddr validates and normalizes an observability HTTP listen
// address ([server].pprof_addr / [server].metrics_addr).
//
// Rules (v2.3 design §2.2):
//   - surrounding whitespace is trimmed; empty (or whitespace-only) means the
//     endpoint is disabled and returns ("", false, nil);
//   - the value must be host:port or :port (net.SplitHostPort); schemes, URLs,
//     paths, queries, whitespace and missing/empty ports are rejected;
//   - the port must be decimal 0..65535 (0 is allowed; the actual bound port
//     is logged at startup);
//   - an empty host and "localhost" normalize to 127.0.0.1 (loopback by
//     default, never the wildcard address);
//   - any other host must be an IP literal (IPv6 must be bracketed as
//     [addr]:port; zones are rejected); other hostnames are rejected so DNS
//     resolver ambiguity cannot pick an unexpected address;
//   - non-loopback IP literals (0.0.0.0, ::, LAN IPs) are allowed, and exposed
//     reports whether the normalized address binds beyond loopback so the
//     caller can log one WARN.
func NormalizeListenAddr(raw string) (normalized string, exposed bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, nil
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", false, errors.New("must not contain whitespace")
	}
	if strings.Contains(s, "://") || strings.ContainsAny(s, "/?#") {
		return "", false, fmt.Errorf("must be host:port, not a URL or path (got %q)", raw)
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return "", false, fmt.Errorf("must be host:port (got %q): %v", raw, err)
	}
	if port == "" {
		return "", false, errors.New("port must not be empty")
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return "", false, fmt.Errorf("invalid port %q (want 0..65535)", port)
		}
	}
	p, convErr := strconv.Atoi(port)
	if convErr != nil || p < 0 || p > 65535 {
		return "", false, fmt.Errorf("invalid port %q (want 0..65535)", port)
	}
	port = strconv.Itoa(p)

	if host == "" || strings.EqualFold(host, "localhost") {
		return net.JoinHostPort("127.0.0.1", port), false, nil
	}
	ip, parseErr := netip.ParseAddr(host)
	if parseErr != nil {
		return "", false, fmt.Errorf("invalid host %q: must be an IP literal or localhost", host)
	}
	if ip.Zone() != "" {
		return "", false, fmt.Errorf("invalid host %q: IPv6 zone is not supported", host)
	}
	return net.JoinHostPort(ip.String(), port), !ip.IsLoopback(), nil
}
