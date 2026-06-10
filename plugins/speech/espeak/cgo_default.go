//go:build !espeak_real

package espeak

// The espeak package contains sibling .c files (ringbuffer.c,
// callback.c, plus ringbuffer.h) that are needed for the real
// libespeak backend (-tags espeak_real). The Go tool only permits
// .c files in a package that uses cgo. This file makes the default
// build cgo-aware with an empty preamble; the .c files themselves
// carry //go:build espeak_real constraints so they are filtered
// out and add nothing to the default build's link surface.

import "C"
