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
	"context"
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
	cmd       *exec.Cmd
	name      string
	command   string
	args      []string
	shell     string
	stdout    io.ReadCloser
	stderr    io.ReadCloser
	handler   LineHandler
	onEnd     StreamEndHandler
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	killTimer *time.Timer
	timerMu   sync.Mutex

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
	ctx, cancel := context.WithCancel(context.Background())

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
	cmd := exec.CommandContext(ctx, shell, "-c", fullCommand)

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
		ctx:     ctx,
		cancel:  cancel,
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

// Wait waits for the process to complete and all output to be captured
func (w *ProcessWrapper) Wait() error {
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

	// Cancel kill timer if process exited gracefully
	w.timerMu.Lock()
	if w.killTimer != nil {
		w.killTimer.Stop()
		w.killTimer = nil
	}
	w.timerMu.Unlock()

	return err
}

// Stop gracefully stops the process and all its children
func (w *ProcessWrapper) Stop() error {
	if w.cmd.Process != nil {
		pid := w.cmd.Process.Pid
		// Get process group ID (negative PID sends signal to process group)
		pgid, err := syscall.Getpgid(pid)
		hasPgid := err == nil && pgid > 0

		if hasPgid {
			// We have PGID, kill entire process group
			// Send SIGTERM to entire process group
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
		} else {
			// If we can't get PGID, kill just the process
			// Send SIGTERM to process
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}

		// Also proactively find and kill any child processes
		// This helps with processes like Uvicorn that create child processes
		// Run it immediately (not in goroutine) to avoid races
		findAndKillChildProcesses(pid)

		// Give it 2 seconds to shut down gracefully (reduced from 5 for faster restart)
		w.timerMu.Lock()
		w.killTimer = time.AfterFunc(2*time.Second, func() {
			w.timerMu.Lock()
			defer w.timerMu.Unlock()

			// Check if process is still running
			if w.cmd.Process != nil && w.IsRunning() {
				termout.Errorf("[running-man] Process didn't stop gracefully, sending SIGKILL...\n")
				// Re-get PID and PGID since they might have changed
				currentPid := w.cmd.Process.Pid
				currentPgid, err := syscall.Getpgid(currentPid)
				currentHasPgid := err == nil && currentPgid > 0

				// Kill forcefully with SIGKILL
				if currentHasPgid {
					// Try to kill process group if we have it
					_ = syscall.Kill(-currentPgid, syscall.SIGKILL)
				} else {
					// Kill just the process
					_ = syscall.Kill(currentPid, syscall.SIGKILL)
				}
				// Also kill any remaining child processes
				findAndKillChildProcesses(currentPid)
			}
		})
		w.timerMu.Unlock()
	}

	// Cancel context
	w.cancel()

	return nil
}

// procEntry is one row of `ps` output: a pid, its parent, and its start time.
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
	lstart string
}

// psFormat lists pid, ppid and start time. lstart MUST stay last: it contains
// spaces ("Mon 14 Sep 19:04:51 2026"), so it can only be parsed as the
// remainder of the line.
const psFormat = "pid=,ppid=,lstart="

// listProcesses snapshots the process table.
func listProcesses() ([]procEntry, error) {
	output, err := exec.Command("ps", "-o", psFormat, "-A").Output()
	if err != nil {
		return nil, err
	}

	var entries []procEntry
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			// No start time available: skip rather than record a process we
			// cannot verify later. Failing safe matters more than completeness.
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			continue
		}
		entries = append(entries, procEntry{
			pid:    pid,
			ppid:   ppid,
			lstart: strings.Join(fields[2:], " "),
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

// findAndKillChildProcesses kills the descendants of parentPid.
//
// Verifies each pid's start time immediately before signalling it, so a pid
// recycled since the snapshot is skipped rather than killed.
func findAndKillChildProcesses(parentPid int) {
	entries, err := listProcesses()
	if err != nil {
		termout.Errorf("[running-man] Warning: failed to list processes: %v\n", err)
		return
	}

	// Build the descendant set, remembering each one's start time.
	descendants := make(map[int]string)
	for changed := true; changed; {
		changed = false
		for _, e := range entries {
			if _, known := descendants[e.pid]; known {
				continue
			}
			_, parentIsDescendant := descendants[e.ppid]
			if e.ppid == parentPid || parentIsDescendant {
				descendants[e.pid] = e.lstart
				changed = true
			}
		}
	}

	for pid, snapshotStart := range descendants {
		// Re-check just before signalling. An identical start time means this
		// is still the same process; anything else means the pid was recycled
		// or the process is already gone.
		if current := startTimeOf(pid); current != snapshotStart {
			continue
		}

		_ = syscall.Kill(pid, syscall.SIGTERM)
		time.Sleep(50 * time.Millisecond)

		// Verify again before escalating: SIGTERM may have worked, and the pid
		// could have been reused in the interval.
		if current := startTimeOf(pid); current != snapshotStart {
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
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
