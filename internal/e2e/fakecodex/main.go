// Command fakecodex stands in for Codex CLI in the teleport tests. It is built
// as "codex" so telepane recognizes it by name, keeps its rollout file open
// while running, and supports `codex resume -C <dir> <id>`.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "resume" {
		runResume(os.Args[2:])
		return
	}
	sessionID := flag.String("session-id", "", "id of a new session")
	busy := flag.Bool("busy", false, "leave the rollout in task_started")
	flag.Parse()
	if *sessionID == "" {
		fmt.Println("fakecodex: no session id")
		os.Exit(1)
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Println("fakecodex: getwd:", err)
		os.Exit(1)
	}
	cfg := codexHome()
	rollout := filepath.Join(cfg, "sessions", "2026", "12", "19", "rollout-2026-12-19T00-00-00-"+*sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o755); err != nil {
		fmt.Println("fakecodex:", err)
		os.Exit(1)
	}
	lines := []string{
		fmt.Sprintf(`{"timestamp":"2026-12-19T00:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":%q,"source":"cli"}}`, *sessionID, cwd),
		`{"timestamp":"2026-12-19T00:00:01Z","type":"event_msg","payload":{"type":"task_started"}}`,
	}
	if !*busy {
		lines = append(lines, `{"timestamp":"2026-12-19T00:00:02Z","type":"event_msg","payload":{"type":"task_complete"}}`)
	}
	f, err := os.OpenFile(rollout, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		fmt.Println("fakecodex:", err)
		os.Exit(1)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		fmt.Println("fakecodex:", err)
		os.Exit(1)
	}
	// Keep f open so telepane can discover the session from open descriptors.
	fmt.Printf("fakecodex started %s\n", *sessionID)
	waitExit()
}

func runResume(args []string) {
	fsFlag := flag.NewFlagSet("resume", flag.ExitOnError)
	cd := fsFlag.String("C", "", "working root")
	_ = fsFlag.Parse(args)
	if fsFlag.NArg() < 1 {
		fmt.Println("fakecodex: resume needs session id")
		os.Exit(1)
	}
	id := fsFlag.Arg(0)
	cwd, _ := os.Getwd()
	cfg := codexHome()
	var found string
	_ = filepath.WalkDir(filepath.Join(cfg, "sessions"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), "-"+id+".jsonl") {
			found = p
		}
		return nil
	})
	if found == "" {
		fmt.Printf("fakecodex MISSING ROLLOUT %s\n", id)
	} else {
		f, err := os.Open(found)
		if err != nil {
			fmt.Printf("fakecodex OPEN ERROR %v\n", err)
		} else {
			defer f.Close()
			data, _ := io.ReadAll(f)
			fmt.Printf("fakecodex resumed %s lines=%d cd=%s cwd=%s config=%s\n",
				id, bytes.Count(data, []byte("\n")), *cd, cwd, cfg)
		}
	}
	waitExit()
}

func codexHome() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	return filepath.Join(os.Getenv("HOME"), ".codex")
}

func waitExit() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; os.Exit(1) }()
	_, _ = io.Copy(io.Discard, os.Stdin)
}
