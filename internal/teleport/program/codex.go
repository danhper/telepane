package program

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// CodexSession describes a running Codex CLI session.
type CodexSession struct {
	// ID is the session UUID, passed to `codex resume`.
	ID  string
	Cwd string
	// ConfigDir is CODEX_HOME (absolute).
	ConfigDir string
	// ConfigSet is true when ConfigDir came from CODEX_HOME rather than ~/.codex.
	ConfigSet bool
	// Transcript is the rollout JSONL path; "" when the session has none yet.
	Transcript string
	// RelPath is Transcript relative to <ConfigDir>/sessions with forward slashes.
	RelPath string
	// Busy is true while Codex is working on a turn.
	Busy bool
}

// CodexPane describes the foreground Codex process and its terminal.
type CodexPane struct {
	PID        int
	Args       []string
	Cwd, Title string
}

// FindCodexSession locates the session of a Codex pane. When the process
// environment is unavailable, fallbackEnv supplies CODEX_HOME. A nil
// openFilesFn uses OpenFiles.
func FindCodexSession(
	ctx context.Context,
	pane CodexPane,
	env map[string]string,
	fallbackEnv func(string) string,
	home string,
	openFilesFn func(context.Context, int) ([]string, error),
) (*CodexSession, error) {
	if openFilesFn == nil {
		openFilesFn = OpenFiles
	}
	dir := env["CODEX_HOME"]
	if env == nil && fallbackEnv != nil {
		dir = fallbackEnv("CODEX_HOME")
	}
	s := &CodexSession{ConfigDir: dir, ConfigSet: dir != ""}
	if dir == "" {
		s.ConfigDir = filepath.Join(home, ".codex")
	}
	if !filepath.IsAbs(s.ConfigDir) {
		return nil, fmt.Errorf("the Codex config directory %q is not absolute", s.ConfigDir)
	}
	cmd := parseCodexArgs(pane.Args)
	if cmd.unsupported != "" {
		// The local daemon can have a writer in this directory even when
		// the foreground command has nothing to do with that thread.
		return nil, fmt.Errorf("cannot move codex %s as a local interactive Codex session", cmd.unsupported)
	}
	if cmd.dir != "" {
		if !filepath.IsAbs(cmd.dir) {
			cmd.dir = filepath.Join(pane.Cwd, cmd.dir)
		}
		pane.Cwd = evalOrClean(cmd.dir)
	}

	// A process-local writer is stronger evidence than the initial command
	// line: /resume and /fork can change threads without replacing the TUI.
	if files, err := openFilesFn(ctx, pane.PID); err == nil {
		id, tr, foundDir, err := codexSessionFromOpenFiles(s.ConfigDir, !s.ConfigSet, files)
		if err != nil {
			return nil, err
		}
		if foundDir != "" && evalOrClean(foundDir) != evalOrClean(s.ConfigDir) {
			s.ConfigDir, s.ConfigSet = foundDir, true
		}
		s.ID, s.Transcript = id, tr
	}

	if s.ID == "" && !cmd.standalone {
		candidateDirs := []string{s.ConfigDir}
		if !s.ConfigSet && env == nil && home != "" {
			candidateDirs = append(candidateDirs, siblingDotDirs(home, ".codex")...)
		}
		for _, cd := range candidateDirs {
			dpid := readPIDFile(filepath.Join(cd, "app-server-daemon", "daemon.pid"))
			if dpid <= 0 {
				continue
			}
			files, err := openFilesFn(ctx, dpid)
			if err != nil {
				continue
			}
			id, tr, err := matchCodexDaemonRollout(cd, pane, cmd, files)
			if err != nil {
				return nil, err
			}
			if id == "" {
				continue
			}
			if s.ID != "" && evalOrClean(s.Transcript) != evalOrClean(tr) {
				return nil, fmt.Errorf("several active Codex sessions work in %s (%s, %s) and telepane cannot tell which one is in this pane", pane.Cwd, s.ID, id)
			}
			if evalOrClean(cd) != evalOrClean(s.ConfigDir) {
				s.ConfigDir, s.ConfigSet = cd, true
			}
			s.ID, s.Transcript = id, tr
		}
	}

	if s.ID == "" {
		s.ID = cmd.resume
	}
	sessionsDir := filepath.Join(s.ConfigDir, "sessions")
	if s.ID == "" || s.ID == cmd.fork {
		return nil, fmt.Errorf("telepane cannot tell which Codex session the pane runs (no matching open rollout under %s for %s)", sessionsDir, pane.Cwd)
	}
	if s.Transcript == "" {
		path, err := findCodexRollout(sessionsDir, s.ID)
		if err != nil {
			return nil, err
		}
		if path == "" && cmd.resume != "" {
			return nil, fmt.Errorf("cannot find the rollout for resumed Codex session %s under %s", s.ID, sessionsDir)
		}
		s.Transcript = path
	}
	if s.Transcript != "" {
		info, err := readCodexRollout(s.Transcript)
		if err != nil {
			return nil, fmt.Errorf("read Codex rollout %s: %w", s.Transcript, err)
		}
		s.Cwd, s.Busy = info.cwd, info.busy
		if rel, err := relUnder(sessionsDir, s.Transcript); err == nil {
			s.RelPath = filepath.ToSlash(rel)
		}
	}
	// After a move the original session_meta may still name an existing
	// directory on this host. The TUI's explicit -C overrides that history.
	if cmd.dir != "" {
		s.Cwd = pane.Cwd
	}
	return s, nil
}

type codexArgs struct {
	resume, fork, dir string
	standalone        bool
	unsupported       string
}

// A fork argument names the parent. Never move that conversation in place
// of the newly created fork, even when both are open in the same daemon.
func parseCodexArgs(args []string) codexArgs {
	var cmd codexArgs
	var sub string
	var literal, haveArg bool
	for i := 1; i < len(args); i++ {
		t := args[i]
		if i == 1 && (firstName(args[0]) == "node" || firstName(args[0]) == "bun") {
			continue
		}
		if !literal && t == "--" {
			literal = true
			continue
		}
		if !literal && strings.HasPrefix(t, "-") {
			key, val, eq := strings.Cut(t, "=")
			if strings.HasPrefix(key, "-C") && len(key) > 2 {
				key, val = "-C", t[2:]
			} else if !eq && codexFlagTakesValue(key) && i+1 < len(args) {
				i++
				val = args[i]
			}
			switch key {
			case "-C", "--cd":
				cmd.dir = val
			case "--no-daemon":
				cmd.standalone = true
			case "--remote", "--cloud":
				cmd.unsupported = key
				return cmd
			}
			continue
		}
		// Options may follow the ID, but only the first positional
		// argument after resume or fork can identify a thread.
		if haveArg {
			continue
		}
		if sub == "" && !literal {
			switch t {
			case "resume", "fork":
				sub = t
				continue
			case "exec", "e", "review", "login", "app-server", "exec-server", "mcp-server", "remote-control", "sandbox":
				cmd.unsupported = t
				return cmd
			}
		}
		haveArg = true
		if uuidRe.MatchString(t) {
			switch sub {
			case "resume":
				cmd.resume = t
			case "fork":
				cmd.fork = t
			}
		}
	}
	return cmd
}

func codexFlagTakesValue(flag string) bool {
	switch flag {
	case "-c", "--config", "-C", "--cd", "-m", "--model", "-p", "--profile",
		"-s", "--sandbox", "-a", "--ask-for-approval", "-i", "--image",
		"--add-dir", "--enable", "--disable", "--remote",
		"--remote-auth-token-env", "--env", "--local-provider":
		return true
	}
	return false
}

// codexRolloutID extracts the UUID from a rollout file name such as
// "rollout-2026-12-13T13-51-33-01a26fac-4e98-71f1-9fbf-a12c223b4632.jsonl".
func codexRolloutID(path string) string {
	base := filepath.Base(path)
	if !strings.HasSuffix(base, ".jsonl") {
		return ""
	}
	stem := strings.TrimSuffix(base, ".jsonl")
	const uuidLen = 36
	if len(stem) < uuidLen {
		return ""
	}
	cand := stem[len(stem)-uuidLen:]
	if len(stem) > uuidLen && stem[len(stem)-uuidLen-1] != '-' {
		return ""
	}
	if !uuidRe.MatchString(cand) {
		return ""
	}
	return cand
}

func codexLockID(locksDir, path string) string {
	rel, err := relUnder(locksDir, path)
	if err != nil || strings.ContainsRune(rel, filepath.Separator) {
		return ""
	}
	if !strings.HasSuffix(rel, ".lock") {
		return ""
	}
	id := strings.TrimSuffix(rel, ".lock")
	if !uuidRe.MatchString(id) {
		return ""
	}
	return id
}

func codexSessionFromOpenFiles(configDir string, allowAnyDir bool, files []string) (id, transcript, foundDir string, err error) {
	sessionsDir := filepath.Join(configDir, "sessions")
	locksDir := filepath.Join(configDir, "thread-writer-locks")
	type entry struct{ tr, dir string }
	rollouts := map[string]entry{}
	locks := map[string]string{}
	for _, f := range files {
		if !strings.HasSuffix(f, ".jsonl") && !strings.HasSuffix(f, ".lock") {
			continue
		}
		if _, err := relUnder(sessionsDir, f); err == nil {
			if rid := codexRolloutID(f); rid != "" {
				rollouts[rid] = entry{tr: f, dir: configDir}
				continue
			}
		}
		if lid := codexLockID(locksDir, f); lid != "" {
			locks[lid] = configDir
			continue
		}
		if allowAnyDir {
			if dir, rid, ok := codexDirFromRolloutPath(f); ok {
				rollouts[rid] = entry{tr: f, dir: dir}
			} else if dir, lid, ok := codexDirFromLockPath(f); ok {
				locks[lid] = dir
			}
		}
	}
	if len(rollouts) > 1 {
		// A standalone session may keep helper threads open too.
		for id, r := range rollouts {
			if h, err := readCodexHeader(r.tr, 0); err == nil && h.subagent() {
				delete(rollouts, id)
				delete(locks, id)
			}
		}
	}
	if len(rollouts) == 1 {
		for k, v := range rollouts {
			return k, v.tr, v.dir, nil
		}
	}
	if len(rollouts) > 1 {
		var ids []string
		for k := range rollouts {
			ids = append(ids, k)
		}
		return "", "", "", fmt.Errorf("the Codex process has several session rollouts open (%s)", strings.Join(ids, ", "))
	}
	if len(locks) == 1 {
		for k, dir := range locks {
			return k, "", dir, nil
		}
	}
	return "", "", "", nil
}

// codexDirFromRolloutPath extracts (<codex_home>, <uuid>) from a path like
// /home/me/.codex.personal/sessions/2026/12/13/rollout-...-<uuid>.jsonl.
func codexDirFromRolloutPath(p string) (dir, id string, ok bool) {
	id = codexRolloutID(p)
	if id == "" {
		return "", "", false
	}
	slashed := filepath.ToSlash(filepath.Clean(p))
	idx := strings.LastIndex(slashed, "/sessions/")
	if idx <= 0 {
		return "", "", false
	}
	return filepath.FromSlash(slashed[:idx]), id, true
}

func codexDirFromLockPath(p string) (dir, id string, ok bool) {
	base := filepath.Base(p)
	if !strings.HasSuffix(base, ".lock") {
		return "", "", false
	}
	cand := strings.TrimSuffix(base, ".lock")
	if !uuidRe.MatchString(cand) {
		return "", "", false
	}
	parent := filepath.Dir(p)
	if filepath.Base(parent) != "thread-writer-locks" {
		return "", "", false
	}
	return filepath.Dir(parent), cand, true
}

func siblingDotDirs(home, base string) []string {
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if name == base || !strings.HasPrefix(name, base) {
			continue
		}
		p := filepath.Join(home, name)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

func matchCodexDaemonRollout(configDir string, pane CodexPane, cmd codexArgs, files []string) (id, transcript string, err error) {
	if pane.Cwd == "" {
		return "", "", nil
	}
	cwd := evalOrClean(pane.Cwd)
	sessionsDir := filepath.Join(configDir, "sessions")
	writers := make(map[string]string)
	var ids []string
	for _, f := range files {
		rid := codexRolloutID(f)
		if rid == "" || writers[rid] != "" {
			continue
		}
		if _, err := relUnder(sessionsDir, f); err == nil {
			writers[rid] = f
			ids = append(ids, rid)
		}
	}
	project := codexProject(cwd)
	// /new or /resume changes the active thread without replacing the
	// process. For about a minute both old and new writers can be open.
	// Look for a unique live title before trusting the original argv.
	if named := codexTitleMatch(configDir, project, pane.Title, ids); named != "" && named != cmd.fork {
		info, err := readCodexRollout(writers[named])
		if err == nil && !info.subagent && (named == cmd.resume || evalOrClean(info.cwd) == cwd) {
			return named, writers[named], nil
		}
	}

	// An empty thread owns only a writer lock. Before its first turn
	// it must not be mistaken for another pane in the same directory.
	empty := hasUnmatchedCodexLock(configDir, files, writers)
	if path := writers[cmd.resume]; path != "" && (!empty || pane.Title != project) {
		return cmd.resume, path, nil
	}
	var matches []string
	for _, rid := range ids {
		if rid == cmd.fork {
			continue
		}
		info, err := readCodexRollout(writers[rid])
		if err != nil || info.subagent || info.cwd == "" || evalOrClean(info.cwd) != cwd {
			continue
		}
		if cmd.fork != "" && info.forkedFrom != cmd.fork {
			continue
		}
		matches = append(matches, rid)
	}
	if len(matches) == 0 && !empty {
		return "", "", nil
	}
	if len(matches) == 1 && (!empty || cmd.fork != "") && cmd.resume == "" {
		return matches[0], writers[matches[0]], nil
	}
	if len(matches) < 2 {
		return "", "", fmt.Errorf("cannot tell which thread this Codex pane is using: finish a turn or give the thread a unique name")
	}
	return "", "", fmt.Errorf("several active Codex sessions work in %s (%s) and telepane cannot tell which one is in this pane: give the thread a unique name", pane.Cwd, strings.Join(matches, ", "))
}

func hasUnmatchedCodexLock(dir string, files []string, writers map[string]string) bool {
	for _, f := range files {
		if d, id, ok := codexDirFromLockPath(f); ok && writers[id] == "" && evalOrClean(d) == evalOrClean(dir) {
			return true
		}
	}
	return false
}

// Codex titles use the project name even when -C selects a subdirectory.
// In a linked worktree .git is a file, and the title names that worktree.
func codexProject(cwd string) string {
	for d := cwd; d != filepath.Dir(d); d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return filepath.Base(d)
		}
	}
	return filepath.Base(cwd)
}

// Codex's default terminal title is "<thread name> | <directory>". Use
// the last indexed name only to disambiguate open writers in that directory.
// A truncated, missing or duplicate title must not select a conversation.
func codexTitleMatch(configDir, project, title string, ids []string) string {
	name, ok := strings.CutSuffix(title, " | "+project)
	if !ok || name == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(configDir, "session_index.jsonl"))
	if err != nil {
		return ""
	}
	defer f.Close()
	names := make(map[string]string, len(ids))
	for _, id := range ids {
		names[id] = ""
	}
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var row struct {
			ID   string `json:"id"`
			Name string `json:"thread_name"`
		}
		if json.Unmarshal(scan.Bytes(), &row) != nil {
			continue
		}
		if _, ok := names[row.ID]; ok {
			names[row.ID] = row.Name
		}
	}
	if scan.Err() != nil {
		return ""
	}
	var match string
	for id, n := range names {
		if n == name {
			if match != "" {
				return ""
			}
			match = id
		}
	}
	return match
}

func findCodexRollout(sessionsDir, id string) (string, error) {
	suffix := "-" + strings.ToLower(id) + ".jsonl"
	var matches []string
	err := filepath.WalkDir(sessionsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), suffix) {
			matches = append(matches, p)
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("Codex session %s has several rollout files: %s", id, strings.Join(matches, ", "))
	}
}

type codexHeader struct {
	Type    string `json:"type"`
	Payload struct {
		ID          string          `json:"id"`
		Cwd         string          `json:"cwd"`
		Source      json.RawMessage `json:"source"`
		ForkedFrom  string          `json:"forked_from_id"`
		HistoryBase *struct {
			ThreadID string `json:"thread_id"`
			End      int64  `json:"end_byte_offset"`
		} `json:"history_base"`
	} `json:"payload"`
}

func (h codexHeader) subagent() bool {
	var source struct {
		Subagent json.RawMessage `json:"subagent"`
	}
	return json.Unmarshal(h.Payload.Source, &source) == nil && len(source.Subagent) != 0
}

type codexRolloutMeta struct {
	cwd, forkedFrom string
	subagent        bool
	busy            bool
}

func readCodexRollout(path string) (codexRolloutMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return codexRolloutMeta{}, err
	}
	defer f.Close()

	var out codexRolloutMeta
	r := bufio.NewReaderSize(f, 64<<10)
	first := true
	lastTurnEvent := ""
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if first && len(trimmed) > 0 {
				first = false
				var meta codexHeader
				if json.Unmarshal(trimmed, &meta) == nil && meta.Type == "session_meta" {
					out.cwd = meta.Payload.Cwd
					out.forkedFrom = meta.Payload.ForkedFrom
					out.subagent = meta.subagent()
				}
			} else if bytes.Contains(trimmed, []byte(`"turn_context"`)) {
				var turn struct {
					Type    string `json:"type"`
					Payload struct {
						Cwd string `json:"cwd"`
					} `json:"payload"`
				}
				if json.Unmarshal(trimmed, &turn) == nil && turn.Type == "turn_context" && turn.Payload.Cwd != "" {
					out.cwd = turn.Payload.Cwd
				}
			} else if bytes.Contains(trimmed, []byte(`"event_msg"`)) &&
				(bytes.Contains(trimmed, []byte(`"task_started"`)) ||
					bytes.Contains(trimmed, []byte(`"task_complete"`)) ||
					bytes.Contains(trimmed, []byte(`"turn_aborted"`))) {
				var ev struct {
					Type    string `json:"type"`
					Payload struct {
						Type string `json:"type"`
					} `json:"payload"`
				}
				if json.Unmarshal(trimmed, &ev) == nil && ev.Type == "event_msg" {
					switch ev.Payload.Type {
					case "task_started", "task_complete", "turn_aborted":
						lastTurnEvent = ev.Payload.Type
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return out, err
		}
	}
	out.busy = lastTurnEvent == "task_started"
	return out, nil
}

// InstallCodexSession installs the Codex rollout file read from src under
// <configDir>/sessions/. If a rollout for id already exists there, it is
// compared and updated in place; otherwise relPath (relative to sessions/) is
// used. Identical, prefix, and diverged handling match InstallTranscript.
func InstallCodexSession(configDir, relPath, id, src string, force bool) (path, backup string, err error) {
	if !uuidRe.MatchString(id) {
		return "", "", fmt.Errorf("invalid session id %q", id)
	}
	if !filepath.IsAbs(configDir) {
		return "", "", fmt.Errorf("config directory %q is not absolute", configDir)
	}
	unlock, err := lockConversation(filepath.Join(configDir, "thread-writer-locks"), id, "Codex")
	if err != nil {
		return "", "", err
	}
	defer unlock()
	sessionsDir := filepath.Join(configDir, "sessions")
	existing, err := findCodexRollout(sessionsDir, id)
	if err != nil {
		return "", "", err
	}
	if existing != "" {
		path = existing
	} else {
		rel, err := safeCodexRelPath(relPath, id)
		if err != nil {
			return "", "", err
		}
		path = filepath.Join(sessionsDir, filepath.FromSlash(rel))
	}
	backup, err = installAppendOnlyFile(path, src, force, "")
	if err != nil {
		return "", "", err
	}
	return path, backup, nil
}

func safeCodexRelPath(relPath, id string) (string, error) {
	if relPath == "" {
		now := time.Now().UTC()
		return fmt.Sprintf("%s/rollout-%s-%s.jsonl",
			now.Format("2006/01/02"), now.Format("2006-01-02T15-04-05"), id), nil
	}
	if strings.HasPrefix(relPath, "/") || strings.Contains(relPath, `\`) {
		return "", fmt.Errorf("invalid Codex rollout path %q", relPath)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(relPath)))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("invalid Codex rollout path %q", relPath)
	}
	if !strings.HasSuffix(strings.ToLower(clean), "-"+strings.ToLower(id)+".jsonl") {
		return "", fmt.Errorf("Codex rollout path %q does not match session %s", relPath, id)
	}
	return clean, nil
}

func readPIDFile(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	// Newer app servers include process and executable identity in a JSON
	// object. Older ones wrote just the PID.
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		var info struct {
			PID int `json:"pid"`
		}
		if json.Unmarshal(raw, &info) != nil {
			return 0
		}
		n = info.PID
	}
	if n <= 0 {
		return 0
	}
	return n
}

func evalOrClean(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// relUnder returns path relative to base, checking both raw and symlink-resolved
// paths so /var vs /private/var on macOS match cleanly.
func relUnder(base, path string) (string, error) {
	for attempt := range 2 {
		if attempt == 1 {
			base, path = evalOrClean(base), evalOrClean(path)
		}
		rel, err := filepath.Rel(base, path)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel, nil
		}
	}
	return "", errors.New("not under base")
}
