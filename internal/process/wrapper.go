//go:build !windows
// +build !windows

// Package process provides process wrapping and lifecycle management.
//
// SECURITY MODEL: All processes are executed via shell -c to enable full shell features
// (cd, &&, ||, pipes, redirections, variable expansion, etc.). This means shell metacharacters
// and command substitution will be interpreted.
//
// This is a local development tool. All commands come from sources the developer controls:
//   - CLI flags they type themselves
//   - Config files on their local filesystem
//   - Docker Compose files they created
//
// If an attacker can modify these sources, they already have full access to the system.
// There is no security boundary to defend - the user is intentionally running arbitrary commands.
//
// NOTE: Currently only supports Unix-like systems (macOS, Linux). Default shell: /bin/sh.
package process

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/elbeanio/the_running_man/internal/termout"
	"github.com/elbeanio/the_running_man/internal/tracing"
)

// LineHandler is called for each line of output
type LineHandler func(source string, line string, timestamp time.Time, isStderr bool)

// StreamEndHandler is called when stdout or stderr reaches its end, after the
// stream's last line has gone to the LineHandler. It exists so a consumer that
// holds lines back -- the parser, accumulating a traceback -- can release them:
// without it, whatever was held when the process stopped writing was never
// emitted.
type StreamEndHandler func(source string, isStderr bool)

// MaxLineBytes is the largest single line kept intact. Longer lines are
// truncated to this length rather than ending capture for the stream.
const MaxLineBytes = 1024 * 1024

// streamReadBufferBytes is the read buffer size; unrelated to the maximum line
// length, which is handled by accumulating across reads.
const streamReadBufferBytes = 64 * 1024

// readLine reads one newline-terminated line, keeping at most maxBytes of it.
//
// If the line is longer, the excess is read and discarded so that parsing
// resumes cleanly at the next newline, and truncated is true. The returned
// line never includes the trailing newline. A final line with no newline is
// returned with err == io.EOF.
func readLine(reader *bufio.Reader, maxBytes int) (line string, truncated bool, err error) {
	var buf []byte

	for {
		chunk, readErr := reader.ReadSlice('\n')

		if len(buf) < maxBytes {
			room := maxBytes - len(buf)
			if len(chunk) <= room {
				buf = append(buf, chunk...)
			} else {
				buf = append(buf, chunk[:room]...)
				truncated = true
			}
		} else if len(chunk) > 0 {
			truncated = true
		}

		if readErr == bufio.ErrBufferFull {
			// Line is longer than the read buffer: keep going to find the newline.
			continue
		}

		return strings.TrimRight(string(buf), "\r\n"), truncated, readErr
	}
}

// outputDrainTimeout bounds how long Wait blocks for the output readers before
// reaping the process. Only reached when something other than the direct child
// still holds the pipe open, since an exited process's pipes produce EOF
// immediately.
//
// A var rather than a const so tests can shorten it; treat as read-only
// otherwise.
var outputDrainTimeout = 5 * time.Second

// ProcessWrapper wraps a child process and captures its output
type ProcessWrapper struct {
	cmd     *exec.Cmd
	name    string
	command string
	args    []string
	shell   string
	stdout  io.ReadCloser
	stderr  io.ReadCloser
	handler LineHandler
	onEnd   StreamEndHandler
	wg      sync.WaitGroup

	// waitOnce makes Wait safe to call from several goroutines; waitErr is
	// what they all return.
	waitOnce sync.Once
	waitErr  error

	// grace is StopGrace, shortened by tests.
	grace time.Duration
	// stopping is the stop in progress, if any. Guarded by stopMu.
	stopMu   sync.Mutex
	stopping *stopping

	// State below is owned by the wrapper and guarded by stateMu.
	//
	// It used to proxy cmd.Process and cmd.ProcessState instead. Readers took
	// stateMu.RLock and were documented "safe to call concurrently", but nothing
	// took stateMu for WRITING -- ProcessState is written inside
	// (*exec.Cmd).Wait, which knows nothing about this mutex. The lock only
	// serialised readers against each other, so the race against Wait remained
	// and the comments gave false assurance. os/exec documents ProcessState as
	// safe to read only after Wait returns.
	//
	// Now the wrapper records what it needs under the lock, and readers never
	// touch cmd.
	stateMu   sync.RWMutex
	started   bool
	pid       int
	exited    bool
	exitCode  int
	startTime time.Time
}

// New creates a new ProcessWrapper for the given command.
//
// Commands are executed via shell -c to enable shell features like cd, &&, pipes, etc.
// The command and args are joined with spaces to form the full shell command string.
// If shell is empty, defaults to /bin/sh.
//
// Example:
//
//	New("frontend", "cd", []string{"frontend", "&&", "npm", "start"}, "/bin/bash", handler)
//	Executes: /bin/bash -c "cd frontend && npm start"
//
// Or more simply:
//
//	New("frontend", "cd frontend && npm start", []string{}, "/bin/bash", handler)
//	Executes: /bin/bash -c "cd frontend && npm start"
func New(name string, command string, args []string, shell string, handler LineHandler) *ProcessWrapper {
	return NewWithOTEL(name, command, args, shell, handler, "", 0, false)
}

// NewWithOTEL creates a new ProcessWrapper with OpenTelemetry environment variable injection.
// If otelEndpoint is not empty and otelEnabled is true, OTEL environment variables will be injected.
// Terminal pass-through is suppressed via internal/termout when something else
// owns the screen; the wrapper has no opinion about it.
func NewWithOTEL(name string, command string, args []string, shell string, handler LineHandler, otelEndpoint string, otelPort int, otelEnabled bool) *ProcessWrapper {
	// Default to /bin/sh if no shell specified
	if shell == "" {
		shell = "/bin/sh"
	}

	// Build the full command string for shell execution
	var fullCommand string
	if len(args) == 0 {
		fullCommand = command
	} else {
		fullCommand = command + " " + strings.Join(args, " ")
	}

	// Execute command in shell to support cd, &&, pipes, etc.
	//
	// Not exec.CommandContext. os/exec answers a cancelled context with
	// SIGKILL, and Stop cancelled it straight after sending SIGTERM, so no
	// process was ever given time to shut down.
	cmd := exec.Command(shell, "-c", fullCommand)

	// Set up session for proper termination of shell and all child processes
	// Using Setsid instead of Setpgid creates a new session which is better for
	// killing entire process trees (all descendants are in same session)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true, // Create new session
	}

	// Start with inherited environment. This is also all the shell has to
	// expand the command with: Running Man does not expand `$VAR` in a command
	// itself (see config.expandEnvVars). Variables a config key defines for a
	// process must be added here, or the command cannot use them.
	env := os.Environ()

	// Inject OTEL environment variables if enabled
	if otelEnabled && otelEndpoint != "" {
		// Build full endpoint URL with port if specified
		endpoint := otelEndpoint
		if otelPort > 0 {
			endpoint = fmt.Sprintf("%s:%d", otelEndpoint, otelPort)
		}

		// Inherited OTEL_* variables are replaced, not merged: a project's own
		// exporter settings would otherwise send its telemetry somewhere other
		// than the receiver Running Man is showing.
		cmd.Env = tracing.ProcessEnv(env, endpoint, name)
	} else {
		cmd.Env = env
	}

	return &ProcessWrapper{
		name:    name,
		command: command,
		args:    args,
		shell:   shell,
		cmd:     cmd,
		handler: handler,
		grace:   StopGrace,
	}
}

// Start starts the wrapped process and begins capturing output
func (w *ProcessWrapper) Start() error {
	// Setup stdout pipe
	stdout, err := w.cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	w.stdout = stdout

	// Setup stderr pipe
	stderr, err := w.cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("failed to create stderr pipe: %w", err)
	}
	w.stderr = stderr

	// Start the process
	if err := w.cmd.Start(); err != nil {
		return fmt.Errorf("failed to start process: %w", err)
	}

	// Record start state under the lock, so concurrent readers of PID/StartTime
	// see a consistent view.
	w.stateMu.Lock()
	w.started = true
	w.startTime = time.Now()
	if w.cmd.Process != nil {
		w.pid = w.cmd.Process.Pid
	}
	w.stateMu.Unlock()

	// Start goroutines to read stdout and stderr
	w.wg.Add(2)
	go w.captureStream(stdout, false)
	go w.captureStream(stderr, true)

	return nil
}

// OnStreamEnd registers fn to be called as each output stream ends. It must be
// called before Start.
func (w *ProcessWrapper) OnStreamEnd(fn StreamEndHandler) {
	w.onEnd = fn
}

// captureStream reads lines from a stream and forwards them to the handler.
//
// Uses a bufio.Reader rather than a bufio.Scanner. A Scanner returns
// bufio.ErrTooLong on a line above its buffer limit and cannot continue, which
// ended capture for the stream permanently -- one minified bundle or base64
// blob and everything the process logged afterwards was lost. Worse, the error
// was only printed when not silent, and TUI mode is silent, so it happened
// invisibly.
//
// An over-long line is now truncated and kept, and the truncation is reported
// through the handler so it lands in the buffer rather than only on a terminal
// nobody is watching.
func (w *ProcessWrapper) captureStream(stream io.ReadCloser, isStderr bool) {
	defer w.wg.Done()
	// Reported before wg.Done, so it lands before Wait returns and therefore
	// before the manager reports how the process exited.
	defer func() {
		if w.onEnd != nil {
			w.onEnd(w.name, isStderr)
		}
	}()

	reader := bufio.NewReaderSize(stream, streamReadBufferBytes)

	for {
		line, truncated, err := readLine(reader, MaxLineBytes)

		if line != "" || truncated {
			timestamp := time.Now()

			if truncated {
				line += fmt.Sprintf(" [running-man: line truncated at %d bytes]", MaxLineBytes)
			}

			// Pass-through to terminal with process name prefix. Suppressed
			// by termout while something else owns the screen.
			if isStderr {
				termout.Errorf("[%s] %s\n", w.name, line)
			} else {
				termout.Printf("[%s] %s\n", w.name, line)
			}

			// Call handler if provided
			if w.handler != nil {
				w.handler(w.name, line, timestamp, isStderr)
			}
		}

		if err != nil {
			if err != io.EOF {
				termout.Errorf("[running-man] Error reading %s stream: %v\n", w.name, err)
			}
			return
		}
	}
}

// Wait waits for the process to complete, all output to be captured, and --
// if the process was stopped -- everything it started to be gone.
//
// Any number of callers may wait, and all get the same result. os/exec allows
// one Wait, and there are two callers whenever a process is restarted: the
// manager's waiter, and the restart. The loser got "Wait was already called"
// or "wait: no child processes", and returned without having waited.
func (w *ProcessWrapper) Wait() error {
	if w.PID() <= 0 {
		// Not started. Not remembered, so it can be waited for once it has.
		return w.cmd.Wait()
	}
	w.waitOnce.Do(func() { w.waitErr = w.wait() })
	return w.waitErr
}

func (w *ProcessWrapper) wait() error {
	// Drain the output readers BEFORE reaping the process.
	//
	// os/exec closes the stdout/stderr pipes inside cmd.Wait, and its docs are
	// explicit: "it is thus incorrect to call Wait before all reading from the
	// pipe has completed." Doing so discards whatever the readers had not yet
	// consumed -- which is exactly the output you most want when a process dies.
	//
	// This was previously the other way round, and it lost output
	// intermittently. It showed up as CI failures whose symptom was a scanner
	// error ("read |0: file already closed") alongside a test finding no
	// captured output at all. An earlier attempt to fix it suppressed the error
	// message, which hid the data loss instead of preventing it.
	//
	// The wait is bounded. A grandchild that inherits the pipe and outlives its
	// parent never produces EOF -- common in dev, where a dev server spawns
	// workers -- so in that case accept possible truncation rather than
	// blocking forever.
	drained := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(drained)
	}()

	select {
	case <-drained:
	case <-time.After(outputDrainTimeout):
		termout.Errorf(
			"[running-man] %s: output readers still active after %s, "+
				"reaping anyway (a child process may still hold the pipe open)\n",
			w.name, outputDrainTimeout)
	}

	// Reap the process. Safe now: the readers have finished (or we have given up
	// on them), so closing the pipes cannot discard buffered output.
	err := w.cmd.Wait()

	// Capture the exit state under stateMu before anything can read it.
	w.recordExit()

	// A stopped process is not stopped until what it started is.
	w.awaitStopped()

	return err
}

// StopGrace is how long a stopped process and its descendants have to exit
// after SIGTERM before they are sent SIGKILL.
const StopGrace = 2 * time.Second

// stopping is a stop in progress: what was signalled, and the timer that kills
// whatever is left of it at the end of the grace period.
type stopping struct {
	// members is the process's descendants and the rest of its process group
	// as they stood when Stop was called, by pid. Not the process itself,
	// which Wait reaps.
	members map[int]procEntry
	timer   *time.Timer
	// killed is closed once the timer has sent its SIGKILLs.
	killed chan struct{}
}

// Stop asks the process and everything it started to exit, and returns without
// waiting for them. Whatever is still alive after the grace period is sent
// SIGKILL; Wait returns once all of it is gone.
//
// Stopping a process that has not started, has exited, or is already being
// stopped does nothing.
func (w *ProcessWrapper) Stop() error {
	w.stopMu.Lock()
	defer w.stopMu.Unlock()

	pid := w.PID()
	if pid <= 0 || w.stopping != nil || !w.IsRunning() {
		return nil
	}

	// List what there is to stop BEFORE signalling. A parent that dies of the
	// SIGTERM takes its parent links with it: its children belong to pid 1 a
	// moment later, and a list made then misses the ones that ignored the
	// signal. That was the order here, and those children outlived Running
	// Man.
	members := map[int]procEntry{}
	if entries, err := listProcesses(); err != nil {
		// Carry on: the group can still be signalled, which reaches all but a
		// descendant that has left it.
		termout.Errorf("[running-man] Warning: failed to list processes: %v\n", err)
	} else {
		var listed bool
		if members, listed = stopSet(entries, pid); !listed {
			// Reaped between the check above and the listing, so the pid is
			// no longer ours to signal.
			return nil
		}
	}

	// The process leads its own session, so its group id is its pid.
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		_ = w.cmd.Process.Signal(syscall.SIGTERM)
	}
	// A descendant that left the group did not get that. One inside it must
	// not be signalled twice: to some servers a second signal means "now".
	for _, m := range members {
		if m.pgid != pid && startTimeOf(m.pid) == m.lstart {
			_ = syscall.Kill(m.pid, syscall.SIGTERM)
		}
	}

	st := &stopping{members: members, killed: make(chan struct{})}
	st.timer = time.AfterFunc(w.grace, func() {
		w.killSurvivors(pid, st)
		close(st.killed)
	})
	w.stopping = st

	return nil
}

// killSurvivors sends SIGKILL to whatever Stop signalled that is still alive.
//
// Whether or not the process itself has exited. It used to be only while it
// was running, so a child that outlived its parent was never killed.
func (w *ProcessWrapper) killSurvivors(pid int, st *stopping) {
	// The group as a whole only while its leader is unreaped. Afterwards the
	// leader's pid, which is the group's id, can belong to something else.
	if w.IsRunning() {
		termout.Errorf("[running-man] %s did not stop within %s, sending SIGKILL\n", w.name, w.grace)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	if len(st.members) == 0 {
		return
	}

	// The members one by one, each only if a fresh listing shows the same pid
	// with the same start time: a pid recycled since Stop is skipped.
	entries, err := listProcesses()
	if err != nil {
		termout.Errorf("[running-man] Warning: failed to list processes: %v\n", err)
		return
	}
	for _, e := range entries {
		if m, ok := st.members[e.pid]; ok && m.lstart == e.lstart {
			_ = syscall.Kill(e.pid, syscall.SIGKILL)
		}
	}
}

// killLanding bounds how long awaitStopped waits for SIGKILL to take effect.
// It cannot be refused, so this is only reached by a pid that was recycled
// and so was never sent it.
const killLanding = time.Second

// awaitStopped blocks until everything Stop signalled is gone, which is at
// most the grace period and the time SIGKILL takes to land. It returns at once
// for a process that exited without being stopped.
//
// Restart starts the new run when Wait returns, and Running Man exits when the
// last Wait does. So this is what keeps an old worker from still holding the
// port the new run binds, and from outliving the instance.
func (w *ProcessWrapper) awaitStopped() {
	w.stopMu.Lock()
	st := w.stopping
	w.stopMu.Unlock()
	if st == nil {
		return
	}
	defer st.timer.Stop()

	for {
		if !anyAlive(st.members) {
			return
		}
		select {
		case <-st.killed:
			for deadline := time.Now().Add(killLanding); anyAlive(st.members) && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// anyAlive reports whether any of the pids exists. Signal 0 rather than a
// listing, since this is polled; a pid recycled onto another user's process
// reads as gone, and one recycled onto ours reads as alive until killLanding.
func anyAlive(members map[int]procEntry) bool {
	for pid := range members {
		if syscall.Kill(pid, 0) == nil {
			return true
		}
	}
	return false
}

// procEntry is one row of `ps` output: a pid, its parent, its process group and
// its start time.
//
// The start time is the point of this type. A pid alone cannot be killed
// safely: between listing processes and sending the signal, the pid may have
// been recycled onto something unrelated. A process's start time never
// changes, so re-reading it immediately before the kill and comparing detects
// reuse. This tool exists because something killed the developer's dev server,
// so killing the wrong process is its worst available failure.
type procEntry struct {
	pid    int
	ppid   int
	pgid   int
	lstart string
}

// psFormat lists pid, ppid, pgid and start time. lstart MUST stay last: it contains
// spaces ("Mon 14 Sep 19:04:51 2026"), so it can only be parsed as the
// remainder of the line.
const psFormat = "pid=,ppid=,pgid=,lstart="

// listProcesses snapshots the process table.
func listProcesses() ([]procEntry, error) {
	output, err := exec.Command("ps", "-o", psFormat, "-A").Output()
	if err != nil {
		return nil, err
	}

	var entries []procEntry
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			// No start time available: skip rather than record a process we
			// cannot verify later. Failing safe matters more than completeness.
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		entries = append(entries, procEntry{
			pid:    pid,
			ppid:   ppid,
			pgid:   pgid,
			lstart: strings.Join(fields[3:], " "),
		})
	}
	return entries, nil
}

// startTimeOf returns a pid's current start time, or "" if it is gone.
func startTimeOf(pid int) string {
	output, err := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(output)), " ")
}

// stopSet picks out of a listing what stopping pid must also stop: its
// descendants, and the other members of its process group. listed is false if
// pid itself is not in the listing.
//
// Both, because either alone misses something. A descendant can leave the
// group (a child that starts its own session), and a member of the group can
// stop being a descendant: when its parent exits it is handed to pid 1, and
// nothing but its group id still ties it to the process.
func stopSet(entries []procEntry, pid int) (members map[int]procEntry, listed bool) {
	members = make(map[int]procEntry)
	for changed := true; changed; {
		changed = false
		for _, e := range entries {
			if e.pid == pid {
				listed = true
				continue
			}
			if _, known := members[e.pid]; known {
				continue
			}
			_, parentIsMember := members[e.ppid]
			if e.ppid == pid || e.pgid == pid || parentIsMember {
				members[e.pid] = e
				changed = true
			}
		}
	}
	return members, listed
}

// recordExit captures the process's final state under the lock, so readers
// never have to touch cmd.ProcessState concurrently with cmd.Wait().
func (w *ProcessWrapper) recordExit() {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()

	w.exited = true
	if w.cmd.ProcessState != nil {
		w.exitCode = w.cmd.ProcessState.ExitCode()
	} else {
		w.exitCode = -1
	}
}

// ExitCode returns the exit code of the process, or -1 if still running.
// This method is safe to call concurrently.
func (w *ProcessWrapper) ExitCode() int {
	w.stateMu.RLock()
	defer w.stateMu.RUnlock()

	if !w.exited {
		return -1
	}
	return w.exitCode
}

// PID returns the process ID, or -1 if not started.
// This method is safe to call concurrently.
func (w *ProcessWrapper) PID() int {
	w.stateMu.RLock()
	defer w.stateMu.RUnlock()

	if !w.started {
		return -1
	}
	return w.pid
}

// IsRunning returns true if the process is still running.
// Returns true for processes that haven't been started yet.
// This method is safe to call concurrently.
func (w *ProcessWrapper) IsRunning() bool {
	w.stateMu.RLock()
	defer w.stateMu.RUnlock()

	return !w.exited
}

// GetStatus returns the process status: "running", "stopped", or "failed".
// A process that exited with code 0 is "stopped", non-zero is "failed".
// This method is safe to call concurrently.
func (w *ProcessWrapper) GetStatus() string {
	w.stateMu.RLock()
	defer w.stateMu.RUnlock()

	if !w.exited {
		return "running"
	}
	if w.exitCode == 0 {
		return "stopped"
	}
	return "failed"
}

// StartTime returns when the process was started.
// Returns zero time if the process hasn't been started yet.
// This method is safe to call concurrently.
func (w *ProcessWrapper) StartTime() time.Time {
	w.stateMu.RLock()
	defer w.stateMu.RUnlock()

	return w.startTime
}

// CommandString returns the full command string including arguments.
// Returns just the command if no arguments were provided.
func (w *ProcessWrapper) CommandString() string {
	if len(w.args) == 0 {
		return w.command
	}
	return w.command + " " + strings.Join(w.args, " ")
}
