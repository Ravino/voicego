# mTLS Setup (voicego)

voicego can wrap any transport (UNIX or TCP — see `TRANSPORTS.md`) in **mutual
TLS**: the server presents a certificate AND requires every client to present
one signed by a trusted CA. It is **optional and off by default**; a config with
no `[mtls]` runs exactly as before (plaintext). Use it for authenticated
remote/TCP access, or as defense-in-depth on a multi-user box.

- **TLS 1.3 only.** `RequireAndVerifyClientCert`. Server cert hot-reloadable.
- Use case for a single-user desktop: not required. For multi-user or
  network-exposed deployments: recommended over plaintext TCP.

## Configuration

```toml
[transports.tcp]
enabled      = true
host         = "0.0.0.0"
port         = 6570
mtls_enabled = true        # opt this transport into mTLS

[mtls]                      # process-wide; shared by every mtls_enabled transport
server_cert           = "/etc/voicego/tls/server.crt"
server_key            = "/etc/voicego/tls/server.key"
ca_path               = "/etc/voicego/tls/clients-ca.crt"  # single client CA
revoked_serials_path  = "/etc/voicego/tls/revoked.txt"     # optional
revoked_check_interval = "5m"      # periodic revoked-set reload; default 5m
min_tls_version       = "1.3"      # only "1.3" is accepted
auto_reload_on_change = true       # fsnotify dir-watch of cert/key/revoked
```

`[mtls]` is consulted only when at least one transport sets `mtls_enabled = true`.
When mTLS is enabled, `server_cert`, `server_key` and `ca_path` are **mandatory
and must load at startup** (fatal otherwise). `revoked_serials_path` is optional
(missing → empty revoked set + WARN).

## Generating certificates

A throwaway local PKI (ECDSA P-256). The server cert needs `ExtKeyUsage:
ServerAuth` plus SANs covering the address clients dial; the client cert needs
`ExtKeyUsage: ClientAuth`. With OpenSSL:

```bash
# CA
openssl ecparam -genkey -name prime256v1 -out ca.key
openssl req -x509 -new -key ca.key -days 365 -subj "/CN=voicego client CA" -out ca.crt

# Server cert (SAN must match what clients dial — here 127.0.0.1 + localhost)
openssl ecparam -genkey -name prime256v1 -out server.key
openssl req -new -key server.key -subj "/CN=voicego server" -out server.csr
openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -days 365 \
  -extfile <(printf "subjectAltName=IP:127.0.0.1,DNS:localhost\nextendedKeyUsage=serverAuth") \
  -out server.crt

# Client cert
openssl ecparam -genkey -name prime256v1 -out client.key
openssl req -new -key client.key -subj "/CN=alice" -out client.csr
openssl x509 -req -in client.csr -CA ca.crt -CAkey ca.key -days 365 \
  -extfile <(printf "extendedKeyUsage=clientAuth") -out client.crt
```

`ca_path` → `ca.crt`; `server_cert`/`server_key` → `server.crt`/`server.key`.
Distribute `client.crt`/`client.key` + `ca.crt` to each client.

## Single-CA constraint

voicego currently supports **exactly one client CA**. `ca_path` must contain a
single certificate; a bundle with more than one is rejected at startup with a
clear error. This is because revocation keys on the certificate serial, and X.509
serials are unique only per-issuer (see revocation below). Multi-CA support is
deferred to a future phase.

## TLS 1.3 cipher suites

There is **no `cipher_suites` knob**. Under TLS 1.3 the Go standard library fixes
the cipher suites at runtime (AES-128-GCM, AES-256-GCM, ChaCha20-Poly1305) and
does not allow restricting them. `min_tls_version` accepts only `"1.3"`; anything
lower is rejected by config validation. Session resumption tickets are left
enabled (Go default, auto-rotated); there is no renegotiation in TLS 1.3.

## Post-quantum hybrid key exchange

With Go 1.26 and the default TLS 1.3 settings, voicego negotiates the
post-quantum hybrid key exchange `X25519MLKEM768` out of the box (Go 1.26
also enables `SecP256r1MLKEM768` and `SecP384r1MLKEM1024`; the first common
preference wins). `BuildServerTLSConfig` leaves `CurvePreferences` empty so
the groups come from `crypto/tls` defaults, not a hard-coded list.
`TestTLSTransport_PQCHybridKeyExchangeDefault` in
`internal/transport/pqc_test.go` verifies that the default mTLS transport
negotiates TLS 1.3 with `X25519MLKEM768` while full client-certificate
verification and cert-bound identity still hold — mTLS behaviour is
unchanged. This is key exchange only; certificate authentication remains
X.509. `GODEBUG=tlsmlkem=0` disables the hybrid groups (the test asserts the
default posture and fails under that override).

## Client identity is bound to the certificate

On an mTLS connection the client's identity is derived from its **verified leaf
certificate**, not from anything the client asserts over SSIP:

- **`cert_id` = `sha256(cert.Raw)[:16]` (hex)** — the immutable security identity.
  It keys the per-client connection limit and is the basis for future per-client
  ownership checks. It cannot be changed over the wire.
- **`display_name` = the certificate Subject CN** — a cosmetic label only.
  `SET self CLIENT_NAME` updates this display label and **nothing else**; it can
  never change `cert_id`. So a client cannot impersonate another's identity by
  renaming itself.
- **`audit_serial` = the certificate serial** — used in audit logs and as the
  revocation key.

All three appear in the audit log for an accepted mTLS session.

## Revocation

### `revoked.txt` format

One hex serial per line (no colons, no `0x` prefix, base-16). `#` starts a
comment (full-line or trailing). Blank lines are ignored. A malformed line is
WARNed and skipped (the rest of the file still loads).

```
# revoked client serials
1a2b3c4d5e6f7081
b00f...                # trailing comment ok
```

A missing/unreadable file at startup → empty set + WARN (not fatal). A failed
reload keeps the last-good set.

### Hot-reload procedure

The cert/key and the revoked set reload **without a restart**:

- **`SIGHUP`** reloads both the server cert/key and the revoked set immediately
  (works regardless of `auto_reload_on_change`). The signal is handled for the
  whole daemon lifetime and always triggers the serialized reload worker: the
  independent mTLS reload runs first via `ReloadWithResult` (even when mTLS is
  disabled, recording `last_reload.mtls.outcome` as `unchanged`, `reloaded`,
  `failed`, `disabled`, or `skipped`), then reloadable `[engines]`/`[defaults]`
  and routing changes are applied by snapshot swap and engine reconcile.
  Restart-required `[server]`/transport/SSIP-limit/mTLS-structure/output
  changes are reported in `restart_required`/`restart_required_files` and stay
  on the active snapshot until a restart; every attempt rewrites `runtime.json`.
  `SIGHUP` is never ignored or allowed to fall through to Go's default
  terminate disposition.
- **`auto_reload_on_change = true`** additionally watches the cert/key/revoked
  *directory* with fsnotify (a directory watch survives the editor/tooling
  `write-temp + rename` pattern that a plain file watch would miss).
- The revoked set is **also** reloaded periodically every `revoked_check_interval`
  (default `5m`).
- The server cert and key are validated as a pair (`X509KeyPair`) and swapped
  **atomically as one unit** — never a half-swap. A failed reload (parse error,
  missing file) keeps the OLD cert and logs the error; the listener never breaks.
- When a reload adds a serial that belongs to a **live** session, that session is
  closed asynchronously and immediately rather than waiting for the next
  reconnect. **No in-band SSIP message is guaranteed:** the transport aborts the
  underlying connection directly (no raw `402` text is written, so a binary-framed
  mTLS session can never have text injected mid-frame and a text session cannot
  race its writer). The client observes the connection close; server-side session
  teardown runs the normal cleanup/deregister path. Revocation reload releases
  its internal lock after swapping the revoked set and bounds its wait on the
  asynchronous victim closes (500 ms), so a stalled revoked client cannot block
  certificate reloads or subsequent revocations. The close is idempotent.

To rotate the server certificate: write the new `server.crt`/`server.key` into
the configured directory (atomically, e.g. write-temp + rename) and either send
`SIGHUP` or rely on the directory watch.

## TLS 1.3 handshake nuance (client behaviour)

Under TLS 1.3 the **client's** `Handshake()` can return *success* before the
server's post-handshake verification (chain/expiry/EKU and the voicego revoked
check) has propagated back. A rejected client (revoked, expired, wrong-CA, or
no-cert) therefore often does NOT see a synchronous handshake error — instead the
connection is **closed on its first read/write**, with no successful SSIP `HELLO`
reply.

**Clients must treat a connection that closes immediately after the handshake
(before a `2xx` HELLO reply) as an authentication rejection.** This is by design:
the server returns only a generic failure to the client and writes the specific
reason (serial, expired/wrong-CA/revoked, peer address) to its own audit log — it
never leaks cert paths, CA structure, or config to the client.

## Quick local test

```bash
voicegod -config /etc/voicego/voicego.toml         # with the [mtls] config above
# then connect a client over tcp+mtls presenting client.crt/client.key,
# verifying the server against ca.crt, ServerName matching a server-cert SAN.
```
