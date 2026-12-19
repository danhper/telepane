package program

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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

func TestCodexSessionIDFromArgs(t *testing.T) {
	cases := map[string]string{
		"codex resume " + testCodexUUID:                          testCodexUUID,
		"codex resume -C /work/repo " + testCodexUUID:            testCodexUUID,
		"codex -m gpt-5 resume --all " + testCodexUUID:           testCodexUUID,
		"codex fork " + testCodexUUID:                            testCodexUUID,
		"codex resume -- " + testCodexUUID:                       testCodexUUID,
		"codex resume --last":                                    "",
		"codex -C " + testCodexUUID:                              "",
		"codex":                                                  "",
		"codex resume not-a-uuid":                                "",
		"codex resume -C=/work " + testCodexUUID + " extra text": testCodexUUID,
	}
	for args, want := range cases {
		if got := codexSessionIDFromArgs(args); got != want {
			t.Errorf("codexSessionIDFromArgs(%q) = %q, want %q", args, got, want)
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

	t.Run("via CLI resume args", func(t *testing.T) {
		noFiles := func(context.Context, int) ([]string, error) { return nil, nil }
		s, err := FindCodexSession(ctx, 100, "codex resume -C "+work+" "+testCodexUUID, work, nil, nil, home, noFiles)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != testCodexUUID || s.Transcript != rollout || s.RelPath != rel || s.Busy || s.Cwd != work {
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
		s, err := FindCodexSession(ctx, 100, "codex", work, nil, nil, home, openFn)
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

		daemonDir := filepath.Join(codexHome, "app-server-daemon")
		if err := os.MkdirAll(daemonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(daemonDir, "daemon.pid"), []byte("999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		openFn := func(_ context.Context, pid int) ([]string, error) {
			if pid == 999 {
				return []string{subPath, rollout}, nil
			}
			return nil, nil
		}
		s, err := FindCodexSession(ctx, 100, "codex", work, nil, nil, home, openFn)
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
		if _, err := FindCodexSession(ctx, 100, "codex", work, nil, nil, home, openFn); err == nil || !strings.Contains(err.Error(), "several active Codex sessions") {
			t.Fatalf("err = %v, want ambiguity error", err)
		}
	})

	t.Run("non-default CODEX_HOME via env and via open files fallback", func(t *testing.T) {
		alt := filepath.Join(home, ".codex.personal")
		altRel := "2026/12/13/rollout-2026-12-13T13-59-00-" + testCodexUUID2 + ".jsonl"
		altPath := writeCodexRollout(t, alt, altRel, work, false, "task_complete")
		noFiles := func(context.Context, int) ([]string, error) { return nil, nil }
		s, err := FindCodexSession(ctx, 100, "codex resume "+testCodexUUID2, work, map[string]string{"CODEX_HOME": alt}, nil, home, noFiles)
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
		s2, err := FindCodexSession(ctx, 100, "codex", work, nil, nil, home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s2.ConfigDir != alt || !s2.ConfigSet || s2.ID != testCodexUUID2 {
			t.Fatalf("via open files: got %+v", s2)
		}
	})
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
