# Architecture

[Home](index.md) · [Overview](overview.md) · [Getting started](getting-started.md) · [Configuration](configuration.md) · [API reference](api-reference.md) · [Agent integration](agent-integration.md) · [Tracing](tracing.md) · **Architecture** · [Troubleshooting](troubleshooting.md) · [Development](development.md)

---

## System Diagram

```mermaid
graph TB
    subgraph "Input Sources"
        P1[Process 1]
        P2[Process 2]
        D1[Docker Container 1]
        D2[Docker Container 2]
        OTEL[OTEL Instrumented Apps]
    end
    
    subgraph "The Running Man"
        PW[Process Wrapper]
        DS[Docker Streamer]
        OTEL_REC[OTEL Receiver<br/>Port 4318]
        PARSER[Log Parser]
        BUFFER[(Ring Buffer<br/>30min / 50MB)]
        TRACE_STORE[(Trace Storage<br/>24h / 256MB, on disk)]
        API[API Server<br/>REST, Unix socket]
        TUI[TUI Viewer]
        
        P1 -->|stdout/stderr| PW
        P2 -->|stdout/stderr| PW
        D1 -->|log stream| DS
        D2 -->|log stream| DS
        OTEL -->|OTLP HTTP| OTEL_REC
        
        PW --> PARSER
        DS --> PARSER
        PARSER --> BUFFER
        OTEL_REC --> TRACE_STORE
        BUFFER --> API
        TRACE_STORE --> API
        BUFFER --> TUI
    end
    
    subgraph "Consumers"
        AGENT[AI Agent]
        USER[Developer]
        
        API -->|REST API| AGENT
        API -->|REST API| USER
        TUI --> USER
    end
```

## Components

### Process Wrapper (`internal/process`)

Spawns and monitors child processes, capturing their output.

- Executes via shell (`/bin/sh -c` or configured shell)
- Captures stdout/stderr without blocking
- Handles graceful shutdown (SIGINT, SIGTERM, SIGHUP), stopping processes in reverse
  config order
- Stops a process with SIGTERM to it and everything it started, then SIGKILL after 2
  seconds for whatever is left; a wait on the process returns once all of it is gone
  (see [How a process is stopped](configuration.md#how-a-process-is-stopped))
- Optional restart on crash (`restart_on_crash`)
- Preserves original command for display

### Container runtimes (`internal/runtime`)

Streams logs from the containers of Docker Compose services, through Docker or podman.

- Parses docker-compose.yml for service discovery
- Talks to one container runtime per instance through a `Runtime` interface: the Docker
  daemon, through the moby client, or podman, through its Docker-compatible REST API
- Streams container logs in real-time
- Reattaches to a container that restarts, and attaches to one that starts later
- Demultiplexes the stdout/stderr log format both runtimes use

### Log Parser (`internal/parser`)

Detects log formats and extracts structure.

**Formats supported:**
- **Python tracebacks** - Multi-line grouping with stack traces
- **JSON logs** - Field extraction (level, message, trace_id, etc.)
- **Plain text** - Heuristic level detection (ERROR, WARN, INFO)

**Level detection for plain text**, in order:

1. An explicit level in the text (`ERROR`, `[warn]`, `DEBUG:` …).
2. Unambiguous failure phrases that contain no level word at all — "address already in
   use", "permission denied", "connection refused", "command not found", "no such file or
   directory", "read-only file system", "segmentation fault" and similar. Without these a
   process could die with a perfectly clear message and be classified `info`.
   Deliberately conservative: phrases like "not found" on its own are excluded, because a
   web server logging a 404 is not an error and false positives make `/errors` useless.
3. **stderr raises the floor to `warn`**, not `error`. Many well-behaved tools write
   ordinary progress to stderr (npm, pip, webpack, git), so treating it as an error would
   flood `/errors`. `warn` means "visible if you look, not shouted about".
4. Otherwise `info`.

Separately, the process manager records a `Process "name" failed: exited with code N`
entry whenever a managed process exits non-zero. Process failures used to be printed only
to running-man's own stdout, so nothing about them reached the buffer and `/errors` could
be empty while a process sat there failed.

### Ring Buffer (`internal/storage`)

In-memory circular buffer with time and size limits.

- **Retention:** 30 minutes, 10,000 entries or 50MB (configurable)
- **Indexed by:** trace ID, for log/trace correlation; other filters scan
- **Thread-safe:** RWMutex for concurrent access
- **Eviction:** Drops oldest entries when full
- **Survives:** Application crashes (Running Man keeps running)

### API Server (`internal/api`)

REST endpoints for querying captured logs.

**Endpoints:**
- `GET /logs` - Query with filters (time, source, level, content)
- `GET /errors` - Recent errors with stack traces
- `GET /health` - System status, buffer stats
- `GET /processes` - Process status and exit codes

See [api-reference.md](api-reference.md) for full documentation.

### TUI (`cmd/running-man/tui.go`)

Interactive terminal UI built with Bubble Tea.

- Tab switching between log sources, plus Startup and Traces views
- Polls the API every 2 seconds
- Errors in red; agents' API calls in cyan
- Traces oldest first, opening on the newest; a waterfall detail view, then span and
  value levels

**Log window:** the TUI requests `/logs?source=NAME` with no `since`, so it shows the full
retention window rather than a recent slice. It always sends an explicit `limit`.

### OTEL Tracing (`internal/tracing`)

OpenTelemetry tracing support for distributed tracing.

**Components:**

1. **OTEL Receiver (`receiver.go`)**
   - OTLP HTTP receiver on port 4318 (configurable)
   - Supports both JSON and Protobuf formats
   - Handles trace ingestion from instrumented applications
   - Health endpoint for readiness checks

2. **Trace Storage (`storage.go`)**
   - Spans in memory and on disk (`.running-man/traces/`), so traces survive a restart
   - Default: 24 hours, 256MB or 50,000 spans, whichever binds first
   - Query capabilities by trace ID, service name, span name, status
   - Automatic correlation with logs via `trace_id` field

3. **Span Management (`span.go`)**
   - Span data structure with full OpenTelemetry attributes
   - Parent-child relationship tracking
   - Duration calculation and status mapping
   - Service name extraction from resource attributes

**Integration:**
- Processes can be automatically instrumented with OTEL when tracing is enabled
- Logs and traces are correlated via `trace_id` field
- Trace endpoints provide trace exploration capabilities

### Config System (`internal/config`)

YAML configuration with validation and defaults.

- **Auto-discovery:** Searches up directory tree for `running-man.yml`
- **Validation:** Schema validation with helpful error messages
- **CLI override:** Command-line flags take precedence
- **Defaults:** Sensible defaults for all settings

## Data Flow

### Log Processing Flow
```
1. Process outputs line
   ↓
2. Wrapper captures (via pipe)
   ↓
3. Parser detects format (Python/JSON/plain)
   ↓
4. Parsed entry → Ring Buffer stores
   ↓
5. API serves queries ← Agent queries the REST API
   ↓
6. TUI polls API ← Developer views
```

### Trace Processing Flow
```
1. Instrumented app sends trace via OTLP
   ↓
2. OTEL Receiver processes and validates
   ↓
3. Spans → Trace Storage stores
   ↓
4. API serves trace queries ← Agent queries the REST API
   ↓
5. Logs and traces correlated via trace_id
```

### Agent Integration Flow
```
1. Agent reads the instance marker or probes GET /health
   ↓
2. Agent discovers the surface via GET / or /openapi.yaml
   ↓
3. Agent queries /logs, /errors, /processes, /traces
   ↓
4. API reads the ring buffer / trace storage
   ↓
5. Results returned as JSON
```

## Extension points

### Agent-Facing API (`internal/api/server.go`)

The REST API is the agent-facing interface. It is self-describing: `GET /` lists every
endpoint and `/openapi.yaml` serves the OpenAPI specification.

**Logs:** `/logs` (filters: `since`, `level`, `source`, `contains`, `exclude`, `limit`),
`/errors`

**Processes:** `/processes`, `/processes/{name}`, `/processes/{name}/restart`,
`/processes/stop-all`

**Traces (when OTEL enabled):** `/traces` (filters: `since`, `service`, `span_name`,
`status`, `limit`), `/traces/{id}`, `/traces/{id}/spans/{span_id}`, `/traces/{id}/logs`

**System:** `/health`, `/`, `/openapi.yaml`

**Access control:** no authentication. The API is a Unix socket in the project, mode
0600, so only the same user on the same machine reaches it — see
[network exposure](api-reference.md#network-exposure).

### Agent Integration Patterns

**Common Workflows:**
1. **Error investigation:** `GET /errors?since=10m` → `GET /logs?source=NAME&since=5m` for context
2. **Startup debugging:** `GET /processes` → `startup_error` and `exit_code`, then
   `GET /logs?source=NAME` for the process's own output
3. **Process monitoring:** `GET /processes` → `GET /processes/{name}` for specifics
4. **System health:** `GET /health` for buffer and span stats, uptime and identity

**Safety Features:**
- Process names validated; an unknown name is a 404 listing the real ones
- Local-only access by construction (Unix socket, mode 0600)

## File Structure

```
the_running_man/
├── cmd/running-man/          # CLI entry point + TUI
│   ├── main.go              # Command parsing, orchestration
│   └── tui*.go              # Bubble Tea viewer
│
├── internal/
│   ├── api/                 # HTTP server on a Unix socket, REST endpoints
│   ├── config/              # YAML schema, loading, validation
│   ├── docker/              # Compose parsing, log streaming, readiness
│   ├── health/              # Healthchecks for depends_on
│   ├── instance/            # Instance marker
│   ├── parser/              # Format detection, extraction
│   ├── process/             # Wrapper, manager, startup order
│   ├── storage/             # Ring buffer implementation
│   ├── termout/             # Terminal output under the TUI
│   └── tracing/             # OTLP receiver, span storage on disk, traces API
│
├── docs/                    # Documentation
└── running-man.yml          # Example configuration
```

## Technology Choices

- **Language:** Go (fast, great concurrency, easy distribution)
- **HTTP:** Standard library (`net/http` ServeMux)
- **Docker:** moby/moby/client and moby/moby/api
- **TUI:** Bubble Tea framework
- **Config:** gopkg.in/yaml.v3
- **Storage:** Logs in memory (slices + sync.RWMutex); spans in memory and in JSON-lines
  segment files
- **Tracing:** OTLP protobuf messages (go.opentelemetry.io/proto/otlp); no OpenTelemetry SDK
- **Protocol Buffers:** google.golang.org/protobuf

---

See [implementation-history.md](implementation-history.md) for roadmap and future architecture.
