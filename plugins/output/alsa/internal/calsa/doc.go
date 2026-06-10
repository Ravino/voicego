// Package calsa is reserved for vendored ALSA C glue that needs to live
// in its own cgo compilation unit. The current backend (backend_alsa.go)
// needs no custom C helpers — it uses libasound primitives directly
// (snd_pcm_wait, snd_pcm_drain, snd_pcm_recover, …) — so the cgo preamble
// there is minimal and this package exposes nothing. If a custom C surface
// is ever needed it moves here.
//
// On default (!alsa_real) builds the stub backend lives in pure Go
// alongside the plugin package.
package calsa
