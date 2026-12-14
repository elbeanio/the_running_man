# The Running Man — project document

Background for every session. Standing facts, constraints and vocabulary live here.
Ordered work lives in `plans/` (untracked — see "Planning" below).

## What this is for

Make it easy to run a project with several component parts, capture everything they
emit, and make that capture equally available to the developer and to a coding agent
working on the project.

The point is **keeping the human in the loop on agent-driven development**. When an
agent starts its own dev server and reads its own output, it works fine — but the
developer is blind — and an experienced developer watching a run go wrong is the cheapest
debugging resource available. Seeing it early and saying "that's the wrong approach" saves
minutes of reasoning churn. That saving is the product.

**North star:** both the developer and the agent find it useful enough that the idea
of losing it is annoying. A strong signal would be an agent starting Running Man
unprompted because it is the better option.

## Governing principle

**Everything done to make this better for an agent also makes it better for the human
collaborator.** The two audiences do not trade off against each other, so no design
decision needs to balance them. If a change only helps one, look again — it is
probably the wrong change.

## History, and the lesson from it

Built over several phases through early 2026: process capture, Docker Compose
integration, a TUI, an MCP server, an OTLP receiver. Then it fell out of use.

The original motivating bug: an agent would start its own server, hit a port conflict
on `:8000`, and kill the developer's running process to free the port. **That bug is
gone** — current models detect the conflict and choose another port. But the fix made
the underlying problem worse, because the agent's process is now somewhere the
developer cannot see at all.

Running Man went unused because **nothing cheaply told the agent it existed and covered
its need**. The expected cost of investigating an unknown tool exceeded the known cost
of `npm run dev 2>&1 | tail -50`. This is an information problem.

Two readings that were considered and rejected:

- *The agent refused to cooperate, so adoption must be enforced.* Wrong. An agent is a
  product designed to do as asked; routing around a tool is a verdict on the tool, not
  a behaviour to correct with instructions or coercion. Do not design around compliance.
- *The transport was wrong (MCP vs a skill).* Also wrong. The REST API is good and
  self-describing, and agents handle curl well. A different transport fixes nothing.

## Constraints

- **Per-project, not machine-wide.** Running Man is a process runner scoped to one
  project directory. Anything wanting a machine-wide view of many projects is a
  different product.
- **Logs in memory only; traces on disk, bounded.** Logs live in the ring buffer, 30
  minutes or 50MB by default, and do not survive a restart: they serve the app that is
  running now, and the buffer outliving a crashed app is the feature. Spans are kept on
  disk under `.running-man/traces/`, 24 hours or 256MB by default, and do survive one:
  a trace is the record of one request, and is compared with one from hours later to
  confirm a fix. Different data for different purposes (decided 2026-10-09). Still no
  database: segment files, read back on start.
- **The developer must not lose visibility as a side effect of how a session starts.**
  Today this means the developer normally starts Running Man, since the TUI belongs to
  the starting process.
- **The agent must be able to fall back.** If Running Man is not running, the agent
  should get on with starting its own processes. It should never be blocked.
- **Tests stay fast.** Almost anything here worth testing can be tested in a few
  milliseconds, and the core suite runs in seconds, so it is run before every commit. A
  test that takes over half a second is examined: for an inefficiency in the code, or for
  a quicker way to prove the same thing. If there is neither and the test is valid, it
  stays, with a comment saying why, and is looked at again whenever the suite is timed
  (`make test-slow`). The `integration` tag is for tests that need something outside the
  repository -- Docker, podman -- and is not somewhere to put a slow test: that only makes
  a second slow suite.
- **Known-vulnerable dependencies are fixed, never suppressed.** **Do not add a
  govulncheck allowlist.** A suppression quietly outlives the problem by months, where a
  red check is a reminder to go and look. Everything govulncheck reports is actionable.

  This was tested. The Security workflow stood red from 2026-09-15 to 2026-10-04 on
  `GO-2026-4887` and `GO-2026-4883` in `github.com/docker/docker`, both reported
  `Fixed in: N/A`, on the assumption that a fix would eventually arrive upstream. It would
  not have: Moby renamed to `github.com/moby/moby/v2` and the legacy `+incompatible`
  module was never going to be marked fixed. Waiting was the wrong call, and it took
  someone asking "did you actually check?" to find that out. The fix was to depend on
  `github.com/moby/moby/client` and `github.com/moby/moby/api` — slim, unaffected modules
  — instead of the daemon monolith. **When a check is left red, put a date on the
  assumption and go back to it.**

## Non-goals

- **Intervention.** Running Man does not interject into the agent's session, inject
  context, or relay annotated log lines. The developer reads, then types in their own
  chat window. Visibility is the whole scope.
- **Production observability.** This is a local development tool. Not a monitoring
  product, not a hosted service, no multi-user concerns.
- **Long-term storage or analytics.** No history beyond the retention limits, no trend
  analysis. Keeping traces across a restart, for a day, is in scope; keeping them for
  weeks, or querying across them, is not.
- **MCP.** Removed deliberately (see phases). The scope was wrong: MCP wants a central
  dispatch server and this is a per-project runner. If MCP returns it will be against a
  differently shaped product.
- **A second way to do the same thing.** An agent-facing CLI was considered and
  rejected because the REST API already covers it. Prefer one good path.

## Architecture

```
cmd/running-man/        CLI entry point (run, tui, version, help) and the TUI
internal/process/       Process spawning, output capture, restart, recurring processes
internal/parser/        Log format detection (Python tracebacks, JSON, plain text)
internal/storage/       Ring buffer
internal/runtime/       Container runtimes (Docker, podman) and Docker Compose integration
internal/tracing/       OTLP receiver
internal/api/           REST query endpoints
internal/config/        YAML config and auto-discovery
```

Capture sources (processes, containers, OTLP log records) land in the ring buffer;
OTLP spans land in span storage, which is also written to disk. The REST API and the TUI
are both readers of the two.

**The REST API is the agent-facing interface.** It is self-describing: `/` lists the
endpoints and `/openapi.yaml` serves OpenAPI. `/logs` takes `since`, `level`, `source`,
`contains`, `exclude`, `limit`; there are also `/errors`, `/health`, `/processes`,
`/processes/{name}`, `/processes/{name}/restart`, `/processes/stop-all`, `/traces` with
filters, and `/traces/{id}/logs`. It is served on a Unix socket in the project
(`.running-man/api.sock`), not on a TCP port; the OTLP receiver is on 4318.

Docker Compose support and the OTLP receiver both stay. OTLP has been less useful than
hoped, but some projects talk to OTLP servers when configured, so being able to develop
against it and confirm that path works has real value — and more logging available to
the agent is better.

## Vocabulary

The project's locked vocabulary lives in [`GLOSSARY.md`](GLOSSARY.md) — **instance**,
**source**, **managed process**, **ring buffer**, **retention limits** and the rest.
Follow it for anything user-facing, and challenge any new term against it before adding
one. Definitions live there only; do not restate them here.

One term belongs to planning rather than the product, so it is not in the glossary:

- **Soak** — using the tool on real work to find out whether a change paid off. Not a
  build step; there is nothing to implement.

## Phases

1. **Green build** — fix the process-manager hang behind the two failing tests; get
   `go test ./...` passing in seconds. First, because there is currently no working
   verification command for this repo.
2. **Remove MCP** — delete `internal/api/mcp.go` and its tests, config and docs.
2.5. **Clear-cut bug fixes** — inserted after a breadth-first code review. Closes an
   unauthenticated network-exposure hole, two config-triggered panics, several data-loss
   paths in capture, and the API's misdescription of itself. Before phase 3 because two
   findings (the OpenAPI spec getting every `/logs` field name wrong, and `/logs` silently
   ignoring `limit`) would make the phase 3 soak unattributable.
3. **Instance marker and skill** — `.running-man/instance.json` plus a skill built around
   the REST API. This is the actual bet; phases 1 and 2 are groundwork.
4. **Honest docs and repo hygiene** — rewrite the README, fix dead links, strip beads
   from `AGENTS.md`, deal with the committed binary.

Then a soak, to find out whether phase 3 worked.

Known tension, recorded rather than resolved: if success means the agent starts Running
Man unprompted, then agent-started instances become the goal — and under today's
single-process design the developer cannot attach to one. A client/server split
(headless daemon plus detachable TUI) is the fix, and is deferred until phase 3 shows how
often it actually matters.

## Planning

Work is planned in `plans/<date>-<slug>.md`, one file per phase, with progress
appended as it lands. `plans/ideas.md` holds one-line notes for things that are not
this work.

`plans/` is **deliberately untracked** — the GitHub repo is public and the planning
notes are not for publication. It is excluded via `.git/info/exclude`, not
`.gitignore`. Do not commit it.

Issue tracking previously used beads; it was removed in `5405295` and is not coming
back. Plan files serve the same purpose without the churn.
