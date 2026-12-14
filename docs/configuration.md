# Configuration Guide

[Home](index.md) · [Overview](overview.md) · [Getting started](getting-started.md) · **Configuration** · [API reference](api-reference.md) · [Agent integration](agent-integration.md) · [Tracing](tracing.md) · [Architecture](architecture.md) · [Troubleshooting](troubleshooting.md) · [Development](development.md)

---

The Running Man supports comprehensive configuration through YAML files, CLI flags, and environment variables.

## Configuration File

### File Location

Running Man automatically searches for configuration files in this order:

1. Path specified by `--config` flag
2. `running-man.yml` in the current directory
3. `running-man.yml` in each parent directory in turn, up to the filesystem root

There is no user-level configuration file.

An unknown key is an error at startup, naming the key and its line -- a misspelt key, or one
from another tool, would otherwise silently do nothing:

```
Error loading config: failed to parse config file ./running-man.yml: yaml: unmarshal errors:
  line 4: field shell not found in type config.ProcessConfig
```

### Example Configuration

```yaml
# running-man.yml
processes:
  - name: backend
    type: api
    description: "Python API server"
    command: python server.py
    args: ["--port", "8080"]
    restart_on_crash: true

  - name: frontend
    type: web
    description: "React frontend with Vite"
    url: http://localhost:5173
    command: npm run dev
    # Shell features work! Use cd, &&, pipes, etc.

docker_compose: ./docker-compose.yml

retention: 30m
max_entries: 10000
max_bytes: 52428800

shell: /bin/sh

tracing:
  enabled: true
  port: 4318
  max_spans: 50000
  max_span_age: 24h
  max_span_bytes: 268435456
```

## Configuration Options

### Processes Configuration

#### `processes` (array)
List of processes to run and manage. They are started in the order listed, and
`/processes` reports them in that order. A process is started without waiting
for the one before it to be ready, so list order is a sequence, not a dependency:
to make one process wait for another, use `depends_on` (see
[Dependencies and healthchecks](#dependencies-and-healthchecks)).

**Each process supports:**
- `name` (string, required): Unique identifier for the process
- `type` (string, optional): Process type (web, api, worker, database, cache, etc.)
- `description` (string, optional): Free-text description of the process
- `url` (string, optional): URL for web applications (e.g., http://localhost:3000)
- `command` (string, required): Command to execute
- `args` (array of strings, optional): Command arguments
- `restart_on_crash` (boolean, optional): Auto-restart on non-zero exit (default: `false`)
- `interval` (string, optional): Interval for recurring execution (e.g., "30s", "1m", "5m", "1h"). Must be **positive** — a zero or negative interval is rejected at startup.
- `depends_on` (array of strings, optional): Processes and Compose services that must be **ready** before this process starts. See [Dependencies and healthchecks](#dependencies-and-healthchecks).
- `healthcheck` (object, optional): How to tell this process is ready, for the processes that depend on it. One of `port`, `http` or `log`, plus an optional `timeout`.

**Example:**
```yaml
processes:
  - name: api-server
    type: api
    description: "Go REST API server"
    command: go run cmd/api/main.go
    args: ["--port", "3000"]
    restart_on_crash: true

  - name: frontend
    type: web
    description: "React frontend with Vite"
    url: http://localhost:5173
    command: npm run dev

  - name: worker
    type: worker
    description: "Background job processor"
    command: cd workers && python worker.py

  # Recurring processes (run at specified intervals)
  - name: health-check
    description: "Health check that runs every minute"
    command: ./scripts/check-health.sh
    interval: 1m  # Run every minute

  - name: db-backup
    description: "Hourly database backup"
    command: ./scripts/backup-db.sh
    interval: 1h  # Run every hour
```

#### Recurring Processes

Processes with an `interval` field run repeatedly at the specified interval until The Running Man is stopped.

**Features:**
- **Immediate execution**: Runs immediately when started, then at each interval
- **Log capture**: All output is captured and available via logs/API
- **Independent runs**: Each execution is independent (no state between runs)
- **Error handling**: Failed executions don't stop the recurring schedule

**Supported interval formats:**
- `30s` - 30 seconds
- `1m` - 1 minute
- `5m` - 5 minutes
- `1h` - 1 hour
- `24h` - 24 hours

**Use cases:**
- Health checks and monitoring scripts
- Scheduled backups
- Periodic data synchronization
- Cron-like tasks without cron
- Regular maintenance scripts

**Note**: Recurring processes run forever until The Running Man is stopped. They don't participate in the normal process wait/exit logic.

#### How a process is stopped

On a restart, on `POST /processes/stop-all` and when Running Man quits, a process is sent
`SIGTERM`, and so is everything it started: its process group, and any descendant that has
left the group. They have **2 seconds** to exit. Whatever is still running then is sent
`SIGKILL`, whether or not the process itself has already gone.

- A restart starts the new run only once the old one and its descendants are gone, so
  the new run does not find its port still held by an old worker. It therefore takes as
  long as the process takes to shut down, up to 2 seconds.
- Running Man does not exit until the processes it stopped are gone.
- Each process is signalled once. A server that treats a second signal as "stop now"
  gets its clean shutdown.

**Not covered:** a process that both started its own session and outlived the parent that
started it (a daemon) before the stop. Nothing ties it to the process any longer, so it is
not signalled. The grace period is not configurable.

**Changed:** a process used to be sent `SIGKILL` within milliseconds of its `SIGTERM`, so
no shutdown handler ever finished.

#### Dependencies and healthchecks

A process can wait for other processes, or for Compose services, to be **ready** before it
starts. Readiness is declared once, on the thing being depended on, as a **healthcheck**;
the process that waits names it in `depends_on`.

```yaml
processes:
  - name: backend
    command: uv run uvicorn app:app --port 8000
    depends_on: [postgres, redis]       # Compose services
    healthcheck:
      log: "Application startup complete"
      timeout: 90s

  - name: frontend
    command: npm run dev
    depends_on: [backend]               # a process

docker_compose:
  files: [docker-compose.yml]
  # For Compose services without a healthcheck of their own. postgres has one in
  # docker-compose.yml, so it is not listed here.
  healthchecks:
    redis:
      port: 6379
```

**Healthchecks.** Exactly one of:

| check | ready when |
|---|---|
| `port: 8000` | a TCP connection to `localhost:8000` succeeds **and stays open**. A connection closed at once does not count: Docker listens on a published port as soon as the container exists, before anything inside does, and hangs up when it finds nothing. |
| `http: http://localhost:8000/health` | a `GET` returns any **2xx**. Redirects are not followed; a 3xx is not ready. |
| `log: "Application startup complete"` | a line from the **current run** contains the text (case-sensitive substring). For a Compose service, lines from before the container last started do not count. |

`timeout` is how long the check has to pass, as a duration; the default is `60s`. A slow
starter -- a JVM, a database restoring a snapshot -- needs more.

A **Compose service** is ready when Docker reports it `healthy`, if its Compose file defines
a `healthcheck`. Otherwise give it one under `docker_compose.healthchecks`, keyed by service
name. Declaring one in both places is refused as ambiguous. A healthcheck defined only in
the image (a Dockerfile `HEALTHCHECK`) is not visible to Running Man, so such a service also
needs one under `docker_compose.healthchecks`.

**Startup.** Processes without dependencies start at once, as before. Each process with
`depends_on` starts the moment every dependency is ready -- nothing else waits for it, and
the TUI is up throughout, on a **Startup** tab showing what is ready, what is waiting on
what, and the latest lines from each. Once everything is up it hands over to the logs.

**When a dependency never becomes ready**, startup goes no further: nothing still waiting is
started, and each such process is reported `blocked`, with the reason. What is already
running keeps running -- its output is usually the explanation -- and the failure is in
`/errors`. Fix the cause, then quit and run again; nothing is retried. In headless mode the
failure is printed, and `--keep-alive` applies as for any failed process.

**Refused before anything starts:**

- a name in `depends_on` that is neither a process nor a Compose service
- a dependency cycle, or a process depending on itself
- depending on a recurring (`interval`) process, or giving one a healthcheck
- depending on a Compose service that no active profile starts
- a name that is both a process and a Compose service
- **anything depended on that has no healthcheck**

Every problem is listed at once.

**Statuses.** In `/processes`, a process waiting on dependencies is `pending`; one running
whose own healthcheck has not yet passed is `starting`; one that will never start because
a dependency failed is `blocked`, with `startup_error` saying why. Compose services that are
depended on are listed under `dependencies`, each `pending`, `checking`, `ready` or `failed`.

**Not covered:** restarting a dependent when a dependency restarts later; and
`POST /processes/{name}/restart`, which starts a process at once without waiting.

### Docker Integration

#### `docker_compose` (string, optional)
Path to Docker Compose file. Running Man will:
- Parse the compose file to discover services
- Stream logs from all containers, including those with `tty: true`. On attach it replays
  up to `retention` of each container's existing log, so what happened just before you
  started Running Man is there too. Replayed lines keep the time Docker recorded for them,
  so `since` filters treat them by when they were written, not when they were read.
- Show each service in TUI tabs
- Follow containers that start after it attached: a restart, a container recreated by
  `docker compose up`, or a service that was not running at startup. A restarted container
  is replayed from the start of its new run, so nothing from the previous run is captured
  twice.

**Example:**
```yaml
docker_compose: ./docker-compose.yml
```

#### Structured form

For projects with profiles, several Compose files, or a project name that is not the
directory name:

```yaml
docker_compose:
  files:
    - docker-compose.yml
    - docker-compose.override.yml   # equivalent to repeated -f; later files win
  profiles: [api, workers]
  project_name: myproject
  env_file: .env
  start: ask                        # ask | never | always
  start_timeout: 5m                 # how long to wait for containers (default: 30s)
  healthchecks:                     # for services processes depend on
    redis: {port: 6379}
```

| Key | Meaning |
|---|---|
| `files` | Compose files in order. Merged by service name, later files winning. |
| `profiles` | Active Compose profiles. Services gated behind an inactive profile are not expected, and are reported as "not watched" rather than silently ignored. |
| `project_name` | Overrides the project name. Rarely needed — the compose file's own `name:` is honoured (see below). **Set this if you use `docker compose -p` or `COMPOSE_PROJECT_NAME`**, neither of which Running Man can see. |
| `env_file` | Passed to Compose as `--env-file`. |
| `start` | What to do when some or all services are not running: `ask` (default), `never`, `always`. |
| `start_timeout` | How long to wait for containers to appear after starting the stack (default: `30s`). Raise it for a stack that brings up a database, migrates it, then starts services behind that. |
| `healthchecks` | Healthchecks for Compose services that processes depend on, keyed by service name, for services whose Compose file has none. See [Dependencies and healthchecks](#dependencies-and-healthchecks). |

The plain string form is still valid and equivalent to `files: [path]`.

#### The project name

Container discovery filters on the `com.docker.compose.project` label, so Running Man has
to arrive at the same project name Compose does. A mismatch finds nothing at all, and
Running Man reports a stack that is not running and offers to start one that already is.

It resolves the name the way Compose does, highest precedence first:

1. `project_name` in the config, or `--compose-project`
2. the top-level `name:` in the compose file (the last file that sets one, when several are
   layered)
3. the name of the directory containing the first compose file, lowercased

```yaml
# docker-compose.yml
name: duet        # a stack in ~/Code/eureka whose project is "duet", not "eureka"
```

**`COMPOSE_PROJECT_NAME` is not consulted.** Compose ranks it above the file's `name:`, but
it reaches Compose through the environment or an `.env` file that Running Man does not
read. If you set it, set `project_name` to match.

Running Man prints the name it settled on at startup, which is the fastest way to check:

```
Docker Compose: docker-compose.yml
  project: duet
  services: db, denodo, jaeger, keycloak
```

#### Offering to start the stack

When no containers are running, Running Man offers to start them:

```
[running-man] No containers are running for Compose project "myproject".
[running-man] Running Man can start it for you:

    docker compose -f docker-compose.yml --profile api up -d

[running-man] The stack is yours: it will be left running when running-man exits.
[running-man] Start it now? [y/N]
```

**Running Man does not manage your stack.** It offers to start it and then monitors the
logs. There is no teardown: whatever it starts is left running when you quit, exactly as
if you had run `docker compose up -d` yourself. The exact command is always shown before
anything happens.

`ask` requires a terminal to answer, so in CI or when output is piped it behaves as
`never` and reports that the stack is not running. Use `start: always` or
`--compose-start=always` to start without asking.

After starting, Running Man waits up to `start_timeout` (30s by default) for the first
container to appear, then reports that none did and suggests `docker compose ps`. A stack
that has to bring up a database, run migrations and only then start the services behind
them will exceed that — give it a `start_timeout` that covers a cold start.

When **part** of the stack is running, Running Man offers to start just the missing
services, by the same `start` setting, and without touching what is running:

```
[running-man] 4 services in Compose project "duet" are not running: db, jaeger, keycloak, vault
[running-man] Running Man can start just those, leaving the running ones alone:

    docker compose -f docker-compose.yml --profile denodo up -d --no-recreate db jaeger keycloak vault

[running-man] They will be left running when running-man exits.
[running-man] Start them now? [y/N]
```

`--no-recreate` means a running container is never replaced, even if its configuration has
changed since it started. A one-shot service whose container exited cleanly — a migration,
a seed job — counts as done, not missing, so it does not trigger the offer on every run.
If the missing services have not all appeared within `start_timeout`, Running Man says
which, and carries on watching what is running.

Remember that a profile **adds** services: with `profiles: [denodo]`, the services with no
profile are expected too, as with `docker compose --profile denodo up`.

**Compose CLI:** prefers `docker compose` (v2), falling back to the standalone
`docker-compose` binary.

**Limitation:** `${VAR}` interpolation inside the Compose file is not performed. Only
service names and their `profiles` are read, which are rarely interpolated.

### API Configuration

**There is no API port key.** The API is served on a Unix socket at
`.running-man/api.sock` inside the project, so there is nothing to configure: the path is
derived from the project directory. A project nested too deeply for a Unix socket path
gets one under the temp directory instead; `.running-man/instance.json` records which. See
[Network exposure](api-reference.md#network-exposure).

`api_port` was removed. A config that still sets it is **rejected at startup** with a
message naming the replacement, rather than the generic unknown-key error: quietly
disregarding it would leave you believing you had moved a port that no longer exists.

### Log Retention

#### `retention` (duration string, optional)
How long to keep logs in memory (default: `30m`). Must be **positive** — a zero or
negative retention is rejected at startup, since it would discard every log entry the
moment it arrived.

**Supported formats:**
- `30s` - 30 seconds
- `5m` - 5 minutes
- `1h` - 1 hour
- `24h` - 24 hours

**Example:**
```yaml
retention: 1h
retention: 24h
```

#### `max_entries` (integer, optional)
Maximum number of log entries to keep (default: `10000`).

**Example:**
```yaml
max_entries: 5000
max_entries: 20000
```

#### `max_bytes` (integer, optional)
Maximum total bytes of logs to keep (default: `52428800` = 50MB).

**Example:**
```yaml
max_bytes: 10485760  # 10MB
max_bytes: 1073741824  # 1GB
```

### Shell Configuration

#### `shell` (string, optional)
Shell to use for process execution (default: `/bin/sh`).

Allows you to use shell-specific features:
- `/bin/sh` - POSIX shell (default)
- `/bin/bash` - Bash with arrays, `[[ ]]`, etc.
- `/bin/zsh` - Zsh with advanced globbing
- `/usr/bin/fish` - Fish shell

**Example:**
```yaml
shell: /bin/bash
shell: /bin/zsh
```

### Container Runtime

#### `runtime` (string, optional)
Which **container runtime** Running Man talks to: where it finds the Compose stack's
containers, reads their logs and events, and whose Compose CLI it offers to start the
stack with (see [Glossary](../GLOSSARY.md)).

- `docker` (default) — the Docker daemon, found through `DOCKER_HOST` or the active
  `docker context`. Docker Desktop and Colima are both this.
- `podman` — podman, through its Docker-compatible API. See [Podman](podman.md).

**Example:**
```yaml
runtime: podman
```

Any other value is refused at startup. One instance talks to one runtime.

Override at invocation:
```
running-man run --runtime=podman
```

### OpenTelemetry Tracing

#### `tracing` (object, optional)
OpenTelemetry tracing configuration.

**Sub-fields:**
- `enabled` (boolean): Enable/disable tracing (default: `true`). **Removing the `tracing:`
  block does not disable tracing** — absence means the default applies. Set `enabled: false`.
- `port` (integer): OTLP HTTP receiver port (default: `4318`). Other collectors default to
  4318 as well — Arize Phoenix, the OpenTelemetry Collector, Jaeger — so change this if one
  of them is already running. Left unset, a taken 4318 moves the receiver to the next free
  port; set, a conflict fails at startup instead of quietly using another port.
- `max_spans` (integer): Maximum spans to store (default: `50000`)
- `max_span_age` (duration): How long to keep spans (default: `24h`). Must be **positive**.
  Far longer than log `retention`, because a trace is often compared with one from hours
  later, to confirm a fix.
- `max_span_bytes` (integer): Maximum total bytes of spans to keep (default: `268435456` =
  256MB). Usually the limit that binds: a span from an LLM call, carrying the whole
  conversation, can be hundreds of KB. A span is counted by the bytes of its strings (IDs,
  names, attribute and event keys and values). A single span larger than the limit is
  still kept, on its own.
- `persist` (boolean): Keep spans on disk, so traces survive a restart (default: `true`).
  See [Traces across restarts](tracing.md#traces-across-restarts). Set `false` for a
  project whose span contents (prompts, SQL, data) should not be written anywhere.

Whichever of the three limits binds first evicts the oldest spans, from memory and from
disk alike. `/health` reports what is held against them under `traces`.

**Example:**
```yaml
tracing:
  enabled: true
  port: 4321  # If 4318 is occupied
  max_spans: 5000
  max_span_age: 1h
  max_span_bytes: 104857600  # 100MB
```

## Environment variables Running Man reads

| Variable | Effect |
|---|---|
| `RUNNING_MAN_DEBUG` | Any non-empty value turns on diagnostics: Bubble Tea's own trace to `.running-man/tui-debug.log`, and the per-request OTLP lines that are otherwise suppressed. Off by default because they are verbose — the receiver logs one line per span batch from every instrumented process. |
| `DOCKER_HOST`, `DOCKER_CONTEXT` | Where to find the Docker daemon, read before falling back to the Docker CLI's context. |

Crash reports are written to `.running-man/crash.log` without needing a variable
set. See [Troubleshooting](troubleshooting.md#the-tui-quit-on-its-own).

## Environment Variable Substitution

Environment variables can be used in configuration values. Who replaces them depends on
the value.

### In `command` and `args`: the shell

Running Man hands a command to the [shell](#shell-configuration) exactly as written, and
the shell expands it. A process starts with Running Man's own environment, so everything
exported where `running-man` was started is there to use.

```yaml
processes:
  - name: backend
    command: python server.py --port ${PORT:-8000}
    # Uses PORT, defaults to 8000

  - name: app
    command: cd $PROJECT_DIR && python main.py

  - name: sizes
    command: du -sk ./data/* | awk '{print $1}'
    # $1 is awk's; the single quotes keep the shell away from it
```

The syntax is therefore the shell's, and so are its rules:

- `$VAR`, `${VAR}` and `${VAR:-default}` work in `/bin/sh`, bash and zsh. An unset
  variable with no default is the empty string.
- Nothing inside single quotes is expanded.
- The shell's own parameters and variables are untouched: `$1`, `$?`, `$$`, a loop's `$f`.
- fish has no `${VAR:-default}`. With `shell: /usr/bin/fish`, write fish.
- With [tracing](#opentelemetry-tracing) on, a process's `OTEL_*` variables are the ones
  Running Man sets, not any it inherited.

`/processes` and the TUI show the command as written, not as expanded.

> **Changed.** Running Man used to expand `command` and `args` itself, before the shell
> saw them. Anything the environment did not define became an empty string, the shell's
> own parameters included: `awk '{print $1}'` ran as `awk '{print }'`. If a command relied
> on a variable inside single quotes being replaced, or uses `${VAR:-default}` under fish,
> it needs changing.

### In `shell` and `docker_compose`: Running Man

No shell reads these, so Running Man expands them when it loads the file: `shell`, and
under `docker_compose` the file paths, `project_name` and `env_file`.

- `${VAR}` or `$VAR` - the environment variable `VAR`, or the empty string if it is unset
- `${VAR:-default}` - `default` if `VAR` is unset or empty

```yaml
docker_compose: ${DOCKER_COMPOSE_PATH:-./docker-compose.yml}
shell: ${RM_SHELL:-/bin/sh}
```

## CLI Flags

CLI flags override configuration file values.

### Basic Flags
```bash
# Run processes
running-man run --process "python server.py"

# Multiple processes
running-man run \
  --process "python server.py" \
  --process "npm run dev"

# Docker Compose
running-man run --docker-compose ./docker-compose.yml

# Configuration file
running-man run --config my-config.yml
```

### Overriding config from the command line

Only some settings have flags. Everything else is configuration-file only — there are no
`--retention`, `--shell`, `--max-entries`, `--max-bytes`, `--max-spans` or `--max-span-age`
flags, despite earlier versions of this page claiming otherwise.

```bash
# Headless mode, for CI
running-man run --no-tui

# Tracing
running-man run --tracing=false
running-man run --tracing-port 4321
```

### Complete flag reference

Every flag `running-man run` accepts:

| Flag | Description | Default |
|------|-------------|---------|
| `--config PATH` | Path to configuration file | auto-discover |
| `--process "CMD"` | Process to run (repeatable) | - |
| `--docker-compose PATH` | Compose file (replaces the configured list) | - |
| `--compose-profile NAME` | Active Compose profile (repeatable or comma-separated) | - |
| `--compose-project NAME` | Compose project name | directory name |
| `--compose-start MODE` | When the stack is down: `ask`, `never`, `always` | `ask` |
| `--compose-start-timeout DURATION` | How long to wait for containers after starting the stack | `30s` |
| `--runtime NAME` | Container runtime: `docker` or `podman` | `docker` |
| `--no-tui` | Run headless (no TUI) | false |
| `--keep-alive MODE` | After a failure in headless mode: `auto`, `always`, `never` | `auto` |
| `--tracing` | Enable OpenTelemetry tracing | true |
| `--tracing-port PORT` | OTLP receiver port | 4318 |

Settings with **no flag** — use `running-man.yml`: `retention`, `max_entries`,
`max_bytes`, `shell`, and everything under `tracing:` except port and enablement.

`version` and `help` are subcommands, not flags:

```bash
running-man version
running-man help
```

### Keeping logs after a crash

The ring buffer is in memory, so when Running Man exits its logs are gone. In headless
mode that used to happen the moment the last process exited — destroying exactly the
logs that explain a crash.

`--keep-alive` controls what happens after a process exits non-zero in headless mode:

| Mode | Behaviour |
|---|---|
| `auto` (default) | Keep serving logs **only when stdout is a terminal**, i.e. when someone is plausibly watching. In a pipe or a CI job, exit immediately. |
| `always` | Always keep serving. Requires Ctrl+C to quit. |
| `never` | Always exit immediately, even interactively. |

The `auto` default exists because the two needs conflict: interactively you want the logs
to survive the crash, but in CI a process that never exits would hang the job on the very
failure it is meant to report.

Headless mode **exits non-zero** when any managed process fails, in every mode.

## Configuration Examples

### Basic Development Setup
```yaml
# running-man.yml
processes:
  - name: api
    type: api
    description: "Go API server"
    command: go run cmd/api/main.go
    restart_on_crash: true

  - name: frontend
    type: web
    description: "React frontend"
    url: http://localhost:3000
    command: npm run dev

  - name: database
    type: database
    description: "PostgreSQL database"
    command: docker-compose up postgres

retention: 1h
shell: /bin/bash
```

### Microservices with Tracing
```yaml
# running-man.yml
processes:
  - name: gateway
    type: api
    description: "API Gateway"
    command: go run services/gateway/main.go

  - name: users
    type: api
    description: "User service"
    command: python services/users/main.py

  - name: products
    type: api
    description: "Product catalog service"
    command: node services/products/index.js

  - name: orders
    type: api
    description: "Order processing service"
    command: python services/orders/main.py

docker_compose: ./infra/docker-compose.yml

tracing:
  enabled: true
  max_spans: 20000
  max_span_age: 1h

retention: 2h
```

### CI/CD Pipeline
```yaml
# .github/running-man.yml
processes:
  - name: tests
    command: pytest tests/ --cov=app --cov-report=html

  - name: lint
    command: black --check . && isort --check . && flake8 .

  - name: build
    command: docker build -t myapp:latest .

retention: 10m  # Shorter for CI runs
max_entries: 1000
```

Run it with `running-man run --no-tui`: headless mode is a flag, not a configuration key.

### Environment-Specific Configuration
```yaml
# running-man.yml
processes:
  - name: app
    command: python main.py --env ${ENVIRONMENT:-development}
    args:
      - "--port"
      - "${PORT:-8000}"
      - "--debug"
      - "${DEBUG:-false}"

# Use different configs per environment
# ENVIRONMENT=production running-man run
# ENVIRONMENT=staging running-man run
```

## Configuration Precedence

Running Man uses this precedence order (highest to lowest):

1. **CLI flags** - Direct command-line arguments
2. **Configuration file** - YAML configuration, with any
   [environment variables](#environment-variable-substitution) in its values
3. **Defaults** - Built-in default values

### Example
```bash
# CLI flag overrides config file
running-man run --compose-start never   # even if config says start: ask

# Environment variable in a command
export PORT=3000
running-man run
# A command with ${PORT:-8000} is run with 3000
```

## Validation

Running Man validates configuration with helpful error messages:

### Common Validation Errors
```yaml
# Error: Missing required field
processes:
  - command: python app.py  # Missing 'name'

# Error: Invalid duration
retention: 30  # Should be '30s', '30m', etc.

# Error: removed key
api_port: 9000  # No longer supported; the API is a Unix socket
```

A `docker_compose` file that does not exist passes validation, and fails afterwards, when
the Compose files are parsed.

### Checking your configuration

There is no dry-run, no `validate` subcommand and no verbosity flag — earlier versions of
this page described all three. Configuration is validated when Running Man starts, before
any process is launched, and errors name the offending key:

```
Error loading config: invalid config in ./running-man.yml: process 'bad' has a
non-positive interval '-1m': recurring processes need a positive interval such
as "30s" or "1m"
```

To see what Running Man resolved, start it and read the banner and the startup lines: they
report the API socket path, the Compose project, files and profiles, the services being
watched, and which are not.

## Multiple Configuration Files

`--config` takes one file; given twice, the last one wins and nothing is merged. Use
`${VAR:-default}` in values (see [Environment Variable Substitution](#environment-variable-substitution))
to vary one file between environments.

## Configuration Tips

### 1. Use Environment Variables for Secrets
```yaml
# Don't hardcode secrets
processes:
  - name: app
    command: python app.py --db-url ${DATABASE_URL}
```

### 2. Default Values for Flexibility
```yaml
processes:
  - name: app
    command: python app.py --port ${PORT:-8000} --workers ${WORKERS:-4}
```

### 3. Shell-Specific Configuration
```yaml
shell: /bin/bash

processes:
  - name: complex
    command: |
      cd /app && \
      source venv/bin/activate && \
      python -m uvicorn app:app --host 0.0.0.0 --port 8000
```

### 4. Conditional Configuration
```yaml
# Use different commands based on environment
processes:
  - name: app
    command: |
      if [ "$ENVIRONMENT" = "production" ]; then
        gunicorn app:app
      else
        python -m uvicorn app:app --reload
      fi
```

## Common Issues

### Configuration File Not Found
```bash
# Error: No configuration file found
# Solution: Create running-man.yml or use --process flags
running-man run --process "python app.py"
```

### Permission Denied
```bash
# Error: Permission denied for shell
# Solution: Use absolute path or check permissions
shell: /usr/bin/bash  # Instead of /bin/bash
```

### Port Conflicts
```bash
# Error: Address already in use (only for a port you named)
# Solution: Name a free port, or leave it unset to take the next free one
tracing:
  port: 4321
```

### Invalid Duration Format
```yaml
# Error: Invalid duration '30'
# Solution: Use proper duration format
retention: 30m  # Correct
retention: 30   # Incorrect
```

## Related Documentation

- [getting-started.md](getting-started.md) - Getting started guide
- [tracing.md](tracing.md) - OpenTelemetry configuration
- [api-reference.md](api-reference.md) - API configuration reference
- [troubleshooting.md](troubleshooting.md) - Troubleshooting configuration issues

---

*Need help?* Check the example [running-man.yml](https://github.com/elbeanio/the_running_man/blob/main/running-man.yml) file or file an issue on [GitHub](https://github.com/elbeanio/the_running_man/issues).