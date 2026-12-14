# Glossary

The locked vocabulary for The Running Man — the words used in the config, the code, the
TUI, the API and the docs. One word per concept, one concept per word.

If you need a name for something new, check here first and add it here when it ships.

---

The Running Man is a per-project process runner with a memory. You describe your
project's **managed processes** in `running-man.yml`, start an **instance**, and it
spawns them and captures every line they emit — along with **container** logs and OTLP
**spans** — into a single **ring buffer**. Every producer is a **source**; the **TUI**
gives you a tab per source, and the **REST API** serves the same data to a coding agent,
so the developer and the agent are looking at the same run.

---

## The tool and its lifetime

- **The Running Man** — the project. Written `running-man` as a command, binary or config
  filename; "The Running Man" in prose. Never "Runner" or "RM".
- **Instance** — one Running Man process supervising one project directory. Started by
  `running-man run`. The unit that owns the **ring buffer**, the **REST API** and the
  **OTLP receiver**.
  *("Session" is reserved — see below. An instance is not a session.)*
- **Session** — **reserved, and not used for Running Man's own lifetime.** In this project
  "session" means either a coding agent's conversation, or a POSIX session
  (`Setsid` in `process/wrapper.go`, used to kill whole process trees). Use **instance**
  for a Running Man run.
- **Instance marker** — `.running-man/instance.json`, written while an instance is live so
  an agent can cheaply discover it and see what is already running. Holds only **stable**
  facts (API URL, pid, configured processes, curl hints); live state comes from
  `/processes`, so the marker cannot drift out of date about status or ports. Removed on
  clean exit; if it exists but `/health` does not answer, it is stale and can be ignored.

## Running things

- **Managed process** — a process Running Man started from a `processes:` entry and can
  restart. Distinct from a **container**, which Running Man attaches to but never starts.
- **Recurring process** — a **managed process** with an `interval`, re-run on a timer
  rather than supervised as long-lived. Recurrence is determined **only** by `interval`
  being set.
- **Process type** — the `type:` field (`web`, `api`, `worker`, `database`, `cache`).
  **Descriptive metadata only** — it is exposed on the API for humans and agents to read
  and never changes behaviour. `type: recurring` is not a thing; see **recurring process**.
- **Observed port** — a TCP port a **managed process** (or any of its descendants) is
  listening on, reported in `/processes`. *Observed* because nothing in the config records
  a port: it is read from the OS, so it is a strong hint rather than a guarantee — a
  process that has just started may not have bound yet.
- **Status** — a managed process's state: `running`, `stopped`, `failed` or `waiting`.
  Carries an **exit code** (`-1` while running). **Waiting** applies only to a **recurring
  process** between runs whose last run succeeded — distinct from `stopped`, which would
  read as "down", and from `running`, which would be untrue.
  Three more come from **dependencies**: **pending** (not started; a dependency is not
  **ready**), **starting** (running, its own **healthcheck** not yet passed) and
  **blocked** (will not start: a dependency never became ready and startup stopped).
  *Pending* is not *waiting*, which stays reserved for recurring processes.
- **Startup error** — `startup_error` in `/processes`: why startup stopped at a process.
  On a **blocked** process, the dependency that never became ready; on a running one,
  that its own healthcheck did not pass in time.
- **Restart on crash** — the `restart_on_crash` flag: respawn a managed process when it
  exits non-zero. Not used for **recurring processes**, which re-run on schedule anyway.
- **Dependency** — a **managed process** or **Compose service** named in another managed
  process's `depends_on`. A **hard** dependency: the dependent does not start until the
  dependency is **ready**, and if it never becomes ready, startup goes no further. A
  recurring process cannot be one.
- **Healthcheck** — how Running Man tells that a **dependency** is **ready**: one of
  `port` (a TCP connect succeeds), `http` (a 2xx response) or `log` (a line of the current
  run contains the text), with a `timeout`. Declared once, on the thing depended on --
  `healthcheck:` on a process, the service's own Compose healthcheck, or
  `docker_compose.healthchecks` for a service without one. One word, as in Compose.
- **Ready** — a **dependency** whose **healthcheck** has passed. Distinct from `running`:
  a process is running as soon as it starts, and ready only once its healthcheck passes.
- **Wrapper** — internal: the object owning one managed process's OS handle and output
  capture (`ProcessWrapper`). Not a user-facing term.

## Capture

- **Source** — anything that feeds lines or spans into the **ring buffer**. Every entry
  has a source, identified by name. Sources are what the **TUI** tabs between.
- **Source type** — what kind of producer a source is: `process`, `container`, `system`,
  `traces` or `otlp`. Distinct from **process type**, which is free-text metadata about a
  managed process; source type is a closed set used by the buffer and the TUI. `container`
  is a container of either **container runtime**; it was `docker` before podman was one.
- **OTLP source** — log records POSTed to the OTLP receiver's `/v1/logs`, typically from a
  browser, which has no stdout to capture. Distinct from a **managed process**: the source
  name and timestamp come from the sender, so an `otlp` entry is *not* evidence of its own
  origin. Grouped with processes in the **TUI**, being application output either way.
- **System source** — the source named for Running Man's own output. Its own logs are
  captured alongside everything else, so a startup failure is visible in the same place.
- **Traces source** — spans arriving over OTLP, treated as a data source for the ring
  buffer like any other. Traces are a source even though they are not log lines.

## Log data

- **Log entry** — one captured line, parsed: **timestamp**, **level**, **source**, source
  type, **message**, **raw**, optional **stacktrace** and **trace ID**.
- **Level** — `debug`, `info`, `warn` or `error`. **The single authority on whether an
  entry is an error**; `/errors` selects on it. A line that **states its own level**
  (`INFO:`, `- WARNING -`, `level=error`, `[debug]`) is that level, whatever words follow;
  otherwise it is judged by keywords. A stack trace found at a lower level
  promotes the entry to `error`. A line that arrived on **stderr** and matched nothing else
  is recorded as `warn`, never `error` — stderr is weak evidence, since many tools write
  progress there — so `warn` is worth checking when `/errors` looks thin.
- **Message** — the human-readable content of an entry, after parsing. Distinct from
  **raw**, which is the unmodified line as captured; for a Python traceback the message is
  the summary and the raw is the whole trace.
- **Stacktrace** — a multi-line trace grouped onto a single entry rather than scattered
  across many. Python tracebacks and JSON `stack`/`stacktrace` fields both land here.
- **Parser** — the component deciding an entry's shape. Three exist: Python traceback,
  JSON, and plain text (which infers **level** heuristically).

## Storage

- **Ring buffer** — the single in-memory circular store holding every entry from every
  **source**. Oldest entries are evicted first. There is no database and no entry survives
  an instance exiting; the buffer outliving a *crashed app* is the point. Spans are not in
  it: see **span storage**.
- **Retention limits** — collectively, the bounds on what the ring buffer keeps: **max
  age**, **max entries**, **max bytes**. Configured by three top-level keys: `retention`
  (the max age; the key is older than this entry), `max_entries` and `max_bytes`. Use
  "retention limits" for the policy and the specific limit name for one of them — never
  "retention" on its own for either.
- **Max age / max entries / max bytes** — the three retention limits: how old, how many,
  how large. Whichever binds first wins.
- **Span storage** — where **spans** are held, separately from the ring buffer, under its
  own retention limits: `tracing.max_span_age`, `max_spans` and `max_span_bytes`. Far
  longer by default than the ring buffer's (24 hours against 30 minutes), because a trace
  is compared with one from hours later to confirm a fix, where a log line is read while it
  is current. Also written to disk (`tracing.persist`, on by default), so spans survive a
  restart.
- **Segment** — one file of saved spans under `.running-man/traces/`, written by one
  instance and started afresh hourly or at 16MB. Retention limits delete whole segments,
  so a span can outlive `max_span_age` by up to an hour.
- **Restart** — in the trace list and `/traces`, the start of a later instance, among the
  traces held. Traces from before it have lost their correlated logs.

## Tracing

- **Span** — one OpenTelemetry operation: name, service, start, duration, status,
  attributes. The unit the OTLP receiver stores.
- **Trace** — a set of **spans** sharing a **trace ID**, forming one distributed
  operation. A trace is never stored as an object; it is spans grouped by ID.
- **Root span** — the span of a trace whose parent is not in the trace: normally the one
  with no parent, the earliest if an exporter dropped a parent and left several.
- **Trace summary** — what `/traces` returns for a trace: root span, a one-line summary
  (the root's `input.value`, `http.route`, `http.target` or `db.statement`), start,
  duration, span and error counts, services. The first of the **three levels** of trace
  detail; then one trace with values cut at 1 KB and 8 KB a span; then one span in full.
- **OTLP receiver** — the endpoint accepting spans over OTLP/HTTP (default port 4318).
  Running Man injects the matching `OTEL_*` variables into **managed processes**, so an
  instrumented app finds it without configuration.
- **Trace ID** — the correlation key. Present on **spans** and, when the app emits it, on
  **log entries** too — which is what makes "show me the logs for this trace" possible.
- **Service name** — the OTEL service a span came from. Related to but not the same as a
  **source** name: one managed process may report a different service name.

## Container runtime

- **Container runtime** — the engine that produces the **containers** Running Man watches.
  Today, either Docker or podman. Selected via the `runtime:` config field and the
  `--runtime` flag. Default is docker; podman is opt-in because podman machines ship without
  dockerd, and Running Man's events and log-stream shapes diverge enough between the two
  that the change is not just a configuration value.
- **Runtime socket** — where Running Man reaches the **container runtime**'s API. For
  Docker, `DOCKER_HOST` or the active `docker context`. For podman, `CONTAINER_HOST`, else
  what `podman system info` reports, else `podman machine inspect`. Running Man only reads
  through it -- containers, their logs and their events -- and has no socket of its own
  for containers.
- **Compose file** — the `docker-compose.yml` (or `compose.yml`) Running Man reads to
  discover what to watch. File-name conventions, profile gating and project-name rules all
  work the same regardless of the active runtime; only the underlying engine differs.
- **Compose service** — a service defined in the compose file. Used to *find* containers;
  it is not itself a **source**.
- **Profile** — a Compose profile gating a service. A service with no profiles always runs;
  one with profiles runs only when a listed profile is **active**. Running Man expects only
  the services the active profiles would start, and reports the rest as "not watched".
- **Project name** — the Compose project label containers are discovered by. Compose
  defaults it to the compose file's directory name; `docker compose -p` and
  `COMPOSE_PROJECT_NAME` override that, so `project_name` exists to match. A mismatch finds
  no containers at all.
- **Offering to start** — when no containers are running, Running Man offers to run the
  active runtime's compose up (e.g. `docker compose up -d`) with the configured options. It
  is an **offer**, not management: the stack is the developer's, the exact command is shown
  first, and whatever is started is **left running** when Running Man exits. There is
  deliberately no teardown.
- **Container** — a running container from the active **container runtime**. A container
  is a **source**, named by its **container name** (not its compose service name). Running
  Man never starts or stops containers — contrast **managed process**. The same definition
  applies to docker and podman containers; only the addressable endpoint differs.

## Interfaces

- **REST API** — the query interface, served on a Unix socket in the project, and the
  agent-facing interface. Self-describing: `/` lists endpoints, `/openapi.yaml` serves the
  OpenAPI specification. The only programmatic
  path — there is deliberately no agent-facing CLI.
- **TUI** — the interactive terminal viewer, one tab per **source**, owned by the process
  that started the instance.
- **Skill** — the instructions telling a coding agent when and how to reach for Running
  Man. Its job is to answer "is what I'm about to start already running?" before it
  answers anything else.
- **Headless** — running with `--no-tui`: capture and API, no viewer. For CI and
  automation.

---

## Spelling and conventions

- **British spelling in prose, docs and this file** — "colour", "behaviour", "initialise".
- **American spelling in identifiers where a library forces it.** `lipgloss.Color` and
  friends mean `tui.go` is full of `color`; matching the library beats consistency with
  the docs, because half-anglicised identifiers are worse than either. Expect this
  discrepancy at the code/prose boundary — it is deliberate, not drift.
- **Singular for entity names** — `log entry`, `span`, `source`, `managed process`.
- **Internal names may differ from user-facing ones** where flagged (e.g. **wrapper**).
  Anything a user or agent reads uses the locked term.
