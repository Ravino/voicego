package main

import (
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"strings"

	"voicego/internal/server"
)

// printVersion writes the daemon's version and Go build information. It is
// read at runtime (server.Version via debug.ReadBuildInfo / ldflags
// versionOverride) so it also proves the embedded build info survives release
// transforms such as UPX packing.
func printVersion(w io.Writer) error {
	if _, err := fmt.Fprintf(w, "voicegod %s\n", server.Version); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "go=%s os=%s arch=%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH); err != nil {
		return err
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi == nil {
		_, err := fmt.Fprintln(w, "buildinfo=unavailable")
		return err
	}
	if _, err := fmt.Fprintf(w, "mod=%s@%s\n", bi.Main.Path, bi.Main.Version); err != nil {
		return err
	}
	var settings []string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision", "vcs.modified", "vcs.time", "GOAMD64":
			settings = append(settings, s.Key+"="+s.Value)
		}
	}
	if len(settings) > 0 {
		if _, err := fmt.Fprintf(w, "%s\n", strings.Join(settings, " ")); err != nil {
			return err
		}
	}
	return nil
}
