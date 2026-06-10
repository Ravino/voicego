# Transports (voicego)

voicego accepts SSIP connections over one or more **transports**. A transport is
a listener: a UNIX domain socket or a TCP socket, each optionally wrapped in
mutual TLS (mTLS — see `MTLS_SETUP.md`). The SSIP command semantics are
identical on every transport; only the wire underneath differs.

The default — and the only behaviour a pre-Phase-3 config produces — is a single
**plaintext UNIX socket**, exactly as `speech-dispatcher`. Everything below is
opt-in and additive.

## Backward compatibility

A config that only sets the legacy `[server].socket` keeps working unchanged: at
load time voicego synthesises an enabled `transports.unix` from it. The moment
ANY `[transports.*]` table is present, `[transports]` is authoritative and
`[server].socket` is ignored (a startup WARN is logged so the operator notices).

```toml
# Legacy, still valid — yields one plaintext UNIX socket:
[server]
socket = "$XDG_RUNTIME_DIR/voicego.sock"
```

## Configuration

```toml
[transports.unix]
enabled      = true
path         = "$XDG_RUNTIME_DIR/voicego.sock"
idle_timeout = ""          # unset → INFINITE for UNIX (see below)
mtls_enabled = false

[transports.tcp]
enabled               = true
host                  = "127.0.0.1"
port                  = 6570
idle_timeout          = ""              # unset → 1h for TCP (see below)
plain_allowed         = "loopback_only" # never | loopback_only | subnets | always
plain_allowed_subnets = []              # CIDRs, consulted only when plain_allowed = "subnets"
mtls_enabled          = false

[ssip.limits]
max_connections            = 1000   # per transport
max_connections_per_client = 10     # per client identity, per transport
max_frame_size             = 1048576 # binary-SSIP frame cap (bytes); see BINARY_SSIP.md
```

At least one transport must be enabled or validation fails.

## Idle timeout

Per-connection idle read timeout (Go duration string, e.g. `"30s"`, `"1h"`). An
explicit value — **including `"0s"` for infinite** — is always honoured. When
**unset**, the default depends on the transport type:

| Transport | `idle_timeout` unset | Why |
|-----------|----------------------|-----|
| UNIX | **infinite** (no timeout) | Preserves the long-lived idle connections Orca/`spd-say` hold over a filesystem-perm-gated local socket — matches prior behaviour. |
| TCP  | **1h** | DoS protection: an idle TCP connection must not pin a session goroutine forever. |

The idle deadline is re-armed before each command read (and before reading a
SPEAK data block), so an active connection never times out mid-use.

## Plain-TCP admission policy

A **plaintext** (non-TLS) TCP transport applies an IP admission gate before a
session is spawned. A rejected peer gets a best-effort `402` line, is closed, and
logged; it never reaches the SSIP layer.

| `plain_allowed` | Admits |
|-----------------|--------|
| `never` | nothing (rejects all plaintext TCP) |
| `loopback_only` *(default)* | loopback peers only (`127.0.0.0/8`, `::1`) |
| `subnets` | peers within `plain_allowed_subnets` (CIDR list, each must parse) |
| `always` | all peers (a single startup WARN is emitted) |

A **TLS-wrapped** TCP transport does NOT apply this gate — TLS is the
authentication, so the plaintext IP gate is absent on the TLS path (not merely
skipped). Exposing plaintext SSIP beyond loopback is discouraged; prefer mTLS.

## Connection limits

Both limits in `[ssip.limits]` are applied **per transport** (each enabled
transport has its own counters):

- `max_connections` (default 1000) — total concurrent sessions on the transport.
- `max_connections_per_client` (default 10) — concurrent sessions per client
  identity. The identity is the **peer IP** on a plaintext transport, the
  shared key `@unix` on a UNIX socket (already filesystem-perm gated), and the
  **certificate identity (`cert_id`)** on an mTLS transport (see `MTLS_SETUP.md`).

## TCP keepalive

Accepted TCP connections get `SO_KEEPALIVE` enabled (OS-default interval) so a
silently-dropped peer is eventually reaped independently of the idle timeout.

## Transport names

Transports report a stable name used in logs and the `X-CAPABILITIES` reply:
`unix`, `tcp`, `unix+tls`, `tcp+tls`.

## Examples

Plaintext UNIX only (the default; drop-in for speech-dispatcher):

```toml
[transports.unix]
enabled = true
path    = "$XDG_RUNTIME_DIR/voicego.sock"
```

UNIX (local clients) + TCP with mTLS (remote/authenticated clients):

```toml
[transports.unix]
enabled = true
path    = "$XDG_RUNTIME_DIR/voicego.sock"

[transports.tcp]
enabled      = true
host         = "0.0.0.0"
port         = 6570
mtls_enabled = true
# plain_allowed is irrelevant here — the TLS path has no plaintext gate.

[mtls]
server_cert = "/etc/voicego/tls/server.crt"
server_key  = "/etc/voicego/tls/server.key"
ca_path     = "/etc/voicego/tls/clients-ca.crt"
```

See `MTLS_SETUP.md` for the mTLS details and `BINARY_SSIP.md` for the optional
binary framing (`max_frame_size`).
