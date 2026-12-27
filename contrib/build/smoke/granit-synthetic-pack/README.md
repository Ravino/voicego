# Synthetic Granit smoke pack

Test-only fixture for local `granit_smoke.sh` runs. `voice.vgv` is a tiny
synthetic VGV1 file containing one sine-wave unit; it is not speech, not
derived from any voice recording, and is not a catalog or release asset. The
catalog publish smoke container installs the real signed `granit-voice-miron*`
catalog assets instead; this fixture remains useful for offline wrapper tests
without the voice-pack release.
