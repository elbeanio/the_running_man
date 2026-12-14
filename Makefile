.PHONY: build test test-slow test-coverage test-integration test-race clean deps install install-local fmt lint help

# Default target
all: build

# Build the binary
build:
	@echo "Generating embedded files..."
	@go generate ./internal/api/...
	@echo "Building running-man..."
	@go build -o running-man ./cmd/running-man
	@echo "✓ Build successful"

# Timeout for test runs. The suite completes in seconds, so this only ever fires
# on a genuine hang -- which is a far better signal than the Go default of 10m.
TEST_TIMEOUT ?= 60s

# Run all tests
test:
	@echo "Running tests..."
	@go test ./... -timeout $(TEST_TIMEOUT)

# List the tests that take half a second or more, subtests included. PROJECT.md
# says each is to be examined, so this is the list to examine. A report, not a
# gate: it does not fail, and it says nothing about whether the tests passed.
test-slow:
	@go test ./... -count=1 -v -timeout $(TEST_TIMEOUT) | awk ' \
		/^ *--- (PASS|FAIL)/ { t = $$NF; gsub(/[()s]/, "", t); \
			if (t + 0 >= 0.5) { print; n++ } } \
		END { if (!n) print "No test took half a second or more." }'

# Run tests with coverage
test-coverage:
	@echo "Running tests with coverage..."
	@go test ./... -cover -timeout $(TEST_TIMEOUT)

# Run the integration tests: the ones tagged `integration`, which use Docker and
# real processes and signals. -count=1 because a cached pass says nothing about
# the Docker daemon now. The phase scripts this used to run were deleted long ago.
# The tests against a real podman are among them; they skip without one.
INTEGRATION_TIMEOUT ?= 5m
test-integration:
	@echo "Running integration tests..."
	@go test -tags integration -count=1 ./... -timeout $(INTEGRATION_TIMEOUT)

# Run tests with race detector
test-race:
	@echo "Running race detector..."
	@go test -race ./... -timeout $(TEST_TIMEOUT)

# Clean build artifacts
clean:
	@echo "Cleaning..."
	@rm -f running-man
	@echo "✓ Clean complete"

# Install dependencies
deps:
	@echo "Installing dependencies..."
	@go mod download
	@go mod tidy

# Install binary to GOPATH
install:
	@echo "Installing to GOPATH..."
	@go install ./cmd/running-man

# Install binary to ~/bin
install-local: build
	@echo "Installing to ~/bin..."
	@mkdir -p ~/bin
	@cp running-man ~/bin/
	@echo "✓ Installed to ~/bin/running-man"

# Format code
fmt:
	@echo "Formatting code..."
	@go fmt ./...

# Run linter.
#
# The version is pinned here and nowhere else: CI runs this target. `go run`
# builds exactly that version on first use and takes it from the build cache
# after, so nothing has to be installed, and whatever golangci-lint is on PATH
# is ignored -- one older than v2 cannot read a Go 1.27 module at all.
#
# This was `golangci-lint run || echo "golangci-lint not installed, skipping"`,
# which exited 0 whatever happened: no binary, the wrong binary, or findings.
GOLANGCI_LINT_VERSION ?= v2.14.0
lint:
	@echo "Running linter (golangci-lint $(GOLANGCI_LINT_VERSION))..."
	@go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run --timeout 5m

# Link the skill into an agent's skills directory.
#
# Deliberately not opinionated about which agent harness you use: SKILLS_DIR is
# a variable, and the default is only a default. A symlink rather than a copy,
# so editing skills/running-man/SKILL.md takes effect immediately instead of
# silently drifting from whatever was installed.
SKILLS_DIR ?= $(HOME)/.claude/skills

# Colons in target names must be escaped in the Makefile but are written
# plainly on the command line: `make skill:link`.
#
# The FORCE prerequisite is not decoration. .PHONY does not work with an
# escaped colon in GNU Make 3.81 (which macOS ships), so without FORCE these
# targets would be silently skipped as "up to date" if a file named
# `skill:link` ever existed.
FORCE:

skill\:link: FORCE
	@if [ ! -d "skills/running-man" ]; then \
		echo "Error: skills/running-man not found"; \
		exit 1; \
	fi
	@mkdir -p "$(SKILLS_DIR)"
	@rm -rf "$(SKILLS_DIR)/running-man"
	@ln -s "$(CURDIR)/skills/running-man" "$(SKILLS_DIR)/running-man"
	@echo "Linked $(SKILLS_DIR)/running-man -> $(CURDIR)/skills/running-man"

skill\:unlink: FORCE
	@rm -rf "$(SKILLS_DIR)/running-man"
	@echo "Removed $(SKILLS_DIR)/running-man"

# Show help
help:
	@echo "Available targets:"
	@echo "  build            - Build the binary (default)"
	@echo "  test             - Run unit tests"
	@echo "  test-slow        - List tests that take half a second or more"
	@echo "  test-coverage    - Run tests with coverage"
	@echo "  test-integration - Run the integration-tagged tests (needs Docker)"
	@echo "  test-race        - Run tests with race detector"
	@echo "  clean            - Remove build artifacts"
	@echo "  deps             - Install/update dependencies"
	@echo "  install          - Install to GOPATH"
	@echo "  install-local    - Install to ~/bin"
	@echo "  skill:link       - Symlink the agent skill into SKILLS_DIR"
	@echo "                     (default ~/.claude/skills; override with SKILLS_DIR=...)"
	@echo "  skill:unlink     - Remove that symlink"
	@echo "  fmt              - Format code"
	@echo "  lint             - Run linter"
	@echo "  help             - Show this help"
