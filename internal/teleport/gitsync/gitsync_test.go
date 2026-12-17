package gitsync

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testID = "0123456789abcdef"

func setup(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
}

func g(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "init.defaultBranch=main", "-c", "protocol.file.allow=always"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, stderr.String())
	}
	return strings.TrimRight(string(b), "\n")
}

func write(t *testing.T, dir, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	g(t, dir, "add", "-A")
	g(t, dir, "commit", "-q", "-m", msg)
}

// newPair returns a source repo and a clone of it.
func newPair(t *testing.T) (src, tgt string) {
	t.Helper()
	setup(t)
	base := t.TempDir()
	src = filepath.Join(base, "src")
	tgt = filepath.Join(base, "tgt")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	g(t, src, "init", "-q", "-b", "main")
	write(t, src, "a.txt", "a\n", 0o644)
	write(t, src, "b.txt", "b\n", 0o644)
	write(t, src, "c.txt", "c\n", 0o644)
	write(t, src, "dir/d.txt", "d\n", 0o644)
	write(t, src, "run.sh", "#!/bin/sh\n", 0o755)
	write(t, src, ".gitignore", "ignored.txt\n", 0o644)
	commitAll(t, src, "init")
	g(t, base, "clone", "-q", src, tgt)
	return src, tgt
}

func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == ".git" {
			return filepath.SkipDir
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			m[rel] = "L:" + l
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			info, _ := d.Info()
			m[rel] = "F:" + info.Mode().String() + ":" + string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func sameTrees(t *testing.T, a, b string) {
	t.Helper()
	ta, tb := tree(t, a), tree(t, b)
	if !reflect.DeepEqual(ta, tb) {
		for k, v := range ta {
			if tb[k] != v {
				t.Errorf("%s differs: src %q tgt %q", k, v, tb[k])
			}
		}
		for k := range tb {
			if _, ok := ta[k]; !ok {
				t.Errorf("%s only on target", k)
			}
		}
	}
}

// prepare runs the source side and returns the Apply for the target.
func prepare(t *testing.T, src, tgt string, have []string) Apply {
	t.Helper()
	ctx := context.Background()
	repo, err := Inspect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := Snapshot(ctx, src, testID, repo.Head)
	if err != nil {
		t.Fatal(err)
	}
	a := Apply{ID: testID, Branch: repo.Branch, Head: repo.Head, Snapshot: snap}
	path := filepath.Join(t.TempDir(), "x.bundle")
	ok, err := Bundle(ctx, src, testID, have, path)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		a.Bundle = path
	}
	return a
}

func roundTrip(t *testing.T, src, tgt string) (Apply, error) {
	t.Helper()
	tips, err := Tips(context.Background(), tgt)
	if err != nil {
		t.Fatal(err)
	}
	a := prepare(t, src, tgt, tips)
	return a, ApplyTo(context.Background(), tgt, a)
}

func refExists(t *testing.T, dir string) bool {
	t.Helper()
	return g(t, dir, "for-each-ref", "refs/telepane") != ""
}

func TestRoundTripMixedChanges(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "modified\n", 0o644)
	write(t, src, "b.txt", "staged\n", 0o644)
	g(t, src, "add", "b.txt")
	if err := os.Remove(filepath.Join(src, "c.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, src, "new/deep/n.txt", "new\n", 0o644)
	write(t, src, "tool.sh", "#!/bin/sh\n", 0o755)
	if err := os.Symlink("a.txt", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	write(t, src, "ignored.txt", "secret\n", 0o644)
	bin := make([]byte, 4096)
	_, _ = rand.Read(bin)
	write(t, src, "blob.bin", string(bin), 0o644)

	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tgt, "ignored.txt")); err == nil {
		t.Error("ignored file arrived")
	}
	ts := tree(t, src)
	delete(ts, "ignored.txt")
	tt := tree(t, tgt)
	if !reflect.DeepEqual(ts, tt) {
		t.Errorf("trees differ:\nsrc %v\ntgt %v", ts, tt)
	}
	if g(t, tgt, "rev-parse", "HEAD") != g(t, src, "rev-parse", "HEAD") {
		t.Error("HEAD differs")
	}
	if g(t, tgt, "diff", "--cached", "--name-status") != "" {
		t.Error("target index not equal to HEAD")
	}
	st := "\n" + g(t, tgt, "status", "--porcelain")
	for _, want := range []string{"\n M a.txt", "\n M b.txt", "\n D c.txt", "\n?? new/", "\n?? link", "\n?? blob.bin", "\n?? tool.sh"} {
		if !strings.Contains(st, want) {
			t.Errorf("status missing %q:\n%s", want, st)
		}
	}
	if refExists(t, tgt) {
		t.Error("temp ref left behind")
	}
}

func TestSnapshotLeavesSourceUntouched(t *testing.T) {
	src, _ := newPair(t)
	write(t, src, "a.txt", "staged\n", 0o644)
	g(t, src, "add", "a.txt")
	write(t, src, "a.txt", "staged then worktree\n", 0o644)
	write(t, src, "u.txt", "u\n", 0o644)
	state := func() [4]string {
		return [4]string{
			g(t, src, "status", "--porcelain=v1"), g(t, src, "rev-parse", "HEAD"),
			g(t, src, "diff", "--cached", "--name-status"), g(t, src, "for-each-ref", "refs/heads"),
		}
	}
	before := state()
	snap, err := Snapshot(context.Background(), src, testID, before[1])
	if err != nil {
		t.Fatal(err)
	}
	if after := state(); before != after {
		t.Errorf("source changed:\n%v\n%v", before, after)
	}
	if snap == before[1] {
		t.Error("expected a new commit")
	}
	if g(t, src, "rev-parse", snap+"^") != before[1] {
		t.Error("snapshot parent is not HEAD")
	}
	if g(t, src, "show", snap+":u.txt") != "u" {
		t.Error("untracked file missing from snapshot")
	}
}

func TestCleanTree(t *testing.T) {
	src, tgt := newPair(t)
	ctx := context.Background()
	head := g(t, src, "rev-parse", "HEAD")
	snap, err := Snapshot(ctx, src, testID, head)
	if err != nil || snap != head {
		t.Fatalf("snap=%s err=%v", snap, err)
	}
	if g(t, src, "rev-parse", refPrefix+testID) != head {
		t.Error("ref not set")
	}
	tips, _ := Tips(ctx, tgt)
	ok, err := Bundle(ctx, src, testID, tips, filepath.Join(t.TempDir(), "b"))
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	a := Apply{ID: testID, Branch: "main", Head: head, Snapshot: snap}
	if err := ApplyTo(ctx, tgt, a); err != nil {
		t.Fatal(err)
	}
	if err := DropRef(ctx, src, testID); err != nil {
		t.Fatal(err)
	}
	if err := DropRef(ctx, src, testID); err != nil {
		t.Fatal("second drop:", err)
	}
	if refExists(t, src) {
		t.Error("ref not dropped")
	}
}

func TestFastForwardTarget(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "v2\n", 0o644)
	commitAll(t, src, "second")
	write(t, src, "a.txt", "v3\n", 0o644)
	write(t, src, "x.txt", "x\n", 0o644)
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	sameTrees(t, src, tgt)
	if g(t, tgt, "rev-parse", "main") != g(t, src, "rev-parse", "main") {
		t.Error("branch not fast-forwarded")
	}
	if g(t, tgt, "symbolic-ref", "--short", "HEAD") != "main" {
		t.Error("not on main")
	}
}

func TestNewBranchCreated(t *testing.T) {
	src, tgt := newPair(t)
	g(t, src, "checkout", "-q", "-b", "feature/x")
	write(t, src, "f.txt", "f\n", 0o644)
	commitAll(t, src, "feat")
	write(t, src, "g.txt", "g\n", 0o644)
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	sameTrees(t, src, tgt)
	if g(t, tgt, "symbolic-ref", "--short", "HEAD") != "feature/x" {
		t.Error("branch not created")
	}
	if g(t, tgt, "rev-parse", "HEAD") != g(t, src, "rev-parse", "HEAD") {
		t.Error("HEAD differs")
	}
}

func TestDetachedHead(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "v2\n", 0o644)
	commitAll(t, src, "second")
	g(t, src, "checkout", "-q", "--detach")
	write(t, src, "a.txt", "dirty\n", 0o644)
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	sameTrees(t, src, tgt)
	if out, err := exec.Command("git", "-C", tgt, "symbolic-ref", "-q", "HEAD").Output(); err == nil {
		t.Errorf("target not detached: %s", out)
	}
	if g(t, tgt, "rev-parse", "HEAD") != g(t, src, "rev-parse", "HEAD") {
		t.Error("HEAD differs")
	}
}

func TestDivergedTargetRefused(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "src\n", 0o644)
	commitAll(t, src, "src commit")
	write(t, src, "s.txt", "dirty\n", 0o644)
	write(t, tgt, "t.txt", "t\n", 0o644)
	commitAll(t, tgt, "tgt commit")
	head, tip, status := g(t, tgt, "rev-parse", "HEAD"), g(t, tgt, "rev-parse", "main"), g(t, tgt, "status", "--porcelain")
	before := tree(t, tgt)

	_, err := roundTrip(t, src, tgt)
	if err == nil || !strings.Contains(err.Error(), "commits the source does not have") {
		t.Fatalf("err=%v", err)
	}
	if g(t, tgt, "rev-parse", "HEAD") != head || g(t, tgt, "rev-parse", "main") != tip ||
		g(t, tgt, "status", "--porcelain") != status || !reflect.DeepEqual(before, tree(t, tgt)) {
		t.Error("target changed")
	}
	if refExists(t, tgt) {
		t.Error("temp ref left behind")
	}
}

func TestDirtyTargetRefused(t *testing.T) {
	for name, dirty := range map[string]func(t *testing.T, tgt string){
		"modified":  func(t *testing.T, tgt string) { write(t, tgt, "a.txt", "mine\n", 0o644) },
		"untracked": func(t *testing.T, tgt string) { write(t, tgt, "mine.txt", "mine\n", 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			src, tgt := newPair(t)
			write(t, src, "b.txt", "src\n", 0o644)
			dirty(t, tgt)
			before := tree(t, tgt)
			_, err := roundTrip(t, src, tgt)
			if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
				t.Fatalf("err=%v", err)
			}
			if !reflect.DeepEqual(before, tree(t, tgt)) || refExists(t, tgt) {
				t.Error("target changed")
			}
		})
	}
}

func TestHaveNegotiation(t *testing.T) {
	src, tgt := newPair(t)
	ctx := context.Background()
	big := make([]byte, 200*1024)
	_, _ = rand.Read(big)
	write(t, src, "big.bin", string(big), 0o644)
	commitAll(t, src, "big")
	g(t, tgt, "pull", "-q", "--ff-only")
	write(t, src, "a.txt", "small change\n", 0o644)
	commitAll(t, src, "small")
	write(t, src, "u.txt", "u\n", 0o644)

	tips, _ := Tips(ctx, tgt)
	if len(tips) == 0 {
		t.Fatal("no tips")
	}
	if _, err := Snapshot(ctx, src, testID, g(t, src, "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	small := filepath.Join(t.TempDir(), "small")
	full := filepath.Join(t.TempDir(), "full")
	junk := strings.Repeat("a", 40)
	if ok, err := Bundle(ctx, src, testID, append(tips, junk), small); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := Bundle(ctx, src, testID, nil, full); !ok || err != nil {
		t.Fatal(ok, err)
	}
	si, _ := os.Stat(small)
	fi, _ := os.Stat(full)
	if si.Size()*5 > fi.Size() {
		t.Errorf("small bundle %d not much smaller than full %d", si.Size(), fi.Size())
	}
	_ = DropRef(ctx, src, testID)

	for _, have := range [][]string{tips, nil} {
		c := filepath.Join(t.TempDir(), "c")
		g(t, filepath.Dir(c), "clone", "-q", tgt, c)
		a := prepare(t, src, c, have)
		if err := ApplyTo(ctx, c, a); err != nil {
			t.Fatal(err)
		}
		sameTrees(t, src, c)
		_ = DropRef(ctx, src, testID)
	}
}

func TestIgnoredFileCollision(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "x.txt", "from source\n", 0o644)
	write(t, tgt, ".git/info/exclude", "x.txt\n", 0o644)
	write(t, tgt, "x.txt", "precious\n", 0o644)
	if d, err := Dirty(context.Background(), tgt); err != nil || d {
		t.Fatalf("setup: dirty=%v err=%v", d, err)
	}
	if _, err := roundTrip(t, src, tgt); err == nil {
		t.Fatal("expected error")
	}
	b, _ := os.ReadFile(filepath.Join(tgt, "x.txt"))
	if string(b) != "precious\n" {
		t.Errorf("content overwritten: %q", b)
	}
	if refExists(t, tgt) {
		t.Error("temp ref left behind")
	}
}

func TestValidation(t *testing.T) {
	src, _ := newPair(t)
	ctx := context.Background()
	head := g(t, src, "rev-parse", "HEAD")
	for _, id := range []string{"", "short", "UPPERCASE12345", "../../evil12", "abcdef12;x"} {
		if _, err := Snapshot(ctx, src, id, head); err == nil {
			t.Errorf("Snapshot accepted %q", id)
		}
		if _, err := Bundle(ctx, src, id, nil, "x"); err == nil {
			t.Errorf("Bundle accepted %q", id)
		}
		if DropRef(ctx, src, id) == nil {
			t.Errorf("DropRef accepted %q", id)
		}
	}
	for _, c := range []string{"--upload-pack=x", "HEAD", "main", head[:39]} {
		if _, err := Bundle(ctx, src, testID, []string{c}, filepath.Join(t.TempDir(), "b")); err == nil {
			t.Errorf("Bundle accepted have %q", c)
		}
		if ApplyTo(ctx, src, Apply{ID: testID, Head: c, Snapshot: head}) == nil {
			t.Errorf("ApplyTo accepted head %q", c)
		}
		if ApplyTo(ctx, src, Apply{ID: testID, Head: head, Snapshot: c}) == nil {
			t.Errorf("ApplyTo accepted snapshot %q", c)
		}
	}
	for _, b := range []string{"-x", "--detach", "a b", "@{-1}", "a..b"} {
		if ApplyTo(ctx, src, Apply{ID: testID, Branch: b, Head: head, Snapshot: head}) == nil {
			t.Errorf("ApplyTo accepted branch %q", b)
		}
	}
	if ApplyTo(ctx, src, Apply{ID: "bad", Head: head, Snapshot: head}) == nil {
		t.Error("ApplyTo accepted bad id")
	}
}

func TestInspect(t *testing.T) {
	setup(t)
	ctx := context.Background()
	base := t.TempDir()

	if _, err := Inspect(ctx, base); !errors.Is(err, ErrNotRepo) {
		t.Errorf("not a repo: %v", err)
	}

	unborn := filepath.Join(base, "unborn")
	_ = os.Mkdir(unborn, 0o755)
	g(t, unborn, "init", "-q", "-b", "main")
	if _, err := Inspect(ctx, unborn); err == nil || errors.Is(err, ErrNotRepo) {
		t.Errorf("unborn: %v", err)
	}

	bare := filepath.Join(base, "bare.git")
	g(t, base, "init", "-q", "--bare", bare)
	if _, err := Inspect(ctx, bare); err == nil {
		t.Error("bare accepted")
	}

	src, _ := newPair(t)
	repo, err := Inspect(ctx, filepath.Join(src, "dir"))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(src)
	if repo.Root != want || repo.Branch != "main" || repo.Head != g(t, src, "rev-parse", "HEAD") {
		t.Errorf("repo = %+v", repo)
	}

	wt := filepath.Join(base, "wt")
	g(t, src, "worktree", "add", "-q", "-b", "other", wt)
	r2, err := Inspect(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	wtReal, _ := filepath.EvalSymlinks(wt)
	if r2.Root != wtReal || r2.Branch != "other" {
		t.Errorf("worktree repo = %+v", r2)
	}

	g(t, src, "checkout", "-q", "--detach")
	if r3, err := Inspect(ctx, src); err != nil || r3.Branch != "" {
		t.Errorf("detached: %+v %v", r3, err)
	}
	g(t, src, "checkout", "-q", "main")

	// Merge in progress.
	g(t, src, "checkout", "-q", "-b", "m1")
	write(t, src, "a.txt", "m1\n", 0o644)
	commitAll(t, src, "m1")
	g(t, src, "checkout", "-q", "main")
	write(t, src, "a.txt", "main\n", 0o644)
	commitAll(t, src, "main")
	cmd := exec.Command("git", "-C", src, "merge", "m1")
	_ = cmd.Run() // conflicts are expected
	if _, err := Inspect(ctx, src); err == nil || !strings.Contains(err.Error(), "MERGE_HEAD") {
		t.Errorf("merge in progress: %v", err)
	}
}

// state captures everything a refused apply must leave alone.
type state struct {
	tree               map[string]string
	head, refs, status string
}

func capture(t *testing.T, dir string) state {
	t.Helper()
	return state{tree(t, dir), g(t, dir, "rev-parse", "HEAD"), g(t, dir, "for-each-ref", "refs/heads"), g(t, dir, "status", "--porcelain")}
}

func wantRefused(t *testing.T, tgt string, before state, err error, msg string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), msg) {
		t.Fatalf("err=%v, want %q", err, msg)
	}
	var pe *PartialError
	if errors.As(err, &pe) {
		t.Fatalf("refusal reported as partial: %v", err)
	}
	if !reflect.DeepEqual(before, capture(t, tgt)) {
		t.Error("target changed")
	}
	if refExists(t, tgt) {
		t.Error("temp ref left behind")
	}
}

func TestLeadingComponentCollision(t *testing.T) {
	for _, kind := range []string{"file", "symlink"} {
		for _, mode := range []string{"snapshot", "behind"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				src, tgt := newPair(t)
				name := "cache"
				if kind == "symlink" {
					name = "vendor"
				}
				write(t, src, name+"/x", "x\n", 0o644)
				if mode == "behind" {
					commitAll(t, src, "add "+name)
					write(t, src, "u.txt", "u\n", 0o644)
				}
				write(t, tgt, ".git/info/exclude", name+"\n", 0o644)
				other := t.TempDir()
				if kind == "file" {
					write(t, tgt, name, "precious\n", 0o644)
				} else if err := os.Symlink(other, filepath.Join(tgt, name)); err != nil {
					t.Fatal(err)
				}
				if d, err := Dirty(context.Background(), tgt); err != nil || d {
					t.Fatalf("setup: dirty=%v err=%v", d, err)
				}
				before := capture(t, tgt)
				_, err := roundTrip(t, src, tgt)
				wantRefused(t, tgt, before, err, "would be overwritten")
				if kind == "symlink" {
					if l, err := os.Readlink(filepath.Join(tgt, name)); err != nil || l != other {
						t.Errorf("symlink changed: %q %v", l, err)
					}
					if ents, _ := os.ReadDir(other); len(ents) != 0 {
						t.Error("wrote through the symlink")
					}
				}
			})
		}
	}
}

// A tracked file that the source replaced by a directory is not a collision.
func TestTrackedFileReplacedByDirectory(t *testing.T) {
	for _, mode := range []string{"snapshot", "behind"} {
		t.Run(mode, func(t *testing.T) {
			src, tgt := newPair(t)
			if err := os.Remove(filepath.Join(src, "a.txt")); err != nil {
				t.Fatal(err)
			}
			write(t, src, "a.txt/x", "x\n", 0o644)
			if mode == "behind" {
				commitAll(t, src, "swap")
				write(t, src, "u.txt", "u\n", 0o644)
			}
			if _, err := roundTrip(t, src, tgt); err != nil {
				t.Fatal(err)
			}
			sameTrees(t, src, tgt)
		})
	}
}

func TestSparseCheckoutRefused(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, tgt string){
		"config": func(t *testing.T, tgt string) { g(t, tgt, "config", "core.sparseCheckout", "true") },
		"skip-worktree": func(t *testing.T, tgt string) {
			g(t, tgt, "update-index", "--skip-worktree", "a.txt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			src, tgt := newPair(t)
			write(t, src, "b.txt", "src\n", 0o644)
			setup(t, tgt)
			before := capture(t, tgt)
			_, err := roundTrip(t, src, tgt)
			wantRefused(t, tgt, before, err, "sparse")
		})
	}
}

func TestDetachedAtUnreferencedCommitRefused(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "v2\n", 0o644)
	commitAll(t, src, "second")
	g(t, tgt, "checkout", "-q", "--detach")
	write(t, tgt, "t.txt", "t\n", 0o644)
	commitAll(t, tgt, "lonely")
	before := capture(t, tgt)
	_, err := roundTrip(t, src, tgt)
	wantRefused(t, tgt, before, err, "no branch or tag holds")
	if !strings.Contains(err.Error(), "branch") {
		t.Error("error does not suggest a branch")
	}
}

func TestDetachedOnBranchStillWorks(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "v2\n", 0o644)
	commitAll(t, src, "second")
	write(t, src, "u.txt", "u\n", 0o644)
	g(t, tgt, "checkout", "-q", "--detach")
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	sameTrees(t, src, tgt)
	if g(t, tgt, "symbolic-ref", "--short", "HEAD") != "main" {
		t.Error("not on main")
	}
}

func TestUnrelatedRepositoryRefused(t *testing.T) {
	src, _ := newPair(t)
	setup(t)
	other := filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	g(t, other, "init", "-q", "-b", "main")
	write(t, other, "o.txt", "o\n", 0o644)
	commitAll(t, other, "other")
	write(t, src, "b.txt", "src\n", 0o644)
	a := prepare(t, src, other, nil)
	if a.Bundle == "" {
		t.Fatal("expected a full bundle")
	}
	before := capture(t, other)
	err := ApplyTo(context.Background(), other, a)
	wantRefused(t, other, before, err, "no history in common")
}

func TestHooksDoNotRun(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "v2\n", 0o644)
	commitAll(t, src, "second")
	write(t, src, "u.txt", "u\n", 0o644)
	write(t, tgt, ".git/hooks/post-checkout", "#!/bin/sh\necho hook > hook-ran.txt\n", 0o755)
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tgt, "hook-ran.txt")); err == nil {
		t.Error("post-checkout hook ran")
	}
	sameTrees(t, src, tgt)
}

func TestFailingFilterIsPartial(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, ".gitattributes", "*.bin filter=boom\n", 0o644)
	write(t, src, "f.bin", "one\n", 0o644)
	commitAll(t, src, "bin")
	g(t, tgt, "pull", "-q", "--ff-only")
	g(t, tgt, "config", "filter.boom.clean", "cat")
	g(t, tgt, "config", "filter.boom.smudge", "false")
	g(t, tgt, "config", "filter.boom.required", "true")
	write(t, src, "f.bin", "two\n", 0o644)

	a, err := roundTrip(t, src, tgt)
	var pe *PartialError
	if !errors.As(err, &pe) {
		t.Fatalf("err=%v, want PartialError", err)
	}
	if pe.Ref != refPrefix+testID {
		t.Errorf("Ref=%q", pe.Ref)
	}
	if got := g(t, tgt, "rev-parse", pe.Ref); got != a.Snapshot {
		t.Errorf("ref at %s, want snapshot %s", got, a.Snapshot)
	}
}

func TestAlteringFilterIsPartial(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, ".gitattributes", "*.dat filter=x\n", 0o644)
	commitAll(t, src, "attrs")
	g(t, tgt, "pull", "-q", "--ff-only")
	g(t, tgt, "config", "filter.x.smudge", "sed s/a/b/")
	g(t, tgt, "config", "filter.x.clean", "cat")
	write(t, src, "f.dat", "aaa\n", 0o644)

	a, err := roundTrip(t, src, tgt)
	var pe *PartialError
	if !errors.As(err, &pe) {
		t.Fatalf("err=%v, want PartialError", err)
	}
	if !strings.Contains(err.Error(), `"f.dat"`) || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("error does not name the path: %v", err)
	}
	if got := g(t, tgt, "rev-parse", pe.Ref); got != a.Snapshot {
		t.Errorf("ref at %s, want snapshot %s", got, a.Snapshot)
	}
}

func TestSnapshotHeadMoved(t *testing.T) {
	src, _ := newPair(t)
	old := g(t, src, "rev-parse", "HEAD")
	write(t, src, "a.txt", "v2\n", 0o644)
	commitAll(t, src, "second")
	_, err := Snapshot(context.Background(), src, testID, old)
	if err == nil || !strings.Contains(err.Error(), "moved to another commit") {
		t.Fatalf("err=%v", err)
	}
	if refExists(t, src) {
		t.Error("ref written")
	}
}

// ignoreOnTarget makes git on the target ignore the patterns.
func ignoreOnTarget(t *testing.T, tgt string, patterns ...string) {
	t.Helper()
	write(t, tgt, ".git/info/exclude", strings.Join(patterns, "\n")+"\n", 0o644)
}

func TestTrackedFileDeletedAndReaddedIsNotCollision(t *testing.T) {
	for _, shape := range []string{"file", "child"} {
		t.Run(shape, func(t *testing.T) {
			src, tgt := newPair(t)
			write(t, src, "notes.txt", "n\n", 0o644)
			commitAll(t, src, "add notes")
			g(t, tgt, "pull", "-q")
			g(t, src, "rm", "-q", "notes.txt")
			g(t, src, "commit", "-q", "-m", "rm notes")
			if shape == "file" {
				write(t, src, "notes.txt", "again\n", 0o644)
			} else {
				write(t, src, "notes.txt/x", "x\n", 0o644)
			}
			if _, err := roundTrip(t, src, tgt); err != nil {
				t.Fatal(err)
			}
			sameTrees(t, src, tgt)
		})
	}
}

func TestTrackedDirectoryReplacedByFileOrSymlink(t *testing.T) {
	for _, kind := range []string{"file", "symlink"} {
		for _, mode := range []string{"snapshot", "behind"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				src, tgt := newPair(t)
				if err := os.RemoveAll(filepath.Join(src, "dir")); err != nil {
					t.Fatal(err)
				}
				if kind == "file" {
					write(t, src, "dir", "now a file\n", 0o644)
				} else if err := os.Symlink("a.txt", filepath.Join(src, "dir")); err != nil {
					t.Fatal(err)
				}
				if mode == "behind" {
					commitAll(t, src, "swap")
					write(t, src, "u.txt", "u\n", 0o644)
				}
				if _, err := roundTrip(t, src, tgt); err != nil {
					t.Fatal(err)
				}
				sameTrees(t, src, tgt)
			})
		}
	}
}

func TestTrackedDirectoryWithIgnoredFileReplacedIsRefused(t *testing.T) {
	src, tgt := newPair(t)
	if err := os.RemoveAll(filepath.Join(src, "dir")); err != nil {
		t.Fatal(err)
	}
	write(t, src, "dir", "now a file\n", 0o644)
	write(t, tgt, "dir/ignored.txt", "precious\n", 0o644)
	if d, err := Dirty(context.Background(), tgt); err != nil || d {
		t.Fatalf("setup: dirty=%v err=%v", d, err)
	}
	before := capture(t, tgt)
	_, err := roundTrip(t, src, tgt)
	wantRefused(t, tgt, before, err, "would be overwritten")
	b, _ := os.ReadFile(filepath.Join(tgt, "dir", "ignored.txt"))
	if string(b) != "precious\n" {
		t.Errorf("ignored file changed: %q", b)
	}
}

func TestUntrackedFileCollisionStillRefused(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "new.txt", "from source\n", 0o644)
	ignoreOnTarget(t, tgt, "new.txt")
	write(t, tgt, "new.txt", "precious\n", 0o644)
	before := capture(t, tgt)
	_, err := roundTrip(t, src, tgt)
	wantRefused(t, tgt, before, err, "would be overwritten")
}

func TestIgnoredFileAndSymlinkWhereDirectoryNeeded(t *testing.T) {
	for _, kind := range []string{"file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			src, tgt := newPair(t)
			write(t, src, "cfg/x", "x\n", 0o644)
			ignoreOnTarget(t, tgt, "cfg")
			if kind == "file" {
				write(t, tgt, "cfg", "precious\n", 0o644)
			} else if err := os.Symlink("a.txt", filepath.Join(tgt, "cfg")); err != nil {
				t.Fatal(err)
			}
			before := capture(t, tgt)
			_, err := roundTrip(t, src, tgt)
			wantRefused(t, tgt, before, err, "would be overwritten")
		})
	}
}

func TestMatchName(t *testing.T) {
	names := []string{"Foo.txt", "bar", "Bar"}
	for want, exp := range map[string]string{
		"Foo.txt": "Foo.txt", "foo.txt": "Foo.txt", "bar": "bar", "BAR": "bar", "baz": "baz",
	} {
		if got := matchName(names, want); got != exp {
			t.Errorf("matchName(%q) = %q, want %q", want, got, exp)
		}
	}
}

func TestForceStagedIgnoredFileDoesNotTravel(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, ".gitignore", "ignored.txt\nlocal.env\n", 0o644)
	commitAll(t, src, "ignore local.env")
	g(t, tgt, "pull", "-q")
	write(t, src, "local.env", "secret\n", 0o644)
	g(t, src, "add", "-f", "local.env")
	write(t, src, "a.txt", "modified\n", 0o644)
	staged := g(t, src, "diff", "--cached", "--name-only")
	if staged != "local.env" {
		t.Fatalf("setup: staged = %q", staged)
	}
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(tgt, "local.env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("local.env travelled: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(tgt, "a.txt")); string(b) != "modified\n" {
		t.Errorf("a.txt = %q", b)
	}
	if got := g(t, src, "diff", "--cached", "--name-only"); got != staged {
		t.Errorf("source index changed: %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(src, "local.env")); string(b) != "secret\n" {
		t.Errorf("source file changed: %q", b)
	}
}

func TestIgnoredButCommittedFileTravels(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "kept.env", "v1\n", 0o644)
	g(t, src, "add", "-f", "kept.env")
	write(t, src, ".gitignore", "ignored.txt\nkept.env\n", 0o644)
	commitAll(t, src, "commit ignored file")
	g(t, tgt, "pull", "-q")
	write(t, src, "kept.env", "v2\n", 0o644)
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(tgt, "kept.env")); string(b) != "v2\n" {
		t.Errorf("kept.env = %q", b)
	}
}

// An edit that keeps a file's size, made in the second the index was written,
// is only seen because git reads again every file that is not older than the
// index. The snapshot's private copy of the index must keep that property.
func TestSameSecondSameSizeEdit(t *testing.T) {
	src, tgt := newPair(t)
	write(t, src, "a.txt", "v2\n", 0o644)
	commitAll(t, src, "second")
	write(t, src, "a.txt", "v3\n", 0o644)
	// Make the race certain: the file and the index carry the same time.
	index := filepath.Join(src, ".git", "index")
	st, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	// git only reads a file again when its recorded time is not older than
	// the index, so the commit must have recorded this time as well.
	if err := os.Chtimes(filepath.Join(src, "a.txt"), st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := roundTrip(t, src, tgt); err != nil {
		t.Fatal(err)
	}
	sameTrees(t, src, tgt)
}
