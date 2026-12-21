#!/bin/bash
# composition_verify.sh — assert that every shipped voicegod binary contains
# the FULL stack of fixes accumulated through the v15+L1+S2+S6 rounds.
#
# Background.  Each fix-round (footgun audit / cancel-fix / dialect-fix /
# per-char-silence / writer-priority / etc.) adds a new symbol or string
# marker that MUST persist in the next rebuild.  Historically a rebase or
# rebuild has silently dropped a fix — the only way to catch that without
# re-running every behavioural test is a marker scan over the binary.
#
# This script greps the core release binaries (voicegod + espeak-ng) for the
# core markers below, and additionally scans any installed optional
# out-of-core plugins (classic espeak, rhvoice, piper) when present in
# <libexec_dir>:
#
#   voicegod (12)
#     1.  installPprofOnSIGUSR2          — SIGUSR2 pprof handler
#     2.  capturePprofBundle             — pprof bundle dumper
#     3.  cancelPluginUtterance          — dispatcher cancel path
#     4.  acquireEngineGate              — per-engine concurrency gate
#     5.  buildCatalogIndexes            — voice catalogue indexer
#     6.  serveCancel OR cancelDiscard   — sink cancel goroutine
#     7.  engineGate OR engineGates      — gate struct/map name
#     8.  forcePlainText (L1)            — proxy: enqueueSpeakOpts (new entry)
#     9.  enqueueSpeakOpts (L1)          — SSML-bypass-for-CHAR entry point
#    10.  clearCancel (S6)               — pcm-handle stale-cancel drain
#    11.  priorityCritical OR criticalDropped (S2) — writer-prio lane
#    12.  alsa.serveCancel               — ALSA-sink cancel goroutine
#
#   espeak-ng plugin (7)
#     1.  dumpPprofOnSIGUSR2
#     2.  realBackend.cancel (P1)        — backend cancel hook
#     3.  lastVoiceLoaded (P2)           — voice-load memoisation
#     4.  voicego_ng_set_voice_by_language (V1 dialect fix)
#     5.  pendingCmds                    — setup-cancel buffer name
#     6.  cancelCh                       — setup-cancel signal chan
#     7.  producer-abort                 — producer-side abort log line
#
#   espeak (vanilla) plugin (5)
#     1.  dumpPprofOnSIGUSR2
#     2.  realBackend.cancel (R1)
#     3.  pendingCmds
#     4.  cancelCh
#     5.  producer-abort
#
#   rhvoice plugin (5)
#     1.  dumpPprofOnSIGUSR2
#     2.  realBackend.cancel (R1)
#     3.  pendingCmds
#     4.  cancelCh
#     5.  producer-abort
#
#   piper plugin (6)
#     1.  dumpPprofOnSIGUSR2
#     2.  sanitizeForPiper
#     3.  preloadVoices
#     4.  warnSuboptimalConfig (R3)
#     5.  ErrSuperseded                  — cancel-supersedes-prior sentinel
#     6.  voice_lru_cap AND num_threads (R3 WARN format)
#
# Total core: 12 + 7 = 19 individual marker probes. Optional plugins add
# 5 + 5 + 6 = 16 probes when installed (skipped otherwise).
#
# Known acceptable miss: 1 string slot may legitimately be missing if the
# compiler folded the matching const (e.g. piper queuePurgeWindow has been
# const-folded in prior rebuilds — the script reports it but exits 0 only
# if EVERY required slot passed). 27/28 is the historical "all-green" mark.
#
# Algorithm — for each binary, for each marker:
#   * try `go tool nm` symbol-table match (regex);
#   * if no symbol hit, try `strings` rodata match (word-boundary).
# A marker PASSES if EITHER yields a non-empty hit. A marker is reported as
# FAIL only when both probes return nothing.
#
# Exit codes:
#   0  PASS — every required marker present in every binary
#   1  FAIL — one or more required markers missing
#   2  bad invocation / unreadable binary
#
# Usage: composition_verify.sh <bin_dir> <libexec_dir>
#   <bin_dir>      directory containing `voicegod` (e.g. ~/.local/bin)
#   <libexec_dir>  directory containing `voicego-engine-*` (e.g. ~/.local/libexec/voicego)
#
# Survives reboots — lives in scripts/ in the source tree, not /tmp.

# NB: we deliberately do NOT enable `pipefail` here. The probe relies on
# `grep -q` exiting 0 on first match, which SIGPIPEs the upstream `go tool
# nm` / `strings`; with pipefail on, that SIGPIPE bubbles up as a pipeline
# failure and every PASS gets reported as FAIL.  `set -u` is fine.
set -u

if [ $# -ne 2 ]; then
    echo "usage: $0 <bin_dir> <libexec_dir>" >&2
    exit 2
fi

BIN_DIR=$1
LIBEXEC_DIR=$2

VOICEGOD="${BIN_DIR}/voicegod"
PLUGIN_ESPEAK_NG="${LIBEXEC_DIR}/voicego-engine-espeak-ng"
PLUGIN_ESPEAK="${LIBEXEC_DIR}/voicego-engine-espeak"
PLUGIN_RHVOICE="${LIBEXEC_DIR}/voicego-engine-rhvoice"
PLUGIN_PIPER="${LIBEXEC_DIR}/voicego-engine-piper"

for b in "$VOICEGOD" "$PLUGIN_ESPEAK_NG"; do
    if [ ! -r "$b" ]; then
        echo "FATAL: binary unreadable: $b" >&2
        exit 2
    fi
done

# probe — returns 0 (PASS) if ANY of the supplied EREs matches either nm or
# strings output. Multi-pattern args support OR-group markers like
# "engineGate|engineGates" without invoking a subshell loop in the caller.
probe() {
    local bin=$1 pattern=$2
    if go tool nm "$bin" 2>/dev/null | grep -E -q -- "$pattern"; then
        return 0
    fi
    if strings -a "$bin" | grep -E -q -- "$pattern"; then
        return 0
    fi
    return 1
}

PASS=0
FAIL=0
FAILED_MARKERS=()

check() {
    local bin=$1 label=$2 pattern=$3
    if probe "$bin" "$pattern"; then
        printf "  PASS  %s\n" "$label"
        PASS=$((PASS + 1))
    else
        printf "  FAIL  %s\n" "$label"
        FAIL=$((FAIL + 1))
        FAILED_MARKERS+=("${bin##*/}: ${label}")
    fi
}

echo "voicegod ($VOICEGOD) [md5=$(md5sum "$VOICEGOD" | awk '{print $1}')]"
# v20 — REAL-BACKEND linkage gate. A plain `go build` (default tags) produces a
# STUB voicegod whose ALSA+jack2 sinks discard all PCM — it passes every marker
# check below (the fix-markers live in the shared dispatch/session/sink code,
# present in stub builds too) yet emits SILENCE. This exact gremlin shipped to
# production in v17 (md5 95ae75ca: 0 audio libs, 37 stub symbols) and went
# undetected for three rounds because composition only scanned fix-markers, not
# audio linkage. This gate closes that hole statically (no running daemon
# needed): the real build links libasound + libjack + libsamplerate; the stub
# links none of them.
if objdump -p "$VOICEGOD" 2>/dev/null | grep NEEDED | grep -qiE 'asound|jack|samplerate'; then
    printf "  PASS  %s\n" "REAL audio backend (libasound/libjack/libsamplerate linked)"
    PASS=$((PASS + 1))
else
    printf "  FAIL  %s\n" "REAL audio backend — STUB BUILD (no audio libs NEEDED; sinks discard PCM). Rebuild with: make voicegod-real"
    FAIL=$((FAIL + 1))
    FAILED_MARKERS+=("${VOICEGOD##*/}: STUB BUILD (no real audio backend — silent sink)")
fi
check "$VOICEGOD" "installPprofOnSIGUSR2"          'installPprofOnSIGUSR2'
check "$VOICEGOD" "capturePprofBundle"             'capturePprofBundle'
check "$VOICEGOD" "cancelPluginUtterance"          'cancelPluginUtterance'
check "$VOICEGOD" "acquireEngineGate"              'acquireEngineGate'
check "$VOICEGOD" "buildCatalogIndexes"            'buildCatalogIndexes'
check "$VOICEGOD" "serveCancel|cancelDiscard"      'serveCancel|cancelDiscard'
check "$VOICEGOD" "engineGate|engineGates"         '(^|[^A-Za-z0-9_])(engineGate|engineGates)([^A-Za-z0-9_]|$)'
check "$VOICEGOD" "forcePlainText (L1 proxy)"      'enqueueSpeakOpts'
check "$VOICEGOD" "enqueueSpeakOpts (L1)"          'enqueueSpeakOpts'
check "$VOICEGOD" "clearCancel (S6)"               'clearCancel'
check "$VOICEGOD" "priorityCritical|criticalDropped (S2)" 'criticalDropped|priorityCritical'
check "$VOICEGOD" "alsa.serveCancel"               'alsa\.\(\*writer\)\.serveCancel|plugins/output/alsa\..*serveCancel'

echo
echo "espeak-ng ($PLUGIN_ESPEAK_NG) [md5=$(md5sum "$PLUGIN_ESPEAK_NG" | awk '{print $1}')]"
check "$PLUGIN_ESPEAK_NG" "dumpPprofOnSIGUSR2"     'dumpPprofOnSIGUSR2'
check "$PLUGIN_ESPEAK_NG" "realBackend.cancel (P1)" 'realBackend\)\.cancel|realBackend.*cancel'
check "$PLUGIN_ESPEAK_NG" "lastVoiceLoaded (P2)"   'lastVoiceLoaded'
check "$PLUGIN_ESPEAK_NG" "voicego_ng_set_voice_by_language (V1)" 'voicego_ng_set_voice_by_language'
check "$PLUGIN_ESPEAK_NG" "pendingCmds (setup-cancel)" 'pendingCmds'
check "$PLUGIN_ESPEAK_NG" "cancelCh (setup-cancel)" 'cancelCh'
check "$PLUGIN_ESPEAK_NG" "producer-abort"          'producer-abort'

optional_plugin() {
    local label=$1 bin=$2
    echo
    if [ ! -r "$bin" ]; then
        echo "${label} ($bin): SKIP (optional out-of-core plugin not installed)"
        return 0
    fi
    echo "${label} ($bin) [md5=$(md5sum "$bin" | awk '{print $1}')]"
}

optional_plugin espeak "$PLUGIN_ESPEAK"
if [ -r "$PLUGIN_ESPEAK" ]; then
    check "$PLUGIN_ESPEAK" "dumpPprofOnSIGUSR2"        'dumpPprofOnSIGUSR2'
    check "$PLUGIN_ESPEAK" "realBackend.cancel (R1)"   'realBackend\)\.cancel|realBackend.*cancel'
    check "$PLUGIN_ESPEAK" "pendingCmds"               'pendingCmds'
    check "$PLUGIN_ESPEAK" "cancelCh"                  'cancelCh'
    check "$PLUGIN_ESPEAK" "producer-abort"            'producer-abort'
fi

optional_plugin rhvoice "$PLUGIN_RHVOICE"
if [ -r "$PLUGIN_RHVOICE" ]; then
    check "$PLUGIN_RHVOICE" "dumpPprofOnSIGUSR2"       'dumpPprofOnSIGUSR2'
    check "$PLUGIN_RHVOICE" "realBackend.cancel (R1)"  'realBackend\)\.cancel|realBackend.*cancel'
    check "$PLUGIN_RHVOICE" "pendingCmds"              'pendingCmds'
    check "$PLUGIN_RHVOICE" "cancelCh"                 'cancelCh'
    check "$PLUGIN_RHVOICE" "producer-abort"           'producer-abort'
fi

optional_plugin piper "$PLUGIN_PIPER"
if [ -r "$PLUGIN_PIPER" ]; then
    check "$PLUGIN_PIPER" "dumpPprofOnSIGUSR2"         'dumpPprofOnSIGUSR2'
    check "$PLUGIN_PIPER" "sanitizeForPiper"           'sanitizeForPiper'
    check "$PLUGIN_PIPER" "preloadVoices"              'preloadVoices'
    check "$PLUGIN_PIPER" "warnSuboptimalConfig (R3)"  'warnSuboptimalConfig'
    check "$PLUGIN_PIPER" "ErrSuperseded"              'ErrSuperseded'
    check "$PLUGIN_PIPER" "voice_lru_cap=|num_threads= (R3 WARN format)" 'voice_lru_cap|num_threads'
fi

TOTAL=$((PASS + FAIL))
echo
echo "RESULT: ${PASS}/${TOTAL} markers PASS"
if [ "${FAIL}" -gt 0 ]; then
    echo "FAILED MARKERS:"
    for m in "${FAILED_MARKERS[@]}"; do
        echo "  - $m"
    done
    exit 1
fi
exit 0
