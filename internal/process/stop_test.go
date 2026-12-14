package process

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pids returns the pids a process named "p" printed as "pid=<n>".
func (l *lineLog) pids() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	var pids []int
	for _, line := range l.lines {
		var pid int
		if _, err := fmt.Sscanf(line, "p: pid=%d", &pid); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// gate is a fifo a test process blocks on in its SIGTERM handler, so the test
// decides when the clean-up finishes: after Stop has returned and done
// whatever it does. No duration to tune, and a process killed too early is
// killed before the gate opens however fast the machine is.
type gate struct {
	path string
	f    *os.File
}

func newGate(t *testing.T) *gate {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Read-write, so the open does not wait for the process to open its end:
	// when the process has been killed, it never will.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &gate{path: path, f: f}
}

func (g *gate) open(t *testing.T) {
	t.Helper()
	if _, err := g.f.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
}

// script writes a shell script for a test process to run. A file, because a
// trap inside a trap inside `sh -c` is three levels of quoting.
//
// Where the script is to be the process itself, run it as "exec sh <path>".
// Given the bare path, dash forks to run it and waits: the process is then a
// shell with no trap, which dies of the SIGTERM whatever the script does. bash
// (macOS's /bin/sh) execs instead, so the difference only shows on Linux.
func script(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// killOnCleanup makes sure a failing test does not leave its processes behind.
func killOnCleanup(t *testing.T, l *lineLog) {
	t.Cleanup(func() {
		for _, pid := range l.pids() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

// Stop sent SIGTERM and then cancelled the context the command was built with,
// which os/exec answers with SIGKILL. A process handling SIGTERM was dead
// about 15ms later, its clean-up unfinished: `signal: killed`, every time, for
// every process Running Man stopped.
func TestStop_ProcessFinishesItsCleanUp(t *testing.T) {
	t.Parallel()
	g := newGate(t)
	log := &lineLog{}
	// `read` is a builtin, so the handler has no child: nothing here is a
	// descendant when the gate opens.
	w := New("p", "exec sh "+script(t, "main.sh", `
trap 'read go < "`+g.path+`"; echo clean; exit 0' TERM
echo ready
while :; do sleep 0.05; done
`), nil, "", log.handle)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(5*time.Second, func() bool { return log.contains("p: ready") }) {
		t.Fatal("the process did not start")
	}

	_ = w.Stop()
	g.open(t)
	err := w.Wait()

	if err != nil || !log.contains("p: clean") {
		t.Errorf("the process did not finish its SIGTERM handler: Wait() = %v, clean-up line seen: %v",
			err, log.contains("p: clean"))
	}
}

// A descendant handling SIGTERM was sent a second SIGTERM by the sweep, and
// SIGKILL 50ms after that, while its parent waited for it.
func TestStop_DescendantFinishesItsCleanUp(t *testing.T) {
	t.Parallel()
	g := newGate(t)
	log := &lineLog{}
	child := script(t, "child.sh", `
trap 'read go < "`+g.path+`"; echo child-clean; exit 0' TERM
echo ready
while :; do sleep 0.05; done
`)
	// The parent outlives the SIGTERM to wait for its child, as a server waits
	// for its workers.
	w := New("p", "exec sh "+script(t, "main.sh", `
trap 'wait; exit 0' TERM
sh `+child+` &
wait
wait
`), nil, "", log.handle)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(5*time.Second, func() bool { return log.contains("p: ready") }) {
		t.Fatal("the child did not start")
	}

	_ = w.Stop()
	g.open(t)
	err := w.Wait()

	if err != nil || !log.contains("p: child-clean") {
		t.Errorf("the child did not finish its SIGTERM handler: Wait() = %v, clean-up line seen: %v",
			err, log.contains("p: child-clean"))
	}
}

// A child ignoring SIGTERM, whose parent died of it at once, was never killed.
// By the time the process table was read the child belonged to pid 1, so it
// was not found as a descendant; and the SIGKILL at the end of the grace
// period was only sent while the process itself was running. It outlived
// Running Man, holding whatever port it had.
func TestStop_KillsOrphanThatIgnoresSIGTERM(t *testing.T) {
	t.Parallel()
	log := &lineLog{}
	killOnCleanup(t, log)
	// The child lets go of the output pipe, as a daemon does. Holding it
	// would keep Wait in its drain until the child died, and hide whether
	// Wait waits for the child itself.
	child := script(t, "child.sh", `
trap '' TERM
echo "pid=$$"
exec sleep 30 > /dev/null 2>&1
`)
	w := New("p", "sh "+child+" & wait", nil, "", log.handle)
	w.grace = 100 * time.Millisecond
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(5*time.Second, func() bool { return len(log.pids()) == 1 }) {
		t.Fatal("the child did not start")
	}
	orphan := log.pids()[0]

	_ = w.Stop()
	_ = w.Wait()

	// No waiting here: Wait returning means nothing is left.
	if alive(orphan) {
		t.Errorf("pid %d ignored SIGTERM and is still running after Wait()", orphan)
	}
}

// The sweep slept 50ms for each descendant that outlived its SIGTERM, one
// after another, inside Stop: 612ms for ten, with the manager's lock held.
// Stop signals and returns now, and what ignores SIGTERM is killed together
// at the end of the grace period.
func TestStop_DoesNotWaitOnStubbornDescendants(t *testing.T) {
	t.Parallel()
	const children = 10
	log := &lineLog{}
	killOnCleanup(t, log)
	child := script(t, "child.sh", `
trap '' TERM
echo "pid=$$"
exec sleep 30
`)
	w := New("p", "exec sh "+script(t, "main.sh", `
trap '' TERM
i=0
while [ $i -lt `+fmt.Sprint(children)+` ]; do sh `+child+` & i=$((i+1)); done
wait
`), nil, "", log.handle)
	w.grace = 100 * time.Millisecond
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(5*time.Second, func() bool { return len(log.pids()) == children }) {
		t.Fatalf("%d of %d children started", len(log.pids()), children)
	}

	start := time.Now()
	_ = w.Stop()
	// Ten sleeps were at least 500ms. One read of the process table is about
	// 15ms; the bound leaves room for a loaded machine.
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Errorf("Stop() took %v with %d descendants ignoring SIGTERM", took, children)
	}

	err := w.Wait()
	if err == nil || !strings.Contains(err.Error(), "killed") {
		t.Errorf("Wait() = %v, want the process killed at the end of the grace period", err)
	}
	for _, pid := range log.pids() {
		if alive(pid) {
			t.Errorf("pid %d ignored SIGTERM and is still running after Wait()", pid)
		}
	}
}

// A descendant that started its own session is outside the process group, so
// only the process table connects it to the process -- and only while its
// parent is alive. The table is read before anything is signalled for that
// reason: read afterwards, with the parent already dead of the SIGTERM, this
// child is nobody's.
func TestStop_KillsDescendantOutsideTheGroup(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl is not installed; it is the portable way to call setsid")
	}
	log := &lineLog{}
	killOnCleanup(t, log)
	w := New("p", "exec sh "+script(t, "main.sh", `
perl -MPOSIX -e '$SIG{TERM} = "IGNORE"; setsid(); $| = 1; print "pid=$$\n"; exec "sleep", "30"' &
wait
`), nil, "", log.handle)
	w.grace = 100 * time.Millisecond
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(5*time.Second, func() bool { return len(log.pids()) == 1 }) {
		t.Fatal("the child did not start")
	}
	outside := log.pids()[0]

	_ = w.Stop()
	_ = w.Wait()

	if alive(outside) {
		t.Errorf("pid %d left the process group and is still running after Wait()", outside)
	}
}

func TestStopSet(t *testing.T) {
	t.Parallel()
	entries := []procEntry{
		{pid: 100, ppid: 1, pgid: 100},   // the process
		{pid: 101, ppid: 100, pgid: 100}, // a child
		{pid: 102, ppid: 101, pgid: 100}, // a grandchild
		{pid: 103, ppid: 1, pgid: 100},   // orphaned, still in the group
		{pid: 104, ppid: 100, pgid: 104}, // a child in its own session
		{pid: 105, ppid: 104, pgid: 104}, // and that child's child
		{pid: 200, ppid: 1, pgid: 200},   // someone else
		{pid: 201, ppid: 200, pgid: 200},
	}

	members, listed := stopSet(entries, 100)
	if !listed {
		t.Error("the process is in the listing but was reported missing")
	}
	var got []int
	for pid := range members {
		got = append(got, pid)
	}
	slices.Sort(got)
	if want := []int{101, 102, 103, 104, 105}; !slices.Equal(got, want) {
		t.Errorf("stopSet = %v, want %v", got, want)
	}

	if _, listed := stopSet(entries, 999); listed {
		t.Error("a pid that is not in the listing was reported as listed")
	}
}

// Wait did not wait for a recurring process's run, only for the manager to be
// stopped. A run in flight when Running Man quit was sent SIGTERM and then
// left: Running Man exited before the grace period ended, taking the SIGKILL
// with it.
func TestManager_WaitCoversARecurringRunInFlight(t *testing.T) {
	t.Parallel()
	log := &lineLog{}
	killOnCleanup(t, log)
	m := NewManager([]ProcessConfig{{
		Name: "p",
		Command: "exec sh " + script(t, "run.sh", `
trap '' TERM
echo "pid=$$"
exec sleep 30 > /dev/null 2>&1
`),
		Interval: "1h",
	}}, log.handle)
	m.grace = 100 * time.Millisecond
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitFor(5*time.Second, func() bool { return len(log.pids()) == 1 }) {
		t.Fatal("the run did not start")
	}
	run := log.pids()[0]

	_ = m.Stop()
	_ = m.Wait()

	if alive(run) {
		t.Errorf("pid %d, a recurring run, is still running after Wait()", run)
	}
}

// A restart waits for the old run while the manager's own waiter is still
// waiting for it, and os/exec allows one Wait. The second caller got "Wait was
// already called" or "wait: no child processes", at once or not depending on
// which won, so a restart could start the new run before the old was gone.
func TestProcessWrapper_WaitFromSeveralCallers(t *testing.T) {
	t.Parallel()
	g := newGate(t)
	w := New("p", `read go < "`+g.path+`"; exit 3`, nil, "", nil)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}

	const callers = 4
	errs := make(chan error, callers)
	for range callers {
		go func() { errs <- w.Wait() }()
	}
	g.open(t)

	for range callers {
		err := <-errs
		var exited *exec.ExitError
		if !errors.As(err, &exited) || exited.ExitCode() != 3 {
			t.Errorf("Wait() = %v, want exit status 3 for every caller", err)
		}
	}
}

// Wait's waiter for a process ends when that process is restarted, so the new
// run had nobody waiting for it. Headless, where Wait is what Running Man
// exits on, it exited with a restarted process still inside its grace period.
func TestManager_WaitCoversARestartedProcess(t *testing.T) {
	t.Parallel()
	log := &lineLog{}
	killOnCleanup(t, log)
	m := NewManager([]ProcessConfig{
		{Name: "keep", Command: "exec sleep 30"},
		{Name: "p", Command: "exec sh " + script(t, "run.sh", `
trap '' TERM
echo "pid=$$"
exec sleep 30 > /dev/null 2>&1
`)},
	}, log.handle)
	m.grace = 100 * time.Millisecond
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		_ = m.Wait()
	}()
	if !waitFor(5*time.Second, func() bool { return len(log.pids()) == 1 }) {
		t.Fatal("the process did not start")
	}
	if err := m.Restart("p"); err != nil {
		t.Fatal(err)
	}
	if !waitFor(5*time.Second, func() bool { return len(log.pids()) == 2 }) {
		t.Fatal("the process did not restart")
	}
	restarted := log.pids()[1]

	_ = m.Stop()
	<-waited

	if alive(restarted) {
		t.Errorf("pid %d, a restarted process, is still running after Wait()", restarted)
	}
}
