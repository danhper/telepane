package server

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/danhper/telepane/internal/install"
	"github.com/danhper/telepane/internal/service"
	"github.com/danhper/telepane/internal/wire"
)

// InstallOptions are the parts of install-binary that depend on the machine,
// so that tests can replace them. Zero values mean the real thing.
type InstallOptions struct {
	// Executable returns the path of the binary to replace.
	Executable func() (string, error)
	// Managed reports whether the daemon runs under a service manager that
	// restarts it when it exits with an error.
	Managed func() bool
	// GOOS and GOARCH are the platform the daemon claims to run on.
	GOOS, GOARCH string
	// IdleTimeout is how long an upload may stay silent before it is dropped.
	IdleTimeout time.Duration
	// RestartDelay is how long after the reply the daemon starts to shut
	// down, so that the reply reaches the caller.
	RestartDelay time.Duration
}

// ErrRestart is returned by Run when it stopped because a new binary was
// installed. The process should exit with a non-zero status so that systemd
// (Restart=on-failure) or launchd (KeepAlive) start the new binary.
var ErrRestart = errors.New("restarting to run the newly installed binary")

func (o InstallOptions) withDefaults() InstallOptions {
	if o.Executable == nil {
		o.Executable = func() (string, error) {
			exe, err := os.Executable()
			if err != nil {
				return "", err
			}
			return install.Resolve(exe)
		}
	}
	if o.Managed == nil {
		o.Managed = underServiceManager
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.GOARCH == "" {
		o.GOARCH = runtime.GOARCH
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = time.Minute
	}
	if o.RestartDelay <= 0 {
		o.RestartDelay = 300 * time.Millisecond
	}
	return o
}

// underServiceManager reports whether this process was started by systemd or
// launchd for the telepane service: on Linux, INVOCATION_ID alone can be
// inherited by interactive shells inside a user slice, so we also verify that
// this process's cgroup belongs to telepane.service; on macOS, launchd sets
// XPC_SERVICE_NAME to the agent's label.
func underServiceManager() bool {
	switch runtime.GOOS {
	case "linux":
		cgroup, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			return false
		}
		return isSystemdService(os.Getenv("INVOCATION_ID"), string(cgroup))
	case "darwin":
		return os.Getenv("XPC_SERVICE_NAME") == service.Label
	}
	return false
}

func isSystemdService(invocationID, cgroup string) bool {
	return invocationID != "" && strings.Contains(cgroup, service.Unit)
}

// upload is the one binary upload in progress.
type upload struct {
	id    string
	dest  string
	f     *os.File
	size  int64
	got   int64
	want  []byte
	sum   hash.Hash
	timer *time.Timer
}

// installBinary handles one chunk. The returned func, when not nil, must run
// after the reply was written.
func (s *Server) installBinary(p wire.InstallBinaryParams) (*wire.InstallBinaryResult, func(), error) {
	o := s.o.Install.withDefaults()
	if p.Upload == "" || len(p.Upload) > 64 {
		return nil, nil, errors.New("install-binary: bad upload id")
	}
	if len(p.Data) > wire.MaxInstallChunk {
		return nil, nil, fmt.Errorf("install-binary: chunk of %d bytes is over the limit of %d", len(p.Data), wire.MaxInstallChunk)
	}
	s.instMu.Lock()
	defer s.instMu.Unlock()

	if p.Offset == 0 {
		if s.up != nil && s.up.id != p.Upload {
			return nil, nil, errors.New("install-binary: another upload is in progress")
		}
		s.dropUploadLocked()
		up, err := s.beginUploadLocked(o, p)
		if err != nil {
			return nil, nil, err
		}
		s.up = up
	}
	up := s.up
	if up == nil || up.id != p.Upload {
		return nil, nil, errors.New("install-binary: no such upload (it timed out or was replaced)")
	}
	if p.Offset != up.got {
		s.dropUploadLocked()
		return nil, nil, fmt.Errorf("install-binary: chunk at offset %d, expected %d; upload dropped", p.Offset, up.got)
	}
	if up.got+int64(len(p.Data)) > up.size {
		s.dropUploadLocked()
		return nil, nil, errors.New("install-binary: more data than the announced size; upload dropped")
	}
	if _, err := up.f.Write(p.Data); err != nil {
		s.dropUploadLocked()
		return nil, nil, fmt.Errorf("install-binary: writing: %w", err)
	}
	up.sum.Write(p.Data)
	up.got += int64(len(p.Data))
	up.timer.Reset(o.IdleTimeout)
	if up.got < up.size {
		return &wire.InstallBinaryResult{Received: up.got}, nil, nil
	}

	// Last chunk: nothing is installed unless every check passes.
	res := &wire.InstallBinaryResult{Received: up.got}
	tmp := up.f.Name()
	ferr := up.f.Sync()
	if cerr := up.f.Close(); ferr == nil {
		ferr = cerr
	}
	sum := up.sum.Sum(nil)
	dest := up.dest
	s.clearUploadLocked()
	switch {
	case ferr != nil:
		_ = os.Remove(tmp)
		return nil, nil, fmt.Errorf("install-binary: writing: %w", ferr)
	case !bytes.Equal(sum, up.want):
		_ = os.Remove(tmp)
		return nil, nil, errors.New("install-binary: checksum mismatch; nothing installed")
	}
	if err := install.CheckPlatform(tmp, o.GOOS, o.GOARCH); err != nil {
		_ = os.Remove(tmp)
		return nil, nil, fmt.Errorf("install-binary: %w; nothing installed", err)
	}
	if err := install.Swap(tmp, dest); err != nil {
		return nil, nil, fmt.Errorf("install-binary: replacing %s: %w", dest, err)
	}
	s.log.Info("installed new binary", "path", dest, "version", p.Version, "bytes", up.got)
	res.Done = true
	if !o.Managed() {
		return res, nil, nil
	}
	res.Restarting = true
	return res, func() { s.scheduleRestart(o.RestartDelay) }, nil
}

func (s *Server) beginUploadLocked(o InstallOptions, p wire.InstallBinaryParams) (*upload, error) {
	switch {
	case p.Size <= 0:
		return nil, errors.New("install-binary: the first chunk must announce the size")
	case p.Size > wire.MaxInstallSize:
		return nil, fmt.Errorf("install-binary: %d bytes is over the limit of %d", p.Size, wire.MaxInstallSize)
	case len(p.SHA256) != sha256.Size:
		return nil, errors.New("install-binary: the first chunk must carry the sha256 of the binary")
	}
	dest, err := o.Executable()
	if err != nil {
		return nil, fmt.Errorf("install-binary: cannot find this daemon's binary: %w", err)
	}
	f, err := install.TempIn(dest)
	if err != nil {
		return nil, fmt.Errorf("install-binary: cannot write next to %s: %w", dest, err)
	}
	up := &upload{id: p.Upload, dest: dest, f: f, size: p.Size, want: p.SHA256, sum: sha256.New()}
	up.timer = time.AfterFunc(o.IdleTimeout, func() {
		s.instMu.Lock()
		defer s.instMu.Unlock()
		if s.up == up {
			s.log.Warn("dropping stalled binary upload")
			s.dropUploadLocked()
		}
	})
	return up, nil
}

// dropUploadLocked abandons the upload in progress and deletes its file.
func (s *Server) dropUploadLocked() {
	if s.up == nil {
		return
	}
	up := s.up
	_ = up.f.Close()
	_ = os.Remove(up.f.Name())
	s.clearUploadLocked()
}

func (s *Server) clearUploadLocked() {
	if s.up != nil {
		s.up.timer.Stop()
		s.up = nil
	}
}

func (s *Server) dropUpload() {
	s.instMu.Lock()
	defer s.instMu.Unlock()
	s.dropUploadLocked()
}

// scheduleRestart stops the daemon after delay. Run then returns ErrRestart.
// The wait is owned by Run: it ends early when the daemon stops for another
// reason.
func (s *Server) scheduleRestart(delay time.Duration) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-t.C:
			s.restarting.Store(true)
			s.stop()
		case <-s.stopped:
		}
	}()
}
