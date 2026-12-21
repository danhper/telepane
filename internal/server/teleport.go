package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/danhper/telepane/internal/config"
	"github.com/danhper/telepane/internal/teleport/gitsync"
	"github.com/danhper/telepane/internal/teleport/history"
	"github.com/danhper/telepane/internal/teleport/program"
	"github.com/danhper/telepane/internal/wire"
)

const (
	// teleportDirName is where the files of teleports in progress are kept,
	// under the runtime directory, one directory per teleport.
	teleportDirName = "teleport"
	// teleportTTL is how long the files of a teleport that was never finished
	// are kept. They are removed when the next teleport starts.
	teleportTTL = time.Hour
	// maxTeleportHistory bounds the scrollback that travels with a pane.
	maxTeleportHistory = 16 << 20
	// teleportMeta is the file in which the source keeps what it needs to
	// clean up after an export.
	teleportMeta = "meta.json"
	// teleportRunCommand is the hidden telepane command that a new pane runs
	// first: it replays the scrollback and then becomes the program.
	teleportRunCommand = "teleport-run"
)

var teleportIDRE = regexp.MustCompile(`^[a-f0-9]{32}$`)

// teleportMetaFile is what the source remembers about an export, so that it
// can tell at the end whether the pane still is what was exported.
type teleportMetaFile struct {
	Pane    string `json:"pane"`
	Kind    string `json:"kind"`
	PID     int    `json:"pid"`
	Dir     string `json:"dir"`
	Session string `json:"session,omitempty"`
	// Stamp is the state of the agent's transcript (program.TranscriptStamp).
	Stamp string `json:"stamp,omitempty"`
}

// inspected is what the source knows about a pane it is asked to move.
type inspected struct {
	res     wire.TeleportInspectResult
	session *program.ClaudeSession
	codex   *program.CodexSession
	agy     *program.AgySession
	// pid is the process that owns the pane's foreground.
	pid int
}

func (i *inspected) meta(pane string) (teleportMetaFile, error) {
	m := teleportMetaFile{Pane: pane, Kind: i.res.Kind, PID: i.pid, Dir: i.res.Dir}
	var err error
	switch {
	case i.session != nil:
		m.Session = i.session.ID
		m.Stamp, err = program.TranscriptStamp(i.session.Transcript)
	case i.codex != nil:
		m.Session = i.codex.ID
		m.Stamp, err = program.TranscriptStamp(i.codex.Transcript)
	case i.agy != nil:
		m.Session = i.agy.ID
		m.Stamp, err = program.AgyStamp(i.agy.DB)
	}
	return m, err
}

func (s *Server) home() (string, error) {
	home := s.o.Home
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return "", err
		}
	}
	// Panes and git report physical paths, so a home that is reached
	// through a symlink would never be a prefix of them.
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	return home, nil
}

// teleportPath returns the directory that holds the files of teleport id.
func (s *Server) teleportPath(id string) (string, error) {
	if !teleportIDRE.MatchString(id) {
		return "", errors.New("bad teleport id")
	}
	return filepath.Join(s.o.RuntimeDir, teleportDirName, id), nil
}

func teleportBlobName(name string) error {
	switch name {
	case wire.TeleportBundle, wire.TeleportHistory, wire.TeleportTranscript, wire.TeleportAnnotation:
		return nil
	}
	if id, ok := strings.CutPrefix(name, wire.TeleportCodexBase); ok && program.ValidSessionID(id) {
		return nil
	}
	return fmt.Errorf("unknown teleport file %q", name)
}

// sweepTeleports removes what teleports that never finished left behind.
func (s *Server) sweepTeleports() {
	base := filepath.Join(s.o.RuntimeDir, teleportDirName)
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < teleportTTL || !teleportIDRE.MatchString(e.Name()) {
			continue
		}
		s.dropTeleport(e.Name())
	}
}

// dropTeleport removes the files of a teleport.
func (s *Server) dropTeleport(id string) {
	if dir, err := s.teleportPath(id); err == nil {
		_ = os.RemoveAll(dir)
	}
}

// paneFacts reads what tmux knows about a pane's process.
func (s *Server) paneFacts(ctx context.Context, pane string) (pid int, tty, cwd string, err error) {
	if !paneIDRE.MatchString(pane) {
		return 0, "", "", fmt.Errorf("%q is not a pane id", pane)
	}
	out, err := s.o.Target.Run(ctx, "display-message", "-p", "-t", pane,
		"#{pane_id}\t#{pane_dead}\t#{pane_pid}\t#{pane_tty}\t#{pane_current_path}")
	if err != nil {
		return 0, "", "", err
	}
	// display-message does not fail for a pane that is gone: it prints empty
	// values (architecture.md, fact 0).
	f := strings.SplitN(out, "\t", 5)
	if len(f) != 5 || f[0] != pane {
		return 0, "", "", fmt.Errorf("pane %s does not exist", pane)
	}
	if f[1] == "1" {
		return 0, "", "", fmt.Errorf("the program in pane %s has exited", pane)
	}
	if pid, err = strconv.Atoi(f[2]); err != nil {
		return 0, "", "", fmt.Errorf("unexpected tmux output %q", out)
	}
	return pid, f[3], f[4], nil
}

// inspect works out what a pane runs and whether it can be moved.
func (s *Server) inspect(ctx context.Context, p wire.TeleportInspectParams) (*inspected, error) {
	pid, tty, cwd, err := s.paneFacts(ctx, p.Pane)
	if err != nil {
		return nil, err
	}
	procs, err := program.List(ctx, tty)
	if err != nil {
		return nil, err
	}
	prog, err := program.Detect(procs, pid, p.IgnorePID)
	if err != nil {
		return nil, err
	}
	home, err := s.home()
	if err != nil {
		return nil, err
	}
	// They would die with the pane, and nobody asked for that.
	if len(prog.Others) > 0 && !p.Force {
		return nil, fmt.Errorf("the pane also runs %s, which would not move and would be killed with it: end or detach what is running there, or pass --force", strings.Join(prog.Others, ", "))
	}
	ins := &inspected{pid: prog.PID, res: wire.TeleportInspectResult{Dir: cwd, Home: home, RootShell: prog.RootShell}}
	var proc program.Proc
	for _, pr := range procs {
		if pr.PID == prog.PID {
			proc = pr
		}
	}
	switch prog.Kind {
	case program.KindShell:
		ins.res.Kind = wire.TeleportKindShell
	case program.KindClaude:
		ins.res.Kind = wire.TeleportKindClaude
		// Fall back to the daemon's config if the environment is unreadable.
		env, _ := program.ProcessEnv(prog.PID)
		sess, err := program.FindClaudeSession(prog.PID, proc.Args, env, os.Getenv, home)
		if err != nil {
			return nil, err
		}
		if sess.Busy && !p.Force {
			return nil, errors.New("the agent in the pane is working: wait until it is idle, or pass --force to move it anyway and lose the turn in progress")
		}
		// The directory the session was started in names its transcript,
		// and the agent may have moved since. Only use it when it exists on
		// this machine (a resumed session moved from another OS may still
		// carry the other machine's path).
		if dirExists(sess.Cwd) {
			ins.res.Dir = sess.Cwd
		} else {
			sess.Cwd = cwd
		}
		ins.session = sess
		ins.res.Claude = &wire.TeleportClaude{
			Session: sess.ID, ConfigDir: sess.ConfigDir, ConfigSet: sess.ConfigSet, Busy: sess.Busy,
		}
	case program.KindCodex:
		ins.res.Kind = wire.TeleportKindCodex
		env, _ := program.ProcessEnv(prog.PID)
		title, _ := s.o.Target.Run(ctx, "display-message", "-p", "-t", p.Pane, "#{pane_title}")
		pane := program.CodexPane{PID: prog.PID, Args: proc.Argv(), Cwd: cwd, Title: title}
		sess, err := program.FindCodexSession(ctx, pane, env, os.Getenv, home, nil)
		if err != nil {
			return nil, err
		}
		if sess.Busy && !p.Force {
			return nil, errors.New("the agent in the pane is working: wait until it is idle, or pass --force to move it anyway and lose the turn in progress")
		}
		if dirExists(sess.Cwd) {
			ins.res.Dir = sess.Cwd
		} else {
			sess.Cwd = cwd
		}
		ins.codex = sess
		ins.res.Codex = &wire.TeleportCodex{
			Session: sess.ID, ConfigDir: sess.ConfigDir, ConfigSet: sess.ConfigSet, Busy: sess.Busy, RelPath: sess.RelPath,
		}
	case program.KindAgy:
		ins.res.Kind = wire.TeleportKindAgy
		sess, err := program.FindAgySession(ctx, prog.PID, proc.Args, cwd, home, nil)
		if err != nil {
			return nil, err
		}
		if sess.Busy && !p.Force {
			return nil, errors.New("the agent in the pane is working: wait until it is idle, or pass --force to move it anyway and lose the turn in progress")
		}
		if dirExists(sess.Cwd) {
			ins.res.Dir = sess.Cwd
		} else {
			sess.Cwd = cwd
		}
		ins.agy = sess
		ins.res.Agy = &wire.TeleportAgy{
			Session: sess.ID, Busy: sess.Busy, ConfigDir: sess.AppDir, ConfigSet: sess.ConfigSet,
		}
	default:
		return nil, fmt.Errorf("cannot move a %s", prog.Kind)
	}
	if ins.res.Dir == "" {
		return nil, fmt.Errorf("cannot tell which directory pane %s works in", p.Pane)
	}

	repo, err := gitsync.Inspect(ctx, ins.res.Dir)
	switch {
	case errors.Is(err, gitsync.ErrNotRepo):
	case err != nil:
		return nil, err
	default:
		sub, err := subdir(repo.Root, ins.res.Dir)
		if err != nil {
			return nil, err
		}
		ins.res.Git = &wire.TeleportGit{Root: repo.Root, Subdir: sub, Branch: repo.Branch, Head: repo.Head}
	}
	return ins, nil
}

// subdir returns dir relative to root with forward slashes, empty for the root
// itself. Both are resolved first: git reports the physical path of a work
// tree, and a pane can have reached it through a symlink.
func subdir(root, dir string) (string, error) {
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(r, d)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is not inside %s", dir, root)
	}
	if rel == "." {
		return "", nil
	}
	return filepath.ToSlash(rel), nil
}

func (s *Server) teleportInspect(ctx context.Context, p wire.TeleportInspectParams) (*wire.TeleportInspectResult, error) {
	ins, err := s.inspect(ctx, p)
	if err != nil {
		return nil, err
	}
	return &ins.res, nil
}

// teleportExport snapshots a pane into files that the caller then reads. It
// changes nothing that the pane or its work tree can see.
func (s *Server) teleportExport(ctx context.Context, p wire.TeleportInspectParams) (res *wire.TeleportExportResult, err error) {
	if len(p.Have) > wire.MaxTeleportHave {
		return nil, fmt.Errorf("%d commits listed, over the limit of %d", len(p.Have), wire.MaxTeleportHave)
	}
	s.tpMu.Lock()
	defer s.tpMu.Unlock()
	s.sweepTeleports()

	ins, err := s.inspect(ctx, p)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(raw)
	dir, err := s.teleportPath(id)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.dropTeleport(id)
		}
	}()

	m, err := ins.meta(p.Pane)
	if err != nil {
		return nil, err
	}
	raw, _ = json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, teleportMeta), raw, 0o600); err != nil {
		return nil, err
	}
	if g := ins.res.Git; g != nil {
		if g.Snapshot, err = gitsync.Snapshot(ctx, g.Root, id, g.Head); err != nil {
			return nil, err
		}
		_, err = gitsync.Bundle(ctx, g.Root, id, p.Have, filepath.Join(dir, wire.TeleportBundle))
		// The ref only had to keep the snapshot until it was in the bundle.
		// Left behind, it would hold on to uncommitted work for good.
		if derr := gitsync.DropRef(context.WithoutCancel(ctx), g.Root, id); derr != nil {
			s.log.Info("could not remove the teleport ref", "root", g.Root, "err", derr)
		}
		if err != nil {
			return nil, err
		}
	}
	// An agent draws its conversation again when it resumes, so only a
	// shell's scrollback travels.
	if ins.res.Kind == wire.TeleportKindShell && !p.NoHistory {
		data, err := history.Capture(ctx, s.o.Target, p.Pane, maxTeleportHistory)
		if err != nil {
			return nil, err
		}
		if len(data) > 0 {
			if err := os.WriteFile(filepath.Join(dir, wire.TeleportHistory), data, 0o600); err != nil {
				return nil, err
			}
		}
	}
	res = &wire.TeleportExportResult{ID: id, Inspect: ins.res}
	// A copy, so that every chunk the caller reads is of the same instant.
	switch {
	case ins.session != nil && ins.session.Transcript != "":
		if err := copyFile(ins.session.Transcript, filepath.Join(dir, wire.TeleportTranscript)); err != nil {
			return nil, fmt.Errorf("copying the session transcript: %w", err)
		}
	case ins.codex != nil && ins.codex.Transcript != "":
		rollout := filepath.Join(dir, wire.TeleportTranscript)
		if err := copyFile(ins.codex.Transcript, rollout); err != nil {
			return nil, fmt.Errorf("copying the Codex session rollout: %w", err)
		}
		bases, err := program.CodexHistory(ins.codex.ConfigDir, ins.codex.ID, rollout)
		if err != nil {
			return nil, err
		}
		for _, b := range bases {
			if b.Size > wire.MaxTeleportBlob {
				return nil, fmt.Errorf("Codex parent %s is too large to teleport", b.ID)
			}
			name := wire.TeleportCodexBase + b.ID
			if err := copyPrefix(b.Path, filepath.Join(dir, name), b.Size); err != nil {
				return nil, fmt.Errorf("copying Codex parent %s: %w", b.ID, err)
			}
			res.Blobs = append(res.Blobs, wire.TeleportBlob{Name: name, Size: b.Size, RelPath: b.RelPath})
		}
	case ins.agy != nil:
		if ins.agy.DB != "" {
			if err := program.ExportAgyDB(ctx, ins.agy.DB, filepath.Join(dir, wire.TeleportTranscript)); err != nil {
				return nil, fmt.Errorf("snapshotting the Antigravity conversation: %w", err)
			}
		}
		if ins.agy.Annotation != "" {
			if err := copyFile(ins.agy.Annotation, filepath.Join(dir, wire.TeleportAnnotation)); err != nil {
				return nil, fmt.Errorf("copying the Antigravity annotation: %w", err)
			}
		}
	}

	for _, name := range []string{wire.TeleportBundle, wire.TeleportHistory, wire.TeleportTranscript, wire.TeleportAnnotation} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if st.Size() > wire.MaxTeleportBlob {
			return nil, fmt.Errorf("the %s is %d bytes, over the limit of %d", name, st.Size(), int64(wire.MaxTeleportBlob))
		}
		res.Blobs = append(res.Blobs, wire.TeleportBlob{Name: name, Size: st.Size()})
	}
	return res, nil
}

func copyFile(src, dst string) error {
	return copyPrefix(src, dst, -1)
}

func copyPrefix(src, dst string, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if size < 0 {
		_, err = io.Copy(out, in)
	} else {
		_, err = io.CopyN(out, in, size)
	}
	if err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (s *Server) teleportRead(p wire.TeleportReadParams) (*wire.TeleportReadResult, error) {
	dir, err := s.teleportPath(p.ID)
	if err != nil {
		return nil, err
	}
	if err := teleportBlobName(p.Name); err != nil {
		return nil, err
	}
	if p.Offset < 0 {
		return nil, errors.New("negative offset")
	}
	s.tpMu.Lock()
	defer s.tpMu.Unlock()
	f, err := os.Open(filepath.Join(dir, p.Name))
	if err != nil {
		return nil, fmt.Errorf("no such teleport file (the export expired or was finished)")
	}
	defer f.Close()
	buf := make([]byte, wire.TeleportChunk)
	n, err := f.ReadAt(buf, p.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return &wire.TeleportReadResult{Data: buf[:n], EOF: errors.Is(err, io.EOF)}, nil
}

func (s *Server) teleportWrite(ctx context.Context, p wire.TeleportWriteParams) (*wire.TeleportWriteResult, error) {
	dir, err := s.teleportPath(p.ID)
	if err != nil {
		return nil, err
	}
	if err := teleportBlobName(p.Name); err != nil {
		return nil, err
	}
	if len(p.Data) > 2*wire.TeleportChunk {
		return nil, fmt.Errorf("chunk of %d bytes is over the limit of %d", len(p.Data), 2*wire.TeleportChunk)
	}
	s.tpMu.Lock()
	defer s.tpMu.Unlock()
	path := filepath.Join(dir, p.Name)
	flags := os.O_WRONLY | os.O_APPEND
	if p.Offset == 0 {
		s.sweepTeleports()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("no upload of the %s to continue", p.Name)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() != p.Offset {
		return nil, fmt.Errorf("chunk at offset %d, expected %d", p.Offset, st.Size())
	}
	if p.Offset+int64(len(p.Data)) > wire.MaxTeleportBlob {
		return nil, fmt.Errorf("the %s is over the limit of %d bytes", p.Name, int64(wire.MaxTeleportBlob))
	}
	if _, err := f.Write(p.Data); err != nil {
		return nil, err
	}
	// The sweep goes by the directory's age, which a write to a file in it
	// does not change.
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
	if err := f.Close(); err != nil {
		return nil, err
	}
	return &wire.TeleportWriteResult{Received: p.Offset + int64(len(p.Data))}, nil
}

// landing is where a teleported pane goes on this machine.
type landing struct {
	// dir is the directory the pane starts in, with symlinks resolved: that
	// is the path the program will report as its own.
	dir string
	// root is the git work tree, empty when the source had none.
	root string
	// A dirty work tree can only receive a pane if no files need to change.
	dirty bool
	// missingSubdir must be supplied by the incoming snapshot itself.
	missingSubdir string
	// claudeDir is Claude Code's configuration directory here, and
	// claudeEnv whether the new pane must be told, because it is not the
	// default one.
	claudeDir string
	claudeEnv bool
	// codexDir is Codex's CODEX_HOME here, and codexEnv whether the new pane
	// must set CODEX_HOME.
	codexDir string
	codexEnv bool
	// agyDir is Antigravity CLI's data directory (~/.gemini/antigravity-cli).
	agyDir string
}

// mapHome translates a path on the source to this machine: a path under the
// source's home is taken to be the same path under this home.
func mapHome(path, srcHome, home string) string {
	if srcHome == "" || home == "" {
		return path
	}
	if rel, err := filepath.Rel(srcHome, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.Join(home, rel)
	}
	return path
}

// land checks that this machine can take the pane, and changes nothing.
func (s *Server) land(ctx context.Context, ins wire.TeleportInspectResult, dirFlag string) (*landing, error) {
	home, err := s.home()
	if err != nil {
		return nil, err
	}
	dir := dirFlag
	if dir == "" {
		dir = mapHome(ins.Dir, ins.Home, home)
	}
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("directory %q is not an absolute path", dir)
	}
	l := &landing{}
	check := dir
	if g := ins.Git; g != nil && g.Subdir != "" && filepath.IsLocal(g.Subdir) && filepath.Clean(g.Subdir) == g.Subdir {
		// A branch or an untracked file can introduce the directory the
		// pane is in. Only defer its existence check when the exact work
		// tree root is already present. Never create an arbitrary path.
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			if root, ok := strings.CutSuffix(filepath.Clean(dir), "/"+g.Subdir); ok {
				check, l.missingSubdir = root, g.Subdir
			}
		}
	}
	if !dirExists(check) {
		return nil, fmt.Errorf("directory %s does not exist on %s: create it, or name another with --dir", dir, s.host)
	}
	if l.dir, err = filepath.EvalSymlinks(check); err != nil {
		return nil, err
	}

	if g := ins.Git; g != nil {
		repo, err := gitsync.Inspect(ctx, l.dir)
		if errors.Is(err, gitsync.ErrNotRepo) {
			return nil, fmt.Errorf("%s on %s is not a git work tree: clone the repository there first, or name its directory with --dir", dir, s.host)
		}
		if err != nil {
			return nil, fmt.Errorf("%s on %s: %w", dir, s.host, err)
		}
		sub, err := subdir(repo.Root, l.dir)
		if err != nil {
			return nil, err
		}
		if l.missingSubdir != "" {
			sub = filepath.Join(sub, l.missingSubdir)
			l.dir = filepath.Join(l.dir, l.missingSubdir)
		}
		if sub != g.Subdir {
			return nil, fmt.Errorf("%s on %s is %q inside its work tree, but the pane is at %q inside its own", dir, s.host, sub, g.Subdir)
		}
		dirty, err := gitsync.Dirty(ctx, repo.Root)
		if err != nil {
			return nil, err
		}
		if dirty && (repo.Head != g.Head || repo.Branch != g.Branch) {
			return nil, fmt.Errorf("the work tree %s on %s has uncommitted changes: commit, stash or remove them first", repo.Root, s.host)
		}
		l.root, l.dirty = repo.Root, dirty
	}

	if c := ins.Claude; c != nil {
		if !program.ValidSessionID(c.Session) {
			return nil, errors.New("bad session id")
		}
		l.claudeDir = filepath.Join(home, ".claude")
		// A source that used the default directory says nothing about this
		// machine, where the daemon's environment may name another.
		if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" && filepath.IsAbs(d) && !c.ConfigSet {
			l.claudeDir, l.claudeEnv = filepath.Clean(d), true
		}
		if c.ConfigSet {
			if !filepath.IsAbs(c.ConfigDir) {
				return nil, fmt.Errorf("configuration directory %q is not an absolute path", c.ConfigDir)
			}
			l.claudeEnv = true
			l.claudeDir = mapHome(c.ConfigDir, ins.Home, home)
			if st, err := os.Stat(l.claudeDir); err != nil || !st.IsDir() {
				return nil, fmt.Errorf("the pane's Claude Code uses the configuration directory %s, and %s does not exist on %s", c.ConfigDir, l.claudeDir, s.host)
			}
		}
	}
	if c := ins.Codex; c != nil {
		if !program.ValidSessionID(c.Session) {
			return nil, errors.New("bad session id")
		}
		l.codexDir = filepath.Join(home, ".codex")
		if d := os.Getenv("CODEX_HOME"); d != "" && filepath.IsAbs(d) && !c.ConfigSet {
			l.codexDir, l.codexEnv = filepath.Clean(d), true
		}
		if c.ConfigSet {
			if !filepath.IsAbs(c.ConfigDir) {
				return nil, fmt.Errorf("configuration directory %q is not an absolute path", c.ConfigDir)
			}
			l.codexEnv = true
			l.codexDir = mapHome(c.ConfigDir, ins.Home, home)
			if st, err := os.Stat(l.codexDir); err != nil || !st.IsDir() {
				return nil, fmt.Errorf("the pane's Codex uses CODEX_HOME %s, and %s does not exist on %s", c.ConfigDir, l.codexDir, s.host)
			}
		}
	}
	if a := ins.Agy; a != nil {
		if !program.ValidSessionID(a.Session) {
			return nil, errors.New("bad session id")
		}
		l.agyDir = filepath.Join(home, ".gemini", "antigravity-cli")
		if a.ConfigSet {
			if !filepath.IsAbs(a.ConfigDir) {
				return nil, fmt.Errorf("configuration directory %q is not an absolute path", a.ConfigDir)
			}
			l.agyDir = mapHome(a.ConfigDir, ins.Home, home)
			if st, err := os.Stat(l.agyDir); err != nil || !st.IsDir() {
				return nil, fmt.Errorf("the pane's Antigravity uses %s, and %s does not exist on %s", a.ConfigDir, l.agyDir, s.host)
			}
		}
	}
	return l, nil
}

func (s *Server) teleportPrepare(ctx context.Context, p wire.TeleportPrepareParams) (*wire.TeleportPrepareResult, error) {
	l, err := s.land(ctx, p.Inspect, p.Dir)
	if err != nil {
		return nil, err
	}
	res := &wire.TeleportPrepareResult{Dir: l.dir}
	if c := p.Inspect.Codex; c != nil {
		if res.CodexOpen, err = program.CodexOpen(l.codexDir, c.Session); err != nil || res.CodexOpen {
			return res, err
		}
	}
	if l.root != "" {
		if res.Have, err = gitsync.Tips(ctx, l.root); err != nil {
			return nil, err
		}
		if len(res.Have) > wire.MaxTeleportHave {
			res.Have = res.Have[:wire.MaxTeleportHave]
		}
	}
	return res, nil
}

// teleportImport recreates an exported pane here from the files written under
// its id.
func (s *Server) teleportImport(ctx context.Context, p wire.TeleportImportParams) (*wire.TeleportImportResult, error) {
	ins := p.Export.Inspect
	stage, err := s.teleportPath(p.Export.ID)
	if err != nil {
		return nil, err
	}
	switch ins.Kind {
	case wire.TeleportKindShell, wire.TeleportKindClaude, wire.TeleportKindCodex, wire.TeleportKindAgy:
	default:
		return nil, fmt.Errorf("this daemon cannot recreate a %q pane: update telepane on %s", ins.Kind, s.host)
	}
	if (ins.Kind == wire.TeleportKindClaude && ins.Claude == nil) ||
		(ins.Kind == wire.TeleportKindCodex && ins.Codex == nil) ||
		(ins.Kind == wire.TeleportKindAgy && ins.Agy == nil) {
		return nil, errors.New("the export names no agent session")
	}
	s.tpMu.Lock()
	defer s.tpMu.Unlock()
	l, err := s.land(ctx, ins, p.Dir)
	if err != nil {
		return nil, err
	}
	// Every blob the export lists must have arrived whole, or a cut-off
	// bundle or transcript would be taken for the real thing.
	have := map[string]string{}
	bases := map[string]program.CodexBase{}
	for _, b := range p.Export.Blobs {
		if err := teleportBlobName(b.Name); err != nil {
			return nil, err
		}
		path := filepath.Join(stage, b.Name)
		st, err := os.Stat(path)
		if err != nil || st.Size() != b.Size {
			return nil, fmt.Errorf("the %s did not arrive whole", b.Name)
		}
		have[b.Name] = path
		if id, ok := strings.CutPrefix(b.Name, wire.TeleportCodexBase); ok {
			bases[id] = program.CodexBase{ID: id, Path: path, RelPath: b.RelPath, Size: b.Size}
		}
	}
	exe, err := s.o.Install.withDefaults().Executable()
	if err != nil {
		return nil, fmt.Errorf("cannot find this daemon's binary: %w", err)
	}

	// Whatever can still refuse must do so before the work tree changes.
	if p.Session != "" {
		target := "=" + p.Session + ":"
		if strings.HasPrefix(p.Session, "$") {
			target = p.Session + ":"
		}
		if _, err := s.o.Target.Run(ctx, "has-session", "-t", target); err != nil {
			return nil, fmt.Errorf("session %q does not exist", p.Session)
		}
	}

	var apply gitsync.Apply
	if g := ins.Git; g != nil {
		if g.Snapshot == "" {
			return nil, errors.New("the export has no snapshot of the work tree")
		}
		apply = gitsync.Apply{
			ID: p.Export.ID, Bundle: have[wire.TeleportBundle], Branch: g.Branch,
			Head: g.Head, Snapshot: g.Snapshot, MatchOnly: l.dirty, RequireSubdir: l.missingSubdir,
		}
		// We only learn the snapshot at import. Refuse a different dirty
		// checkout before replacing any transcript on this machine.
		if l.dirty {
			if err := gitsync.ApplyTo(ctx, l.root, apply); err != nil {
				return nil, fmt.Errorf("%s on %s: %w", l.root, s.host, err)
			}
		}
	}

	// The transcript goes first: it is checked against what is here before
	// it is written, and a copy that stays behind when a later step fails
	// does no harm. The work tree is changed last.
	out := &wire.TeleportImportResult{}
	resume := false
	sessionID := ""
	switch {
	case ins.Claude != nil:
		sessionID = ins.Claude.Session
		if path := have[wire.TeleportTranscript]; path != "" {
			_, backup, err := program.InstallTranscript(l.claudeDir, l.dir, ins.Claude.Session, path, p.Force)
			out.Backup = backup
			if err != nil {
				if errors.Is(err, program.ErrDiverged) {
					return nil, fmt.Errorf("session %s has a different conversation on %s than in the pane: pass --replace-session to replace it (the one there is kept as a backup file)", ins.Claude.Session, s.host)
				}
				return nil, err
			}
			resume = true
		}
	case ins.Codex != nil:
		sessionID = ins.Codex.Session
		if path := have[wire.TeleportTranscript]; path != "" {
			if err := program.InstallCodexHistory(l.codexDir, sessionID, path, bases); err != nil {
				return nil, err
			}
			_, backup, err := program.InstallCodexSession(l.codexDir, ins.Codex.RelPath, ins.Codex.Session, path, p.Force)
			out.Backup = backup
			if err != nil {
				if errors.Is(err, program.ErrDiverged) {
					return nil, fmt.Errorf("session %s has a different conversation on %s than in the pane: pass --replace-session to replace it (the one there is kept as a backup file)", ins.Codex.Session, s.host)
				}
				return nil, err
			}
			resume = true
		}
	case ins.Agy != nil:
		sessionID = ins.Agy.Session
		if path := have[wire.TeleportTranscript]; path != "" {
			pathMap := map[string]string{ins.Dir: l.dir}
			if ins.Git != nil && ins.Git.Root != "" && l.root != "" {
				pathMap[ins.Git.Root] = l.root
			}
			if home, err := s.home(); err == nil && ins.Home != "" && home != "" {
				pathMap[ins.Home] = home
			}
			_, backup, err := program.InstallAgyConversation(ctx, l.agyDir, ins.Agy.Session, path, have[wire.TeleportAnnotation], pathMap, p.Force)
			out.Backup = backup
			if err != nil {
				if errors.Is(err, program.ErrDiverged) {
					return nil, fmt.Errorf("session %s has a different conversation on %s than in the pane: pass --replace-session to replace it (the one there is kept as a backup file)", ins.Agy.Session, s.host)
				}
				return nil, err
			}
			resume = true
		}
	}
	// A step that fails from here on must still say where the conversation
	// that was replaced went: a second attempt finds nothing to replace.
	fail := func(err error) error {
		if out.Backup == "" {
			return err
		}
		return fmt.Errorf("%w. The conversation that session %s had on %s was replaced all the same; it is kept as %s", err, sessionID, s.host, out.Backup)
	}
	if ins.Git != nil && !l.dirty {
		err := gitsync.ApplyTo(ctx, l.root, apply)
		var partial *gitsync.PartialError
		if errors.As(err, &partial) {
			return nil, fail(fmt.Errorf("the work tree %s on %s was only partly brought to the pane's state: %w. What the pane had is kept there as the commit %s; look at 'git status' there before trying again", l.root, s.host, partial.Err, partial.Ref))
		}
		if err != nil {
			return nil, fail(fmt.Errorf("%s on %s: %w", l.root, s.host, err))
		}
	}

	nw := wire.NewWindowParams{Dir: l.dir, Session: p.Session}
	// keepHistory reports that the pane's first process reads the scrollback
	// file and removes it.
	keepHistory := false
	var typed string
	var agent []string
	var waitKind program.Kind
	var configDir string
	switch ins.Kind {
	case wire.TeleportKindShell:
		if path := have[wire.TeleportHistory]; path != "" {
			nw.Command = []string{exe, teleportRunCommand, "--history", path}
			keepHistory = true
		}
	case wire.TeleportKindClaude:
		if l.claudeEnv {
			nw.Env = map[string]string{"CLAUDE_CONFIG_DIR": l.claudeDir}
		}
		agent = []string{"claude"}
		if resume {
			agent = append(agent, "--resume", ins.Claude.Session)
		}
		waitKind, configDir = program.KindClaude, l.claudeDir
	case wire.TeleportKindCodex:
		if l.codexEnv {
			nw.Env = map[string]string{"CODEX_HOME": l.codexDir}
		}
		agent = []string{"codex"}
		if resume {
			agent = append(agent, "resume", "-C", l.dir, ins.Codex.Session)
		}
		waitKind, configDir = program.KindCodex, l.codexDir
	case wire.TeleportKindAgy:
		agent = []string{agyCommandName()}
		if resume {
			agent = append(agent, "--resume", ins.Agy.Session)
		}
		waitKind, configDir = program.KindAgy, l.agyDir
	}
	if len(agent) > 0 {
		if ins.RootShell {
			// The agent was started from a prompt, so it is started from
			// one here: the user's shell finds it as it would when typed,
			// and is there when the agent exits.
			typed = shellJoinArgs(agent)
		} else {
			nw.Command = append([]string{exe, teleportRunCommand, "--"}, agent...)
		}
	}
	// The replay process removes the staging directory as soon as it
	// consumes the history. Leave it empty apart from that file before
	// starting the window, or a fast replay races removal of the bundle.
	if keepHistory {
		for name, path := range have {
			if name != wire.TeleportHistory {
				_ = os.Remove(path)
			}
		}
	}
	res, err := s.newWindow(ctx, nw)
	if err != nil {
		return nil, fail(err)
	}
	out.Pane, out.Window, out.Session, out.Started = res.Pane, res.Window, res.Session, true
	if typed != "" {
		// Typed before the shell reads: the terminal keeps it until then.
		_, err := s.o.Target.Run(ctx, "send-keys", "-t", res.Pane, "-l", "--", typed)
		if err == nil {
			_, err = s.o.Target.Run(ctx, "send-keys", "-t", res.Pane, "Enter")
		}
		if err != nil {
			s.log.Warn("could not start the agent in the new pane", "pane", res.Pane, "err", err)
		}
	}
	if !keepHistory {
		_ = os.RemoveAll(stage)
	}
	if waitKind != "" {
		out.Resume = shellJoinArgs(agent)
		for k, v := range nw.Env {
			out.Resume = shellJoinArgs([]string{"env", k + "=" + v}) + " " + out.Resume
		}
		if !resume {
			sessionID = ""
		}
		out.Started, out.StartError = s.waitForAgent(ctx, res.Pane, waitKind, configDir, sessionID)
	}
	return out, nil
}

// agentStartWait is how long an agent gets to appear in its new pane.
var agentStartWait = 10 * time.Second

// waitForAgent waits for a stable foreground process and evidence that the
// requested conversation loaded. A launcher or an unrelated background
// process with the right name is not enough to close the source pane.
func (s *Server) waitForAgent(ctx context.Context, pane string, kind program.Kind, configDir, id string) (bool, string) {
	deadline := time.Now().Add(agentStartWait)
	var lastPID int
	for {
		root, tty, _, err := s.paneFacts(ctx, pane)
		if err != nil {
			return false, ""
		}
		procs, err := program.List(ctx, tty)
		prog, detectErr := program.Detect(procs, root, 0)
		if err == nil && detectErr == nil && prog.Kind == kind {
			if prog.PID == lastPID && (id == "" && kind != program.KindClaude || program.SessionOpen(ctx, kind, prog.PID, configDir, id)) {
				if kind == program.KindClaude {
					// A signed-out Claude can load the entire transcript
					// and still be unable to continue the conversation.
					screen, _ := s.o.Target.Run(ctx, "capture-pane", "-p", "-J", "-t", pane)
					if claudeSignedOut(screen) {
						return false, "Claude Code is signed out. Run /login"
					}
				}
				return true, ""
			}
			lastPID = prog.PID
		} else {
			lastPID = 0
		}
		if time.Now().After(deadline) || !sleep(ctx, 100*time.Millisecond) {
			return false, ""
		}
	}
}

// Only consider the status footer, never an earlier message or scrollback.
func claudeSignedOut(screen string) bool {
	lines := strings.Split(strings.TrimSpace(screen), "\n")
	for _, line := range lines[max(0, len(lines)-2):] {
		if strings.HasSuffix(strings.TrimSpace(line), "Not logged in · run /login") {
			return true
		}
	}
	return false
}

// agyCommandName picks the executable name to invoke Antigravity CLI with:
// `agy` when installed (the standard CLI wrapper), else `antigravity` when only
// that binary is on PATH.
func agyCommandName() string {
	if _, err := exec.LookPath("agy"); err == nil {
		return "agy"
	}
	if _, err := exec.LookPath("antigravity"); err == nil {
		return "antigravity"
	}
	return "agy"
}

var safeShellArgRE = regexp.MustCompile(`^[A-Za-z0-9_./:@+-]+$`)

// shellJoinArgs formats argv for typing into a shell prompt or printing as a
// resume command, single-quoting only arguments that contain spaces or shell
// metacharacters.
func shellJoinArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		if safeShellArgRE.MatchString(a) {
			parts[i] = a
		} else {
			parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(parts, " ")
}

// stillExported checks that the pane of an export is the one named and still
// runs what was exported. Minutes can pass between the export and the end of
// a teleport, and whatever was started in the pane meanwhile, an editor or
// another turn of the agent, exists nowhere else.
func (s *Server) stillExported(ctx context.Context, p wire.TeleportFinishParams) (teleportMetaFile, error) {
	dir, err := s.teleportPath(p.ID)
	if err != nil {
		return teleportMetaFile{}, err
	}
	var m teleportMetaFile
	raw, err := os.ReadFile(filepath.Join(dir, teleportMeta))
	if err != nil || json.Unmarshal(raw, &m) != nil || m.Pane != p.Pane {
		return teleportMetaFile{}, fmt.Errorf("this daemon has no export of pane %s (it expired or was finished): the pane was left as it is", p.Pane)
	}
	if p.Force {
		// Force may dispose of whatever now runs in the pane. A PID in an
		// old export may meanwhile have been reused on another terminal.
		if m.Kind != wire.TeleportKindShell {
			root, tty, _, err := s.paneFacts(ctx, p.Pane)
			if err != nil {
				return teleportMetaFile{}, err
			}
			procs, err := program.List(ctx, tty)
			prog, detectErr := program.Detect(procs, root, p.IgnorePID)
			if err != nil || detectErr != nil || prog.PID != m.PID || string(prog.Kind) != m.Kind {
				m.PID = 0
			}
		}
		return m, nil
	}
	changed := func(what string) error {
		return fmt.Errorf("pane %s changed while it was being moved (%s): it was left running, and its copy runs as well", p.Pane, what)
	}
	ins, err := s.inspect(ctx, wire.TeleportInspectParams{Pane: p.Pane, IgnorePID: p.IgnorePID})
	if err != nil {
		return teleportMetaFile{}, changed(err.Error())
	}
	now, err := ins.meta(p.Pane)
	if err != nil {
		return teleportMetaFile{}, changed(err.Error())
	}
	switch {
	case now.Kind != m.Kind || now.PID != m.PID:
		return teleportMetaFile{}, changed("it runs another program now")
	case now.Dir != m.Dir:
		return teleportMetaFile{}, changed("its working directory changed")
	case now.Session != m.Session:
		return teleportMetaFile{}, changed("the agent switched conversations")
	case now.Stamp != m.Stamp:
		if ins.agy == nil || !program.SameAgyConversation(ctx, ins.agy.DB, filepath.Join(dir, wire.TeleportTranscript)) {
			return teleportMetaFile{}, changed("the agent's conversation went on")
		}
	}
	return m, nil
}

// stopAgentGracefully sends SIGTERM to an exported agent process and waits
// briefly for it to flush state (such as SQLite WALs, lock files, and session
// files) before tmux kills or respawns its pane.
func stopAgentGracefully(ctx context.Context, m teleportMetaFile) {
	if m.Kind == "" || m.Kind == wire.TeleportKindShell || m.PID <= 1 || m.PID == os.Getpid() {
		return
	}
	if err := syscall.Kill(m.PID, syscall.SIGTERM); err != nil {
		return
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(m.PID, 0); err != nil {
			return
		}
		if !sleep(ctx, 25*time.Millisecond) {
			return
		}
	}
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// teleportFinish drops what this daemon kept for a teleport, and on the
// source disposes of the pane that was moved.
func (s *Server) teleportFinish(ctx context.Context, p wire.TeleportFinishParams) error {
	if _, err := s.teleportPath(p.ID); err != nil {
		return err
	}
	if p.Pane != "" && !paneIDRE.MatchString(p.Pane) {
		return fmt.Errorf("%q is not a pane id", p.Pane)
	}
	if strings.ContainsFunc(p.Viewer+p.ViewerAddr, isControl) {
		return errors.New("viewer target contains control characters")
	}
	// One lock over the check and the removal: of two requests to finish
	// the same teleport, the second finds no export and leaves the pane.
	var meta teleportMetaFile
	s.tpMu.Lock()
	if p.Pane != "" {
		var err error
		if meta, err = s.stillExported(ctx, p); err != nil {
			s.tpMu.Unlock()
			return err
		}
	}
	s.dropTeleport(p.ID)
	s.tpMu.Unlock()
	if p.Pane == "" {
		return nil
	}
	if p.Viewer == "" {
		stopAgentGracefully(ctx, meta)
		if _, err := s.o.Target.Run(ctx, "kill-pane", "-t", p.Pane); err != nil {
			// If the agent was the pane's root process, SIGTERM may have
			// already closed the pane.
			if strings.Contains(err.Error(), "can't find pane") {
				return nil
			}
			return err
		}
		return nil
	}
	exe, err := s.o.Install.withDefaults().Executable()
	if err != nil {
		return fmt.Errorf("cannot find this daemon's binary: %w", err)
	}
	// Capture window info before stopping/respawning the pane so tmux's
	// automatic-rename does not replace the window name with "telepane" first.
	var winID, winName string
	if out, err := s.o.Target.Run(ctx, "display-message", "-p", "-t", p.Pane, "#{window_panes}\t#{window_id}\t#{window_name}"); err == nil {
		f := strings.SplitN(out, "\t", 3)
		if len(f) == 3 && f[0] == "1" && f[1] != "" {
			winID, winName = f[1], f[2]
		}
	}
	// Keep the pane alive across graceful SIGTERM when the agent is the pane's
	// first process so respawn-pane still finds it.
	restoreRemain := "" // "" = untouched, "unset" = -pu, else previous pane value
	if meta.Kind != "" && meta.Kind != wire.TeleportKindShell {
		prev, err := s.o.Target.Run(ctx, "show-options", "-p", "-v", "-t", p.Pane, "remain-on-exit")
		prev = strings.TrimSpace(prev)
		if err != nil || prev == "" {
			if _, err := s.o.Target.Run(ctx, "set-option", "-p", "-t", p.Pane, "remain-on-exit", "on"); err == nil {
				restoreRemain = "unset"
			}
		} else if prev != "on" {
			if _, err := s.o.Target.Run(ctx, "set-option", "-p", "-t", p.Pane, "remain-on-exit", "on"); err == nil {
				restoreRemain = prev
			}
		}
	}
	stopAgentGracefully(ctx, meta)
	args := []string{"respawn-pane", "-k", "-t", p.Pane}
	// The viewer must find the same config and host cache as this daemon.
	for _, k := range []string{config.EnvConfig, config.EnvRuntimeDir} {
		if v, ok := os.LookupEnv(k); ok {
			args = append(args, "-e", k+"="+v)
		}
	}
	args = append(args, "--", exe, "attach")
	if p.ViewerAddr != "" {
		args = append(args, "--addr", p.ViewerAddr)
	}
	args = append(args, "--", p.Viewer)
	_, err = s.o.Target.Run(ctx, args...)
	switch restoreRemain {
	case "":
	case "unset":
		_, _ = s.o.Target.Run(ctx, "set-option", "-pu", "-t", p.Pane, "remain-on-exit")
	default:
		_, _ = s.o.Target.Run(ctx, "set-option", "-p", "-t", p.Pane, "remain-on-exit", restoreRemain)
	}
	if err != nil {
		return err
	}
	// Mark the pane as a viewer so that another teleport (and notifications)
	// can find the remote pane it shows, even before the viewer starts. For a
	// single-pane window, also tag and rename the window like `telepane open`
	// does so the tab reflects the destination host.
	key := viewerTargetKey(p.Viewer, p.ViewerAddr)
	if key != "" {
		_, _ = s.o.Target.Run(ctx, "set-option", "-p", "-t", p.Pane, "@telepane_target", key)
	}
	if winID != "" {
		if key != "" {
			_, _ = s.o.Target.Run(ctx, "set-option", "-w", "-t", winID, "@telepane_target", key)
		}
		if host := viewerTargetHost(p.Viewer); host != "" {
			base := winName
			if at := strings.LastIndexByte(base, '@'); at > 0 {
				base = base[:at]
			}
			if base == "" {
				base = p.Pane
			}
			_, _ = s.o.Target.Run(ctx, "rename-window", "-t", winID, base+"@"+host)
		}
	}
	return nil
}

// viewerTargetHost extracts the host prefix from "host:%N", or "" when viewer
// is a bare pane id.
func viewerTargetHost(viewer string) string {
	if i := strings.LastIndexByte(viewer, ':'); i > 0 {
		return strings.ToLower(viewer[:i])
	}
	return ""
}

// viewerTargetKey is the @telepane_target value for a respawned viewer pane.
func viewerTargetKey(viewer, addr string) string {
	if i := strings.LastIndexByte(viewer, ':'); i > 0 {
		return strings.ToLower(viewer[:i]) + viewer[i:]
	}
	if addr != "" && viewer != "" {
		return addr + ":" + viewer
	}
	return ""
}
