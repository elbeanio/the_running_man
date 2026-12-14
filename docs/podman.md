# Podman

[Home](index.md) · [Configuration](configuration.md) · **Podman**

---

Running Man can watch a Compose stack run by **podman** instead of Docker: find its
containers, capture their logs, follow them through restarts, and wait on them for
`depends_on`. Docker is the default and podman is opt-in.

```yaml
runtime: podman
```

```bash
running-man run --runtime=podman
```

One instance talks to one container runtime. Everything else in `running-man.yml` --
`docker_compose`, profiles, project name, healthchecks -- means what it means for Docker.

## Requirements

- **podman, with its API reachable.**
  - macOS: a running podman machine.
    ```bash
    podman machine init
    podman machine start
    ```
  - Linux: podman's API service, which is not on by default.
    ```bash
    systemctl --user enable --now podman.socket
    ```
- **A Compose provider**, for the offer to start the stack: `podman compose` (which runs
  `docker-compose` or `podman-compose`, whichever is installed) or the standalone
  `podman-compose`. Running Man tries `podman compose` first. A stack that is already
  running is found without one.

## What it has been run against

| podman | Where | How |
|---|---|---|
| 6.2.1 | macOS, podman machine | A Compose stack started by `podman compose` backed by docker-compose 5.5.1; and the adapter's own tests |
| 5.7.0 | Linux, in CI on every pull request | The adapter's tests, against containers labelled as Compose labels them |

Running Man uses podman's Docker-compatible API (`/v1.40/...`), not the libpod one.
Containers are found by the `com.docker.compose.project` and `com.docker.compose.service`
labels. A stack started by `podman-compose` on its own has not been tried.

## How the socket is found

In this order, once per instance:

1. **`CONTAINER_HOST`**, or `PODMAN_HOST` if that is unset. `unix://` and `tcp://` are
   accepted; anything else, `ssh://` included, is refused. It is used as given, without
   being checked first.
2. **`podman system info --format '{{.Host.RemoteSocket.Path}}'`**.
3. **`podman machine inspect --format '{{.ConnectionInfo.PodmanSocket.Path}}'`**, if
   nothing answers at the socket from step 2. This is the usual case on macOS, where
   `system info` reports the socket inside the virtual machine and not the one on the host.

## Differences from Docker you may notice

- **Log timestamps can be coarser.** podman 5.7 stamps a container's log lines to the
  second, where Docker and podman 6.2 give fractions of one. Entries from the same second
  then carry the same `timestamp`; their order is still the order they were written in.
- **`source_type` is `container`** for a podman container, as for a Docker one.

## Troubleshooting

**`runtime not available`, at startup.** podman's API did not answer at the socket Running
Man found. On macOS, `podman machine start`. On Linux, start the API service (see
[Requirements](#requirements)). `podman info` shows whether podman itself is working.

**`podman system info: ...`.** The `podman` command failed or is not installed. Running
Man runs it to find the socket unless `CONTAINER_HOST` is set.

**`CONTAINER_HOST "...": unsupported scheme`.** Only `unix://` and `tcp://` are supported.

**`no Podman Compose CLI found`.** Neither `podman compose` nor `podman-compose` works, so
Running Man cannot offer to start the stack. Install a Compose provider, or start the stack
yourself and run Running Man again.

**No containers found, though the stack is up.** Usually the Compose project name: see
[`project_name`](configuration.md). Check what the containers are labelled with:

```bash
podman ps --format '{{.Names}} {{.Labels}}'
```
