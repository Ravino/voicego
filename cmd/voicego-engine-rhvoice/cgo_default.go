//go:build !rhvoice_real

// This package contains sibling .c files (ringbuffer.c, callback.c) + a header
// needed only for the real librhvoice backend (-tags rhvoice_real). The Go tool
// only permits .c files in a package that uses cgo, so this file makes the
// DEFAULT build cgo-aware with an empty preamble. The .c files themselves carry
// //go:build rhvoice_real constraints, so they are filtered out of the default
// build and add nothing to its link surface (no librhvoice dependency).

package main

import "C"
