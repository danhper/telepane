version := `git describe --tags --always --dirty 2>/dev/null || echo dev`
ldflags := "-X github.com/danhper/telepane/internal/cli.Version=" + version

# List available recipes
default:
    @just --list

# Build the telepane binary
build:
    CGO_ENABLED=0 go build -ldflags "{{ldflags}}" -o bin/telepane ./cmd/telepane

# Install telepane into GOPATH/bin
install:
    CGO_ENABLED=0 go install -ldflags "{{ldflags}}" ./cmd/telepane

# Run all tests
test *args:
    CGO_ENABLED=0 go test {{args}} ./...

# Run tests with the race detector
test-race *args:
    GORACE=atexit_sleep_ms=0 go test -race {{args}} ./...

# Run go vet for Linux and macOS
vet:
    CGO_ENABLED=0 go vet ./...
    CGO_ENABLED=0 GOOS=darwin go vet ./...

# Format Go source files
fmt:
    gofmt -w .

# Check formatting without modifying files
fmt-check:
    @test -z "$(gofmt -l .)" || (echo "Unformatted files:"; gofmt -l .; exit 1)

# Check go.mod and go.sum are tidy
tidy-check:
    go mod tidy -diff

# Run golangci-lint
lint:
    golangci-lint run ./...

# Run formatting, vet, tests, and build
check: fmt-check vet test build

# Run telepane with arguments
run *args:
    go run ./cmd/telepane {{args}}

# Build the release archives into dist/, as the release workflow does (no upload)
release-snapshot:
    #!/usr/bin/env bash
    set -euo pipefail
    version="{{version}}"
    rm -rf dist
    mkdir -p dist
    for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
        os=${target%/*}
        arch=${target#*/}
        stage="$(mktemp -d)"
        CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
            -ldflags "-s -w -X github.com/danhper/telepane/internal/cli.Version=${version}" \
            -o "$stage/telepane" ./cmd/telepane
        for f in README.md LICENSE; do
            if [ -f "$f" ]; then cp "$f" "$stage/"; fi
        done
        tar -C "$stage" -czf "dist/telepane_${version}_${os}_${arch}.tar.gz" .
        rm -rf "$stage"
    done
    cd dist
    if command -v sha256sum >/dev/null; then sha256sum telepane_*.tar.gz > checksums.txt; else shasum -a 256 telepane_*.tar.gz > checksums.txt; fi
    cat checksums.txt

# Tag VERSION and push the tag, which publishes a release; only the maintainer runs this
release VERSION:
    #!/usr/bin/env bash
    set -euo pipefail
    case "{{VERSION}}" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "version must look like v1.2.3" >&2; exit 1 ;; esac
    test -z "$(git status --porcelain)" || { echo "the working tree is not clean" >&2; exit 1; }
    test "$(git rev-parse --abbrev-ref HEAD)" = main || { echo "not on main" >&2; exit 1; }
    git fetch origin main --tags
    test "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" || { echo "main differs from origin/main" >&2; exit 1; }
    git tag -a "{{VERSION}}" -m "{{VERSION}}"
    git push origin "{{VERSION}}"

# Remove build artifacts
clean:
    rm -rf bin/ dist/
