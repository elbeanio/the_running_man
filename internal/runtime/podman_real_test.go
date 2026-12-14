//go:build integration

// Tests against a real podman. Tagged, because they take seconds and need
// podman: run them before review with
//
//	go test -tags integration -run RealPodman ./internal/runtime
//
// Without a podman that answers they are skipped, unless
// RUNNING_MAN_REQUIRE_PODMAN is set, as it is in CI, where a skip would hide
// the job having tested nothing.
//
// The containers are started with `podman run` and given the labels Compose
// would give them, so no Compose provider is needed.
package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const realPodmanImage = "docker.io/library/alpine:3.20"

// realPodman returns an adapter for the machine's podman, or skips.
func realPodman(t *testing.T) *Podman {
	t.Helper()
	unavailable := func(format string, args ...any) {
		if os.Getenv("RUNNING_MAN_REQUIRE_PODMAN") != "" {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}
	if _, err := exec.LookPath("podman"); err != nil {
		unavailable("podman is not installed")
	}
	p := NewPodman()
	t.Cleanup(func() { _ = p.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.Ping(ctx); err != nil {
		unavailable("podman does not answer: %v", err)
	}
	return p
}

func podmanCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("podman", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("podman %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// runLabelled starts a container labelled as Compose would label the
// project's service, and removes it when the test ends.
func runLabelled(t *testing.T, project, service, script string) string {
	t.Helper()
	name := project + "-" + service + "-1"
	podmanCLI(t, "run", "-d", "--name", name,
		"--label", "com.docker.compose.project="+project,
		"--label", "com.docker.compose.service="+service,
		realPodmanImage, "sh", "-c", script)
	t.Cleanup(func() { _ = exec.Command("podman", "rm", "-f", "-t", "0", name).Run() })
	return name
}

// One container taken through what the supervisor does with it: found,
// waited on, restarted and stopped.
func TestRealPodman_ContainerLifecycle(t *testing.T) {
	p := realPodman(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	project := fmt.Sprintf("rmtest%d", os.Getpid())
	name := runLabelled(t, project, "ticker", "echo READY; while true; do sleep 1; done")

	discover := func() []Container {
		t.Helper()
		cs, err := p.DiscoverContainersInProject(ctx, project, []string{"ticker"})
		if err != nil {
			t.Fatalf("discover: %v", err)
		}
		return cs
	}

	cs := discover()
	if len(cs) != 1 || cs[0].Name != name || cs[0].ServiceName != "ticker" {
		t.Fatalf("discovered %+v, want the one container %s", cs, name)
	}
	id := cs[0].ID

	first, err := p.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if first.StartedAt.IsZero() || time.Since(first.StartedAt) > time.Minute {
		t.Errorf("StartedAt = %v, want when the container started, just now", first.StartedAt)
	}

	// The line was written before anything was listening, and the container
	// is still running: the check must read back to the run's start, and
	// must not wait for the log to end.
	logCtx, cancelLog := context.WithTimeout(ctx, 15*time.Second)
	if err := p.WaitServiceLog(logCtx, project, "ticker", "READY"); err != nil {
		t.Errorf("WaitServiceLog on a running container that said READY: %v", err)
	}
	cancelLog()

	// A restart, with a container outside the project started alongside it.
	events := make(chan ContainerEvent, 64)
	watchCtx, stopWatching := context.WithCancel(ctx)
	watched := make(chan error, 1)
	go func() {
		watched <- p.WatchEvents(watchCtx, project, func(e ContainerEvent) { events <- e })
	}()
	time.Sleep(500 * time.Millisecond) // let the event stream open
	podmanCLI(t, "run", "--rm", "--name", project+"-unrelated", realPodmanImage, "true")
	podmanCLI(t, "restart", "-t", "0", name)

	deadline := time.After(20 * time.Second)
	for started := false; !started; {
		select {
		case e := <-events:
			if e.Name != name {
				t.Errorf("an event for %q arrived on the stream for project %s", e.Name, project)
			}
			if e.Type == "start" {
				if e.ServiceName != "ticker" || e.ContainerID != id {
					t.Errorf("start event = %+v, want service ticker and container %s", e, id)
				}
				started = true
			}
		case <-deadline:
			t.Fatal("no start event within 20s of the restart")
		}
	}
	stopWatching()
	if err := <-watched; err != nil {
		t.Errorf("WatchEvents returned %v after being cancelled, want nil", err)
	}

	// The restart is a new run of the same container: what the watcher tells
	// one run from the next by.
	second, err := p.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !second.StartedAt.After(first.StartedAt) {
		t.Errorf("StartedAt after the restart = %v, not after the first run's %v", second.StartedAt, first.StartedAt)
	}

	podmanCLI(t, "stop", "-t", "0", name)
	if cs := discover(); len(cs) != 0 {
		t.Errorf("a stopped container was discovered: %+v", cs)
	}
}
