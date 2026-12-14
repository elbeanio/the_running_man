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
	"strconv"
	"strings"
	"sync"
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

// One container taken through what Running Man does with it: found,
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

// The bug: podman's log stream carries on from one run of a container into
// the next, where Docker's ends, so the watcher's reattach after a restart
// delivered the new run's first lines a second time. Seen live: `run started`
// and `tick 1` twice, then single lines.
func TestRealPodman_RestartIsCapturedOnce(t *testing.T) {
	p := realPodman(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	project := fmt.Sprintf("rmonce%d", os.Getpid())
	// Each run says so in every line, so a line is unique across runs.
	name := runLabelled(t, project, "ticker",
		`run=$(date +%s%N); i=0; while true; do i=$((i+1)); echo "run $run line $i"; sleep 0.2; done`)

	var mu sync.Mutex
	seen := map[string]int{}
	runs := map[string][]int{} // run -> the line numbers captured, in order
	var arrivals []string      // every line with the runtime's timestamp, for a failure
	w := NewWatcher(p, project, []string{"ticker"}, time.Hour, func(_ string, line string, at time.Time, _ bool) {
		mu.Lock()
		defer mu.Unlock()
		seen[line]++
		arrivals = append(arrivals, at.UTC().Format(time.RFC3339Nano)+" "+line)
		if f := strings.Fields(line); len(f) == 4 {
			n, _ := strconv.Atoi(f[3])
			runs[f[1]] = append(runs[f[1]], n)
		}
	}, nil)
	discover := func() ([]Container, error) {
		return p.DiscoverContainersInProject(ctx, project, []string{"ticker"})
	}
	cs, err := discover()
	if err != nil || len(cs) != 1 {
		t.Fatalf("discover: %v, %+v", err, cs)
	}
	if err := w.Attach(cs[0]); err != nil {
		t.Fatal(err)
	}
	w.Watch(discover)

	time.Sleep(time.Second)
	podmanCLI(t, "restart", "-t", "0", name)
	time.Sleep(2 * time.Second)
	w.Stop()
	w.Wait()

	mu.Lock()
	defer mu.Unlock()
	// Shown under -v, pass or fail: what a failure here turns on is how each
	// line's timestamp sits against the run's start, which differs by podman.
	restarted, _ := p.Inspect(ctx, cs[0].ID)
	t.Logf("the second run started at %s; lines as they arrived:\n%s",
		restarted.StartedAt.UTC().Format(time.RFC3339Nano), strings.Join(arrivals, "\n"))
	if len(runs) != 2 {
		t.Fatalf("captured lines from %d run(s), want 2: before and after the restart", len(runs))
	}
	for line, n := range seen {
		if n != 1 {
			t.Errorf("captured %d times: %q", n, line)
		}
	}
	// And nothing dropped in avoiding that: each run's lines from its first,
	// with no gap.
	for run, lines := range runs {
		for i, n := range lines {
			if n != i+1 {
				t.Errorf("run %s: captured lines %v, want 1 onwards with none missing", run, lines)
				break
			}
		}
	}
}

// The socket is resolved once, so the TUI and the API report the same
// endpoint, and it is a unix:// URL or empty.
//
// Here, not with the untagged tests, because NewPodman runs the podman CLI to
// find the socket: the result, and the third of a second it took, depended on
// what the machine had installed. It asks nothing of a running podman, so it
// does not skip without one.
func TestRealPodman_EndpointIsStableAcrossCalls(t *testing.T) {
	p := NewPodman()
	first := p.Endpoint()
	second := p.Endpoint()
	if first != second {
		t.Errorf("Endpoint resolved differently across calls: %q vs %q", first, second)
	}
	if first != "" && !strings.HasPrefix(first, "unix://") {
		t.Errorf("Endpoint not a unix:// URL or empty: %q", first)
	}
}
