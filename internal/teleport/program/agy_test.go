package program

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const testAgyUUID = "4f605d0c-b451-4a46-9a3d-15b97d264d2d"
const testAgyUUID2 = "442408e4-1ef1-4ff5-8a12-3d7dc9c948a5"

func requireSQLiteTool(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err == nil {
		return
	}
	if _, err := exec.LookPath("python3"); err == nil {
		return
	}
	t.Skip("neither sqlite3 nor python3 installed")
}

func runSQL(t *testing.T, dbPath, sql string) {
	t.Helper()
	if bin, err := exec.LookPath("sqlite3"); err == nil {
		cmd := exec.Command(bin, dbPath)
		cmd.Stdin = strings.NewReader(sql)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sqlite3 %s: %v\n%s", dbPath, err, out)
		}
		return
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("neither sqlite3 nor python3 installed")
	}
	cmd := exec.Command(py, "-c", "import sqlite3,sys; c=sqlite3.connect(sys.argv[1]); c.executescript(sys.argv[2]); c.commit(); c.close()", dbPath, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("python3 sqlite3 %s: %v\n%s", dbPath, err, out)
	}
}

func makeAgyDB(t *testing.T, dbPath string, wal bool, payloads ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	if wal {
		sb.WriteString("PRAGMA journal_mode=WAL;\n")
	}
	sb.WriteString("CREATE TABLE IF NOT EXISTS steps (idx INTEGER PRIMARY KEY, step_type INTEGER NOT NULL DEFAULT 0, step_payload BLOB);\n")
	for i, p := range payloads {
		fmt.Fprintf(&sb, "INSERT OR REPLACE INTO steps (idx, step_type, step_payload) VALUES (%d, 15, %s);\n", i, sqliteSingleQuote(p))
	}
	runSQL(t, dbPath, sb.String())
}

func TestAgySessionIDFromArgs(t *testing.T) {
	cases := map[string]string{
		"agy --resume " + testAgyUUID:               testAgyUUID,
		"agy -r " + testAgyUUID:                     testAgyUUID,
		"agy --conversation=" + testAgyUUID:         testAgyUUID,
		"antigravity --resume=" + testAgyUUID:       testAgyUUID,
		"antigravity":                               "",
		"agy --resume not-a-uuid":                   "",
		"agy --conversation " + testAgyUUID + " -p": testAgyUUID,
	}
	for args, want := range cases {
		if got := agySessionIDFromArgs(args); got != want {
			t.Errorf("agySessionIDFromArgs(%q) = %q, want %q", args, got, want)
		}
	}
}

func TestFindAgySession(t *testing.T) {
	requireSQLiteTool(t)
	ctx := context.Background()
	home := t.TempDir()
	appDir := filepath.Join(home, ".gemini", "antigravity-cli")
	work := filepath.Join(home, "proj")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(appDir, "conversations", testAgyUUID+".db")
	makeAgyDB(t, dbPath, false, "hello", "world")
	annPath := filepath.Join(appDir, "annotations", testAgyUUID+".pbtxt")
	if err := os.MkdirAll(filepath.Dir(annPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(annPath, []byte(`title:"Test Conv"`), 0o600); err != nil {
		t.Fatal(err)
	}

	summaryDB := filepath.Join(appDir, "conversation_summaries.db")
	runSQL(t, summaryDB, fmt.Sprintf(`
CREATE TABLE conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  workspace_uris TEXT NOT NULL,
  status TEXT NOT NULL,
  not_fully_idle INTEGER NOT NULL
);
INSERT INTO conversation_summaries VALUES (%s, %s, 'CASCADE_RUN_STATUS_IDLE', 0);
INSERT INTO conversation_summaries VALUES (%s, %s, 'CASCADE_RUN_STATUS_RUNNING', 1);
`, sqliteSingleQuote(testAgyUUID), sqliteSingleQuote(`["file://`+work+`"]`),
		sqliteSingleQuote(testAgyUUID2), sqliteSingleQuote(`["file://`+work+`"]`)))

	t.Run("via presence lock idle", func(t *testing.T) {
		lock := filepath.Join(appDir, "presence", testAgyUUID+".lock")
		openFn := func(context.Context, int) ([]string, error) { return []string{lock}, nil }
		s, err := FindAgySession(ctx, 100, "antigravity", "/fallback", home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != testAgyUUID || s.DB != dbPath || s.Annotation != annPath || s.Busy || s.Cwd != work {
			t.Fatalf("got %+v", s)
		}
	})

	t.Run("via resume flag busy", func(t *testing.T) {
		openFn := func(context.Context, int) ([]string, error) { return nil, nil }
		s, err := FindAgySession(ctx, 100, "agy --resume "+testAgyUUID2, "/fallback", home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s.ID != testAgyUUID2 || !s.Busy || s.DB != "" {
			t.Fatalf("got %+v, want busy without DB", s)
		}
	})

	t.Run("multiple presence locks refused", func(t *testing.T) {
		openFn := func(context.Context, int) ([]string, error) {
			return []string{
				filepath.Join(appDir, "presence", testAgyUUID+".lock"),
				filepath.Join(appDir, "presence", testAgyUUID2+".lock"),
			}, nil
		}
		if _, err := FindAgySession(ctx, 100, "antigravity", work, home, openFn); err == nil || !strings.Contains(err.Error(), "several presence locks") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("skips nonexistent workspace URI from another OS", func(t *testing.T) {
		runSQL(t, summaryDB, fmt.Sprintf(
			"UPDATE conversation_summaries SET workspace_uris = %s WHERE conversation_id = %s;",
			sqliteSingleQuote(`["file:///Users/other/does-not-exist","file://`+work+`"]`),
			sqliteSingleQuote(testAgyUUID)))
		lock := filepath.Join(appDir, "presence", testAgyUUID+".lock")
		openFn := func(context.Context, int) ([]string, error) { return []string{lock}, nil }
		s, err := FindAgySession(ctx, 100, "antigravity", "/fallback", home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s.Cwd != work {
			t.Fatalf("Cwd = %q, want %q", s.Cwd, work)
		}
		// When none exist, fall back to paneCwd.
		runSQL(t, summaryDB, fmt.Sprintf(
			"UPDATE conversation_summaries SET workspace_uris = %s WHERE conversation_id = %s;",
			sqliteSingleQuote(`["file:///Users/other/does-not-exist"]`),
			sqliteSingleQuote(testAgyUUID)))
		s2, err := FindAgySession(ctx, 100, "antigravity", "/fallback", home, openFn)
		if err != nil {
			t.Fatal(err)
		}
		if s2.Cwd != "/fallback" {
			t.Fatalf("Cwd = %q, want /fallback", s2.Cwd)
		}
	})
}

func appendProtoBytes(dst []byte, fieldNum uint64, val []byte) []byte {
	dst = binary.AppendUvarint(dst, (fieldNum<<3)|2)
	dst = binary.AppendUvarint(dst, uint64(len(val)))
	return append(dst, val...)
}

func appendProtoVarint(dst []byte, fieldNum, val uint64) []byte {
	dst = binary.AppendUvarint(dst, fieldNum<<3)
	return binary.AppendUvarint(dst, val)
}

func makeSampleTrajectoryMetadata(wsURI, gitRootURI string) []byte {
	var ws []byte
	ws = appendProtoBytes(ws, 1, []byte(wsURI))
	ws = appendProtoBytes(ws, 2, []byte(gitRootURI))
	ws = appendProtoBytes(ws, 4, []byte("main"))

	var root []byte
	root = appendProtoBytes(root, 1, ws)
	root = appendProtoBytes(root, 6, []byte(testAgyUUID))
	root = appendProtoBytes(root, 7, []byte(wsURI))
	root = appendProtoBytes(root, 15, []byte{0xc9, 0xd0, 0x68, 0xcd})
	root = appendProtoVarint(root, 25, 1)
	return root
}

func TestRewriteAgyTrajectoryMetadata(t *testing.T) {
	oldDir := "/Users/daniel/workspace/organizations/danhper/telepane"
	newDir := "/home/daniel/workspace/organisations/danhper/telepane"
	in := makeSampleTrajectoryMetadata("file://"+oldDir, "file://"+oldDir)
	want := makeSampleTrajectoryMetadata("file://"+newDir, "file://"+newDir)

	got, changed, err := rewriteAgyTrajectoryMetadata(in, agyURIRewrites(map[string]string{oldDir: newDir}))
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected metadata to change")
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("rewritten proto mismatch:\ngot:  %x\nwant: %x", got, want)
	}
	// Rewriting a second time is a no-op.
	got2, changed2, err := rewriteAgyTrajectoryMetadata(got, agyURIRewrites(map[string]string{oldDir: newDir}))
	if err != nil || changed2 || !bytes.Equal(got2, want) {
		t.Fatalf("second rewrite: changed=%v err=%v", changed2, err)
	}
}

func TestExportAndInstallAgyConversation(t *testing.T) {
	requireSQLiteTool(t)
	ctx := context.Background()

	srcDir := t.TempDir()
	srcDB := filepath.Join(srcDir, testAgyUUID+".db")
	makeAgyDB(t, srcDB, true, "turn1", "turn2")
	oldWS := "/Users/daniel/workspace/organizations/danhper/telepane"
	newWS := "/home/daniel/workspace/organisations/danhper/telepane"
	metaHex := strings.ToUpper(hex.EncodeToString(makeSampleTrajectoryMetadata("file://"+oldWS, "file://"+oldWS)))
	runSQL(t, srcDB, fmt.Sprintf(
		"CREATE TABLE trajectory_metadata_blob (id TEXT PRIMARY KEY, data BLOB); INSERT INTO trajectory_metadata_blob VALUES ('main', X'%s');",
		metaHex))

	// Export produces a standalone snapshot.
	snap1 := filepath.Join(t.TempDir(), "snap1.db")
	if err := ExportAgyDB(ctx, srcDB, snap1); err != nil {
		t.Fatal(err)
	}
	annSrc := filepath.Join(t.TempDir(), "ann.pbtxt")
	if err := os.WriteFile(annSrc, []byte(`title:"My Title"`), 0o600); err != nil {
		t.Fatal(err)
	}

	appDir := t.TempDir()
	pathMap := map[string]string{oldWS: newWS}
	installed, backup, err := InstallAgyConversation(ctx, appDir, testAgyUUID, snap1, annSrc, pathMap, false)
	if err != nil || backup != "" {
		t.Fatalf("first install: path=%q backup=%q err=%v", installed, backup, err)
	}
	if b, err := os.ReadFile(filepath.Join(appDir, "annotations", testAgyUUID+".pbtxt")); err != nil || string(b) != `title:"My Title"` {
		t.Fatalf("annotation = %q err=%v", b, err)
	}
	gotMetaHex, ok := readAgyTrajectoryMetadataHex(ctx, installed)
	if !ok {
		t.Fatal("failed to read trajectory_metadata_blob from installed DB")
	}
	gotMeta, err := hex.DecodeString(gotMetaHex)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(gotMeta, []byte("file://"+newWS)) || bytes.Contains(gotMeta, []byte("file://"+oldWS)) {
		t.Fatalf("workspace URI was not rewritten: %q", gotMeta)
	}

	// Identical re-install is a no-op.
	if _, backup, err := InstallAgyConversation(ctx, appDir, testAgyUUID, snap1, "", pathMap, false); err != nil || backup != "" {
		t.Fatalf("identical install: backup=%q err=%v", backup, err)
	}

	// Prefix continuation (turn3 added) replaces cleanly without force.
	makeAgyDB(t, srcDB, true, "turn1", "turn2", "turn3")
	snap2 := filepath.Join(t.TempDir(), "snap2.db")
	if err := ExportAgyDB(ctx, srcDB, snap2); err != nil {
		t.Fatal(err)
	}
	if _, backup, err := InstallAgyConversation(ctx, appDir, testAgyUUID, snap2, "", pathMap, false); err != nil || backup != "" {
		t.Fatalf("prefix install: backup=%q err=%v", backup, err)
	}

	// Diverged conversation (different step 1) refuses without force, backs up with force.
	divDB := filepath.Join(t.TempDir(), "div.db")
	makeAgyDB(t, divDB, false, "turn1", "diverged")
	if _, _, err := InstallAgyConversation(ctx, appDir, testAgyUUID, divDB, "", nil, false); !errors.Is(err, ErrDiverged) {
		t.Fatalf("diverged err = %v, want ErrDiverged", err)
	}
	_, backup, err = InstallAgyConversation(ctx, appDir, testAgyUUID, divDB, "", nil, true)
	if err != nil || backup == "" {
		t.Fatalf("forced install: backup=%q err=%v", backup, err)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
}

func TestParseLsofNames(t *testing.T) {
	raw := "p123\nf30\nn/Users/me/.gemini/antigravity-cli/presence/" + testAgyUUID + ".lock\nf31\nn127.0.0.1:8080\nf32\nn/Users/me/.gemini/antigravity-cli/presence/" + testAgyUUID + ".lock\n"
	got := parseLsofNames(raw)
	if len(got) != 1 || !strings.HasSuffix(got[0], testAgyUUID+".lock") {
		t.Fatalf("got %v", got)
	}
}

func TestSameAgyConversation(t *testing.T) {
	requireSQLiteTool(t)
	ctx := t.Context()
	live := filepath.Join(t.TempDir(), "live.db")
	backup := filepath.Join(t.TempDir(), "snapshot")
	makeAgyDB(t, live, true, "first", "second")
	if err := ExportAgyDB(ctx, live, backup); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"extra":      "INSERT INTO steps VALUES(2, 15, 'third');",
		"deleted":    "DELETE FROM steps WHERE idx=1;",
		"edited":     "UPDATE steps SET step_payload='change' WHERE idx=1;",
		"type":       "UPDATE steps SET step_type=42 WHERE idx=0;",
		"unreadable": "DROP TABLE steps;",
	} {
		t.Run(name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "copy.db")
			makeAgyDB(t, db, true, "first", "second")
			runSQL(t, db, "PRAGMA user_version=2; PRAGMA wal_checkpoint(TRUNCATE);")
			if !SameAgyConversation(ctx, db, backup) {
				t.Fatal("changed SQLite bookkeeping marked as a new turn")
			}
			runSQL(t, db, sql)
			if SameAgyConversation(ctx, db, backup) || SameAgyConversation(ctx, backup, db) {
				t.Fatal("changed or unreadable steps matched")
			}
		})
	}
	if SameAgyConversation(ctx, live, "") || SameAgyConversation(ctx, "", backup) {
		t.Fatal("missing DB matched")
	}
}

func TestInstallAgyAlreadyOpen(t *testing.T) {
	requireSQLiteTool(t)
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "presence", testAgyUUID+".lock")
	write(t, lockPath, "")
	lock, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "conversations", testAgyUUID+".db")
	in := filepath.Join(dir, "incoming")
	makeAgyDB(t, db, true, "first")
	makeAgyDB(t, in, false, "first", "second")
	install := func() error {
		_, _, err := InstallAgyConversation(t.Context(), dir, testAgyUUID, in, "", nil, true)
		return err
	}
	if err := install(); err == nil || !strings.Contains(err.Error(), "already open") {
		t.Fatalf("unexpected error: %v", err)
	}
	if SameAgyConversation(t.Context(), db, in) {
		t.Fatal("replaced an active conversation")
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := install(); err != nil {
		t.Fatalf("stale lock file should not block a retry: %v", err)
	}
}

func TestAgyURIAndMalformedMetadata(t *testing.T) {
	for _, p := range []string{"/path with spaces", "/a%20b", "/café/#1"} {
		if got := fileURIToPath(pathToFileURI(p)); got != p {
			t.Errorf("URI round trip %q: got %q", p, got)
		}
	}
	truncated := binary.AppendUvarint([]byte{0x0a}, ^uint64(0))
	if _, _, err := rewriteAgyTrajectoryMetadata(truncated, nil); err == nil {
		t.Fatal("accepted an overflowing protobuf field length")
	}
}
