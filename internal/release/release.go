// Package release finds and downloads telepane builds: from a GitHub release
// of the (private) repository, or by cross-compiling the current source tree.
// Everything that touches the outside world (the gh CLI, the GitHub API, go
// build) sits behind a small interface or function so that tests run offline.
package release

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/danhper/telepane/internal/install"
	"github.com/danhper/telepane/internal/wire"
)

// Repo is the GitHub repository releases are published to.
const Repo = "danhper/telepane"

// Platform is a build target.
type Platform struct{ OS, Arch string }

func (p Platform) String() string { return p.OS + "/" + p.Arch }

// Supported lists the platforms releases are built for.
var Supported = []Platform{{"darwin", "arm64"}, {"darwin", "amd64"}, {"linux", "amd64"}, {"linux", "arm64"}}

// IsSupported reports whether p is a release platform.
func (p Platform) IsSupported() bool {
	for _, s := range Supported {
		if s == p {
			return true
		}
	}
	return false
}

// Source provides telepane executables.
type Source interface {
	// Resolve returns the version that Fetch will return.
	Resolve(ctx context.Context) (string, error)
	// Fetch returns the executable of version for each platform.
	Fetch(ctx context.Context, version string, platforms []Platform) (map[Platform][]byte, error)
}

var versionRE = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// CheckVersion validates a release tag such as v1.2.3.
func CheckVersion(v string) error {
	if !versionRE.MatchString(v) {
		return fmt.Errorf("%q is not a release version like v1.2.3", v)
	}
	return nil
}

// ArchiveName is the file name of the release archive of version for p.
func ArchiveName(version string, p Platform) string {
	return fmt.Sprintf("telepane_%s_%s_%s.tar.gz", version, p.OS, p.Arch)
}

// ChecksumsName is the name of the checksum file of a release.
const ChecksumsName = "checksums.txt"

// unpack verifies an archive against the release checksums and returns the
// executable inside.
func unpack(sums map[string]string, name string, archive []byte) ([]byte, error) {
	if err := install.VerifyChecksum(sums, name, archive); err != nil {
		return nil, err
	}
	bin, err := install.ExtractBinary(archive, wire.MaxInstallSize)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return bin, nil
}

func platformNames(ps []Platform) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return strings.Join(s, ", ")
}
