package program

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// ErrNoProcessEnv is returned by ProcessEnv on systems where another
// process's environment cannot be read.
var ErrNoProcessEnv = errors.New("cannot read the environment of another process on this system")

// ErrDiverged says that a transcript already exists locally and is not a
// prefix of the one being installed.
var ErrDiverged = errors.New("the session transcript has diverged on this machine")

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Slug returns the name of the projects subdirectory Claude Code uses for cwd.
func Slug(cwd string) string {
	var b strings.Builder
	// Claude Code is JavaScript and replaces per UTF-16 code unit, so a
	// character outside the BMP becomes two dashes.
	for _, u := range utf16.Encode([]rune(cwd)) {
		if u < 0x80 && (u >= 'a' && u <= 'z' || u >= 'A' && u <= 'Z' || u >= '0' && u <= '9') {
			b.WriteByte(byte(u))
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// ClaudeSession describes a Claude Code conversation.
type ClaudeSession struct {
	// ID is the session uuid.
	ID  string
	Cwd string
	// ConfigDir is absolute.
	ConfigDir string
	// ConfigSet is true when ConfigDir came from CLAUDE_CONFIG_DIR rather than the default.
	ConfigSet bool
	// Transcript is the path of the .jsonl; "" when the session has no transcript yet.
	Transcript string
	// Busy is true while claude is working on a turn.
	Busy bool
}

// parseProcArgs2 parses the macOS kern.procargs2 buffer layout:
// int32 argc, NUL-terminated exec_path + NUL padding, argc NUL-terminated
// argv entries, followed by NUL-terminated KEY=VALUE environment entries.
func parseProcArgs2(raw []byte) ([]string, map[string]string, error) {
	if len(raw) < 4 {
		return nil, nil, errors.New("kern.procargs2 buffer too short")
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	if argc < 0 || argc > len(raw) {
		return nil, nil, fmt.Errorf("kern.procargs2 invalid argc %d", argc)
	}
	pos := 4
	// Skip exec_path and trailing NUL alignment bytes.
	nul := bytes.IndexByte(raw[pos:], 0)
	if nul < 0 {
		return nil, nil, errors.New("kern.procargs2 missing executable")
	}
	pos += nul + 1
	for pos < len(raw) && raw[pos] == 0 {
		pos++
	}
	var args []string
	for range argc {
		i := bytes.IndexByte(raw[pos:], 0)
		if i < 0 {
			return nil, nil, errors.New("kern.procargs2 truncated arguments")
		}
		args = append(args, string(raw[pos:pos+i]))
		pos += i + 1
	}
	env := make(map[string]string)
	for pos < len(raw) {
		if raw[pos] == 0 {
			break
		}
		i := bytes.IndexByte(raw[pos:], 0)
		var entry string
		if i < 0 {
			entry = string(raw[pos:])
			pos = len(raw)
		} else {
			entry = string(raw[pos : pos+i])
			pos += i + 1
		}
		if k, v, ok := strings.Cut(entry, "="); ok && k != "" {
			env[k] = v
		}
	}
	return args, env, nil
}

// FindClaudeSession locates the session of the claude process pid. env is
// that process's environment (nil when unreadable, then fallbackEnv decides
// CLAUDE_CONFIG_DIR), home is the user's home directory and args the
// process's command line.
func FindClaudeSession(pid int, args string, env map[string]string, fallbackEnv func(string) string, home string) (*ClaudeSession, error) {
	dir := ""
	if env != nil {
		dir = env["CLAUDE_CONFIG_DIR"]
	} else if fallbackEnv != nil {
		dir = fallbackEnv("CLAUDE_CONFIG_DIR")
	}
	s := &ClaudeSession{ConfigDir: dir, ConfigSet: dir != ""}
	if dir == "" {
		s.ConfigDir = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(s.ConfigDir) {
		return nil, fmt.Errorf("the Claude Code config directory %q is not absolute", s.ConfigDir)
	}

	var info struct {
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
		Status    string `json:"status"`
	}
	data, err := os.ReadFile(filepath.Join(s.ConfigDir, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil && !s.ConfigSet && home != "" {
		// Fallback when process env was unavailable or lacked CLAUDE_CONFIG_DIR:
		// check sibling ~/.claude* directories (such as ~/.claude.personal) for
		// this exact PID's session file.
		if altDir, altData, ok := findClaudeSessionFileInHome(home, pid); ok {
			s.ConfigDir = altDir
			s.ConfigSet = true
			data, err = altData, nil
		}
	}
	if err == nil && json.Unmarshal(data, &info) == nil && uuidRe.MatchString(info.SessionID) {
		s.ID, s.Cwd, s.Busy = info.SessionID, info.Cwd, info.Status == "busy"
	} else if id := sessionIDFromArgs(args); id != "" {
		s.ID = id
	} else {
		return nil, fmt.Errorf("telepane cannot tell which Claude Code session the pane runs (no usable %s/sessions/%d.json and no session id in %q)", s.ConfigDir, pid, args)
	}

	projects := filepath.Join(s.ConfigDir, "projects")
	if s.Cwd != "" {
		p := filepath.Join(projects, Slug(s.Cwd), s.ID+".jsonl")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			s.Transcript = p
			return s, nil
		}
	}
	// The cwd may be unknown or may have changed since the transcript was
	// created, so look in every project directory. ReadDir rather than Glob:
	// the config directory may contain glob metacharacters.
	entries, _ := os.ReadDir(projects)
	var matches []string
	for _, e := range entries {
		p := filepath.Join(projects, e.Name(), s.ID+".jsonl")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 0:
	case 1:
		s.Transcript = matches[0]
	default:
		return nil, fmt.Errorf("the transcript of session %s exists in several project directories and telepane cannot tell which one the pane uses: %s", s.ID, strings.Join(matches, ", "))
	}
	return s, nil
}

// findClaudeSessionFileInHome looks for sessions/<pid>.json inside ~/.claude*
// directories other than ~/.claude. Returns a match only when exactly one
// directory has it.
func findClaudeSessionFileInHome(home string, pid int) (dir string, data []byte, ok bool) {
	entries, err := os.ReadDir(home)
	if err != nil {
		return "", nil, false
	}
	sessFile := strconv.Itoa(pid) + ".json"
	for _, e := range entries {
		name := e.Name()
		if name == ".claude" || !strings.HasPrefix(name, ".claude") {
			continue
		}
		candDir := filepath.Join(home, name)
		b, err := os.ReadFile(filepath.Join(candDir, "sessions", sessFile))
		if err != nil {
			continue
		}
		if ok {
			return "", nil, false // ambiguous
		}
		dir, data, ok = candDir, b, true
	}
	return dir, data, ok
}

func sessionIDFromArgs(args string) string {
	toks := strings.Fields(args)
	for i, t := range toks {
		var v string
		switch {
		case t == "--resume" || t == "-r" || t == "--session-id":
			if i+1 < len(toks) {
				v = toks[i+1]
			}
		case strings.HasPrefix(t, "--resume="):
			v = strings.TrimPrefix(t, "--resume=")
		case strings.HasPrefix(t, "--session-id="):
			v = strings.TrimPrefix(t, "--session-id=")
		}
		if uuidRe.MatchString(v) {
			return v
		}
	}
	return ""
}

// InstallTranscript puts the transcript read from src at
// <configDir>/projects/<Slug(cwd)>/<id>.jsonl on this machine. An identical
// file is left alone, a file that is a byte prefix of the new one (apart
// from Claude's exit accounting) is replaced, and any other
// existing file is a divergence that returns ErrDiverged unless force. With
// force the diverged file is first kept as <id>.jsonl.<UTC time>.bak, which
// Claude Code does not list, and backup is its path ("" when none was made).
func InstallTranscript(configDir, cwd, id, src string, force bool) (path, backup string, err error) {
	if !uuidRe.MatchString(id) {
		return "", "", fmt.Errorf("invalid session id %q", id)
	}
	if !filepath.IsAbs(configDir) {
		return "", "", fmt.Errorf("config directory %q is not absolute", configDir)
	}
	// Claude keeps a per-process record instead of a writer lock. An
	// earlier --keep or failed return may have left this session live.
	if pid := activeClaudePID(configDir, id); pid != 0 {
		return "", "", fmt.Errorf("Claude Code session %s is already open here (pid %d): close it before retrying", id, pid)
	}
	dir := filepath.Join(configDir, "projects", Slug(cwd))
	path = filepath.Join(dir, id+".jsonl")
	backup, err = installAppendOnlyFile(path, src, force, id)
	if err != nil {
		return "", "", err
	}
	return path, backup, nil
}

// installAppendOnlyFile installs src at path atomically (mode 0600). Identical
// content is left alone, an existing file that is a byte prefix of src is
// replaced, and any other existing file returns ErrDiverged unless force is
// set, in which case the old file is kept at <path>.<UTC time>.bak.
func installAppendOnlyFile(path, src string, force bool, claudeID string) (backup string, err error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()

	rel, err := compareTranscript(path, in, claudeID)
	switch {
	case err != nil:
		return "", err
	case rel == relIdentical:
		return "", nil
	case rel == relDiverged && !force:
		return "", fmt.Errorf("%w: %s", ErrDiverged, path)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Same directory so the rename is atomic; CreateTemp creates mode 0600.
	tmp, err := os.CreateTemp(dir, ".telepane-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if rel == relDiverged {
		backup, err = backupFile(path)
		if err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return backup, nil
}

// nextBackupPath returns an unused <path>.<UTC time>.bak name.
func nextBackupPath(path string) string {
	stamp := time.Now().UTC().Format("20060102T150405Z")
	backup := path + "." + stamp + ".bak"
	for i := 1; ; i++ {
		if _, err := os.Lstat(backup); errors.Is(err, os.ErrNotExist) {
			return backup
		}
		backup = fmt.Sprintf("%s.%s-%d.bak", path, stamp, i)
	}
}

// backupFile keeps the existing file at path as <path>.<UTC time>.bak, using a
// hard link when possible so path is never missing before rename.
func backupFile(path string) (string, error) {
	backup := nextBackupPath(path)
	if err := os.Link(path, backup); err != nil {
		if err := os.Rename(path, backup); err != nil {
			return "", err
		}
	}
	return backup, nil
}

type relation int

const (
	relAbsent relation = iota
	relIdentical
	relPrefix
	relDiverged
)

// compareFiles streams the existing file at path against in without seeking.
func compareFiles(path string, in *os.File) (relation, error) {
	return compareTranscript(path, in, "")
}

func compareTranscript(path string, in *os.File, claudeID string) (relation, error) {
	cur, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return relAbsent, nil
	}
	if err != nil {
		return 0, err
	}
	defer cur.Close()
	curSt, err := cur.Stat()
	if err != nil {
		return 0, err
	}
	inSt, err := in.Stat()
	if err != nil {
		return 0, err
	}
	size, incoming := curSt.Size(), inSt.Size()
	if size > incoming && claudeID == "" {
		return relDiverged, nil
	}
	common, err := commonPrefix(cur, in, min(size, incoming))
	if err != nil {
		return 0, err
	}
	if common < size {
		// Claude flushes accounting and cached metadata on SIGTERM, after
		// export. On a return trip only these records may follow the last
		// shared byte. In particular, never ignore an extra local turn.
		if claudeID == "" || claudeBeforeExit(cur, size, claudeID) > common {
			return relDiverged, nil
		}
	}
	if common == incoming {
		return relIdentical, nil
	}
	return relPrefix, nil
}

func claudeBeforeExit(f *os.File, size int64, id string) int64 {
	// Bound the read even if the last line is an enormous attachment.
	tail := make([]byte, min(size, 64<<10))
	start := size - int64(len(tail))
	if _, err := f.ReadAt(tail, start); err != nil {
		return size
	}
	end := size
	for len(tail) > 0 && tail[len(tail)-1] == '\n' {
		i := bytes.LastIndexByte(tail[:len(tail)-1], '\n') + 1
		if i == 0 {
			break // no complete preceding record in this tail
		}
		var rec struct {
			Type    string `json:"type"`
			Session string `json:"sessionId"`
		}
		if json.Unmarshal(tail[i:], &rec) != nil || rec.Session != id {
			break
		}
		switch rec.Type {
		case "cost-state":
			size = start + int64(i)
		case "last-prompt", "data-flow-records", "api-request-route", "ai-title",
			"mode", "permission-mode", "session-owner", "atis-latch":
			// A resumed session can repeat the session metadata between
			// two cost-state records. Require both ends of that block.
			if size == end {
				return size
			}
		default:
			return size
		}
		tail = tail[:i]
	}
	return size
}

func commonPrefix(a, b io.ReaderAt, n int64) (int64, error) {
	x, y := make([]byte, 64<<10), make([]byte, 64<<10)
	for offset := int64(0); offset < n; {
		block := min(int64(len(x)), n-offset)
		if _, err := a.ReadAt(x[:block], offset); err != nil {
			return 0, err
		}
		if _, err := b.ReadAt(y[:block], offset); err != nil {
			return 0, err
		}
		if !bytes.Equal(x[:block], y[:block]) {
			for i := range block {
				if x[i] != y[i] {
					return offset + i, nil
				}
			}
		}
		offset += block
	}
	return n, nil
}

// ValidSessionID reports whether id has the form of a Claude Code session id.
func ValidSessionID(id string) bool { return uuidRe.MatchString(id) }

// TranscriptStamp identifies the state of a transcript file: it changes
// whenever the file is appended to or replaced. It is "" when path is "" or
// the file does not exist.
func TranscriptStamp(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%d", st.Size(), st.ModTime().UnixNano()), nil
}
