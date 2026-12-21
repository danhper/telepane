// Command fakeclaude stands in for Claude Code in the teleport tests. It is
// built to a file named claude so that its argv[0] base name is what telepane
// looks for. It keeps the files Claude Code keeps: a session file under
// <config>/sessions and a transcript under <config>/projects/<slug>.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// slug is the name of the projects subdirectory for cwd: every byte that is
// not an ASCII letter or digit becomes a dash.
func slug(cwd string) string {
	b := []byte(cwd)
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

func main() {
	resume := flag.String("resume", "", "session to resume")
	sessionID := flag.String("session-id", "", "id of a new session")
	busy := flag.Bool("busy", false, "report the session as working")
	flag.Parse()

	config := os.Getenv("CLAUDE_CONFIG_DIR")
	if config == "" {
		config = filepath.Join(os.Getenv("HOME"), ".claude")
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Println("fakeclaude: getwd:", err)
		os.Exit(1)
	}
	id := *resume
	if id == "" {
		id = *sessionID
	}
	if id == "" {
		fmt.Println("fakeclaude: no session id")
		os.Exit(1)
	}
	transcript := filepath.Join(config, "projects", slug(cwd), id+".jsonl")

	status := "idle"
	if *busy {
		status = "busy"
	}
	sessions := filepath.Join(config, "sessions")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		fmt.Println("fakeclaude:", err)
		os.Exit(1)
	}
	file := filepath.Join(sessions, fmt.Sprintf("%d.json", os.Getpid()))
	body := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"status":%q}`, os.Getpid(), id, cwd, status)
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		fmt.Println("fakeclaude:", err)
		os.Exit(1)
	}
	cleanup := func() { _ = os.Remove(file) }
	defer cleanup()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; cleanup(); os.Exit(1) }()

	if *resume != "" {
		data, err := os.ReadFile(transcript)
		if err != nil {
			fmt.Printf("fakeclaude MISSING TRANSCRIPT %s\n", transcript)
		} else {
			fmt.Printf("fakeclaude resumed %s lines=%d cwd=%s config=%s\n",
				id, bytes.Count(data, []byte("\n")), cwd, config)
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(transcript), 0o755); err != nil {
			fmt.Println("fakeclaude:", err)
			os.Exit(1)
		}
		lines := []string{
			fmt.Sprintf(`{"type":"user","sessionId":%q,"message":"hello"}`, id),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"message":"hi"}`, id),
		}
		if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			fmt.Println("fakeclaude:", err)
			os.Exit(1)
		}
		fmt.Printf("fakeclaude started %s\n", id)
	}
	if os.Getenv("FAKECLAUDE_SIGNED_OUT") != "" {
		fmt.Println("  ⏵⏵ auto mode on   Not logged in · run /login")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}
