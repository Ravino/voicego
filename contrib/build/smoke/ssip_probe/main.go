// Command ssip_probe is a minimal isolated SSIP smoke client.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

type reply struct {
	code  int
	lines []string
}

func main() {
	sock := flag.String("sock", "", "unix socket path")
	engine := flag.String("engine", "", "expected default engine")
	language := flag.String("language", "", "expected default language")
	voice := flag.String("voice", "", "expected default voice")
	text := flag.String("text", "smoke test", "SPEAK payload")
	timeout := flag.Duration("timeout", 30*time.Second, "overall I/O timeout")
	flag.Parse()
	if *sock == "" {
		fatal("missing -sock")
	}
	conn, err := net.DialTimeout("unix", *sock, 10*time.Second)
	if err != nil {
		fatal("connect: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(*timeout))
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)

	send := func(line string) error {
		if _, err := w.WriteString(line + "\r\n"); err != nil {
			return err
		}
		return w.Flush()
	}
	read := func() (reply, error) {
		var rep reply
		for {
			raw, err := r.ReadString('\n')
			if err != nil {
				return rep, err
			}
			line := strings.TrimRight(raw, "\r\n")
			rep.lines = append(rep.lines, line)
			if len(line) >= 4 && line[3] == ' ' {
				code, err := strconv.Atoi(line[:3])
				if err != nil {
					return rep, fmt.Errorf("bad reply code %q", line)
				}
				rep.code = code
				return rep, nil
			}
		}
	}
	command := func(cmd string) (reply, error) {
		if err := send(cmd); err != nil {
			return reply{}, err
		}
		return read()
	}
	checkRep := func(label string, want int, got reply, err error) reply {
		if err != nil {
			fatal("%s: %v", label, err)
		}
		if got.code != want {
			fatal("%s: got %d (%v), want %d", label, got.code, got.lines, want)
		}
		return got
	}
	commandCheck := func(cmd string, want int) reply {
		rep, err := command(cmd)
		return checkRep(cmd, want, rep, err)
	}
	readCheck := func(label string, want int) reply {
		rep, err := read()
		return checkRep(label, want, rep, err)
	}
	firstBody := func(rep reply) string {
		if len(rep.lines) == 0 {
			return ""
		}
		ln := rep.lines[0]
		if len(ln) > 4 {
			return strings.TrimSpace(ln[4:])
		}
		return ""
	}

	commandCheck("HELLO", 200)
	cap := commandCheck("X-CAPABILITIES", 281)
	version := ""
	for _, ln := range cap.lines {
		if strings.HasPrefix(ln, "281-version:") {
			version = strings.TrimSpace(strings.TrimPrefix(ln, "281-version:"))
		}
	}
	if version == "" {
		fatal("X-CAPABILITIES missing version: %v", cap.lines)
	}

	engRep := commandCheck("X-ENGINES", 282)
	var defaultEngine string
	var enabled []string
	for _, ln := range engRep.lines {
		if !strings.HasPrefix(ln, "282-") {
			continue
		}
		body := strings.TrimPrefix(ln, "282-")
		if strings.Contains(body, " enabled") {
			fields := strings.Fields(body)
			if len(fields) > 0 {
				enabled = append(enabled, fields[0])
				if strings.HasSuffix(body, " default") {
					if defaultEngine != "" {
						fatal("X-ENGINES has multiple defaults: %v", engRep.lines)
					}
					defaultEngine = fields[0]
				}
			}
		}
	}
	if len(enabled) == 0 || defaultEngine == "" {
		fatal("X-ENGINES missing enabled/default: %v", engRep.lines)
	}
	if *engine != "" && defaultEngine != *engine {
		fatal("default engine = %q, want %q (enabled=%v)", defaultEngine, *engine, enabled)
	}

	modRep := commandCheck("GET OUTPUT_MODULE", 251)
	if got := firstBody(modRep); got != defaultEngine {
		fatal("GET OUTPUT_MODULE = %q, want %q", got, defaultEngine)
	}
	langRep := commandCheck("GET LANGUAGE", 251)
	gotLang := firstBody(langRep)
	if *language != "" && !strings.EqualFold(gotLang, *language) {
		fatal("GET LANGUAGE = %q, want %q", gotLang, *language)
	}
	voiceRep := commandCheck("GET VOICE", 251)
	gotVoice := firstBody(voiceRep)
	if *voice != "" && !strings.EqualFold(gotVoice, *voice) {
		fatal("GET VOICE = %q, want %q", gotVoice, *voice)
	}

	commandCheck("SET self NOTIFICATION all on", 220)
	if err := send("SPEAK"); err != nil {
		fatal("SPEAK send: %v", err)
	}
	readCheck("SPEAK data prompt", 230)
	if err := send(*text); err != nil {
		fatal("SPEAK text: %v", err)
	}
	if err := send("."); err != nil {
		fatal("SPEAK dot: %v", err)
	}
	readCheck("SPEAK queued", 225)
	for {
		rep, err := read()
		if err != nil {
			fatal("SPEAK completion: %v", err)
		}
		if rep.code == 702 {
			break
		}
		if rep.code == 703 {
			fatal("SPEAK failed/cancelled: %v", rep.lines)
		}
	}
	commandCheck("QUIT", 231)
	fmt.Printf("ok: ssip version=%s engines=%v default=%s language=%s voice=%s\n",
		version, enabled, defaultEngine, gotLang, gotVoice)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ssip_probe: "+format+"\n", args...)
	os.Exit(1)
}
