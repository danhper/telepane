package program

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// AgySession describes a running Antigravity CLI (agy) conversation.
type AgySession struct {
	// ID is the conversation UUID, passed to `agy --resume`.
	ID  string
	Cwd string
	// AppDir is the Antigravity data directory (default ~/.gemini/antigravity-cli).
	AppDir string
	// ConfigSet is true when AppDir differs from ~/.gemini/antigravity-cli.
	ConfigSet bool
	// DB is the conversation SQLite database path; "" when not created yet.
	DB string
	// Annotation is the optional annotations/<id>.pbtxt path; "" when absent.
	Annotation string
	// Busy is true while the conversation is running a turn.
	Busy bool
}

// FindAgySession locates the Antigravity CLI conversation of process pid.
// openFilesFn inspects open file descriptors of pid; nil uses OpenFiles.
func FindAgySession(
	ctx context.Context,
	pid int,
	args, paneCwd, home string,
	openFilesFn func(context.Context, int) ([]string, error),
) (*AgySession, error) {
	if openFilesFn == nil {
		openFilesFn = OpenFiles
	}
	defaultAppDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if !filepath.IsAbs(defaultAppDir) {
		return nil, fmt.Errorf("the Antigravity data directory %q is not absolute", defaultAppDir)
	}
	s := &AgySession{AppDir: defaultAppDir}

	if files, err := openFilesFn(ctx, pid); err == nil {
		id, foundDir, ferr := agyIDFromOpenFiles(defaultAppDir, files)
		if ferr != nil {
			return nil, ferr
		}
		s.ID = id
		if foundDir != "" && evalOrClean(foundDir) != evalOrClean(defaultAppDir) {
			s.AppDir = foundDir
			s.ConfigSet = true
		}
	}
	if s.ID == "" {
		s.ID = agySessionIDFromArgs(args)
	}
	if s.ID == "" {
		return nil, fmt.Errorf("telepane cannot tell which Antigravity conversation the pane runs (no open presence lock under %s and no --resume in %q)", filepath.Join(s.AppDir, "presence"), args)
	}

	dbPath := filepath.Join(s.AppDir, "conversations", s.ID+".db")
	if st, err := os.Stat(dbPath); err == nil && st.Mode().IsRegular() {
		s.DB = dbPath
	}
	annPath := filepath.Join(s.AppDir, "annotations", s.ID+".pbtxt")
	if st, err := os.Stat(annPath); err == nil && st.Mode().IsRegular() {
		s.Annotation = annPath
	}

	summaryDB := filepath.Join(s.AppDir, "conversation_summaries.db")
	if st, err := os.Stat(summaryDB); err == nil && st.Mode().IsRegular() {
		if busy, cwd, ok := queryAgySummary(ctx, summaryDB, s.ID); ok {
			s.Busy = busy
			if cwd != "" {
				s.Cwd = cwd
			}
		}
	}
	if s.Cwd == "" {
		s.Cwd = paneCwd
	}
	return s, nil
}

func agyIDFromOpenFiles(defaultAppDir string, files []string) (id, appDir string, err error) {
	presIDs := map[string]string{}
	convIDs := map[string]string{}
	for _, f := range files {
		clean := filepath.Clean(f)
		parent := filepath.Dir(clean)
		base := filepath.Base(clean)
		switch filepath.Base(parent) {
		case "presence":
			if strings.HasSuffix(base, ".lock") {
				cand := strings.TrimSuffix(base, ".lock")
				if uuidRe.MatchString(cand) {
					presIDs[cand] = filepath.Dir(parent)
				}
			}
		case "conversations":
			trimmed := strings.TrimSuffix(strings.TrimSuffix(base, "-wal"), "-shm")
			if strings.HasSuffix(trimmed, ".db") {
				cand := strings.TrimSuffix(trimmed, ".db")
				if uuidRe.MatchString(cand) {
					convIDs[cand] = filepath.Dir(parent)
				}
			}
		}
	}
	pick := func(m map[string]string, what string) (string, string, error) {
		if len(m) == 0 {
			return "", "", nil
		}
		if len(m) == 1 {
			for k, d := range m {
				return k, d, nil
			}
		}
		var ids []string
		for k := range m {
			ids = append(ids, k)
		}
		sort.Strings(ids)
		return "", "", fmt.Errorf("Antigravity has several %s open (%s) and telepane cannot tell which conversation is active", what, strings.Join(ids, ", "))
	}
	if id, d, err := pick(presIDs, "presence locks"); id != "" || err != nil {
		return id, d, err
	}
	if id, d, err := pick(convIDs, "conversation databases"); id != "" || err != nil {
		return id, d, err
	}
	return "", defaultAppDir, nil
}

func agySessionIDFromArgs(args string) string {
	toks := strings.Fields(args)
	for i, t := range toks {
		var v string
		switch {
		case t == "--resume" || t == "-r" || t == "--conversation":
			if i+1 < len(toks) {
				v = toks[i+1]
			}
		case strings.HasPrefix(t, "--resume="):
			v = strings.TrimPrefix(t, "--resume=")
		case strings.HasPrefix(t, "--conversation="):
			v = strings.TrimPrefix(t, "--conversation=")
		}
		if uuidRe.MatchString(v) {
			return v
		}
	}
	return ""
}

// AgyStamp identifies the state of an Antigravity conversation database,
// including its WAL file so uncheckpointed turns are detected.
func AgyStamp(dbPath string) (string, error) {
	if dbPath == "" {
		return "", nil
	}
	mainStamp, err := TranscriptStamp(dbPath)
	if err != nil {
		return "", err
	}
	walStamp, err := TranscriptStamp(dbPath + "-wal")
	if err != nil {
		return "", err
	}
	return mainStamp + "|" + walStamp, nil
}

// ExportAgyDB writes a consistent, self-contained copy of the SQLite database
// at srcDB (including any uncheckpointed WAL) to dstDB with mode 0600.
func ExportAgyDB(ctx context.Context, srcDB, dstDB string) error {
	_ = os.Remove(dstDB)
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		// Pass .backup via stdin to avoid argv quoting pitfalls.
		script := fmt.Sprintf(".timeout 5000\n.backup %s\n", sqliteSingleQuote(dstDB))
		cmd := exec.CommandContext(ctx, bin, srcDB)
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err == nil {
			normalizeExportedSQLite(ctx, dstDB)
			if err := os.Chmod(dstDB, 0o600); err != nil {
				return err
			}
			return nil
		} else {
			// Fall through to python3 if sqlite3 failed (e.g. non-SQLite test file).
			_ = os.Remove(dstDB)
			if !hasNonEmptyFile(srcDB+"-wal") && !isSQLiteFile(srcDB) {
				return copyPlainFile(srcDB, dstDB)
			}
			if pyErr := backupSQLitePython(ctx, srcDB, dstDB); pyErr == nil {
				normalizeExportedSQLite(ctx, dstDB)
				return os.Chmod(dstDB, 0o600)
			}
			return fmt.Errorf("sqlite3 backup of %s failed: %w (%s)", srcDB, err, strings.TrimSpace(string(out)))
		}
	}
	if err := backupSQLitePython(ctx, srcDB, dstDB); err == nil {
		normalizeExportedSQLite(ctx, dstDB)
		return os.Chmod(dstDB, 0o600)
	}
	if hasNonEmptyFile(srcDB + "-wal") {
		return fmt.Errorf("cannot snapshot active Antigravity database %s (with WAL): install sqlite3 or python3", srcDB)
	}
	return copyPlainFile(srcDB, dstDB)
}

// normalizeExportedSQLite converts a backed-up WAL database to DELETE journal
// mode so reading it later never leaves -wal/-shm sidecar files behind.
func normalizeExportedSQLite(ctx context.Context, dbPath string) {
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		cmd := exec.CommandContext(ctx, bin, dbPath, "PRAGMA journal_mode=DELETE;")
		_ = cmd.Run()
	} else if py, err := exec.LookPath("python3"); err == nil {
		cmd := exec.CommandContext(ctx, py, "-c", "import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); c.execute('PRAGMA journal_mode=DELETE'); c.close()", dbPath)
		_ = cmd.Run()
	}
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
}

func backupSQLitePython(ctx context.Context, srcDB, dstDB string) error {
	py, err := exec.LookPath("python3")
	if err != nil {
		return err
	}
	const code = `import sqlite3, sys
s = sqlite3.connect(sys.argv[1], timeout=5.0)
d = sqlite3.connect(sys.argv[2])
try:
    s.backup(d)
finally:
    d.close()
    s.close()
`
	cmd := exec.CommandContext(ctx, py, "-c", code, srcDB, dstDB)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(dstDB)
		return fmt.Errorf("python3 sqlite3 backup: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// InstallAgyConversation installs an Antigravity conversation database (and
// optional annotation file) under appDir. An identical conversation is left
// alone, an existing conversation whose steps are a prefix of the incoming one
// is replaced, and a diverged conversation returns ErrDiverged unless force is
// set (keeping a .bak snapshot of the replaced database).
func InstallAgyConversation(ctx context.Context, appDir, id, srcDB, srcAnnotation string, force bool) (path, backup string, err error) {
	if !uuidRe.MatchString(id) {
		return "", "", fmt.Errorf("invalid conversation id %q", id)
	}
	if !filepath.IsAbs(appDir) {
		return "", "", fmt.Errorf("data directory %q is not absolute", appDir)
	}
	convDir := filepath.Join(appDir, "conversations")
	path = filepath.Join(convDir, id+".db")

	rel, err := compareAgyDBs(ctx, path, srcDB)
	switch {
	case err != nil:
		return "", "", err
	case rel == relIdentical:
		if srcAnnotation != "" {
			_ = writeAnnotation(appDir, id, srcAnnotation)
		}
		return path, "", nil
	case rel == relDiverged && !force:
		return "", "", fmt.Errorf("%w: %s", ErrDiverged, path)
	}

	if err := os.MkdirAll(convDir, 0o700); err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp(convDir, ".telepane-*.tmp")
	if err != nil {
		return "", "", err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)
	if err := copyPlainFile(srcDB, tmpName); err != nil {
		return "", "", err
	}

	if rel == relDiverged {
		if hasNonEmptyFile(path + "-wal") {
			backup = nextBackupPath(path)
			if err := ExportAgyDB(ctx, path, backup); err != nil {
				return "", "", fmt.Errorf("back up diverged conversation: %w", err)
			}
		} else {
			backup, err = backupFile(path)
			if err != nil {
				return "", "", err
			}
		}
	}

	// Remove stale WAL/SHM before putting the new standalone DB in place, or
	// SQLite would replay the old WAL onto the new database.
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
	if err := os.Rename(tmpName, path); err != nil {
		return "", "", err
	}
	if srcAnnotation != "" {
		if err := writeAnnotation(appDir, id, srcAnnotation); err != nil {
			return path, backup, err
		}
	}
	return path, backup, nil
}

func writeAnnotation(appDir, id, src string) error {
	dir := filepath.Join(appDir, "annotations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".telepane-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)
	if err := copyPlainFile(src, tmpName); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, id+".pbtxt"))
}

func compareAgyDBs(ctx context.Context, curPath, incPath string) (relation, error) {
	if _, err := os.Stat(curPath); errors.Is(err, os.ErrNotExist) {
		return relAbsent, nil
	} else if err != nil {
		return 0, err
	}
	if !hasNonEmptyFile(curPath + "-wal") {
		in, err := os.Open(incPath)
		if err != nil {
			return 0, err
		}
		rel, cerr := compareFiles(curPath, in)
		in.Close()
		if cerr == nil && rel == relIdentical {
			return relIdentical, nil
		}
	}
	if isSQLiteFile(curPath) && isSQLiteFile(incPath) {
		if rel, ok := compareSQLiteSteps(ctx, curPath, incPath); ok {
			return rel, nil
		}
	}
	in, err := os.Open(incPath)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	return compareFiles(curPath, in)
}

func compareSQLiteSteps(ctx context.Context, curPath, incPath string) (relation, bool) {
	const sqlQuery = `SELECT
  (SELECT COUNT(*) FROM main.steps),
  (SELECT COUNT(*) FROM inc.steps),
  (SELECT COUNT(*) FROM main.steps m LEFT JOIN inc.steps i ON m.idx = i.idx
   WHERE i.idx IS NULL OR m.step_type != i.step_type OR IFNULL(m.step_payload, X'') != IFNULL(i.step_payload, X''));`

	var line string
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		script := fmt.Sprintf(".timeout 5000\n.mode list\n.separator |\nATTACH DATABASE %s AS inc;\n%s\n",
			sqliteSingleQuote(incPath), sqlQuery)
		cmd := exec.CommandContext(ctx, bin, curPath)
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.Output(); err == nil {
			line = strings.TrimSpace(string(out))
		}
	}
	if line == "" {
		if py, err := exec.LookPath("python3"); err == nil {
			const code = `import sqlite3, sys
c = sqlite3.connect(sys.argv[1], timeout=5.0)
try:
    c.execute("ATTACH DATABASE ? AS inc", (sys.argv[2],))
    row = c.execute(sys.argv[3]).fetchone()
    print(f"{row[0]}|{row[1]}|{row[2]}")
finally:
    c.close()
`
			cmd := exec.CommandContext(ctx, py, "-c", code, curPath, incPath, sqlQuery)
			if out, err := cmd.Output(); err == nil {
				line = strings.TrimSpace(string(out))
			}
		}
	}
	parts := strings.Split(line, "|")
	if len(parts) != 3 {
		return 0, false
	}
	curN, e1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	incN, e2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	mismatch, e3 := strconv.Atoi(strings.TrimSpace(parts[2]))
	if e1 != nil || e2 != nil || e3 != nil {
		return 0, false
	}
	switch {
	case mismatch == 0 && curN == incN:
		return relIdentical, true
	case mismatch == 0 && curN < incN:
		return relPrefix, true
	default:
		return relDiverged, true
	}
}

func queryAgySummary(ctx context.Context, summaryDB, id string) (busy bool, cwd string, ok bool) {
	if !uuidRe.MatchString(id) {
		return false, "", false
	}
	var raw string
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		script := fmt.Sprintf(".timeout 2000\n.mode list\nSELECT json_array(status, not_fully_idle, workspace_uris) FROM conversation_summaries WHERE conversation_id = %s LIMIT 1;\n",
			sqliteSingleQuote(id))
		cmd := exec.CommandContext(ctx, bin, "-readonly", summaryDB)
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.Output(); err == nil {
			raw = strings.TrimSpace(string(out))
		}
	}
	if raw == "" {
		if py, err := exec.LookPath("python3"); err == nil {
			const code = `import json, sqlite3, sys
c = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True, timeout=2.0)
try:
    row = c.execute("SELECT status, not_fully_idle, workspace_uris FROM conversation_summaries WHERE conversation_id = ? LIMIT 1", (sys.argv[2],)).fetchone()
    if row:
        print(json.dumps([row[0], row[1], row[2]]))
finally:
    c.close()
`
			cmd := exec.CommandContext(ctx, py, "-c", code, summaryDB, id)
			if out, err := cmd.Output(); err == nil {
				raw = strings.TrimSpace(string(out))
			}
		}
	}
	if raw == "" {
		return false, "", false
	}
	var row [3]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		return false, "", false
	}
	var status, urisJSON string
	var notIdle int
	_ = json.Unmarshal(row[0], &status)
	_ = json.Unmarshal(row[1], &notIdle)
	_ = json.Unmarshal(row[2], &urisJSON)
	busy = status == "CASCADE_RUN_STATUS_RUNNING" || status == "CASCADE_RUN_STATUS_CANCELLING" || notIdle != 0
	var uris []string
	if json.Unmarshal([]byte(urisJSON), &uris) == nil && len(uris) > 0 {
		if p := fileURIToPath(uris[0]); filepath.IsAbs(p) {
			cwd = p
		}
	}
	return busy, cwd, true
}

func fileURIToPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p, err := url.PathUnescape(u.Path)
	if err != nil {
		return u.Path
	}
	return p
}

func sqliteSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func isSQLiteFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [16]byte
	n, _ := io.ReadFull(f, hdr[:])
	return n == 16 && string(hdr[:]) == "SQLite format 3\x00"
}

func hasNonEmptyFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Size() > 0
}

func copyPlainFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
