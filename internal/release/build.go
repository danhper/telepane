package release

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/danhper/telepane/internal/install"
)

// Build cross-compiles the source tree in Dir. It replaces copying binaries
// by hand during development.
type Build struct {
	// Dir is the repository root; default is the current directory.
	Dir string
	// Run runs go and git; default ExecRunner.
	Run Runner
}

func (b *Build) run() Runner {
	if b.Run == nil {
		return ExecRunner
	}
	return b.Run
}

// Resolve returns what `git describe` says about the tree, or "dev" when
// it cannot, so that a development build never looks like a release.
func (b *Build) Resolve(ctx context.Context) (string, error) {
	out, err := b.run()(ctx, b.Dir, nil, "git", "describe", "--tags", "--always", "--dirty")
	v := strings.TrimSpace(string(out))
	if err != nil || v == "" {
		return "dev", nil
	}
	return v, nil
}

// Fetch builds an executable for each platform.
func (b *Build) Fetch(ctx context.Context, version string, platforms []Platform) (map[Platform][]byte, error) {
	if _, err := os.Stat(filepath.Join(b.Dir, "go.mod")); err != nil {
		return nil, fmt.Errorf("--from-build must run in the telepane source tree: %w", err)
	}
	dir, err := os.MkdirTemp("", "telepane-build-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	out := map[Platform][]byte{}
	for _, p := range platforms {
		path := filepath.Join(dir, p.OS+"_"+p.Arch)
		env := []string{"CGO_ENABLED=0", "GOOS=" + p.OS, "GOARCH=" + p.Arch}
		ldflags := "-X github.com/danhper/telepane/internal/cli.Version=" + version
		if _, err := b.run()(ctx, b.Dir, env, "go", "build", "-trimpath", "-ldflags", ldflags, "-o", path, "./cmd/telepane"); err != nil {
			return nil, fmt.Errorf("go build for %s: %w", p, err)
		}
		bin, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := install.CheckPlatformBytes(bin, p.OS, p.Arch); err != nil {
			return nil, fmt.Errorf("build for %s: %w", p, err)
		}
		out[p] = bin
	}
	return out, nil
}
