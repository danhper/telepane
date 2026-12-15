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

# Remove build artifacts
clean:
    rm -rf bin/
