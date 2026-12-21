// Package gitsync moves the uncommitted state of a git work tree from one
// machine to another. The source records its work tree as a commit under a
// private ref and bundles it; the target fetches the bundle and makes its own
// work tree look the same. Everything shells out to the git binary.
package gitsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrNotRepo is returned when a directory is not inside a git work tree.
var ErrNotRepo = errors.New("not inside a git work tree")

const (
	refPrefix = "refs/telepane/teleport/"
	maxTips   = 4096
)

var (
	idRe     = regexp.MustCompile(`^[a-f0-9]{8,64}$`)
	commitRe = regexp.MustCompile(`^[a-f0-9]{40,64}$`)
)

// Repo describes a git work tree.
type Repo struct {
	Root   string // absolute path of the work tree top level
	Branch string // short branch name; "" when HEAD is detached
	Head   string // full commit id of HEAD
}

// Apply carries what the target needs to reproduce the source's work tree.
type Apply struct {
	ID       string // same id as Snapshot
	Bundle   string // path of the bundle file, "" when Bundle returned false
	Branch   string // source branch, "" for detached
	Head     string // source HEAD commit
	Snapshot string // snapshot commit
	// MatchOnly requires the work tree to match already. Leave both the
	// files and the user's staging area alone, even if the tree is clean.
	MatchOnly bool
	// RequireSubdir must be a directory in the snapshot if nonempty.
	RequireSubdir string
}

// gitError keeps git's stderr so callers see why a command failed.
type gitError struct {
	args   []string
	code   int
	stderr string
	err    error
}

func (e *gitError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		return fmt.Sprintf("git %s: %v", strings.Join(e.args, " "), e.err)
	}
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.args, " "), e.err, msg)
}

func (e *gitError) Unwrap() error { return e.err }

// environ drops the variables that would redirect git to a different
// repository than the one named with -C, and makes git non-interactive.
func environ(extra []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "GIT_DIR="),
			strings.HasPrefix(kv, "GIT_WORK_TREE="),
			strings.HasPrefix(kv, "GIT_INDEX_FILE="),
			strings.HasPrefix(kv, "GIT_PREFIX="):
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	return append(env, extra...)
}

// run executes git in dir and returns stdout and the exit code (-1 when git
// could not run at all).
func run(ctx context.Context, dir string, extraEnv []string, stdin string, args ...string) (string, int, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = environ(extraEnv)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), 0, nil
	}
	code := -1
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return stdout.String(), code, &gitError{args: args, code: code, stderr: stderr.String(), err: err}
}

// out runs git and returns trimmed stdout.
func out(ctx context.Context, dir string, args ...string) (string, error) {
	s, _, err := run(ctx, dir, nil, "", args...)
	return strings.TrimSpace(s), err
}

func validID(id string) error {
	if !idRe.MatchString(id) {
		return fmt.Errorf("invalid snapshot id %q", id)
	}
	return nil
}

func validCommit(c string) error {
	if !commitRe.MatchString(c) {
		return fmt.Errorf("invalid commit id %q", c)
	}
	return nil
}

// validBranch rejects names git would treat as options or revision
// expressions (such as @{-1}) rather than as a plain branch name.
func validBranch(ctx context.Context, root, b string) error {
	if b == "" {
		return nil
	}
	if strings.HasPrefix(b, "-") {
		return fmt.Errorf("invalid branch name %q", b)
	}
	got, err := out(ctx, root, "check-ref-format", "--branch", b)
	if err != nil || got != b {
		return fmt.Errorf("invalid branch name %q", b)
	}
	return nil
}

// Inspect describes the work tree containing dir. It returns ErrNotRepo when
// dir is not in a work tree, and a descriptive error when the repository is in
// a state that cannot be teleported.
func Inspect(ctx context.Context, dir string) (*Repo, error) {
	s, _, err := run(ctx, dir, nil, "", "rev-parse", "--is-bare-repository", "--is-inside-work-tree")
	if err != nil {
		var ge *gitError
		if errors.As(err, &ge) && strings.Contains(ge.stderr, "not a git repository") {
			return nil, fmt.Errorf("%s: %w", dir, ErrNotRepo)
		}
		return nil, err
	}
	lines := strings.Fields(s)
	if len(lines) != 2 {
		return nil, fmt.Errorf("unexpected git rev-parse output %q", s)
	}
	if lines[0] == "true" {
		return nil, fmt.Errorf("%s is a bare repository", dir)
	}
	if lines[1] != "true" {
		return nil, fmt.Errorf("%s: %w", dir, ErrNotRepo)
	}
	root, err := out(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	head, err := out(ctx, dir, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil || !commitRe.MatchString(head) {
		return nil, fmt.Errorf("%s has no commits yet (HEAD is unborn)", root)
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "BISECT_LOG"} {
		p, err := out(ctx, dir, "rev-parse", "--git-path", name)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Lstat(p); err == nil {
			return nil, fmt.Errorf("%s has an operation in progress (%s exists)", root, name)
		}
	}
	// symbolic-ref exits 1 when HEAD is detached.
	branch, code, err := run(ctx, dir, nil, "", "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil && code != 1 {
		return nil, err
	}
	return &Repo{Root: root, Branch: strings.TrimSpace(branch), Head: head}, nil
}

// Tips returns the distinct commit ids of HEAD, refs/heads/* and
// refs/remotes/*, at most 4096.
func Tips(ctx context.Context, root string) ([]string, error) {
	seen := map[string]bool{}
	var tips []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if commitRe.MatchString(id) && !seen[id] && len(tips) < maxTips {
			seen[id] = true
			tips = append(tips, id)
		}
	}
	// An unborn HEAD is not an error here: the other refs still count.
	if head, code, err := run(ctx, root, nil, "", "rev-parse", "--verify", "-q", "HEAD^{commit}"); err == nil {
		add(head)
	} else if code != 1 {
		return nil, err
	}
	refs, err := out(ctx, root, "for-each-ref", "--format=%(objectname)", "refs/heads", "refs/remotes")
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(refs, "\n") {
		add(l)
	}
	return tips, nil
}

// Dirty reports whether the work tree has uncommitted changes, untracked files
// included and ignored files excluded.
func Dirty(ctx context.Context, root string) (bool, error) {
	s, err := out(ctx, root, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return false, err
	}
	return s != "", nil
}

// worktreeTree returns the tree object of the work tree: the index plus every
// change and untracked file (ignored files excluded). It works in a private
// copy of the index so the user's staging area is left alone.
func worktreeTree(ctx context.Context, root string) (string, error) {
	indexPath, err := out(ctx, root, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(root, indexPath)
	}
	tmpDir, err := os.MkdirTemp("", "telepane-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	tmpIndex := filepath.Join(tmpDir, "index")
	env := []string{"GIT_INDEX_FILE=" + tmpIndex}

	switch data, err := os.ReadFile(indexPath); {
	case err == nil:
		st, err := os.Stat(indexPath)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(tmpIndex, data, 0o600); err != nil {
			return "", err
		}
		// git trusts an index entry whose file is older than the index
		// itself, and reads again a file that is not: that is how it sees
		// an edit of the same size made in the second the index was
		// written. A copy is newer than every file, so it gets the
		// original's time, or such an edit would be left out.
		if err := os.Chtimes(tmpIndex, st.ModTime(), st.ModTime()); err != nil {
			return "", err
		}
	case errors.Is(err, os.ErrNotExist):
		if _, _, err := run(ctx, root, env, "", "read-tree", "HEAD"); err != nil {
			return "", err
		}
	default:
		return "", err
	}
	if _, _, err := run(ctx, root, env, "", "add", "-A"); err != nil {
		return "", err
	}
	if err := dropIgnoredNotInHead(ctx, root, env); err != nil {
		return "", err
	}
	treeOut, _, err := run(ctx, root, env, "", "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(treeOut), nil
}

// dropIgnoredNotInHead removes from the private index the entries that are
// ignored and not in HEAD, such as a file staged with "git add -f". Ignored
// files do not travel, and the target would otherwise end up with it untracked
// and ignored, which verification cannot see. Ignored files that HEAD tracks
// stay: their changes must travel.
func dropIgnoredNotInHead(ctx context.Context, root string, env []string) error {
	s, _, err := run(ctx, root, env, "", "ls-files", "-c", "-i", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	if s == "" {
		return nil
	}
	h, _, err := run(ctx, root, nil, "", "ls-tree", "-r", "-z", "--name-only", "HEAD")
	if err != nil {
		return err
	}
	inHead := map[string]bool{}
	for _, p := range strings.Split(h, "\x00") {
		inHead[p] = true
	}
	var drop strings.Builder
	for _, p := range strings.Split(s, "\x00") {
		if p != "" && !inHead[p] {
			drop.WriteString(p + "\x00")
		}
	}
	if drop.Len() == 0 {
		return nil
	}
	_, _, err = run(ctx, root, env, drop.String(), "update-index", "--force-remove", "-z", "--stdin")
	return err
}

// Snapshot records the work tree as a commit whose parent is head and points
// refs/telepane/teleport/<id> at it, without touching the user's index, work
// tree, HEAD or branches. head is the commit the caller saw as HEAD; Snapshot
// fails if HEAD is no longer that commit. When the tree equals head's tree the
// commit is head.
func Snapshot(ctx context.Context, root, id, head string) (string, error) {
	if err := validID(id); err != nil {
		return "", err
	}
	if err := validCommit(head); err != nil {
		return "", err
	}
	cur, err := out(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if cur != head {
		return "", fmt.Errorf("the repository at %s moved to another commit (%s) while it was being read; expected %s", root, cur, head)
	}
	tree, err := worktreeTree(ctx, root)
	if err != nil {
		return "", err
	}
	headTree, err := out(ctx, root, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return "", err
	}
	commit := head
	if tree != headTree {
		ident := []string{
			"GIT_AUTHOR_NAME=telepane", "GIT_AUTHOR_EMAIL=telepane@localhost",
			"GIT_COMMITTER_NAME=telepane", "GIT_COMMITTER_EMAIL=telepane@localhost",
		}
		c, _, err := run(ctx, root, ident, "", "commit-tree", tree, "-p", head, "-m", "telepane teleport snapshot")
		if err != nil {
			return "", err
		}
		commit = strings.TrimSpace(c)
	}
	if _, err := out(ctx, root, "update-ref", refPrefix+id, commit); err != nil {
		return "", err
	}
	return commit, nil
}

// knownCommits keeps the ids that exist in the repository and are commits.
func knownCommits(ctx context.Context, root string, have []string) ([]string, error) {
	var uniq []string
	seen := map[string]bool{}
	for _, h := range have {
		if err := validCommit(h); err != nil {
			return nil, err
		}
		if !seen[h] {
			seen[h] = true
			uniq = append(uniq, h)
		}
	}
	if len(uniq) == 0 {
		return nil, nil
	}
	s, _, err := run(ctx, root, nil, strings.Join(uniq, "\n")+"\n", "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	var known []string
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && f[1] == "commit" {
			known = append(known, f[0])
		}
	}
	return known, nil
}

// Bundle writes to path a git bundle holding refs/telepane/teleport/<id>,
// leaving out everything reachable from the commits in have. It returns false
// and writes nothing when the snapshot is already reachable from have.
func Bundle(ctx context.Context, root, id string, have []string, path string) (bool, error) {
	if err := validID(id); err != nil {
		return false, err
	}
	known, err := knownCommits(ctx, root, have)
	if err != nil {
		return false, err
	}
	var neg strings.Builder
	for _, k := range known {
		neg.WriteString("^" + k + "\n")
	}
	ref := refPrefix + id
	if _, err := out(ctx, root, "rev-parse", "--verify", "-q", ref+"^{commit}"); err != nil {
		return false, fmt.Errorf("no snapshot for id %s: %w", id, err)
	}
	// Ids go on stdin: there can be thousands, more than argv holds.
	count, _, err := run(ctx, root, nil, ref+"\n"+neg.String(), "rev-list", "--count", "--stdin")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(count) == "0" {
		return false, nil
	}
	// git runs with -C root, so a relative path would land in the repository.
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	if _, _, err := run(ctx, root, nil, ref+"\n"+neg.String(), "bundle", "create", abs, "--stdin"); err != nil {
		_ = os.Remove(abs)
		return false, err
	}
	return true, nil
}

// DropRef deletes refs/telepane/teleport/<id> if it exists.
func DropRef(ctx context.Context, root, id string) error {
	if err := validID(id); err != nil {
		return err
	}
	ref := refPrefix + id
	if _, code, err := run(ctx, root, nil, "", "rev-parse", "--verify", "-q", ref); err != nil {
		if code == 1 {
			return nil
		}
		return err
	}
	_, err := out(ctx, root, "update-ref", "-d", ref)
	return err
}

// commitOf resolves a validated commit id and checks it names a commit.
func commitOf(ctx context.Context, root, id string) error {
	got, err := out(ctx, root, "rev-parse", "--verify", "-q", id+"^{commit}")
	if err != nil || got != id {
		return fmt.Errorf("commit %s is not available on this machine", id)
	}
	return nil
}

// PartialError reports that ApplyTo failed after it had begun to change the
// work tree. The snapshot is kept at Ref so that nothing is lost.
type PartialError struct {
	Ref string // full name of the ref that still holds the snapshot
	Err error
}

func (e *PartialError) Error() string {
	return fmt.Sprintf("teleport stopped half-way through changing the work tree (the pane's state is kept at %s): %v", e.Ref, e.Err)
}

func (e *PartialError) Unwrap() error { return e.Err }

// noHooks keeps a post-checkout hook from changing the tree between steps.
var noHooks = []string{"-c", "core.hooksPath=/dev/null"}

func gitNoHooks(ctx context.Context, root string, args ...string) error {
	_, err := out(ctx, root, append(append([]string{}, noHooks...), args...)...)
	return err
}

// ApplyTo makes the work tree at root look like the source's: HEAD at a.Head,
// content equal to the snapshot, index equal to HEAD. With MatchOnly it
// only checks that HEAD, branch and work tree already match.
//
// It runs in two phases. The pre-check phase fetches the bundle and verifies
// everything it can (clean tree, no sparse checkout, history shared with the
// source, no branch commits or detached HEAD commit that would be lost, no
// untracked or ignored file in the way); a failure there leaves nothing
// changed except fetched objects, deletes the temporary ref and returns a plain
// error. The change phase then checks out a.Head, applies the snapshot and
// verifies that the resulting work tree equals the snapshot's tree. A failure
// in that phase returns a *PartialError and keeps refs/telepane/teleport/<id>
// pointing at the snapshot, so the pane's state is not lost. On success the ref
// is deleted.
func ApplyTo(ctx context.Context, root string, a Apply) (err error) {
	if err := validID(a.ID); err != nil {
		return err
	}
	if err := validCommit(a.Head); err != nil {
		return err
	}
	if err := validCommit(a.Snapshot); err != nil {
		return err
	}
	if err := validBranch(ctx, root, a.Branch); err != nil {
		return err
	}

	repo, err := Inspect(ctx, root)
	if err != nil {
		return err
	}
	want, err1 := filepath.EvalSymlinks(root)
	got, err2 := filepath.EvalSymlinks(repo.Root)
	if err1 != nil || err2 != nil || want != got {
		return fmt.Errorf("%s is not the top level of a git work tree (found %s)", root, repo.Root)
	}
	dirty, err := Dirty(ctx, root)
	if err != nil {
		return err
	}
	if dirty && !a.MatchOnly {
		return fmt.Errorf("the work tree at %s has uncommitted changes", root)
	}
	if err := checkNotSparse(ctx, root); err != nil {
		return err
	}

	ref := refPrefix + a.ID
	defer func() {
		// A partial apply keeps the ref: it is the only copy of the snapshot.
		var pe *PartialError
		if errors.As(err, &pe) {
			return
		}
		// The caller's context may be what failed; cleanup must still run.
		if derr := DropRef(context.WithoutCancel(ctx), root, a.ID); derr != nil && err == nil {
			err = derr
		}
	}()

	if a.Bundle != "" {
		bundle, err := filepath.Abs(a.Bundle)
		if err != nil {
			return err
		}
		if _, _, err := run(ctx, root, nil, "", "fetch", "--quiet", "--no-tags", bundle, "+"+ref+":"+ref); err != nil {
			return err
		}
	}

	if err := commitOf(ctx, root, a.Head); err != nil {
		return err
	}
	if err := commitOf(ctx, root, a.Snapshot); err != nil {
		return err
	}
	if a.Snapshot != a.Head {
		p, err := out(ctx, root, "rev-list", "--parents", "-n", "1", a.Snapshot)
		if err != nil {
			return err
		}
		if f := strings.Fields(p); len(f) != 2 || f[1] != a.Head {
			return fmt.Errorf("snapshot %s is not a direct child of %s", a.Snapshot, a.Head)
		}
	}
	if _, code, err := run(ctx, root, nil, "", "merge-base", "HEAD", a.Head); err != nil {
		if code != 1 {
			return err
		}
		return fmt.Errorf("the repository at %s has no history in common with the pane's", root)
	}

	if sub := a.RequireSubdir; sub != "" {
		if !filepath.IsLocal(sub) || filepath.Clean(sub) != sub {
			return fmt.Errorf("invalid work tree subdirectory %q", sub)
		}
		kind, err := out(ctx, root, "cat-file", "-t", a.Snapshot+":"+sub)
		if err != nil || kind != "tree" {
			return fmt.Errorf("the snapshot does not contain directory %q: create it on the target first", sub)
		}
	}
	if a.MatchOnly {
		// On a round trip the original checkout can still contain exactly
		// what we sent. Compare the snapshot using a private index and
		// return before checkout, read-tree or reset can disturb staging.
		if repo.Branch != a.Branch || repo.Head != a.Head {
			return fmt.Errorf("the work tree at %s is on a different branch or commit", root)
		}
		got, want, err := compareTrees(ctx, root, a.Snapshot)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("the work tree at %s has different uncommitted changes: commit or stash them first", root)
		}
		return nil
	}

	if repo.Branch == "" && repo.Head != a.Head {
		// Checking out another commit would leave this one unreferenced.
		held, err := out(ctx, root, "for-each-ref", "--contains", "HEAD", "--count=1", "--format=%(refname)", "refs/heads", "refs/remotes", "refs/tags")
		if err != nil {
			return err
		}
		if held == "" {
			return fmt.Errorf("the work tree at %s is at commit %s, which no branch or tag holds; create a branch there first", root, repo.Head)
		}
	}

	branchExists := false
	if a.Branch != "" {
		tip, code, err := run(ctx, root, nil, "", "rev-parse", "--verify", "-q", "refs/heads/"+a.Branch+"^{commit}")
		switch {
		case err == nil:
			branchExists = true
			tip = strings.TrimSpace(tip)
			if tip != a.Head {
				_, code, err := run(ctx, root, nil, "", "merge-base", "--is-ancestor", tip, a.Head)
				if err != nil {
					if code != 1 {
						return err
					}
					return fmt.Errorf("branch %q on this machine has commits the source does not have", a.Branch)
				}
			}
		case code != 1:
			return err
		}
	}

	if err := checkCollisions(ctx, root, repo.Head, a); err != nil {
		return err
	}

	// The ref must exist from here on whether or not a bundle brought it.
	if _, err := out(ctx, root, "update-ref", ref, a.Snapshot); err != nil {
		return err
	}

	// Change phase: from here on, failures are partial.
	if err := applyChanges(ctx, root, repo, a, branchExists); err != nil {
		return &PartialError{Ref: ref, Err: err}
	}
	return nil
}

func applyChanges(ctx context.Context, root string, repo *Repo, a Apply, branchExists bool) error {
	switch {
	case a.Branch != "" && repo.Branch == a.Branch && repo.Head == a.Head:
	case a.Branch != "" && branchExists:
		if err := gitNoHooks(ctx, root, "checkout", "-q", "--no-overwrite-ignore", "-B", a.Branch, a.Head); err != nil {
			return err
		}
	case a.Branch != "":
		if err := gitNoHooks(ctx, root, "checkout", "-q", "--no-overwrite-ignore", "--no-track", "-b", a.Branch, a.Head); err != nil {
			return err
		}
	case repo.Branch == "" && repo.Head == a.Head:
	default:
		if err := gitNoHooks(ctx, root, "checkout", "-q", "--no-overwrite-ignore", "--detach", a.Head); err != nil {
			return err
		}
	}

	if a.Snapshot != a.Head {
		if err := gitNoHooks(ctx, root, "read-tree", "-m", "-u", a.Head, a.Snapshot); err != nil {
			return err
		}
		// Leave the source's changes unstaged, as they were on the source.
		if err := gitNoHooks(ctx, root, "reset", "-q"); err != nil {
			return err
		}
	}
	return verify(ctx, root, a.Snapshot)
}

func compareTrees(ctx context.Context, root, snapshot string) (got, want string, err error) {
	got, err = worktreeTree(ctx, root)
	if err != nil {
		return "", "", fmt.Errorf("verifying the work tree: %w", err)
	}
	want, err = out(ctx, root, "rev-parse", "--verify", snapshot+"^{tree}")
	return got, want, err
}

// verify checks that the work tree now holds exactly the snapshot's tree.
func verify(ctx context.Context, root, snapshot string) error {
	got, want, err := compareTrees(ctx, root, snapshot)
	if err != nil {
		return err
	}
	if got == want {
		return nil
	}
	names, err := out(ctx, root, "diff-tree", "-r", "--name-only", "-z", got, want)
	if err != nil {
		return err
	}
	var paths []string
	for _, n := range strings.Split(names, "\x00") {
		if n != "" {
			paths = append(paths, fmt.Sprintf("%q", n))
		}
	}
	list := strings.Join(paths, ", ")
	if len(paths) > 10 {
		list = strings.Join(paths[:10], ", ") + fmt.Sprintf(" and %d more", len(paths)-10)
	}
	return fmt.Errorf("the work tree does not match what the pane had (differing paths: %s); possible causes are clean/smudge filters or LFS, line-ending settings, a case-insensitive file system, or submodules", list)
}

// checkNotSparse refuses sparse checkouts: read-tree would silently skip the
// paths outside the sparse set.
func checkNotSparse(ctx context.Context, root string) error {
	v, code, err := run(ctx, root, nil, "", "config", "--bool", "core.sparseCheckout")
	if err != nil && code != 1 {
		return err
	}
	if strings.TrimSpace(v) == "true" {
		return fmt.Errorf("the work tree at %s uses sparse checkout, which teleport does not support", root)
	}
	s, err := out(ctx, root, "ls-files", "-t")
	if err != nil {
		return err
	}
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "S ") {
			return fmt.Errorf("the work tree at %s has skip-worktree entries (sparse checkout), which teleport does not support", root)
		}
	}
	return nil
}

// checkCollisions refuses when a file the apply would create already exists
// on disk and is not tracked in cur, the commit the target has checked out, or
// when a leading directory of one is such a file or symlink. The tree is
// clean, so such a path is untracked-and-ignored and git would overwrite it
// without complaint. Anything tracked in cur is left to git, which removes or
// replaces it as part of the checkout.
func checkCollisions(ctx context.Context, root, cur string, a Apply) error {
	pairs := [][2]string{{a.Head, a.Snapshot}}
	if cur != a.Head {
		pairs = append(pairs, [2]string{cur, a.Head})
	}
	var tr *tracker
	for _, p := range pairs {
		if p[0] == p[1] {
			continue
		}
		s, _, err := run(ctx, root, nil, "", "diff-tree", "-r", "--no-renames", "--name-only", "--diff-filter=A", "-z", p[0], p[1])
		if err != nil {
			return err
		}
		for _, name := range strings.Split(s, "\x00") {
			if name == "" {
				continue
			}
			if tr == nil {
				// Read once: there can be thousands of added paths.
				if tr, err = newTracker(ctx, root, cur); err != nil {
					return err
				}
			}
			if err := tr.checkPath(ctx, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// tracker answers what is tracked in the commit the target has checked out.
type tracker struct {
	root    string
	paths   map[string]string   // path -> object type ("blob", "tree", "commit")
	listing map[string][]string // directory (relative) -> entry names on disk
}

func newTracker(ctx context.Context, root, cur string) (*tracker, error) {
	s, _, err := run(ctx, root, nil, "", "ls-tree", "-r", "-t", "-z", cur)
	if err != nil {
		return nil, err
	}
	t := &tracker{root: root, paths: map[string]string{}, listing: map[string][]string{}}
	for _, ent := range strings.Split(s, "\x00") {
		meta, path, ok := strings.Cut(ent, "\t")
		if !ok {
			continue
		}
		if f := strings.Fields(meta); len(f) >= 2 {
			t.paths[path] = f[1]
		}
	}
	return t, nil
}

// matchName returns the entry of names that is want: the exact name if there is
// one, otherwise the entry differing only by case, which is how a
// case-insensitive file system answers for a name spelled differently. It
// returns want when nothing matches.
func matchName(names []string, want string) string {
	folded := ""
	for _, n := range names {
		if n == want {
			return n
		}
		if folded == "" && strings.EqualFold(n, want) {
			folded = n
		}
	}
	if folded != "" {
		return folded
	}
	return want
}

// actualName returns the spelling of rel's last component as stored on disk.
func (t *tracker) actualName(dir, want string) (string, error) {
	names, ok := t.listing[dir]
	if !ok {
		ents, err := os.ReadDir(filepath.Join(t.root, dir))
		if err != nil {
			return "", err
		}
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.listing[dir] = names
	}
	return matchName(names, want), nil
}

// checkPath walks name from the root down. Components that exist and are
// tracked in cur are not collisions: git handles them. A leading component
// that is a file or symlink not tracked in cur, a final component that is such
// a file, or a final directory holding anything not tracked in cur (untracked
// or ignored, at any depth) would be overwritten silently.
func (t *tracker) checkPath(ctx context.Context, name string) error {
	parts := strings.Split(name, "/")
	actual := "" // on-disk spelling of the components walked so far
	for i, part := range parts {
		last := i == len(parts)-1
		fi, err := os.Lstat(filepath.Join(t.root, actual, part))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		onDisk, err := t.actualName(actual, part)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(filepath.Join(actual, onDisk))
		typ := t.paths[rel]
		switch {
		case !fi.IsDir():
			if typ == "blob" {
				return nil // tracked file or link, git replaces it
			}
		case !last:
			actual = rel
			continue
		case typ == "tree":
			// Only files tracked in cur are removed by the checkout.
			other, err := out(ctx, t.root, "ls-files", "-o", "--directory", "-z", "--", rel)
			if err != nil {
				return err
			}
			if other == "" {
				return nil
			}
		}
		return fmt.Errorf("untracked or ignored file %q on this machine would be overwritten", rel)
	}
	return nil
}
