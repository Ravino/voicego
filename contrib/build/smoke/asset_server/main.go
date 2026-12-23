// Command smoke_asset_server serves local smoke assets over loopback HTTP.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	var dirs multiFlag
	flag.Var(&dirs, "dir", "directory to serve (repeatable, first match wins)")
	flag.Var(&dirs, "extra-dir", "additional fallback asset directory (repeatable)")
	listenAddr := flag.String("listen", "127.0.0.1:0", "127.0.0.1 address to listen on")
	readyFile := flag.String("ready-file", "", "file to write the bound 127.0.0.1:port address")
	logFile := flag.String("log-file", "", "optional request log file")
	rewritePrefix := flag.String("rewrite-prefix", "", "optional URL prefix replaced with loopback base in rewritten index")
	rewritePrefix2 := flag.String("rewrite-prefix-2", "", "optional second URL prefix replaced with loopback base")
	rewriteSource := flag.String("rewrite-source", "", "optional source catalog JSON to rewrite")
	rewriteIndex := flag.String("rewrite-index", "", "optional output path for rewritten catalog JSON")
	flag.Parse()
	if len(dirs) == 0 || *readyFile == "" {
		fmt.Fprintln(os.Stderr, "smoke_asset_server: at least one -dir and -ready-file are required")
		os.Exit(2)
	}
	absDirs := make([]string, 0, len(dirs))
	for _, d := range dirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		absDirs = append(absDirs, abs)
	}
	var logMu sync.Mutex
	var logOut *os.File
	if *logFile != "" {
		var err error
		logOut, err = os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer logOut.Close()
	}
	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *rewritePrefix != "" && *rewriteIndex != "" {
		source := *rewriteSource
		if source == "" {
			source = filepath.Join(absDirs[0], "plugin-index-v2.json")
		}
		raw, err := os.ReadFile(source)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		base := []byte("http://" + ln.Addr().String() + "/")
		raw = bytes.ReplaceAll(raw, []byte(*rewritePrefix), base)
		if *rewritePrefix2 != "" {
			raw = bytes.ReplaceAll(raw, []byte(*rewritePrefix2), base)
		}
		tmp := *rewriteIndex + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := os.Rename(tmp, *rewriteIndex); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	fileHandlers := make([]http.Handler, len(absDirs))
	for i, d := range absDirs {
		fileHandlers[i] = http.FileServer(http.Dir(d))
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		clean := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), "/")
		served := false
		for i, d := range absDirs {
			full := filepath.Join(d, filepath.FromSlash(clean))
			if st, err := os.Stat(full); err == nil && !st.IsDir() {
				fileHandlers[i].ServeHTTP(sw, r)
				served = true
				break
			}
		}
		if !served {
			fileHandlers[0].ServeHTTP(sw, r)
		}
		if logOut != nil {
			logMu.Lock()
			fmt.Fprintf(logOut, "%s %s %d\n", r.Method, r.URL.Path, sw.status)
			logMu.Unlock()
		}
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	tmp := *readyFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(ln.Addr().String()+"\n"), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.Rename(tmp, *readyFile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
