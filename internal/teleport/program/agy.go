package program

import (
	"context"
	"encoding/binary"
	"encoding/hex"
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

// SameAgyConversation checks the live database (including the WAL) against
// the exported snapshot. SQLite can checkpoint or recreate the WAL without
// changing a single step. An unreadable comparison never permits a close.
func SameAgyConversation(ctx context.Context, live, snapshot string) bool {
	if !isSQLiteFile(live) || !isSQLiteFile(snapshot) {
		return false
	}
	rel, ok := compareSQLiteSteps(ctx, live, snapshot)
	return ok && rel == relIdentical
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
// optional annotation file) under appDir. When pathMap maps source directories
// to target directories (for example "/Users/me/repo" -> "/home/me/repo"),
// workspace URIs in trajectory_metadata_blob are rewritten to the target paths
// so Antigravity runs commands in the target workspace. An identical
// conversation is left alone, an existing conversation whose steps are a prefix
// of the incoming one is replaced, and a diverged conversation returns
// ErrDiverged unless force is set (keeping a .bak snapshot of the replaced
// database).
func InstallAgyConversation(ctx context.Context, appDir, id, srcDB, srcAnnotation string, pathMap map[string]string, force bool) (path, backup string, err error) {
	if !uuidRe.MatchString(id) {
		return "", "", fmt.Errorf("invalid conversation id %q", id)
	}
	if !filepath.IsAbs(appDir) {
		return "", "", fmt.Errorf("data directory %q is not absolute", appDir)
	}
	convDir := filepath.Join(appDir, "conversations")
	path = filepath.Join(convDir, id+".db")
	uriRewrites := agyURIRewrites(pathMap)

	unlock, err := lockConversation(filepath.Join(appDir, "presence"), id, "Antigravity")
	if err != nil {
		return "", "", err
	}
	defer unlock()
	rel, err := compareAgyDBs(ctx, path, srcDB)
	switch {
	case err != nil:
		return "", "", err
	case rel == relIdentical:
		if len(uriRewrites) > 0 {
			if err := rewriteAgyDBWorkspace(ctx, path, uriRewrites); err != nil {
				return "", "", fmt.Errorf("rewrite workspace paths in conversation: %w", err)
			}
		}
		if srcAnnotation != "" {
			if err := writeAnnotation(appDir, id, srcAnnotation); err != nil {
				return "", "", err
			}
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
	if len(uriRewrites) > 0 {
		if err := rewriteAgyDBWorkspace(ctx, tmpName, uriRewrites); err != nil {
			return "", "", fmt.Errorf("rewrite workspace paths in conversation: %w", err)
		}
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
		if hasNonEmptyFile(curPath + "-wal") {
			return 0, errors.New("cannot compare the Antigravity conversation with uncheckpointed changes: check sqlite3 or python3")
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
   WHERE i.idx IS NULL OR m.step_type IS NOT i.step_type OR m.step_payload IS NOT i.step_payload);`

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
	if json.Unmarshal([]byte(urisJSON), &uris) == nil {
		// Pick the first workspace URI that actually exists on this machine;
		// a conversation previously moved from another OS may still list that
		// machine's path first.
		for _, u := range uris {
			if p := fileURIToPath(u); filepath.IsAbs(p) && isDir(p) {
				cwd = p
				break
			}
		}
	}
	return busy, cwd, true
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func pathToFileURI(p string) string {
	return (&url.URL{Scheme: "file", Path: filepath.Clean(p)}).String()
}

func agyURIRewrites(pathMap map[string]string) map[string]string {
	out := map[string]string{}
	for src, dst := range pathMap {
		if src == "" || dst == "" || filepath.Clean(src) == filepath.Clean(dst) {
			continue
		}
		out[pathToFileURI(src)] = pathToFileURI(dst)
	}
	return out
}

// rewriteAgyDBWorkspace updates workspace URIs inside trajectory_metadata_blob
// (id='main') of an Antigravity conversation database.
func rewriteAgyDBWorkspace(ctx context.Context, dbPath string, uriRewrites map[string]string) error {
	if len(uriRewrites) == 0 || !isSQLiteFile(dbPath) {
		return nil
	}
	hexBlob, ok := readAgyTrajectoryMetadataHex(ctx, dbPath)
	if !ok || hexBlob == "" {
		return nil
	}
	raw, err := hex.DecodeString(hexBlob)
	if err != nil {
		return nil
	}
	updated, changed, err := rewriteAgyTrajectoryMetadata(raw, uriRewrites)
	if err != nil || !changed {
		return err
	}
	return writeAgyTrajectoryMetadataHex(ctx, dbPath, strings.ToUpper(hex.EncodeToString(updated)))
}

func readAgyTrajectoryMetadataHex(ctx context.Context, dbPath string) (string, bool) {
	const q = "SELECT hex(data) FROM trajectory_metadata_blob WHERE id = 'main' LIMIT 1;"
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		cmd := exec.CommandContext(ctx, bin, "-readonly", dbPath, q)
		if out, err := cmd.Output(); err == nil {
			return strings.TrimSpace(string(out)), true
		}
	}
	if py, err := exec.LookPath("python3"); err == nil {
		const code = `import sqlite3, sys
c = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True, timeout=2.0)
try:
    row = c.execute(sys.argv[2]).fetchone()
    if row and row[0]:
        print(row[0])
finally:
    c.close()
`
		cmd := exec.CommandContext(ctx, py, "-c", code, dbPath, q)
		if out, err := cmd.Output(); err == nil {
			return strings.TrimSpace(string(out)), true
		}
	}
	return "", false
}

func writeAgyTrajectoryMetadataHex(ctx context.Context, dbPath, hexBlob string) error {
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		script := fmt.Sprintf(".timeout 5000\nUPDATE trajectory_metadata_blob SET data = X'%s' WHERE id = 'main';\n", hexBlob)
		cmd := exec.CommandContext(ctx, bin, dbPath)
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err == nil {
			return nil
		} else {
			if pyErr := writeAgyMetadataPython(ctx, dbPath, hexBlob); pyErr == nil {
				return nil
			}
			return fmt.Errorf("sqlite3 update trajectory_metadata_blob: %w (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	return writeAgyMetadataPython(ctx, dbPath, hexBlob)
}

func writeAgyMetadataPython(ctx context.Context, dbPath, hexBlob string) error {
	py, err := exec.LookPath("python3")
	if err != nil {
		return err
	}
	const code = `import sqlite3, sys
data = bytes.fromhex(sys.argv[2])
c = sqlite3.connect(sys.argv[1], timeout=5.0)
try:
    c.execute("UPDATE trajectory_metadata_blob SET data = ? WHERE id = 'main'", (data,))
    c.commit()
finally:
    c.close()
`
	cmd := exec.CommandContext(ctx, py, "-c", code, dbPath, hexBlob)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("python3 update trajectory_metadata_blob: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// rewriteAgyTrajectoryMetadata rewrites workspace URIs inside Antigravity's
// protobuf-encoded trajectory_metadata_blob: field 1 (repeated WorkspaceInfo
// submessages, string fields 1 and 2) and field 7 (primary workspace URI). All
// other fields are preserved byte-for-byte.
func rewriteAgyTrajectoryMetadata(data []byte, uriRewrites map[string]string) ([]byte, bool, error) {
	return rewriteProtoFields(data, func(fieldNum uint64, val []byte) ([]byte, bool, error) {
		switch fieldNum {
		case 1:
			return rewriteProtoFields(val, func(subNum uint64, subVal []byte) ([]byte, bool, error) {
				if subNum == 1 || subNum == 2 {
					if repl, ok := rewriteURIString(string(subVal), uriRewrites); ok {
						return []byte(repl), true, nil
					}
				}
				return subVal, false, nil
			})
		case 7:
			if repl, ok := rewriteURIString(string(val), uriRewrites); ok {
				return []byte(repl), true, nil
			}
		}
		return val, false, nil
	})
}

func rewriteURIString(s string, uriRewrites map[string]string) (string, bool) {
	if dst, ok := uriRewrites[s]; ok {
		return dst, true
	}
	// Match longest prefix first so a specific repo path beats a parent path.
	keys := make([]string, 0, len(uriRewrites))
	for k := range uriRewrites {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, oldURI := range keys {
		if strings.HasPrefix(s, oldURI+"/") {
			return uriRewrites[oldURI] + s[len(oldURI):], true
		}
	}
	return s, false
}

// rewriteProtoFields walks wire-format protobuf fields and invokes onBytes for
// every length-delimited (wire type 2) field, re-encoding its varint length
// when modified and copying all other fields verbatim.
func rewriteProtoFields(data []byte, onBytes func(fieldNum uint64, val []byte) ([]byte, bool, error)) ([]byte, bool, error) {
	var out []byte
	changed := false
	pos := 0
	for pos < len(data) {
		start := pos
		tag, n := binary.Uvarint(data[pos:])
		if n <= 0 {
			return nil, false, errors.New("bad protobuf tag varint")
		}
		pos += n
		fieldNum := tag >> 3
		wireType := tag & 7
		switch wireType {
		case 0: // varint
			_, vn := binary.Uvarint(data[pos:])
			if vn <= 0 {
				return nil, false, errors.New("bad protobuf value varint")
			}
			pos += vn
			out = append(out, data[start:pos]...)
		case 1: // 64-bit
			if pos+8 > len(data) {
				return nil, false, errors.New("truncated 64-bit protobuf field")
			}
			pos += 8
			out = append(out, data[start:pos]...)
		case 2: // length-delimited
			ln, lnN := binary.Uvarint(data[pos:])
			if lnN <= 0 || ln > uint64(len(data)-pos-lnN) {
				return nil, false, errors.New("truncated length-delimited protobuf field")
			}
			valStart := pos + lnN
			valEnd := valStart + int(ln)
			pos = valEnd
			newVal, mod, err := onBytes(fieldNum, data[valStart:valEnd])
			if err != nil {
				return nil, false, err
			}
			if mod {
				changed = true
				out = binary.AppendUvarint(out, tag)
				out = binary.AppendUvarint(out, uint64(len(newVal)))
				out = append(out, newVal...)
			} else {
				out = append(out, data[start:pos]...)
			}
		case 5: // 32-bit
			if pos+4 > len(data) {
				return nil, false, errors.New("truncated 32-bit protobuf field")
			}
			pos += 4
			out = append(out, data[start:pos]...)
		default:
			return nil, false, fmt.Errorf("unsupported protobuf wire type %d", wireType)
		}
	}
	if !changed {
		return data, false, nil
	}
	return out, true, nil
}

func fileURIToPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	// url.Parse already decoded the path. A literal "%20" in a folder
	// name must stay "%20" rather than becoming a space.
	return u.Path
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
