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

// FindCodexSession locates the session of Codex process pid. env is that
// process's environment (nil when unreadable, then fallbackEnv decides
// CODEX_HOME). openFilesFn inspects open file descriptors of a PID; nil uses
// OpenFiles.
func FindCodexSession(
	ctx context.Context,
	pid int,
	args, paneCwd string,
	env map[string]string,
	fallbackEnv func(string) string,
	home string,
	openFilesFn func(context.Context, int) ([]string, error),
) (*CodexSession, error) {
	if openFilesFn == nil {
		openFilesFn = OpenFiles
	}
	dir := ""
	if env != nil {
		dir = env["CODEX_HOME"]
	} else if fallbackEnv != nil {
		dir = fallbackEnv("CODEX_HOME")
	}
	s := &CodexSession{ConfigDir: dir, ConfigSet: dir != ""}
	if dir == "" {
		s.ConfigDir = filepath.Join(home, ".codex")
	}
	if !filepath.IsAbs(s.ConfigDir) {
		return nil, fmt.Errorf("the Codex config directory %q is not absolute", s.ConfigDir)
	}
	sessionsDir := filepath.Join(s.ConfigDir, "sessions")

	// 1. Explicit session id in CLI args (`codex resume <uuid>`).
	if id := codexSessionIDFromArgs(args); id != "" {
		s.ID = id
		if p, err := findCodexRollout(sessionsDir, id); err != nil {
			return nil, err
		} else if p != "" {
			s.Transcript = p
		}
	}

	// 2. Open files of the Codex process itself (`--no-daemon` or older builds).
	// When CODEX_HOME was not read from env, also detect a non-default
	// CODEX_HOME from the opened rollout or lock path.
	if s.ID == "" {
		if files, err := openFilesFn(ctx, pid); err == nil {
			id, tr, foundDir, ferr := codexSessionFromOpenFiles(s.ConfigDir, !s.ConfigSet, files)
			if ferr != nil {
				return nil, ferr
			}
			if foundDir != "" && evalOrClean(foundDir) != evalOrClean(s.ConfigDir) {
				s.ConfigDir = foundDir
				s.ConfigSet = true
				sessionsDir = filepath.Join(s.ConfigDir, "sessions")
			}
			s.ID, s.Transcript = id, tr
		}
	}

	// 3. Shared app-server-daemon: match open non-subagent rollouts by pane cwd.
	// When CODEX_HOME was not explicitly set, also scan sibling ~/.codex*
	// directories if the default daemon has no matching rollout.
	if s.ID == "" {
		candidateDirs := []string{s.ConfigDir}
		if !s.ConfigSet && home != "" {
			candidateDirs = append(candidateDirs, siblingDotDirs(home, ".codex")...)
		}
		type daemonMatch struct{ dir, id, tr string }
		var found []daemonMatch
		for _, cd := range candidateDirs {
			dpid := readPIDFile(filepath.Join(cd, "app-server-daemon", "daemon.pid"))
			if dpid <= 0 {
				continue
			}
			files, err := openFilesFn(ctx, dpid)
			if err != nil {
				continue
			}
			id, tr, ferr := matchCodexDaemonRollout(cd, paneCwd, files)
			if ferr != nil {
				return nil, ferr
			}
			if id != "" {
				found = append(found, daemonMatch{dir: cd, id: id, tr: tr})
			}
		}
		switch len(found) {
		case 1:
			m := found[0]
			if evalOrClean(m.dir) != evalOrClean(s.ConfigDir) {
				s.ConfigDir = m.dir
				s.ConfigSet = true
				sessionsDir = filepath.Join(s.ConfigDir, "sessions")
			}
			s.ID, s.Transcript = m.id, m.tr
		case 0:
		default:
			var ids []string
			for _, m := range found {
				ids = append(ids, m.id)
			}
			return nil, fmt.Errorf("several active Codex sessions work in %s (%s) and telepane cannot tell which one is in this pane", paneCwd, strings.Join(ids, ", "))
		}
	}

	if s.ID == "" {
		return nil, fmt.Errorf("telepane cannot tell which Codex session the pane runs (no matching open rollout under %s and no session id in %q)", sessionsDir, args)
	}
	if s.Transcript == "" {
		if p, err := findCodexRollout(sessionsDir, s.ID); err != nil {
			return nil, err
		} else if p != "" {
			s.Transcript = p
		}
	}
	if s.Transcript != "" {
		info, err := readCodexRollout(s.Transcript)
		if err != nil {
			return nil, fmt.Errorf("read Codex rollout %s: %w", s.Transcript, err)
		}
		if info.cwd != "" {
			s.Cwd = info.cwd
		}
		s.Busy = info.busy
		if rel, err := relUnder(sessionsDir, s.Transcript); err == nil {
			s.RelPath = filepath.ToSlash(rel)
		}
	}
	return s, nil
}

// codexSessionIDFromArgs extracts a UUID argument from `codex resume ... <id>`
// or `codex fork ... <id>`.
func codexSessionIDFromArgs(args string) string {
	toks := strings.Fields(args)
	subIdx := -1
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if t == "resume" || t == "fork" {
			subIdx = i
			break
		}
		if codexFlagTakesValue(t) {
			i++
		}
	}
	if subIdx < 0 {
		return ""
	}
	for i := subIdx + 1; i < len(toks); i++ {
		t := toks[i]
		if t == "--" {
			if i+1 < len(toks) && uuidRe.MatchString(toks[i+1]) {
				return toks[i+1]
			}
			return ""
		}
		if strings.HasPrefix(t, "-") {
			if codexFlagTakesValue(t) && !strings.Contains(t, "=") {
				i++
			}
			continue
		}
		if uuidRe.MatchString(t) {
			return t
		}
		return ""
	}
	return ""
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

func matchCodexDaemonRollout(configDir, paneCwd string, files []string) (id, transcript string, err error) {
	if paneCwd == "" {
		return "", "", nil
	}
	wantCwd := evalOrClean(paneCwd)
	sessionsDir := filepath.Join(configDir, "sessions")
	type match struct{ id, path string }
	var matches []match
	seen := map[string]bool{}
	for _, f := range files {
		if _, err := relUnder(sessionsDir, f); err != nil {
			continue
		}
		rid := codexRolloutID(f)
		if rid == "" || seen[rid] {
			continue
		}
		seen[rid] = true
		info, err := readCodexRollout(f)
		if err != nil || info.subagent || info.cwd == "" {
			continue
		}
		if evalOrClean(info.cwd) == wantCwd {
			matches = append(matches, match{id: rid, path: f})
		}
	}
	switch len(matches) {
	case 0:
		return "", "", nil
	case 1:
		return matches[0].id, matches[0].path, nil
	default:
		var ids []string
		for _, m := range matches {
			ids = append(ids, m.id)
		}
		return "", "", fmt.Errorf("several active Codex sessions work in %s (%s) and telepane cannot tell which one is in this pane", paneCwd, strings.Join(ids, ", "))
	}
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

type codexRolloutMeta struct {
	cwd      string
	subagent bool
	busy     bool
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
				var meta struct {
					Type    string `json:"type"`
					Payload struct {
						Cwd    string          `json:"cwd"`
						Source json.RawMessage `json:"source"`
					} `json:"payload"`
				}
				if json.Unmarshal(trimmed, &meta) == nil && meta.Type == "session_meta" {
					out.cwd = meta.Payload.Cwd
					if len(meta.Payload.Source) > 0 && meta.Payload.Source[0] == '{' {
						var src map[string]json.RawMessage
						if json.Unmarshal(meta.Payload.Source, &src) == nil {
							if _, ok := src["subagent"]; ok {
								out.subagent = true
							}
						}
					}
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
	backup, err = installAppendOnlyFile(path, src, force)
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
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || n <= 0 {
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
	for _, pair := range [][2]string{
		{filepath.Clean(base), filepath.Clean(path)},
		{evalOrClean(base), evalOrClean(path)},
	} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel, nil
		}
	}
	return "", errors.New("not under base")
}
