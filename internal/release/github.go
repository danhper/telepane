package release

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/danhper/telepane/internal/install"
)

// Runner runs an external command and returns its stdout. dir may be empty.
type Runner func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error)

// ExecRunner is the real Runner.
func ExecRunner(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// GitHub downloads release assets. It uses the gh CLI when installed and
// logged in, and the GitHub REST API otherwise (with Token if set, or
// unauthenticated for public repositories).
type GitHub struct {
	// Version is the release tag; empty means the latest release.
	Version string
	// Repo defaults to the telepane repository.
	Repo string
	// Run runs gh; default ExecRunner.
	Run Runner
	// HaveGH reports whether gh is installed; default looks it up in PATH.
	HaveGH func() bool
	// Token is a GitHub token for the REST API.
	Token string
	// API is the REST API root; default https://api.github.com.
	API string
	// HTTP is the client for the REST API; default has a 5 minute timeout.
	HTTP *http.Client
}

func (g *GitHub) repo() string {
	if g.Repo == "" {
		return Repo
	}
	return g.Repo
}

func (g *GitHub) run() Runner {
	if g.Run == nil {
		return ExecRunner
	}
	return g.Run
}

// ghReady reports whether the gh CLI can be used.
func (g *GitHub) ghReady(ctx context.Context) bool {
	have := g.HaveGH
	if have == nil {
		have = func() bool { _, err := exec.LookPath("gh"); return err == nil }
	}
	if !have() {
		return false
	}
	_, err := g.run()(ctx, "", nil, "gh", "auth", "status")
	return err == nil
}

func (g *GitHub) client() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (g *GitHub) apiRoot() string {
	if g.API != "" {
		return strings.TrimRight(g.API, "/")
	}
	return "https://api.github.com"
}

// Resolve returns the tag to install: the given version, or the latest one.
func (g *GitHub) Resolve(ctx context.Context) (string, error) {
	if g.Version != "" {
		if err := CheckVersion(g.Version); err != nil {
			return "", err
		}
		return g.Version, nil
	}
	if g.ghReady(ctx) {
		out, err := g.run()(ctx, "", nil, "gh", "release", "view", "--repo", g.repo(), "--json", "tagName", "--jq", ".tagName")
		if err != nil {
			return "", fmt.Errorf("finding the latest release: %w", err)
		}
		tag := strings.TrimSpace(string(out))
		if err := CheckVersion(tag); err != nil {
			return "", fmt.Errorf("latest release: %w", err)
		}
		return tag, nil
	}
	var rel struct {
		Tag string `json:"tag_name"`
	}
	if err := g.getJSON(ctx, "/repos/"+g.repo()+"/releases/latest", &rel); err != nil {
		return "", fmt.Errorf("finding the latest release: %w", err)
	}
	if err := CheckVersion(rel.Tag); err != nil {
		return "", fmt.Errorf("latest release: %w", err)
	}
	return rel.Tag, nil
}

// Fetch downloads, verifies and unpacks the executables of version.
func (g *GitHub) Fetch(ctx context.Context, version string, platforms []Platform) (map[Platform][]byte, error) {
	if err := CheckVersion(version); err != nil {
		return nil, err
	}
	var files map[string][]byte
	var err error
	if g.ghReady(ctx) {
		files, err = g.downloadGH(ctx, version, platforms)
	} else {
		files, err = g.downloadAPI(ctx, version, platforms)
	}
	if err != nil {
		return nil, err
	}
	sums := install.ParseChecksums(string(files[ChecksumsName]))
	out := map[Platform][]byte{}
	for _, p := range platforms {
		name := ArchiveName(version, p)
		bin, err := unpack(sums, name, files[name])
		if err != nil {
			return nil, err
		}
		if err := install.CheckPlatformBytes(bin, p.OS, p.Arch); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[p] = bin
	}
	return out, nil
}

func (g *GitHub) downloadGH(ctx context.Context, version string, platforms []Platform) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "telepane-release-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	args := []string{"release", "download", version, "--repo", g.repo(), "--dir", dir, "--pattern", ChecksumsName}
	names := []string{ChecksumsName}
	for _, p := range platforms {
		n := ArchiveName(version, p)
		names = append(names, n)
		args = append(args, "--pattern", n)
	}
	if _, err := g.run()(ctx, "", nil, "gh", args...); err != nil {
		return nil, fmt.Errorf("gh release download %s: %w", version, err)
	}
	files := map[string][]byte{}
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return nil, fmt.Errorf("release %s has no %s: %w", version, n, err)
		}
		files[n] = data
	}
	return files, nil
}

func (g *GitHub) downloadAPI(ctx context.Context, version string, platforms []Platform) (map[string][]byte, error) {
	var rel struct {
		Assets []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := g.getJSON(ctx, "/repos/"+g.repo()+"/releases/tags/"+version, &rel); err != nil {
		return nil, fmt.Errorf("release %s: %w", version, err)
	}
	ids := map[string]int64{}
	for _, a := range rel.Assets {
		ids[a.Name] = a.ID
	}
	names := []string{ChecksumsName}
	for _, p := range platforms {
		names = append(names, ArchiveName(version, p))
	}
	files := map[string][]byte{}
	for _, n := range names {
		id, ok := ids[n]
		if !ok {
			return nil, fmt.Errorf("release %s has no asset %s (for %s)", version, n, platformNames(platforms))
		}
		data, err := g.get(ctx, fmt.Sprintf("/repos/%s/releases/assets/%d", g.repo(), id), "application/octet-stream")
		if err != nil {
			return nil, fmt.Errorf("downloading %s: %w", n, err)
		}
		files[n] = data
	}
	return files, nil
}

func (g *GitHub) getJSON(ctx context.Context, path string, v any) error {
	data, err := g.get(ctx, path, "application/vnd.github+json")
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func (g *GitHub) get(ctx context.Context, path, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.apiRoot()+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "telepane")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// An archive is a few MiB; the cap keeps a wrong answer from filling memory.
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			if g.Token != "" {
				return nil, fmt.Errorf("GitHub answered %s (check GITHUB_TOKEN / GH_TOKEN)", resp.Status)
			}
		case http.StatusForbidden, http.StatusTooManyRequests:
			if g.Token == "" {
				return nil, fmt.Errorf("GitHub answered %s (rate limit exceeded? set GITHUB_TOKEN or log in with gh)", resp.Status)
			}
		}
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	return data, nil
}
