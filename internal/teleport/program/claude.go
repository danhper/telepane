package program

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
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

// ProcessEnv returns the environment of a process. Only Linux is supported.
func ProcessEnv(pid int) (map[string]string, error) {
	if runtime.GOOS != "linux" {
		return nil, ErrNoProcessEnv
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return nil, err
	}
	env := make(map[string]string)
	for _, kv := range bytes.Split(data, []byte{0}) {
		if k, v, ok := strings.Cut(string(kv), "="); ok && k != "" {
			env[k] = v
		}
	}
	return env, nil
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
// file is left alone, a file that is a byte prefix of the new one (the
// session went away and came back with more turns) is replaced, and any other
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
	dir := filepath.Join(configDir, "projects", Slug(cwd))
	path = filepath.Join(dir, id+".jsonl")

	in, err := os.Open(src)
	if err != nil {
		return "", "", err
	}
	defer in.Close()

	rel, err := compareFiles(path, in)
	switch {
	case err != nil:
		return "", "", err
	case rel == relIdentical:
		return path, "", nil
	case rel == relDiverged && !force:
		return "", "", fmt.Errorf("%w: %s", ErrDiverged, path)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return "", "", err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	// Same directory so the rename is atomic; CreateTemp creates mode 0600.
	tmp, err := os.CreateTemp(dir, ".telepane-*.tmp")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		return "", "", err
	}
	if rel == relDiverged {
		// Link so path is never missing; fall back to rename where hard
		// links are unavailable.
		stamp := time.Now().UTC().Format("20060102T150405Z")
		backup = path + "." + stamp + ".bak"
		for i := 1; ; i++ {
			if _, err := os.Lstat(backup); errors.Is(err, os.ErrNotExist) {
				break
			}
			backup = fmt.Sprintf("%s.%s-%d.bak", path, stamp, i)
		}
		if err := os.Link(path, backup); err != nil {
			if err := os.Rename(path, backup); err != nil {
				return "", "", err
			}
		}
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", "", err
	}
	return path, backup, nil
}

type relation int

const (
	relAbsent relation = iota
	relIdentical
	relPrefix
	relDiverged
)

// compareFiles streams the existing file at path against in, which it leaves
// at an undefined offset.
func compareFiles(path string, in *os.File) (relation, error) {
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
	if curSt.Size() > inSt.Size() {
		return relDiverged, nil
	}
	a, b := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, rerr := io.ReadFull(cur, a)
		if n > 0 {
			if _, err := io.ReadFull(in, b[:n]); err != nil {
				return relDiverged, nil // src shrank under us
			}
			if !bytes.Equal(a[:n], b[:n]) {
				return relDiverged, nil
			}
		}
		if rerr != nil {
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				break
			}
			return 0, rerr
		}
	}
	if curSt.Size() == inSt.Size() {
		return relIdentical, nil
	}
	return relPrefix, nil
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
