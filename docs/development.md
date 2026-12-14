# Development Guide

[Home](index.md) · [Overview](overview.md) · [Getting started](getting-started.md) · [Configuration](configuration.md) · [API reference](api-reference.md) · [Agent integration](agent-integration.md) · [Tracing](tracing.md) · [Architecture](architecture.md) · [Troubleshooting](troubleshooting.md) · **Development**

---

This guide covers how to build, test, and contribute to The Running Man.

## Building from Source

### Prerequisites

- **Go 1.27+** - [Download Go](https://go.dev/dl/)
- **Git** - For version control
- **Docker** (optional) - For Docker integration testing

### Clone the Repository

```bash
git clone https://github.com/elbeanio/the_running_man.git
cd the_running_man
```

### Build the Binary

```bash
# Build for current platform
go build -o running-man ./cmd/running-man

# Install to $GOPATH/bin
go install ./cmd/running-man
```

### Cross-Compilation

```bash
# Build for Linux
GOOS=linux GOARCH=amd64 go build -o running-man-linux ./cmd/running-man

# Build for macOS (Apple Silicon)
GOOS=darwin GOARCH=arm64 go build -o running-man-macos-arm64 ./cmd/running-man

# Windows is not supported. internal/process is //go:build !windows with no
# Windows variant, because process supervision uses Setsid, syscall.Kill and
# ps/lsof. A Windows port would need a separate implementation of that package.
```

## Testing

### Run All Tests

```bash
# Run all tests
go test ./...

# Run tests with coverage
go test ./... -cover

# Run tests with verbose output
go test ./... -v
```

### Test Specific Packages

```bash
# Test API package
go test ./internal/api/...

# Test tracing package
go test ./internal/tracing/...

# Test with race detector
go test -race ./internal/process/...
```

### Slow Tests

```bash
# List every test that takes half a second or more
make test-slow
```

Almost anything here can be tested in a few milliseconds. A test on that list is to be
examined: for an inefficiency in the code, or for a quicker way to prove the same thing.
The usual cause is a test that sleeps and then checks nothing happened; wait for the event
after which it would have happened, and check then. A test that is valid and cannot be
quicker stays, with a comment saying why. It does not move to the `integration` tag, which
is for tests that need Docker or podman.

### Integration Tests

```bash
# Run integration tests (requires Docker)
make test-integration          # or: go test -tags=integration -count=1 ./...

# Run specific integration test
go test -tags=integration ./internal/runtime/...

# The podman adapter only: against a fake of podman's API, and against a real
# podman if one is installed and answering (skipped otherwise)
go test -tags=integration -count=1 -run Podman ./internal/runtime
```

### Test Coverage Report

```bash
# Generate coverage report
go test ./... -coverprofile=coverage.out
go tool cover -html=coverage.out -o coverage.html

# View coverage by function
go tool cover -func=coverage.out
```

## Running Locally

### Development Build

```bash
# Build and run
go run ./cmd/running-man run --process "python -m http.server 8080"

# Build with debug symbols
go build -gcflags="all=-N -l" -o running-man-debug ./cmd/running-man
```

### Debugging

```bash
# Run with debug logging
./running-man run --process "python app.py"

# Use delve debugger
dlv debug ./cmd/running-man -- run --process "python app.py"
```

## Project Structure

```
the_running_man/
├── cmd/running-man/          # CLI entry point
│   ├── main.go              # Command parsing, orchestration
│   ├── compose.go           # Offering to start a Compose stack
│   └── tui*.go              # Bubble Tea TUI: layout, startup screen, traces, text
│
├── internal/                # Core packages
│   ├── api/                # HTTP server on a Unix socket, REST endpoints, call log
│   ├── config/             # YAML schema, loading, validation, depends_on
│   ├── docker/             # Compose parsing and commands, log streaming, readiness
│   ├── health/             # Healthchecks for depends_on
│   ├── instance/           # The instance marker and .running-man/.gitignore
│   ├── parser/             # Format detection, extraction
│   ├── process/            # Wrapper, manager, startup order, ports
│   ├── storage/            # Ring buffer implementation
│   ├── termout/            # Terminal output while the TUI owns the screen
│   └── tracing/            # OTLP receiver, span storage, disk segments, traces API
│
├── docs/                   # Documentation
├── running-man.yml         # Example configuration
└── go.mod                  # Go module definition
```

### Key Packages

#### `internal/api`
- **server.go** - Routes and REST API handlers
- **socket.go** - Serving on the project's Unix socket
- **calllog.go** - Logging external agents' API calls to the running-man source

#### `internal/tracing`
- **receiver.go** - OTLP HTTP receiver
- **storage.go** - Span storage and its retention limits
- **disk.go** - Spans saved to `.running-man/traces/`, read back on start
- **traces.go** - Trace summaries, trimming and lookup for the API
- **env.go** - Environment variable injection

#### `internal/process`
- **manager.go** - Process lifecycle management
- **wrapper.go** - Process execution and output capture
- **startup.go** - Starting processes in dependency order

#### `internal/parser`
- **parser.go** - `MultiParser`: per-stream state, and choosing a format per line
- **json.go**, **plaintext.go**, **python.go** - The format parsers (Python tracebacks
  are grouped across lines)

## Adding New Features

### Adding a New API Endpoint

1. **Add route** in `routes()` in `internal/api/server.go`, and an entry in the endpoint
   list `handleRoot` serves:
```go
mux.HandleFunc("/new-endpoint", s.handleNewEndpoint)
```

2. **Implement handler**:
```go
func (s *Server) handleNewEndpoint(w http.ResponseWriter, r *http.Request) {
    // Parse query parameters
    // Implement logic
    // Return JSON response
}
```

3. **Add tests** in `internal/api/server_test.go`.

4. **Document it** in `docs/api-reference.md` and `docs/openapi.yaml`, then re-sync the
   copy the server embeds:
```bash
go generate ./internal/api
```

### Adding a New Log Parser

The parsers are plain types in `internal/parser` -- `JSONParser`, `PlainTextParser`, and
the Python traceback grouping -- and `MultiParser` in `parser.go` decides which applies to
each line, keeping per-stream state for multi-line entries. A new format is a new parser
type there, called from `MultiParser.parse`, returning `*parser.LogEntry`. Tests sit
alongside, in `internal/parser/*_test.go`.

## Code Style

### Formatting

```bash
# Format all code
go fmt ./...

# Run go vet for static analysis
go vet ./...

# Lint: golangci-lint, which runs staticcheck among others. Nothing to install:
# the Makefile pins the version and builds it on first use. CI runs this target.
make lint
```

### Naming Conventions

- **Packages**: lowercase, single word
- **Interfaces**: `-er` suffix (e.g., `Parser`, `Storage`)
- **Test files**: `_test.go` suffix
- **Test functions**: `TestXxx` prefix

### Error Handling

```go
// Use errors.New for simple errors
return errors.New("invalid configuration")

// Use fmt.Errorf for formatted errors
return fmt.Errorf("failed to parse %s: %w", filename, err)

// Use sentinel errors for specific cases
var ErrNotFound = errors.New("not found")
```

## Dependencies

### Adding a Dependency

```bash
# Add new dependency
go get github.com/example/new-package

# Update go.mod and go.sum
go mod tidy
```

### Current Dependencies

- **go.opentelemetry.io/proto/otlp**, **google.golang.org/protobuf** - OTLP messages
- **github.com/moby/moby/client**, **github.com/moby/moby/api** - Docker client
- **github.com/charmbracelet/bubbletea**, **bubbles**, **lipgloss**, **x/ansi** - TUI
- **gopkg.in/yaml.v3** - YAML parsing
- **github.com/kballard/go-shellquote** - Splitting `--process` commands
- **github.com/mattn/go-isatty** - Terminal detection
- **github.com/stretchr/testify** - Tests

## Debugging

### Common Issues

#### Test Dependencies Missing
```bash
# Error: cannot import testify
# Solution: Install test dependencies
go get github.com/stretchr/testify
```

#### Docker Integration Failing
```bash
# Error: Cannot connect to Docker daemon
# Solution: Ensure Docker is running
docker ps  # Test connection
```

#### OTLP Receiver Port Conflict
```bash
# Error: Address already in use: 4318
# Solution: Change tracing port
running-man run --tracing-port 4321
```

### Debug Logging

Enable debug logging with an environment variable:
```bash
RUNNING_MAN_DEBUG=1 ./running-man run --process "python app.py"
```

Debug output includes:
- Configuration loading
- Process startup
- API server initialization
- Trace ingestion

## Release Process

### Versioning

The Running Man uses semantic versioning: `MAJOR.MINOR.PATCH`

- **MAJOR**: Breaking changes
- **MINOR**: New features, backwards compatible
- **PATCH**: Bug fixes, backwards compatible

### Creating a Release

No binaries are built or published: a release is a `v*` tag, and the SBOM workflow
(`.github/workflows/sbom.yml`) attaches software bills of materials to it. Users install
with `go install` or build from source. The version `running-man version` prints is a
string in `cmd/running-man/main.go`, updated by hand.

1. **Run the gates**:
```bash
make test && make test-race && make lint
go test -tags=integration ./...
```

2. **Update the version string** in `cmd/running-man/main.go`, and the documentation if
   needed.

3. **Tag and push** the tag.

## Contributing

### Workflow

1. **Fork the repository**
2. **Create a feature branch**:
```bash
git checkout -b feature/new-feature
```

3. **Make changes** with tests
4. **Run tests**:
```bash
go test ./...
go fmt ./...
```

5. **Commit changes**:
```bash
git commit -m "Add new feature"
```

6. **Push to fork**:
```bash
git push origin feature/new-feature
```

7. **Create pull request**

### Pull Request Guidelines

- **Description**: Clearly describe changes and motivation
- **Tests**: Include tests for new functionality
- **Documentation**: Update relevant documentation
- **Backwards compatibility**: Note any breaking changes
- **Review**: Address review comments promptly

### Code Review Checklist

- [ ] Code follows project conventions
- [ ] Tests are comprehensive
- [ ] Documentation is updated
- [ ] No breaking changes (or clearly documented)
- [ ] Performance considerations addressed
- [ ] Security implications considered

## Performance Considerations

### Memory Usage

- **Ring buffer**: Configurable size (default 50MB)
- **Trace storage**: Configurable size (default 256MB, 50,000 spans, 24 hours)
- **Process management**: Minimal overhead per process

### Optimization Tips

1. **Use pointers for large structs** in slices
2. **Pre-allocate slices** when size is known
3. **Use sync.Pool** for frequently allocated objects
4. **Avoid global variables** in concurrent code
5. **Profile before optimizing**:
```bash
go test -bench=. -cpuprofile=cpu.prof
go tool pprof cpu.prof
```

## Security

### Best Practices

1. **The query API is not on the network.** It is a Unix socket at
   `.running-man/api.sock`, mode 0600, so reaching it means being this user on this
   machine. Do not add a TCP listener for it: the socket is both the access control and
   the reason an agent can find the right project. See
   [api-reference.md → Network exposure](api-reference.md#network-exposure).
2. **No caller checks are needed, and none should be added.** The loopback 403 guard and
   `requireLocalControl` are gone with the TCP port. A new state-changing endpoint needs no
   permission check — the filesystem already performed it.
3. **OTLP ingestion is unauthenticated input.** `/v1/logs` takes the source name and
   timestamp from the sender, so `otlp` entries cannot be trusted as to origin.
4. **Process isolation**: Each process runs with its environment
5. **Input validation**: Validate all API inputs
6. **No secrets in logs**: Environment variables not logged
7. **Dependency scanning**: Regular security updates

### Security Considerations

- **Process endpoints**: `/processes/{name}/restart` and `/processes/stop-all` change state
- **Docker integration**: Requires Docker socket access
- **Environment variables**: May contain secrets (not logged)
- **Configuration files**: May be in source control
