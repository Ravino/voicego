# voicego — SSIP Wire Protocol Divergences from speech-dispatcher

voicego implements SSIP for drop-in speech-dispatcher
compatibility. The implementation is faithful to upstream
wire semantics with a small set of intentional and
pre-existing divergences documented here.

Reference: refs/speech-dispatcher/src/server/msg.h
Last reviewed: v2.0.2

## 1. Error code family — 4xx vs 3xx (pre-existing)

voicego uses 4xx codes for COULDNT_SET_* errors where
upstream speech-dispatcher uses 3xx:

| Error                       | upstream | voicego |
|-----------------------------|----------|---------|
| ERR_COULDNT_SET_PRIORITY    | 301      | 418     |
| ERR_COULDNT_SET_LANGUAGE    | 302      | 423     |
| ERR_COULDNT_SET_RATE        | 303      | 428     |
| ERR_COULDNT_SET_PITCH       | 304      | 429     |
| ERR_COULDNT_SET_PUNCT_MODE  | 305      | 424     |
| ERR_COULDNT_SET_OUTPUT_MOD  | 312      | 422     |
| ERR_COULDNT_SET_PAUSE       | 313      | 432     |
| ERR_COULDNT_SET_VOLUME      | 314      | 430     |
| ERR_COULDNT_SET_SSML        | 315      | 434     |
| ERR_COULDNT_SET_NOTIFICATION| 316      | 435     |

Source: internal/ssip/codes.go (predates v2.0.1).

Wire phrases match upstream verbatim. Only numeric codes
differ.

Impact: clients branching on 3-digit code class (2xx/4xx/5xx)
are unaffected. Clients branching on specific numeric codes
(e.g. `if code == 312`) will see different responses from
voicego vs speech-dispatcher.

Observed clients tested:
- speechd Python library: class-based branching, unaffected
- Orca: class-based branching via SSIPCommunicationError,
  unaffected
- spd-say: minimal branching, unaffected

## 2. Intentional safety divergences (v2.0.2+)

### SET OUTPUT_MODULE <unknown>: fail-fast at SET
- upstream: 216 OK on any name, fails at SPEAK with 502
- voicego v2.0.2+: 422 immediately on unknown name
- Rationale: voicego is optimized for blind operators where
  silent stalls are catastrophic. Fail-fast on SET surfaces
  engine-name mismatches immediately.
- Since: v2.0.2
- Empty value preserved as deferred lookup (matches upstream)

## 3. Resolution roadmap

- 4xx-vs-3xx canonicalization: candidate for v2.1.0 wire
  release. Will be a breaking change for any voicego-only
  clients depending on 4xx codes.
- v2.1.0 may add a compatibility flag to emit canonical 3xx
  codes (TBD architectural decision).
- Intentional safety divergences (section 2) are permanent
  by design — they prioritize blind-user safety over 1:1
  upstream parity.
