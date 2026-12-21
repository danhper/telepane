package program

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	id1 = "0f8fad5b-d9cb-469f-a165-70867728950e"
	id2 = "AAAAAAAA-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

func itoa(n int) string { return strconv.Itoa(n) }

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"/home/me/src/my.app": "-home-me-src-my-app",
		"/a-b/c_d":            "-a-b-c-d",
		"/home/é/x":           "-home---x",
		"/tmp/x/":             "-tmp-x-",
		"/x/😀":                "-x---",
		"":                    "",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sessionJSON(id, cwd, status string) string {
	return `{"pid":42,"sessionId":"` + id + `","cwd":"` + cwd + `","status":"` + status + `","version":"2.1.0"}`
}

func TestFindClaudeSession(t *testing.T) {
	home := t.TempDir()
	def := filepath.Join(home, ".claude")
	custom := t.TempDir()
	noEnv := func(string) string { return "" }

	t.Run("default dir, idle, transcript by slug", func(t *testing.T) {
		write(t, filepath.Join(def, "sessions", "42.json"), sessionJSON(id1, "/w/my.app", "idle"))
		tr := filepath.Join(def, "projects", "-w-my-app", id1+".jsonl")
		write(t, tr, "{}\n")
		s, err := FindClaudeSession(42, "claude", map[string]string{}, noEnv, home)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != id1 || s.Cwd != "/w/my.app" || s.ConfigDir != def || s.ConfigSet || s.Busy || s.Transcript != tr {
			t.Errorf("%+v", s)
		}
	})
	t.Run("busy, env config dir, glob transcript", func(t *testing.T) {
		write(t, filepath.Join(custom, "sessions", "42.json"), sessionJSON(id1, "/moved", "busy"))
		tr := filepath.Join(custom, "projects", "-elsewhere", id1+".jsonl")
		write(t, tr, "{}\n")
		s, err := FindClaudeSession(42, "claude", map[string]string{"CLAUDE_CONFIG_DIR": custom}, noEnv, home)
		if err != nil {
			t.Fatal(err)
		}
		if !s.Busy || !s.ConfigSet || s.ConfigDir != custom || s.Transcript != tr {
			t.Errorf("%+v", s)
		}
	})
	t.Run("nil env uses fallback", func(t *testing.T) {
		s, err := FindClaudeSession(42, "claude", nil, func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return custom
			}
			return ""
		}, home)
		if err != nil {
			t.Fatal(err)
		}
		if s.ConfigDir != custom || !s.ConfigSet {
			t.Errorf("%+v", s)
		}
	})
	t.Run("env present without var ignores fallback", func(t *testing.T) {
		s, err := FindClaudeSession(42, "claude", map[string]string{}, func(string) string { return custom }, home)
		if err != nil {
			t.Fatal(err)
		}
		if s.ConfigDir != def {
			t.Errorf("%+v", s)
		}
	})
	t.Run("no transcript", func(t *testing.T) {
		write(t, filepath.Join(def, "sessions", "43.json"), sessionJSON(id2, "/none", "idle"))
		s, err := FindClaudeSession(43, "claude", map[string]string{}, noEnv, home)
		if err != nil || s.Transcript != "" {
			t.Errorf("%+v %v", s, err)
		}
	})
	t.Run("ambiguous scan", func(t *testing.T) {
		a := filepath.Join(def, "projects", "a", id2+".jsonl")
		b := filepath.Join(def, "projects", "b", id2+".jsonl")
		write(t, a, "")
		write(t, b, "")
		s, err := FindClaudeSession(43, "claude", map[string]string{}, noEnv, home)
		if err == nil || s != nil {
			t.Fatalf("want error, got %+v %v", s, err)
		}
		for _, want := range []string{a, b, "several project directories"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
	})
	t.Run("slug match wins over other directories", func(t *testing.T) {
		write(t, filepath.Join(def, "sessions", "44.json"), sessionJSON(id2, "/w/x", "idle"))
		tr := filepath.Join(def, "projects", "-w-x", id2+".jsonl")
		write(t, tr, "")
		s, err := FindClaudeSession(44, "claude", map[string]string{}, noEnv, home)
		if err != nil || s.Transcript != tr {
			t.Errorf("%+v %v", s, err)
		}
	})
	t.Run("config dir with glob metacharacters", func(t *testing.T) {
		odd := filepath.Join(t.TempDir(), "cfg[1]*?")
		write(t, filepath.Join(odd, "sessions", "45.json"), sessionJSON(id1, "/w/y", "idle"))
		bySlug := filepath.Join(odd, "projects", "-w-y", id1+".jsonl")
		write(t, bySlug, "")
		env := map[string]string{"CLAUDE_CONFIG_DIR": odd}
		s, err := FindClaudeSession(45, "claude", env, noEnv, home)
		if err != nil || s.Transcript != bySlug {
			t.Errorf("by slug: %+v %v", s, err)
		}
		if err := os.Remove(bySlug); err != nil {
			t.Fatal(err)
		}
		scanned := filepath.Join(odd, "projects", "-moved", id1+".jsonl")
		write(t, scanned, "")
		s, err = FindClaudeSession(45, "claude", env, noEnv, home)
		if err != nil || s.Transcript != scanned {
			t.Errorf("by scan: %+v %v", s, err)
		}
	})
	for _, args := range []string{
		"claude --resume " + id1, "claude -r " + id1, "claude --session-id " + id1,
		"claude --resume=" + id1, "claude --session-id=" + id1,
	} {
		t.Run(args, func(t *testing.T) {
			s, err := FindClaudeSession(999, args, map[string]string{}, noEnv, home)
			if err != nil {
				t.Fatal(err)
			}
			if s.ID != id1 || s.Cwd != "" {
				t.Errorf("%+v", s)
			}
		})
	}
	t.Run("unparsable file falls back to args", func(t *testing.T) {
		write(t, filepath.Join(def, "sessions", "50.json"), "{nope")
		s, err := FindClaudeSession(50, "claude -r "+id1, map[string]string{}, noEnv, home)
		if err != nil || s.ID != id1 {
			t.Errorf("%+v %v", s, err)
		}
	})
	t.Run("nothing", func(t *testing.T) {
		if _, err := FindClaudeSession(999, "claude", map[string]string{}, noEnv, home); err == nil {
			t.Error("want error")
		}
	})
	t.Run("bad uuid", func(t *testing.T) {
		for _, args := range []string{"claude --resume ../../etc", "claude --resume=zzzz", "claude -r " + id1 + "0"} {
			if _, err := FindClaudeSession(999, args, map[string]string{}, noEnv, home); err == nil {
				t.Errorf("%q accepted", args)
			}
		}
		write(t, filepath.Join(def, "sessions", "51.json"), sessionJSON("../evil", "/x", "idle"))
		if _, err := FindClaudeSession(51, "claude", map[string]string{}, noEnv, home); err == nil {
			t.Error("bad id in session file accepted")
		}
	})
	t.Run("relative config dir", func(t *testing.T) {
		if _, err := FindClaudeSession(1, "claude", map[string]string{"CLAUDE_CONFIG_DIR": "rel"}, noEnv, home); err == nil {
			t.Error("want error")
		}
	})
	t.Run("sibling dot-claude dir fallback when env lacks CLAUDE_CONFIG_DIR", func(t *testing.T) {
		personal := filepath.Join(home, ".claude.personal")
		write(t, filepath.Join(personal, "sessions", "77.json"), sessionJSON(id1, "/w/personal", "idle"))
		tr := filepath.Join(personal, "projects", "-w-personal", id1+".jsonl")
		write(t, tr, "")
		s, err := FindClaudeSession(77, "claude", nil, noEnv, home)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != id1 || s.ConfigDir != personal || !s.ConfigSet || s.Transcript != tr {
			t.Fatalf("got %+v, want personal dir %s", s, personal)
		}
	})
}

func TestParseProcArgs2(t *testing.T) {
	// Build a synthetic kern.procargs2 buffer: argc=2, exec_path, NUL padding,
	// argv[0], argv[1], env[0], env[1], empty terminator, apple vars.
	var buf []byte
	buf = append(buf, 2, 0, 0, 0) // argc = 2 (little-endian)
	buf = append(buf, "/opt/bin/claude\x00\x00\x00"...)
	buf = append(buf, "claude\x00a path\x00"...)
	buf = append(buf, "CLAUDE_CONFIG_DIR=/Users/me/.claude.personal\x00"...)
	buf = append(buf, "WITH_EQUALS=a=b=c\x00"...)
	buf = append(buf, "\x00executable_path=/opt/bin/claude\x00"...)

	argv, env, err := parseProcArgs2(buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) != 2 || argv[0] != "claude" || argv[1] != "a path" {
		t.Fatalf("argv = %q", argv)
	}
	if env["CLAUDE_CONFIG_DIR"] != "/Users/me/.claude.personal" || env["WITH_EQUALS"] != "a=b=c" {
		t.Fatalf("env = %v", env)
	}
	if _, leaked := env["executable_path"]; leaked {
		t.Fatalf("apple_vars leaked into env: %v", env)
	}
}

func TestProcessEnv(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		if _, err := ProcessEnv(os.Getpid()); !errors.Is(err, ErrNoProcessEnv) {
			t.Errorf("got %v", err)
		}
		return
	}
	if runtime.GOOS == "darwin" {
		// On macOS, test binaries are non-SIP so ProcessEnv reads our own
		// process environment (and any non-SIP child such as claude/codex/agy).
		t.Setenv("TELEPANE_TEST_VAR", "hello=world")
		// Spawn a copy of the test binary itself (non-SIP!) sleeping briefly?
		// Reading our own PID directly verifies kern.procargs2 against live
		// process startup env (PATH / HOME / etc.).
		env, err := ProcessEnv(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if env["PATH"] == "" && env["HOME"] == "" {
			t.Fatalf("ProcessEnv(self) returned empty env: %v", env)
		}
		// Verify a non-SIP child receives custom env vars through ProcessEnv.
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestProcessEnvChild$")
		cmd.Env = append(os.Environ(), "TELEPANE_PROCENV_CHILD=1", "CLAUDE_CONFIG_DIR=/tmp/custom.claude")
		pr, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}()
		buf := make([]byte, 16)
		if _, err := pr.Read(buf); err != nil {
			t.Fatal(err)
		}
		cenv, err := ProcessEnv(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if got := cenv["CLAUDE_CONFIG_DIR"]; got != "/tmp/custom.claude" {
			t.Errorf("child CLAUDE_CONFIG_DIR = %q, want /tmp/custom.claude", got)
		}
		return
	}
	cmd := exec.Command("sleep", "5")
	cmd.Env = append(os.Environ(), "TELEPANE_TEST_VAR=hello=world")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	var env map[string]string
	var err error
	// The child's environ is readable only once exec has completed.
	for range 100 {
		env, err = ProcessEnv(cmd.Process.Pid)
		if err == nil && env["TELEPANE_TEST_VAR"] != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if env["TELEPANE_TEST_VAR"] != "hello=world" {
		t.Errorf("env = %v", env["TELEPANE_TEST_VAR"])
	}
}

// TestProcessEnvChild is spawned by TestProcessEnv on macOS as a non-SIP child
// process whose environment ProcessEnv reads via kern.procargs2.
func TestProcessEnvChild(t *testing.T) {
	if os.Getenv("TELEPANE_PROCENV_CHILD") == "" {
		return
	}
	_, _ = os.Stdout.WriteString("ready\n")
	time.Sleep(10 * time.Second)
}

func TestInstallTranscript(t *testing.T) {
	cfg := t.TempDir()
	srcDir := t.TempDir()
	mk := func(name, content string) string {
		p := filepath.Join(srcDir, name)
		write(t, p, content)
		return p
	}
	dest := filepath.Join(cfg, "projects", Slug("/w/x"), id1+".jsonl")
	read := func() string {
		b, err := os.ReadFile(dest)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	got, _, err := InstallTranscript(cfg, "/w/x", id1, mk("a", "one\n"), false)
	if err != nil || got != dest {
		t.Fatalf("%q %v", got, err)
	}
	if st, _ := os.Stat(dest); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	if st, _ := os.Stat(filepath.Dir(dest)); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", st.Mode())
	}
	if _, _, err := InstallTranscript(cfg, "/w/x", id1, mk("b", "one\n"), false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InstallTranscript(cfg, "/w/x", id1, mk("c", "one\ntwo\n"), false); err != nil || read() != "one\ntwo\n" {
		t.Fatalf("prefix: %v %q", err, read())
	}
	if _, _, err := InstallTranscript(cfg, "/w/x", id1, mk("d", "other\n"), false); !errors.Is(err, ErrDiverged) || read() != "one\ntwo\n" {
		t.Fatalf("diverged: %v %q", err, read())
	}
	// A shorter source is also a divergence.
	if _, _, err := InstallTranscript(cfg, "/w/x", id1, mk("e", "one\n"), false); !errors.Is(err, ErrDiverged) {
		t.Fatalf("shorter: %v", err)
	}
	// A prefix needs no backup.
	if _, bak, err := InstallTranscript(cfg, "/w/x", id1, mk("c2", "one\ntwo\nthree\n"), false); err != nil || bak != "" {
		t.Fatalf("prefix backup: %q %v", bak, err)
	}
	if _, _, err := InstallTranscript(cfg, "/w/x", id1, mk("c3", "one\ntwo\nthree\n"), true); err != nil {
		t.Fatal(err)
	}
	_, bak, err := InstallTranscript(cfg, "/w/x", id1, mk("f", "other\n"), true)
	if err != nil || read() != "other\n" {
		t.Fatalf("force: %v %q", err, read())
	}
	if !regexp.MustCompile(`/`+id1+`\.jsonl\.\d{8}T\d{6}Z\.bak$`).MatchString(bak) || filepath.Dir(bak) != filepath.Dir(dest) {
		t.Fatalf("backup name %q", bak)
	}
	if b, err := os.ReadFile(bak); err != nil || string(b) != "one\ntwo\nthree\n" {
		t.Fatalf("backup content %q %v", b, err)
	}
	// A second forced replacement within the same second must not clobber the first backup.
	_, bak2, err := InstallTranscript(cfg, "/w/x", id1, mk("f2", "another\n"), true)
	if err != nil || bak2 == bak || bak2 == "" {
		t.Fatalf("second backup %q %v", bak2, err)
	}
	if b, _ := os.ReadFile(bak); string(b) != "one\ntwo\nthree\n" {
		t.Errorf("first backup overwritten: %q", b)
	}
	if err := os.Remove(bak); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bak2); err != nil {
		t.Fatal(err)
	}
	write(t, dest, "other\n")
	if _, _, err := InstallTranscript(cfg, "/w/x", "bad", mk("g", ""), false); err == nil {
		t.Error("bad id accepted")
	}
	if _, _, err := InstallTranscript("rel", "/w/x", id1, mk("h", ""), false); err == nil {
		t.Error("relative config accepted")
	}
	if _, _, err := InstallTranscript(cfg, "/w/x", id1, filepath.Join(srcDir, "missing"), false); err == nil {
		t.Error("missing src accepted")
	}
	ents, _ := os.ReadDir(filepath.Dir(dest))
	if len(ents) != 1 {
		t.Errorf("leftover files: %v", ents)
	}
}

func TestTranscriptStamp(t *testing.T) {
	if s, err := TranscriptStamp(""); s != "" || err != nil {
		t.Errorf("empty path: %q %v", s, err)
	}
	p := filepath.Join(t.TempDir(), "x.jsonl")
	if s, err := TranscriptStamp(p); s != "" || err != nil {
		t.Errorf("missing: %q %v", s, err)
	}
	write(t, p, "one\n")
	s1, err := TranscriptStamp(p)
	if err != nil || s1 == "" {
		t.Fatalf("%q %v", s1, err)
	}
	if again, _ := TranscriptStamp(p); again != s1 {
		t.Errorf("unstable: %q vs %q", again, s1)
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("two\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s2, _ := TranscriptStamp(p)
	if s2 == s1 {
		t.Error("append not noticed")
	}
	// Same size, replaced content: the mtime tells.
	write(t, p, "ONE\nTWO\n")
	if err := os.Chtimes(p, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if s3, _ := TranscriptStamp(p); s3 == s2 {
		t.Error("replacement not noticed")
	}
}

func TestClaudeExitAccounting(t *testing.T) {
	const cwd = "/repo"
	const first = "{\"type\":\"user\",\"message\":\"first\"}\n"
	const second = "{\"type\":\"assistant\",\"message\":\"second\"}\n"
	const cost = "{\"type\":\"cost-state\",\"sessionId\":\"" + id1 + "\",\"totalCostUSD\":1.0}\n"
	var metadata string
	for _, kind := range []string{"last-prompt", "ai-title", "mode", "permission-mode", "session-owner", "atis-latch", "data-flow-records", "api-request-route"} {
		metadata += strings.Replace(cost, "cost-state", kind, 1)
	}
	for _, tc := range []struct {
		name, existing, incoming, want string
		diverged                       bool
	}{
		{"immediate return", first + cost, first, first + cost, false},
		{"continued", first + cost + cost, first + second, first + second, false},
		{"new accounting", first + cost, first + second + cost, first + second + cost, false},
		{"resumed twice", first + cost + metadata + cost, first + second, first + second, false},
		{"unfinished metadata", first + cost + metadata, first + second, first + cost + metadata, true},
		{"no exit record", first + metadata, first + second, first + metadata, true},
		{"extra message between flushes", first + cost + second + cost, first, first + cost + second + cost, true},
		{"new local turn", first + second + cost, first, first + second + cost, true},
		{"different turns", first + cost, second, first + cost, true},
		{"unrelated session", first + strings.Replace(cost, id1, id2, 1), first + second, first + strings.Replace(cost, id1, id2, 1), true},
		{"incomplete", first + strings.TrimSpace(cost), first, first + strings.TrimSpace(cost), true},
		{"invalid", first + "{broken}\n", first, first + "{broken}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := t.TempDir()
			dst := filepath.Join(cfg, "projects", Slug(cwd), id1+".jsonl")
			src := filepath.Join(cfg, "incoming")
			write(t, dst, tc.existing)
			write(t, src, tc.incoming)
			_, backup, err := InstallTranscript(cfg, cwd, id1, src, false)
			if errors.Is(err, ErrDiverged) != tc.diverged || (!tc.diverged && err != nil) || backup != "" {
				t.Fatalf("backup %q, err %v", backup, err)
			}
			if got, err := os.ReadFile(dst); err != nil || string(got) != tc.want {
				t.Fatalf("installed %q, err %v", got, err)
			}
		})
	}
}
