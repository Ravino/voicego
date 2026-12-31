#!/bin/bash
# tremola_smoke.sh — isolated SSIP smoke for the tremola plugin (see voice_engine_smoke.sh).
set -euo pipefail
HERE="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
exec bash "${HERE}/voice_engine_smoke.sh" tremola "$@"
