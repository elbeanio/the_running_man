# API Reference

[Home](index.md) · [Overview](overview.md) · [Getting started](getting-started.md) · [Configuration](configuration.md) · **API reference** · [Agent integration](agent-integration.md) · [Tracing](tracing.md) · [Architecture](architecture.md) · [Troubleshooting](troubleshooting.md) · [Development](development.md)

---

## Overview

The Running Man exposes a REST API on a **Unix socket**, not a TCP port. All endpoints
return JSON responses.

## Base URL

The socket lives in the project directory:

```
.running-man/api.sock
```

`curl` reaches it with `--unix-socket`. The host in the URL is ignored, so `localhost` is
just a convention:

```bash
SOCK=.running-man/api.sock
curl -s --unix-socket "$SOCK" http://localhost/health
```

Every example below assumes `$SOCK` is set that way.

A Unix socket path has a hard length limit (`sun_path`: 104 bytes on macOS, 108 on Linux),
so a deeply nested project gets a short socket under the temp directory instead. The
`socket` field of `.running-man/instance.json` is always authoritative:

```bash
SOCK=$(sed -n 's/.*"socket": "\(.*\)",*/\1/p' .running-man/instance.json)
```

**Why a socket and not a port.** One instance per project, and a port gives an agent no way
to find *its* project's instance: `:9000` may answer from a different project entirely, and
the only fallback is scanning. A path derived from the project directory removes the
question — there is nothing to allocate, nothing to collide over, and an agent in one
project cannot read another's logs. It also replaces the access-control problem: the socket
is mode 0600, so reaching it means being this user on this machine.

**Requests are logged where the developer can see them.** Each request from outside Running
Man is recorded in its own `running-man` source as one line -- method, path and query,
status, response size and time:

```
api GET /traces?since=10m 200 4.1 KB 2ms
```

It is how the developer sees what an agent is asking for, and what each answer costs its
context. A `4xx` or `5xx` answer is logged at `warn`. Running Man's own client (the TUI)
identifies itself with `User-Agent: running-man` and is not logged.

A caller therefore finds its own earlier requests in `/logs` when it reads every source,
and a `contains=` search can match the query it sent before. `exclude=running-man` leaves
them out, along with Running Man's other notices; a process's exit is recorded under the
process's own name and is not affected. `/errors` never includes them.

---

## Log Endpoints

### GET /logs

Query log entries with filters.

**Query Parameters:**
- `since` - Time window back from now: a duration (`30s`, `5m`, `1h`) or a number of
  seconds. Not a timestamp; that is a 400.
- `source` - Filter by source name (e.g., `backend`, `postgres`, `docker-*`)
- `level` - Filter by level (comma-separated: `error,warn`)
- `contains` - Text search in the message or the raw line
- `exclude` - Exclude sources by name or glob (comma-separated)
- `limit` - Maximum entries to return, **most recent first excluded last** — that is, the
  newest matches are kept (default: `1000`, `limit=0` for no limit)

The limit is applied *after* filtering, so `?level=error&limit=50` means "the 50 most
recent errors", not "errors among the 50 most recent entries".

There is no `offset`/pagination. Earlier versions of this document described one; it was
never implemented.

**Example:**
```bash
curl --unix-socket "$SOCK" "http://localhost/logs?since=30s&level=error&source=backend"

# The 20 most recent entries
curl --unix-socket "$SOCK" "http://localhost/logs?limit=20"

# Everything in the buffer, deliberately
curl --unix-socket "$SOCK" "http://localhost/logs?limit=0"
```

**Response:**
```json
{
  "count": 1,
  "limit": 1000,
  "logs": [
    {
      "timestamp": "2024-01-15T10:30:00Z",
      "level": "error",
      "source": "backend",
      "source_type": "process",
      "message": "Database connection failed",
      "raw": "2024-01-15 10:30:00 ERROR Database connection failed",
      "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736"
    }
  ]
}
```

`source_type` is `process`, `container`, `system` (Running Man itself) or `otlp`.
`container` is a container of either runtime, Docker or podman; it was `docker` until
podman became one, so anything comparing the value against `docker` needs changing.
`stacktrace` and `trace_id` appear only when there is one.

---

### GET /errors

Error entries, the same as `/logs?level=error`.

**Query Parameters:**
- `since` - Time window, as for `/logs` (default: none, the whole buffer)
- `limit` - Max entries, the most recent kept (default: `1000`, `limit=0` for no limit)

Nothing else: for a source, a search or context around an error, use `/logs`.

**Example:**
```bash
curl --unix-socket "$SOCK" "http://localhost/errors?since=1h"
```

**Response:**
```json
{
  "count": 1,
  "errors": [ { "timestamp": "...", "level": "error", "source": "backend", "message": "..." } ]
}
```

---

## System Endpoints

### GET /health

System status, the instance's identity, and what the log buffer and span storage hold
against their retention limits.

**Example:**
```bash
curl --unix-socket "$SOCK" "http://localhost/health"
```

**Response:**
```json
{
  "status": "ok",
  "pid": 12345,
  "project": "/home/dev/myapp",
  "started": "2026-10-09T09:00:00Z",
  "uptime": "2h30m0s",
  "uptime_seconds": 9000,
  "otlp_endpoint": "http://localhost:4318",
  "buffer": {
    "total_entries": 1247,
    "total_bytes": 524288,
    "max_entries": 10000,
    "max_bytes": 52428800,
    "max_age": "30m0s",
    "oldest_entry": "2026-10-09T11:00:00Z",
    "newest_entry": "2026-10-09T11:29:59Z"
  },
  "traces": {
    "total_spans": 1830,
    "total_bytes": 41943040,
    "max_spans": 50000,
    "max_bytes": 268435456,
    "max_age": "24h0m0s",
    "oldest_span": "2026-10-09T09:01:12Z",
    "newest_span": "2026-10-09T11:29:58Z",
    "persisted": true,
    "dir": "/home/dev/myapp/.running-man/traces",
    "disk_bytes": 52428800,
    "loading": false,
    "skipped_lines": 0
  },
  "sources": [
    {"name": "backend", "type": "process", "entry_count": 1100, "last_seen": "2026-10-09T11:29:59Z"},
    {"name": "running-man", "type": "system", "entry_count": 147, "last_seen": "2026-10-09T11:29:00Z"}
  ]
}
```

`traces` is absent when tracing is disabled. `oldest_span` and `newest_span` are when the
spans arrived, which is what `max_age` is measured against, and are `null` when no spans
are held. `persisted` says spans are kept on disk, so traces survive a restart; the fields
after it appear only when it is `true`. `loading` is `true` while earlier runs' spans are
still being read back, so a trace missing from `/traces` may be on its way.
`skipped_lines` counts saved lines that could not be read, such as half a line from a
crash.

---

### GET /processes

Status of managed processes.

**Example:**
```bash
curl --unix-socket "$SOCK" "http://localhost/processes"
```

**Response:**
```json
{
  "processes": [
    {
      "name": "backend",
      "command": "python server.py",
      "pid": 12345,
      "status": "running",
      "exit_code": -1,
      "start_time": "2024-01-15T08:00:00Z",
      "ports": [8000],
      "depends_on": ["postgres"],
      "healthcheck": "port 8000"
    },
    {
      "name": "frontend",
      "command": "npm run dev",
      "pid": -1,
      "status": "pending",
      "exit_code": -1,
      "start_time": "0001-01-01T00:00:00Z",
      "depends_on": ["backend"]
    }
  ],
  "count": 2,
  "dependencies": [
    {"name": "postgres", "state": "ready", "sources": ["myproject-postgres-1"]}
  ]
}
```

`status` is `running`, `stopped`, `failed`, `waiting` (a recurring process between runs),
or one of three from `depends_on`: `pending` (not started; a dependency is not ready),
`starting` (running, its own healthcheck not yet passed) and `blocked` (will not start:
a dependency never became ready; `startup_error` says why). `dependencies` lists the
Compose services processes depend on -- `pending`, `checking`, `ready` or `failed`, with
`detail` when failed. `ports` are observed, not configured.

### GET /processes/{name}

One process, in the same shape as an item of `/processes`. A name is letters, digits, `-`
and `_`; anything else is a 400, and an unknown name a 404 listing the real ones:

```json
{ "error": "Process 'api' not found. Available: backend, frontend" }
```

### POST /processes/{name}/restart

Restarts one process, leaving the rest alone.

```bash
curl -s -X POST --unix-socket "$SOCK" http://localhost/processes/backend/restart
```

```json
{ "message": "Process 'backend' restarted successfully", "process": { "name": "backend", "status": "running" } }
```

### POST /processes/stop-all

Stops every managed process. Running Man itself keeps running, and serving their logs.

```json
{ "message": "Stopped 2 process(es) successfully", "count": 2 }
```

The process endpoints answer 405 to the wrong method.

---

## Trace Endpoints (OpenTelemetry)

Traces come in **three levels of detail**, so a caller -- an agent especially -- spends its
context only on what it asks for. A single trace from an LLM application can carry
megabytes of attributes: whole conversations, and the images in them.

1. `GET /traces` -- summaries, enough to choose a trace. No span attributes.
2. `GET /traces/{trace_id}` -- one trace and every span, each value cut at 1 KB and each
   span's values held to 8 KB together.
3. `GET /traces/{trace_id}/spans/{span_id}` -- one span in full.

Status is `ok`, `error` or `unset`; durations are strings (`"3.38s"`).

### GET /traces

Trace summaries, newest first.

**Query Parameters:**
- `since` - Traces with a span that started within this window (e.g. `5m`, `1h`)
- `service` - Traces with a span from this service
- `span_name` - Traces with a span whose name contains this
- `status` - `error` (traces with any failing span) or `ok`
- `limit` - The newest N traces

```bash
curl --unix-socket "$SOCK" "http://localhost/traces?since=10m&status=error"
```

```json
{
  "count": 1,
  "restarts": ["2026-10-08T19:50:00Z"],
  "traces": [
    {
      "trace_id": "a52b1a91528093522205536890ef2f09",
      "root_span": "chat.turn",
      "summary": "Show me the revenue by region",
      "start_time": "2026-10-08T19:42:12Z",
      "duration": "8.659s",
      "span_count": 15,
      "error_count": 1,
      "status": "error",
      "services": ["duet"]
    }
  ]
}
```

`summary` is the root span's `input.value`, `http.route`, `http.target` or `db.statement`
-- the first present -- on one line, at most 120 characters; absent if it has none of them.

`restarts` lists when Running Man restarted, newest first, among the traces held: traces
are kept across a restart, their logs are not. Empty unless spans are kept on disk.

### GET /traces/{trace_id}

The trace's summary and every span, in start order. Each attribute value (and event
attribute value) is **cut at 1 KB**, and a span's values together are held to **8 KB** -- an
LLM span can carry hundreds of attributes, which a per-value cut alone does not bound. The
budget goes to event attributes first (exceptions live there), then to the smallest values,
so the most stay whole. A value cut short keeps its key in `attributes`; a value that did
not fit the budget is left out of `attributes`. Either way `truncated` gives its real size,
keyed by attribute (events as `events.N.key`), so every key is listed in one or the other.
404 for an unknown trace.

```json
{
  "trace": { "trace_id": "a52b1a91…", "root_span": "chat.turn", "...": "..." },
  "count": 15,
  "spans": [
    {
      "trace_id": "a52b1a91…",
      "span_id": "9f1c…",
      "parent_span_id": "41ab…",
      "name": "ChatCompletion",
      "kind": "SPAN_KIND_INTERNAL",
      "start_time": "2026-10-08T19:42:12.1Z",
      "end_time": "2026-10-08T19:42:15.5Z",
      "duration": "3.376812s",
      "status": "ok",
      "status_code": "STATUS_CODE_OK",
      "service_name": "duet",
      "attributes": { "input.value": "[{\"role\": \"system\", ……" },
      "events": [ { "name": "…", "timestamp": "…", "attributes": {} } ],
      "truncated": { "input.value": 136024 }
    }
  ]
}
```

### GET /traces/{trace_id}/spans/{span_id}

One span, nothing cut: the full attribute values, events and links. This is the step that
returns large content, such as images sent to a model -- ask for it deliberately, knowing
from `truncated` how large it is. 404 for an unknown trace or span.

```json
{ "trace_id": "a52b1a91…", "span": { "span_id": "9f1c…", "attributes": { "input.value": "…all 136 KB…" } } }
```

### GET /traces/{trace_id}/logs

Every log entry carrying this trace ID. For a trace from before Running Man restarted, the
response also carries a `note` saying its logs are gone: logs are not kept across a
restart, and an empty list would otherwise read as "this trace logged nothing".

```json
{
  "trace_id": "a52b1a91528093522205536890ef2f09",
  "logs": [],
  "count": 0,
  "note": "This trace is from before Running Man restarted. Logs are not kept across a restart, so its correlated logs are gone."
}
```

---

## Error Responses

Errors are JSON with one field, `error`:

**400 Bad Request** -- a parameter that does not parse:
```json
{ "error": "invalid since parameter: invalid duration format: yesterday (expected: 30s, 5m, 1h)" }
```

**404 Not Found** -- an unknown trace, span or process:
```json
{ "error": "Trace 4bf92f3577b34da6a3ce929d0e0e4736 not found" }
```

**405 Method Not Allowed** -- for example a GET to a restart endpoint.

**503 Service Unavailable** -- `Tracing not enabled`, from the trace endpoints when tracing
is disabled.

**500 Internal Server Error** -- a restart or stop that failed, with the reason.

## Discovery

- `GET /` -- `name`, `version` and `endpoints`: every endpoint with its method and a
  description.
- `GET /openapi.yaml` -- the full OpenAPI 3.0 specification.

---

## Network exposure

**The query API is not on the network.** It is served on a Unix socket at
`.running-man/api.sock` (mode 0600), so there is no port, no bind address and no caller-IP
check. Reaching it requires permission to open a file in the project directory, which is
the same thing as being this user on this machine. There is no authentication because the
filesystem already is the authentication.

This replaced a TCP listener on all interfaces with no authentication at all. It also
removed the loopback guard on `POST /processes/{name}/restart` and `POST /processes/stop-all`
— those used to return 403 to non-loopback callers, and the flags `--listen` and
`--allow-remote-control` that configured it are gone.

### The OTLP receiver is still on TCP

It has to be: containers exporting to `host.docker.internal`, browsers exporting telemetry
and other devices all need a real port, and none of them can use a Unix socket.

| | Reachable from | Notes |
|---|---|---|
| Everything on `.running-man/api.sock` | this machine, this user | Mode 0600 |
| `POST /v1/traces`, `POST /v1/logs` (:4318) | anywhere on the network | Accepts data into the buffer |

- **Anyone who can reach the OTLP port can write into the buffer.** `/v1/logs` accepts log
  records and takes both the source name and the timestamp from the sender, so an entry
  attributed to `backend` is *not* evidence that it came from `backend`. Treat OTLP-sourced
  entries (source type `otlp`) as unauthenticated input.
- **The receiver serves nothing.** It is an ingest endpoint; queries are socket-only.
- CORS uses a wildcard origin (`Access-Control-Allow-Origin: *`) on the receiver, because
  browser-based OTLP export depends on it. The query API no longer sets CORS headers at
  all — a browser cannot reach a Unix socket.

### The OTLP port is not fixed

4318 is the OTLP/HTTP default, so every other collector wants it too — Arize Phoenix, the
OTel Collector, Jaeger, Grafana Alloy, SigNoz — and one Running Man instance per project
means several receivers on one machine. So the receiver takes 4318 or the next free port
above it.

Processes Running Man starts have the chosen endpoint injected, so they follow it without
being told. Anything exporting from outside does not, and should read the port from:

```bash
SOCK=.running-man/api.sock
curl -s --unix-socket "$SOCK" http://localhost/health | jq -r .otlp_endpoint
```

or from the `otlp_endpoint` field of `.running-man/instance.json`.

**Naming the port turns the conflict back into an error.** `--tracing-port` or
`tracing.port` in config means someone chose that port, and quietly using a different one
is the silent substitution this behaviour exists to avoid — so a conflict on a named port
fails at startup instead.
## Examples

### Complete Debugging Workflow

```bash
# 1. Check system health
curl --unix-socket "$SOCK" "http://localhost/health"

# 2. Look for recent errors
curl --unix-socket "$SOCK" "http://localhost/errors?since=5m"

# 3. If trace_id found in errors, investigate trace
curl --unix-socket "$SOCK" "http://localhost/traces/abc123def456"

# 4. Check process status
curl --unix-socket "$SOCK" "http://localhost/processes"

# 5. Search for related logs
curl --unix-socket "$SOCK" "http://localhost/logs?since=10m&contains=database&source=backend"
```

### Using with Scripts

```bash
#!/bin/bash

# Monitor for errors
while true; do
  ERROR_COUNT=$(curl -s --unix-socket "$SOCK" "http://localhost/errors?since=1m" | jq '.count')
  
  if [ "$ERROR_COUNT" -gt 0 ]; then
    echo "Found $ERROR_COUNT error(s) in the last minute"
    curl -s --unix-socket "$SOCK" "http://localhost/errors?since=1m" | jq '.errors[] | .message'
  fi
  
  sleep 60
done
```

### Python Integration

```python
import http.client
import json
import socket


class RunningManClient:
    """Talks to a Running Man instance over its Unix socket.

    http.client is used directly because requests has no Unix-socket support.
    httpx does (``httpx.HTTPTransport(uds=path)``) if you would rather have it.
    """

    def __init__(self, socket_path=".running-man/api.sock"):
        self.socket_path = socket_path

    def _get(self, path, params=None):
        if params:
            from urllib.parse import urlencode
            path = f"{path}?{urlencode(params)}"

        conn = http.client.HTTPConnection("localhost")
        conn.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        conn.sock.connect(self.socket_path)
        try:
            conn.request("GET", path)
            response = conn.getresponse()
            if response.status >= 400:
                raise RuntimeError(f"{path} returned {response.status}")
            return json.load(response)
        finally:
            conn.close()

    def health(self):
        return self._get("/health")

    def get_errors(self, since="5m"):
        return self._get("/errors", {"since": since})

    def get_trace(self, trace_id):
        return self._get(f"/traces/{trace_id}")

    def search_logs(self, **filters):
        return self._get("/logs", filters)


# Usage
client = RunningManClient()

# Confirm which instance answered before trusting anything it says.
print(client.health()["project"])

errors = client.get_errors(since="10m")
for error in errors["errors"]:
    print(f"Error: {error['message']}")
    if error.get("trace_id"):
        spans = client.get_trace(error["trace_id"])
        print(f"  {spans['count']} span(s) in that trace")
```

---

**Note:** All API endpoints are available only when Running Man is running. The server starts automatically when you run `running-man run`.