// Command fakeagy stands in for Antigravity CLI (agy) in the teleport tests.
// It is built as "agy", holds a presence lock open, keeps a SQLite conversation
// database under ~/.gemini/antigravity-cli, and supports `agy --resume <id>`.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	resume := flag.String("resume", "", "conversation to resume")
	sessionID := flag.String("session-id", "", "id of a new conversation")
	busy := flag.Bool("busy", false, "report conversation as running")
	title := flag.String("title", "", "conversation annotation title")
	flag.Parse()

	appDir := filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli")
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Println("fakeagy: getwd:", err)
		os.Exit(1)
	}
	id := *resume
	if id == "" {
		id = *sessionID
	}
	if id == "" {
		fmt.Println("fakeagy: no conversation id")
		os.Exit(1)
	}

	presDir := filepath.Join(appDir, "presence")
	if err := os.MkdirAll(presDir, 0o755); err != nil {
		fmt.Println("fakeagy:", err)
		os.Exit(1)
	}
	lockFile, err := os.OpenFile(filepath.Join(presDir, id+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		fmt.Println("fakeagy:", err)
		os.Exit(1)
	}
	defer lockFile.Close()

	dbPath := filepath.Join(appDir, "conversations", id+".db")
	annPath := filepath.Join(appDir, "annotations", id+".pbtxt")

	if *resume != "" {
		if _, err := os.Stat(dbPath); err != nil {
			fmt.Printf("fakeagy MISSING DB %s\n", dbPath)
		} else {
			steps := querySQL(dbPath, "SELECT COUNT(*) FROM steps;")
			ann, _ := os.ReadFile(annPath)
			fmt.Printf("fakeagy resumed %s steps=%s cwd=%s ann=%s\n",
				id, strings.TrimSpace(steps), cwd, strings.TrimSpace(string(ann)))
		}
		waitExit()
		return
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		fmt.Println("fakeagy:", err)
		os.Exit(1)
	}
	execSQL(dbPath, `
PRAGMA journal_mode=WAL;
CREATE TABLE IF NOT EXISTS steps (idx INTEGER PRIMARY KEY, step_type INTEGER NOT NULL DEFAULT 0, step_payload BLOB);
INSERT OR REPLACE INTO steps VALUES (0, 15, 'hello');
INSERT OR REPLACE INTO steps VALUES (1, 15, 'world');
`)
	if *title != "" {
		if err := os.MkdirAll(filepath.Dir(annPath), 0o755); err != nil {
			fmt.Println("fakeagy:", err)
			os.Exit(1)
		}
		if err := os.WriteFile(annPath, []byte(fmt.Sprintf("title:%q", *title)), 0o600); err != nil {
			fmt.Println("fakeagy:", err)
			os.Exit(1)
		}
	}
	status, notIdle := "CASCADE_RUN_STATUS_IDLE", 0
	if *busy {
		status, notIdle = "CASCADE_RUN_STATUS_RUNNING", 1
	}
	sumPath := filepath.Join(appDir, "conversation_summaries.db")
	execSQL(sumPath, fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  workspace_uris TEXT NOT NULL,
  status TEXT NOT NULL,
  not_fully_idle INTEGER NOT NULL
);
INSERT OR REPLACE INTO conversation_summaries VALUES ('%s', '["file://%s"]', '%s', %d);
`, id, strings.ReplaceAll(cwd, "'", "''"), status, notIdle))

	fmt.Printf("fakeagy started %s\n", id)
	waitExit()
}

func execSQL(dbPath, sql string) {
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		cmd := exec.Command(bin, dbPath)
		cmd.Stdin = strings.NewReader(sql)
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Printf("fakeagy sqlite3: %v %s\n", err, out)
			os.Exit(1)
		}
		return
	}
	cmd := exec.Command("python3", "-c", "import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); c.executescript(sys.argv[2]); c.commit(); c.close()", dbPath, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Printf("fakeagy python3: %v %s\n", err, out)
		os.Exit(1)
	}
}

func querySQL(dbPath, sql string) string {
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		cmd := exec.Command(bin, dbPath, sql)
		if out, err := cmd.Output(); err == nil {
			return string(out)
		}
	}
	cmd := exec.Command("python3", "-c", "import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); print(c.execute(sys.argv[2]).fetchone()[0]); c.close()", dbPath, sql)
	out, _ := cmd.Output()
	return string(out)
}

func waitExit() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; os.Exit(1) }()
	_, _ = io.Copy(io.Discard, os.Stdin)
}
