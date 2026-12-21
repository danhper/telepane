package program

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const testCodexUUID = "01a26fac-4e98-71f1-9fbf-a12c223b4632"
const testCodexUUID2 = "01a26fac-4efd-7753-92ed-3fda5318df2e"

func writeCodexRollout(t *testing.T, codexHome, rel, cwd string, subagent bool, events ...string) string {
	t.Helper()
	p := filepath.Join(codexHome, "sessions", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	src := `"cli"`
	if subagent {
		src = `{"subagent":{"other":"guardian"}}`
	}
	lines := []string{
		`{"timestamp":"2026-12-13T13:51:33Z","type":"session_meta","payload":{"id":"` + codexRolloutID(p) + `","cwd":` + strconv.Quote(cwd) + `,"source":` + src + `}}`,
	}
	for _, ev := range events {
		lines = append(lines, `{"timestamp":"2026-12-13T13:52:00Z","type":"event_msg","payload":{"type":`+strconv.Quote(ev)+`}}`)
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCodexResumeID(t *testing.T) {
	cases := map[string]string{
		"codex resume " + testCodexUUID:                          testCodexUUID,
		"codex resume -C /work/repo " + testCodexUUID:            testCodexUUID,
		"codex -m gpt-5 resume --all " + testCodexUUID:           testCodexUUID,
		"codex fork " + testCodexUUID:                            "",
		"codex resume -- " + testCodexUUID:                       testCodexUUID,
		"codex resume --last":                                    "",
		"codex -C " + testCodexUUID:                              "",
		"codex":                                                  "",
		"codex resume not-a-uuid":                                "",
		"codex resume -C=/work " + testCodexUUID + " extra text": testCodexUUID,
		"codex resume -C/work " + testCodexUUID:                  testCodexUUID,
		"codex resume named-thread " + testCodexUUID:             "",
		"codex -- resume " + testCodexUUID:                       "",
		"codex resume " + testCodexUUID + " " + testCodexUUID2:   testCodexUUID,
	}
	for args, want := range cases {
		if got := parseCodexArgs(strings.Fields(args)).resume; got != want {
			t.Errorf("parseCodexArgs(%q).resume = %q, want %q", args, got, want)
		}
	}
}

func TestFindCodexSession(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	codexHome := filepath.Join(home, ".codex")
	work := filepath.Join(home, "proj")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := "2026/12/13/rollout-2026-12-13T13-51-33-" + testCodexUUID + ".jsonl"
	rollout := writeCodexRollout(t, codexHome, rel, work, false, "task_started", "task_complete")

	write(t, filepath.Join(codexHome, "app-server-daemon", "daemon.pid"), "999\n")
	t.Run("via CLI resume args", func(t *testing.T) {
		noFiles := func(context.Context, int) ([]string, error) { return nil, nil }
		s, err := FindCodexSession(ctx, CodexPane{PID: 100, Args: []string{"codex", "resume", "-C", work, testCodexUUID}, Cwd: work}, nil, nil, home, noFiles)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != testCodexUUID || s.Transcript != rollout || s.RelPath != rel || s.Busy || s.Cwd != evalOrClean(work) {
			t.Fatalf("got %+v", s)
		}
	})

	t.Run("via process open files and busy detection", func(t *testing.T) {
		busyRel := "2026/12/13/rollout-2026-12-13T13-52-00-" + testCodexUUID2 + ".jsonl"
		busyPath := writeCodexRollout(t, codexHome, busyRel, work, false, "task_started")
		openFn := func(_ context.Context, pid int) ([]string, error) {
			if pid == 100 {
				return []string{busyPath}, nil
			}
			return nil, nil
		}
		s, err := FindCodexSession(ctx, CodexPane{PID: 100, Cwd: work}, nil, nil, home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != testCodexUUID2 || !s.Busy || s.RelPath != busyRel {
			t.Fatalf("got %+v, want busy %s", s, testCodexUUID2)
		}
		_ = os.Remove(busyPath)
	})

	t.Run("via app-server-daemon skips subagents and matches cwd", func(t *testing.T) {
		subRel := "2026/12/13/rollout-2026-12-13T13-51-33-" + testCodexUUID2 + ".jsonl"
		subPath := writeCodexRollout(t, codexHome, subRel, work, true, "task_started")
		defer os.Remove(subPath)

		if id, _, _, err := codexSessionFromOpenFiles(codexHome, false, []string{subPath, rollout}); err != nil || id != testCodexUUID {
			t.Fatalf("standalone with subagent: got %q, %v", id, err)
		}
		openFn := func(_ context.Context, pid int) ([]string, error) {
			if pid == 999 {
				return []string{subPath, rollout}, nil
			}
			return nil, nil
		}
		s, err := FindCodexSession(ctx, CodexPane{PID: 100, Cwd: work}, nil, nil, home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != testCodexUUID || s.Busy {
			t.Fatalf("got %+v, want idle %s", s, testCodexUUID)
		}
	})

	t.Run("ambiguous daemon sessions in same cwd refused", func(t *testing.T) {
		rel2 := "2026/12/13/rollout-2026-12-13T13-55-00-" + testCodexUUID2 + ".jsonl"
		rollout2 := writeCodexRollout(t, codexHome, rel2, work, false, "task_complete")
		defer os.Remove(rollout2)
		openFn := func(_ context.Context, pid int) ([]string, error) {
			if pid == 999 {
				return []string{rollout, rollout2}, nil
			}
			return nil, nil
		}
		if _, err := FindCodexSession(ctx, CodexPane{PID: 100, Cwd: work}, nil, nil, home, openFn); err == nil || !strings.Contains(err.Error(), "several active Codex sessions") {
			t.Fatalf("err = %v, want ambiguity error", err)
		}
	})

	t.Run("non-default CODEX_HOME via env and via open files fallback", func(t *testing.T) {
		alt := filepath.Join(home, ".codex.personal")
		altRel := "2026/12/13/rollout-2026-12-13T13-59-00-" + testCodexUUID2 + ".jsonl"
		altPath := writeCodexRollout(t, alt, altRel, work, false, "task_complete")
		noFiles := func(context.Context, int) ([]string, error) { return nil, nil }
		s, err := FindCodexSession(ctx, CodexPane{PID: 100, Args: []string{"codex", "resume", testCodexUUID2}, Cwd: work}, map[string]string{"CODEX_HOME": alt}, nil, home, noFiles)
		if err != nil {
			t.Fatal(err)
		}
		if s.ConfigDir != alt || !s.ConfigSet || s.Transcript != altPath {
			t.Fatalf("via env: got %+v", s)
		}
		// Without env, open file under .codex.personal infers ConfigDir + ConfigSet.
		openFn := func(_ context.Context, pid int) ([]string, error) {
			if pid == 100 {
				return []string{altPath}, nil
			}
			return nil, nil
		}
		s2, err := FindCodexSession(ctx, CodexPane{PID: 100, Cwd: work}, nil, nil, home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s2.ConfigDir != alt || !s2.ConfigSet || s2.ID != testCodexUUID2 {
			t.Fatalf("via open files: got %+v", s2)
		}
	})
}

func TestCodexDaemonIdentity(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".codex")
	cwd := filepath.Join(home, "my project", "subdir")
	write(t, filepath.Join(home, "my project", ".git"), "gitdir: elsewhere")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cfg, "app-server-daemon", "daemon.pid"), `{"pid":999,"executable":"codex"}`)
	pane := CodexPane{PID: 10, Args: []string{"codex"}, Cwd: cwd, Title: "Discuss notes | my project"}
	first := writeCodexRollout(t, cfg, "rollout-"+testCodexUUID+".jsonl", cwd, false, "task_complete")
	second := writeCodexRollout(t, cfg, "rollout-"+testCodexUUID2+".jsonl", cwd, false, "task_started")
	index := filepath.Join(cfg, "session_index.jsonl")
	entry := func(id, name string) string {
		return fmt.Sprintf(`{"id":%q,"thread_name":%q}`+"\n", id, name)
	}
	files := []string{first, second}
	open := func(_ context.Context, pid int) ([]string, error) {
		if pid == 999 {
			return files, nil
		}
		return nil, nil
	}
	find := func() (*CodexSession, error) {
		return FindCodexSession(t.Context(), pane, nil, nil, home, open)
	}
	write(t, index, entry(testCodexUUID, "Discuss notes")+entry(testCodexUUID2, "Discuss notes"))
	if _, err := find(); err == nil {
		t.Fatal("duplicate thread names picked an arbitrary session")
	}
	write(t, index, entry(testCodexUUID, "Discuss notes")+entry(testCodexUUID2, "Discuss notes")+entry(testCodexUUID, "Renamed"))
	if got, err := find(); err != nil || got.ID != testCodexUUID2 || !got.Busy {
		t.Fatalf("latest name: got %+v, %v", got, err)
	}
	pane.Args = []string{"codex", "resume", testCodexUUID}
	if got, err := find(); err != nil || got.ID != testCodexUUID2 {
		t.Fatalf("switched threads after resume: got %+v, %v", got, err)
	}
	pane.Args = []string{"codex"}
	pane.Title = "Discuss | my project"
	if _, err := find(); err == nil {
		t.Fatal("accepted a partial title")
	}
	// Before its first prompt a new session has only a writer lock.
	files = []string{first, filepath.Join(cfg, "thread-writer-locks", testCodexUUID2+".lock")}
	pane.Title = "my project"
	if _, err := find(); err == nil {
		t.Fatal("used a different pane's rollout for an empty thread")
	}
	pane.Title = "Renamed | my project"
	if got, err := find(); err != nil || got.ID != testCodexUUID {
		t.Fatalf("named thread next to an empty thread: got %+v, %v", got, err)
	}
	pane.Args = []string{"codex", "--no-daemon"}
	if _, err := find(); err == nil {
		t.Fatal("selected a daemon thread for a standalone session")
	}
	pane.Args = []string{"codex", "fork", testCodexUUID}
	files = []string{first, second}
	if _, err := find(); err == nil {
		t.Fatal("selected the parent or another unrelated thread for a fork")
	}
	write(t, second, fmt.Sprintf(`{"type":"session_meta","payload":{"cwd":%q,"forked_from_id":%q}}`+"\n", cwd, testCodexUUID))
	if got, err := find(); err != nil || got.ID != testCodexUUID2 {
		t.Fatalf("fork: got %+v, %v", got, err)
	}
}

func TestCodexMovedDirectory(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".codex")
	old, cwd := "/old/path", filepath.Join(home, "a path")
	rollout := writeCodexRollout(t, cfg, "rollout-"+testCodexUUID+".jsonl", old, false)
	pane := CodexPane{PID: 42, Args: []string{"node", "/bin/codex", "resume", "-C", cwd, testCodexUUID}, Cwd: home}
	none := func(context.Context, int) ([]string, error) { return nil, nil }
	got, err := FindCodexSession(t.Context(), pane, nil, nil, home, none)
	if err != nil || got.Cwd != cwd || got.ID != testCodexUUID {
		t.Fatalf("explicit directory: got %+v, %v", got, err)
	}
	// Codex also accepts options after the session ID. The initial prompt
	// after -- must stay literal, even if it looks like another option.
	pane.Args = []string{"codex", "resume", testCodexUUID, "-C", "a path", "--no-daemon", "--", "--cd=/wrong"}
	if got, err := FindCodexSession(t.Context(), pane, nil, nil, home, none); err != nil || got.Cwd != cwd || got.ID != testCodexUUID {
		t.Fatalf("directory after ID: got %+v, %v", got, err)
	}
	if cmd := parseCodexArgs(pane.Args); !cmd.standalone {
		t.Fatal("ignored --no-daemon after ID")
	}
	if cmd := parseCodexArgs([]string{"codex", "resume", "-C" + cwd, testCodexUUID}); cmd.dir != cwd {
		t.Fatalf("attached directory: got %q", cmd.dir)
	}
	header, err := os.ReadFile(rollout)
	if err != nil {
		t.Fatal(err)
	}
	write(t, rollout, string(header)+fmt.Sprintf(`{"type":"turn_context","payload":{"cwd":%q}}`+"\n", cwd))
	info, err := readCodexRollout(rollout)
	if err != nil || info.cwd != cwd {
		t.Fatalf("latest turn: got %+v, %v", info, err)
	}
}

func TestCodexUnrelatedWriter(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".codex")
	rollout := writeCodexRollout(t, cfg, "rollout-"+testCodexUUID+".jsonl", home, false)
	write(t, filepath.Join(cfg, "app-server-daemon", "daemon.pid"), "999")
	open := func(_ context.Context, pid int) ([]string, error) {
		if pid == 999 {
			return []string{rollout}, nil
		}
		return nil, nil
	}
	for _, args := range [][]string{
		{"codex", "--remote", "unix:///tmp/other.sock"},
		{"codex", "resume", testCodexUUID, "--remote=unix:///tmp/other.sock"},
		{"codex", "--cloud"},
		{"codex", "app-server"},
		{"codex", "exec", "list the files"},
		{"codex", "login"},
	} {
		pane := CodexPane{PID: 10, Cwd: home, Args: args}
		if got, err := FindCodexSession(t.Context(), pane, nil, nil, home, open); err == nil {
			t.Errorf("%v picked an unrelated local session %s", args, got.ID)
		}
	}
}

func TestCodexHistoryRefusals(t *testing.T) {
	cfg := t.TempDir()
	child := filepath.Join(cfg, "child")
	parent := filepath.Join(cfg, "sessions", "rollout-"+testCodexUUID2+".jsonl")
	header := func(id, base string, end int) string {
		return fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"history_base":{"thread_id":%q,"end_byte_offset":%d}}}`+"\n", id, base, end)
	}
	line := header(testCodexUUID2, testCodexUUID, 10)
	for _, tc := range []struct {
		name, base string
		end        int
	}{
		{"missing parent", id1, 10},
		{"invalid reference", "../outside", 10},
		{"zero offset", testCodexUUID2, 0},
		{"truncated", testCodexUUID2, len(line) + 1},
		{"mid record", testCodexUUID2, len(line) - 1},
		{"cycle", testCodexUUID2, len(line)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, parent, line)
			write(t, child, header(testCodexUUID, tc.base, tc.end))
			if _, err := CodexHistory(cfg, testCodexUUID, child); err == nil {
				t.Fatal("accepted an invalid history chain")
			}
		})
	}
	write(t, child, header(testCodexUUID, testCodexUUID2, len(line)))
	if err := InstallCodexHistory(cfg, testCodexUUID, child, nil); err == nil {
		t.Fatal("resumed without a required parent")
	}
}

func TestCodexWriterLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "thread-writer-locks", testCodexUUID+".lock")
	write(t, path, "")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if held, err := CodexOpen(dir, testCodexUUID); !held || err != nil {
		t.Fatalf("held=%t, err=%v", held, err)
	}
	if _, _, err := InstallCodexSession(dir, "", testCodexUUID, path, true); !errors.Is(err, errAlreadyOpen) {
		t.Fatalf("install over a writer: %v", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if held, err := CodexOpen(dir, testCodexUUID); held || err != nil {
		t.Fatalf("stale lock: held=%t, err=%v", held, err)
	}
}

func TestInstallCodexSession(t *testing.T) {
	codexHome := t.TempDir()
	rel := "2026/12/13/rollout-2026-12-13T13-51-33-" + testCodexUUID + ".jsonl"

	src1 := filepath.Join(t.TempDir(), "s1")
	if err := os.WriteFile(src1, []byte("line1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst, backup, err := InstallCodexSession(codexHome, rel, testCodexUUID, src1, false)
	if err != nil || backup != "" {
		t.Fatalf("first install: dst=%q backup=%q err=%v", dst, backup, err)
	}

	// Prefix continuation replaces cleanly without force.
	src2 := filepath.Join(t.TempDir(), "s2")
	if err := os.WriteFile(src2, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst2, backup, err := InstallCodexSession(codexHome, rel, testCodexUUID, src2, false)
	if err != nil || backup != "" || dst2 != dst {
		t.Fatalf("prefix install: dst=%q backup=%q err=%v", dst2, backup, err)
	}

	// Diverged transcript refuses without force, backs up with force.
	src3 := filepath.Join(t.TempDir(), "s3")
	if err := os.WriteFile(src3, []byte("line1\ndifferent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InstallCodexSession(codexHome, rel, testCodexUUID, src3, false); !errors.Is(err, ErrDiverged) {
		t.Fatalf("diverged err = %v, want ErrDiverged", err)
	}
	_, backup, err = InstallCodexSession(codexHome, rel, testCodexUUID, src3, true)
	if err != nil || backup == "" {
		t.Fatalf("forced install: backup=%q err=%v", backup, err)
	}
	if b, _ := os.ReadFile(backup); string(b) != "line1\nline2\n" {
		t.Fatalf("backup content = %q", b)
	}
	if b, _ := os.ReadFile(dst); string(b) != "line1\ndifferent\n" {
		t.Fatalf("installed content = %q", b)
	}

	// Path traversal in relPath is rejected.
	if _, _, err := InstallCodexSession(codexHome, "../escape-"+testCodexUUID2+".jsonl", testCodexUUID2, src1, false); err == nil {
		t.Fatal("accepted path traversal relPath")
	}
}
