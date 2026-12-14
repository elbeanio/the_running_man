//go:build !windows
// +build !windows

package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/elbeanio/the_running_man/internal/termout"
)

// ProcessConfig represents a process configuration
type ProcessConfig struct {
	Name           string
	Type           string // web, api, worker, database, cache, etc.
	Description    string // Free-text description of the process
	URL            string // Optional URL for web applications
	Command        string
	Args           []string
	Shell          string // Shell to use (default: /bin/sh)
	RestartOnCrash bool   // Whether to restart process on crash (default: false)
	Interval       string // Interval for recurring execution (e.g., "1m", "30s", "5h")

	// DependsOn names the processes and Compose services that must be ready
	// before this process starts.
	DependsOn []string
	// Healthcheck says when this process is ready, for its dependents.
	Healthcheck *Healthcheck
}

// ProcessInfo contains runtime information about a process
type ProcessInfo struct {
	Name        string    `json:"name"`
	Type        string    `json:"type,omitempty"`        // web, api, worker, database, cache, etc.
	Description string    `json:"description,omitempty"` // Free-text description of the process
	URL         string    `json:"url,omitempty"`         // Optional URL for web applications
	Command     string    `json:"command"`
	PID         int       `json:"pid"`       // -1 if not started
	Status      string    `json:"status"`    // running, stopped, failed, waiting, pending, starting, blocked
	ExitCode    int       `json:"exit_code"` // -1 for running processes
	StartTime   time.Time `json:"start_time"`
	Interval    string    `json:"interval,omitempty"` // Interval for recurring execution (e.g., "1m", "30s")

	// Ports the process (or any of its descendants) is listening on. Observed,
	// not configured -- nothing in running-man.yml records a port. Empty when
	// the process listens on nothing, has exited, or ports could not be
	// determined; treat it as a hint, never a guarantee.
	Ports []int `json:"ports,omitempty"`

	// StartupError says why a process is blocked, or why its healthcheck
	// failed and stopped startup.
	StartupError string `json:"startup_error,omitempty"`

	// DependsOn and Healthcheck are the process's configured dependencies and
	// a description of its healthcheck, so a client can tell a process that
	// is ready from one that is merely running.
	DependsOn   []string `json:"depends_on,omitempty"`
	Healthcheck string   `json:"healthcheck,omitempty"`
}

// Manager manages multiple ProcessWrappers
type Manager struct {
	processes map[string]*ProcessWrapper
	configs   map[string]ProcessConfig
	handler   LineHandler
	onEnd     StreamEndHandler
	mu        sync.RWMutex
	sigChan   chan os.Signal
	ctx       context.Context
	cancel    context.CancelFunc

	// OTEL configuration
	otelEndpoint string
	otelPort     int
	otelEnabled  bool

	// order is the process names as configured. The processes and configs
	// maps have no order, and iterating them started and listed processes in a
	// different random order on every run.
	order []string

	// grace is StopGrace unless a test shortens it.
	grace time.Duration

	// runs counts the recurring runs in flight, so Wait can outlast them.
	// Guarded by runsMu; runsDone is signalled when it reaches zero.
	runs     int
	runsMu   sync.Mutex
	runsDone *sync.Cond

	// startup is the dependency state; see startup.go.
	startup        *startup
	serviceReady   ServiceReadiness
	serviceSources func(service string) []string
}

// NewManager creates a new Manager for multiple processes
func NewManager(configs []ProcessConfig, handler LineHandler) *Manager {
	return NewManagerWithOTEL(configs, handler, "", 0, false)
}

// NewManagerWithOTEL creates a new Manager with OpenTelemetry support
// Terminal pass-through is suppressed via internal/termout when something else
// owns the screen.
func NewManagerWithOTEL(configs []ProcessConfig, handler LineHandler, otelEndpoint string, otelPort int, otelEnabled bool) *Manager {
	ctx, cancel := context.WithCancel(context.Background())

	m := &Manager{
		processes:    make(map[string]*ProcessWrapper),
		configs:      make(map[string]ProcessConfig),
		handler:      handler,
		sigChan:      make(chan os.Signal, 1),
		ctx:          ctx,
		cancel:       cancel,
		otelEndpoint: otelEndpoint,
		otelPort:     otelPort,
		otelEnabled:  otelEnabled,
	}

	m.runsDone = sync.NewCond(&m.runsMu)

	// Store configs for later restart
	for _, cfg := range configs {
		if _, dup := m.configs[cfg.Name]; !dup {
			m.order = append(m.order, cfg.Name)
		}
		m.configs[cfg.Name] = cfg
	}
	m.startup = newStartup(m.configs)

	return m
}

// OnStreamEnd registers fn to be called as each output stream of every
// process run ends -- including runs started later by a restart or an
// interval. It must be called before Start.
func (m *Manager) OnStreamEnd(fn StreamEndHandler) {
	m.onEnd = fn
}

// newWrapper creates a wrapper for one run of a process. Every run goes
// through here so that none is created without the stream-end hook.
func (m *Manager) newWrapper(name string, cfg ProcessConfig) *ProcessWrapper {
	w := NewWithOTEL(name, cfg.Command, cfg.Args, cfg.Shell, m.feedHandler(name), m.otelEndpoint, m.otelPort, m.otelEnabled)
	w.OnStreamEnd(m.onEnd)
	if m.grace > 0 {
		w.grace = m.grace
	}
	return w
}

// adopt makes a run that has just started the process's current one -- unless
// the manager has been stopped meanwhile, in which case it reports false and
// the caller must stop the run itself.
//
// Every run started after Start goes through here, because a run can fork
// before Stop and register after it. Stop cancels the context, then takes the
// lock and stops every registered run. A run registering before that sweep is
// stopped by it; one registering after finds the context cancelled here. With
// no check, it was registered after the sweep and never stopped, and outlived
// Running Man.
func (m *Manager) adopt(name string, w *ProcessWrapper) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return false
	}
	m.processes[name] = w
	return true
}

// discard stops and reaps a run the manager would not adopt. Outside the lock:
// Stop walks the process table.
func discard(w *ProcessWrapper) {
	_ = w.Stop()
	_ = w.Wait()
}

// Start starts all managed processes
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Start each process, in the order configured. A process with dependencies
	// is started by its own goroutine once they are ready, so nothing here
	// waits on the slowest dependency.
	for _, name := range m.order {
		cfg := m.configs[name]
		// Check if this is a recurring process
		if cfg.Interval != "" {
			// Parse interval duration
			interval, err := time.ParseDuration(cfg.Interval)
			if err != nil {
				// Should not happen if Validate() was called
				return fmt.Errorf("invalid interval for process %s: %w", name, err)
			}

			// Start recurring process
			wrapper := m.newWrapper(name, cfg)
			m.processes[name] = wrapper

			// Start the recurring execution in a goroutine
			go m.startRecurringProcess(name, cfg, interval)
		} else if len(cfg.DependsOn) > 0 {
			go m.gate(name, cfg)
		} else {
			// Start regular (non-recurring) process
			wrapper := m.newWrapper(name, cfg)
			if err := wrapper.Start(); err != nil {
				// If any process fails to start, stop all started processes.
				// Cancelled first: a recurring process launched earlier in this
				// loop runs on the context, and without this it kept firing
				// after Start had returned the error.
				m.cancel()
				if err := m.stopAllLocked(); err != nil {
					termout.Errorf("[running-man] Failed to stop processes during cleanup: %v\n", err)
				}
				// Clear the processes map since all have been stopped
				m.processes = make(map[string]*ProcessWrapper)
				return fmt.Errorf("failed to start process %s: %w", name, err)
			}
			m.processes[name] = wrapper
			m.checkHealth(name, cfg)
		}
	}

	// Setup signal handlers after all processes are started
	m.setupSignalHandlers()

	return nil
}

// startRecurringProcess starts a process that runs at regular intervals
func (m *Manager) startRecurringProcess(name string, cfg ProcessConfig, interval time.Duration) {
	// The first run waits for any dependencies.
	if len(cfg.DependsOn) > 0 {
		if err := m.awaitDependencies(name, cfg); err != nil {
			if m.ctx.Err() == nil {
				m.halt(err)
			}
			return
		}
		m.startup.settle(name, "")
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Run immediately on start
	m.runRecurringProcess(name, cfg)

	for {
		select {
		case <-m.ctx.Done():
			// Context cancelled, stop the recurring process
			return
		case <-ticker.C:
			// Interval elapsed, run the process again
			m.runRecurringProcess(name, cfg)
		}
	}
}

// beginRun counts a recurring run in, unless the manager has been stopped.
// The check and the count are one step, so a run cannot slip in after
// awaitRuns has found none.
func (m *Manager) beginRun() bool {
	m.runsMu.Lock()
	defer m.runsMu.Unlock()
	if m.ctx.Err() != nil {
		return false
	}
	m.runs++
	return true
}

func (m *Manager) endRun() {
	m.runsMu.Lock()
	defer m.runsMu.Unlock()
	if m.runs--; m.runs == 0 {
		m.runsDone.Broadcast()
	}
}

// awaitRuns blocks until no recurring run is in flight. Only meaningful once
// the manager is stopped; before that another can always begin.
func (m *Manager) awaitRuns() {
	m.runsMu.Lock()
	defer m.runsMu.Unlock()
	for m.runs > 0 {
		m.runsDone.Wait()
	}
}

// runRecurringProcess executes a single instance of a recurring process
func (m *Manager) runRecurringProcess(name string, cfg ProcessConfig) {
	// The ticker and cancellation can be ready together, and select picks
	// between them at random, so a tick can arrive after Stop.
	if !m.beginRun() {
		return
	}
	defer m.endRun()

	// Create a new wrapper for this execution
	wrapper := m.newWrapper(name, cfg)

	// Start the process
	if err := wrapper.Start(); err != nil {
		termout.Errorf("[running-man] Failed to start recurring process %s: %v\n", name, err)
		if m.handler != nil {
			m.handler(name, fmt.Sprintf("Process %q failed to start: %v", name, err), time.Now(), true)
		}
		return
	}

	// Register the wrapper that is actually running, so the API reports this
	// run rather than the never-started placeholder created by Start().
	//
	// Without this, /processes reported pid -1 and status "running" forever for
	// every recurring process, regardless of whether its runs were succeeding,
	// because ProcessState stays nil on a wrapper whose Start() was never
	// called.
	if !m.adopt(name, wrapper) {
		discard(wrapper)
		return
	}

	// Wait for the process to complete
	err := wrapper.Wait()
	if err != nil {
		termout.Errorf("[running-man] Recurring process %s exited with error: %v\n", name, err)
	}
	// A recurring process that fails every run would otherwise be invisible in
	// the logs, since each run exits and is replaced by the next.
	m.reportExit(name, wrapper.ExitCode())
}

// Wait waits for all processes to complete
// Returns an error if any process exits with an error
// Automatically restarts crashed processes if restart_on_crash is enabled
// Note: Recurring processes (with interval) run forever until context is cancelled
//
// Wait must not be called concurrently. Each call spawns one waiter goroutine per
// managed process, and each waiter restarts the process if it crashes: two
// calls would restart it twice.
func (m *Manager) Wait() error {
	m.mu.RLock()
	// Filter out recurring processes. Configured processes, not just started
	// ones: a process waiting on dependencies starts after this is called.
	nonRecurringProcesses := make([]string, 0)
	hasRecurring := false
	for _, name := range m.order {
		_, started := m.processes[name]
		_, gated := m.startup.gated[name]
		if !started && !gated {
			continue
		}
		if m.configs[name].Interval != "" {
			// This is a recurring process, skip it (runs forever)
			hasRecurring = true
			continue
		}
		nonRecurringProcesses = append(nonRecurringProcesses, name)
	}
	m.mu.RUnlock()

	var firstErr error
	var mu sync.Mutex

	// Wait for each non-recurring process and handle restarts
	var wg sync.WaitGroup
	for _, name := range nonRecurringProcesses {
		wg.Add(1)
		go func(processName string) {
			defer wg.Done()

			// A gated process may not have started yet, and may never.
			if err := m.awaitStarted(processName); err != nil {
				if m.ctx.Err() == nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("process %s did not start: %w", processName, err)
					}
					mu.Unlock()
				}
				return
			}

			for {
				// Get current wrapper
				m.mu.RLock()
				wrapper, exists := m.processes[processName]
				cfg, hasCfg := m.configs[processName]
				m.mu.RUnlock()

				if !exists || !hasCfg {
					return
				}

				// Wait for process to exit
				err := wrapper.Wait()
				exitCode := wrapper.ExitCode()

				// Check if we should restart
				shouldRestart := cfg.RestartOnCrash && exitCode != 0

				// Check if we're shutting down (context cancelled)
				select {
				case <-m.ctx.Done():
					// Manager is shutting down, don't restart
					return
				default:
				}

				if !shouldRestart {
					// Process exited cleanly or restart not enabled
					if err != nil {
						mu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						mu.Unlock()
					}
					m.reportExit(processName, exitCode)
					return
				}

				// Log restart
				m.handler(processName, fmt.Sprintf("Process crashed with exit code %d, restarting...", exitCode), time.Now(), true)

				// Create new wrapper and restart
				newWrapper := m.newWrapper(processName, cfg)
				if err := newWrapper.Start(); err != nil {
					m.handler(processName, fmt.Sprintf("Failed to restart: %v", err), time.Now(), true)
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("failed to restart process %s: %w", processName, err)
					}
					mu.Unlock()
					return
				}

				if !m.adopt(processName, newWrapper) {
					discard(newWrapper)
					return
				}

				// Continue loop to wait for the restarted process
			}
		}(name)
	}

	wg.Wait()

	// Recurring processes are not in the wait group above -- they run on a timer
	// until the manager is stopped -- so keep blocking while any exist.
	//
	// This must stay conditional. Waiting on ctx.Done() unconditionally makes
	// Wait() never return for any configuration, which is what hung the test
	// suites in this package and internal/api. See
	// TestManager_WaitReturnsWhenNoRecurringProcesses.
	if hasRecurring {
		<-m.ctx.Done()

		// A run in flight has been signalled by Stop and is not gone yet.
		// Returning now lets Running Man exit before the grace period ends,
		// and with it the SIGKILL for a run that ignores SIGTERM.
		m.awaitRuns()
	}

	// Once stopped, wait for whatever is registered, not only for what the
	// waiters above were following. A waiter ends when its process is
	// restarted, so a restarted process has none: without this, Running Man
	// exited while that process was still inside its grace period.
	if m.ctx.Err() != nil {
		m.mu.RLock()
		registered := make([]*ProcessWrapper, 0, len(m.processes))
		for _, w := range m.processes {
			registered = append(registered, w)
		}
		m.mu.RUnlock()
		for _, w := range registered {
			// Not started: a recurring process between runs, or one still
			// waiting on its dependencies. Nothing to wait for.
			if w.PID() > 0 {
				_ = w.Wait()
			}
		}
	}

	return firstErr
}

// Stop stops all managed processes
func (m *Manager) Stop() error {
	// Cleanup signal handler
	signal.Stop(m.sigChan)
	m.cancel()

	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopAllLocked()
}

// stopAllLocked stops all processes (must be called with lock held)
func (m *Manager) stopAllLocked() error {
	var firstErr error

	for _, name := range m.stopOrder() {
		if err := m.processes[name].Stop(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("failed to stop process %s: %w", name, err)
		}
	}

	return firstErr
}

// stopOrder returns the registered processes in the order to stop them: the
// reverse of config order, so the last started is the first stopped. It was
// map order, different on every run.
//
// Each process is signalled without waiting for the one before it to exit, so
// this sets the order of the signals, not of the exits. Stopping an API
// strictly before its database needs depends_on.
func (m *Manager) stopOrder() []string {
	names := make([]string, 0, len(m.processes))
	for i := len(m.order) - 1; i >= 0; i-- {
		if _, ok := m.processes[m.order[i]]; ok {
			names = append(names, m.order[i])
		}
	}
	return names
}

// Restart stops and restarts a specific process by name
func (m *Manager) Restart(processName string) error {
	if m.ctx.Err() != nil {
		return fmt.Errorf("cannot restart process %s: the manager is stopped", processName)
	}

	m.mu.Lock()
	cfg, exists := m.configs[processName]
	if !exists {
		m.mu.Unlock()
		return fmt.Errorf("process %s not found", processName)
	}

	var existing *ProcessWrapper
	if proc, ok := m.processes[processName]; ok {
		existing = proc
		delete(m.processes, processName) // Remove from map while locked
	}
	m.mu.Unlock()

	// Wait outside the lock to avoid blocking other operations
	if existing != nil {
		// Log restart message if handler is available
		if m.handler != nil {
			m.handler(processName, "Restarting process...", time.Now(), false)
		}

		if err := existing.Stop(); err != nil {
			// Log warning through handler if available
			if m.handler != nil {
				m.handler("running-man", fmt.Sprintf("Warning: error stopping process %s: %v", processName, err), time.Now(), true)
			}
		}
		if err := existing.Wait(); err != nil {
			// Not an exit status, whatever it is: the process was asked to
			// stop, and one that handles SIGTERM picks its own (143 by
			// convention, 0, or whatever its framework returns).
			var exited *exec.ExitError
			if !errors.As(err, &exited) {
				// Log warning through handler if available
				if m.handler != nil {
					m.handler("running-man", fmt.Sprintf("Warning: error waiting for process %s: %v", processName, err), time.Now(), true)
				}
			}
		}
	}

	// Start new instance
	wrapper := m.newWrapper(cfg.Name, cfg)
	if err := wrapper.Start(); err != nil {
		return fmt.Errorf("failed to restart process %s: %w", processName, err)
	}

	if !m.adopt(processName, wrapper) {
		discard(wrapper)
		return fmt.Errorf("cannot restart process %s: the manager stopped during the restart", processName)
	}
	// Started now, whatever it was waiting for: a restart does not wait.
	m.startup.started(processName)
	m.checkHealth(processName, cfg)

	return nil
}

// ExitCodes returns a map of process names to their exit codes
func (m *Manager) ExitCodes() map[string]int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	codes := make(map[string]int)
	for name, p := range m.processes {
		codes[name] = p.ExitCode()
	}
	// A process blocked by a failed dependency never ran: it failed.
	for _, name := range m.order {
		if status, _ := m.startup.status(name); status == StatusBlocked {
			codes[name] = -1
		}
	}
	return codes
}

// ListProcesses returns information about all managed processes
func (m *Manager) ListProcesses() []ProcessInfo {
	m.mu.RLock()

	infos := make([]ProcessInfo, 0, len(m.order))
	for _, name := range m.order {
		if info, ok := m.infoLocked(name); ok {
			infos = append(infos, info)
		}
	}
	m.mu.RUnlock()

	addPorts(infos)
	return infos
}

// addPorts fills in the listening ports of the running processes in infos.
//
// Called after the manager's lock is released. Looking ports up shells out to
// ps and lsof, and doing that under the lock made Restart and Stop, which need
// it for writing, wait for every subprocess.
func addPorts(infos []ProcessInfo) {
	var pids []int
	for _, info := range infos {
		if info.Status == "running" {
			pids = append(pids, info.PID)
		}
	}
	if len(pids) == 0 {
		return
	}
	ports := ListeningPortsFor(pids)
	for i := range infos {
		if infos[i].Status == "running" {
			infos[i].Ports = ports[infos[i].PID]
		}
	}
}

// reportExit records a non-zero exit in the log buffer.
//
// Process failures were previously only printed to running-man's own stdout,
// so nothing about them reached the buffer: /logs had no record that a process
// had died, and /errors could return zero results while a process was sitting
// there failed. An agent asking "what went wrong?" got nothing back and had to
// already know to check /processes.
//
// The message deliberately contains the word "failed" so the plain-text parser
// classifies it as an error through its normal rules, rather than needing a
// special case. Sent with isStderr set, since that is what it is.
func (m *Manager) reportExit(processName string, exitCode int) {
	if exitCode == 0 || m.handler == nil {
		return
	}
	m.handler(processName,
		fmt.Sprintf("Process %q failed: exited with code %d", processName, exitCode),
		time.Now(), true)
}

// recurringStatus adjusts a status for recurring processes.
//
// A recurring process spends most of its life between runs. Reporting that as
// "stopped" is accurate for the last run but misleading about the process,
// which is healthy and waiting for its next tick -- so a caller (or an agent)
// would reasonably conclude the service was down. "waiting" says what is
// actually true. A failed last run still reports "failed", which is the thing
// worth noticing.
func recurringStatus(status, interval string, exitCode int) string {
	if interval == "" {
		return status
	}
	if status == "stopped" && exitCode == 0 {
		return "waiting"
	}
	return status
}

// ProcessNames returns a list of all managed process names.
// This is more efficient than ListProcesses when only names are needed.
// This method is safe to call concurrently.
func (m *Manager) ProcessNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.processes))
	for _, name := range m.order {
		if _, ok := m.processes[name]; ok {
			names = append(names, name)
		}
	}
	return names
}

// GetProcess returns information about a specific process
func (m *Manager) GetProcess(name string) (*ProcessInfo, error) {
	m.mu.RLock()
	info, exists := m.infoLocked(name)
	m.mu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("process %s not found", name)
	}

	infos := []ProcessInfo{info}
	addPorts(infos)
	return &infos[0], nil
}

// infoLocked describes one process, including one still waiting on its
// dependencies, which has no run yet. Called with m.mu held.
func (m *Manager) infoLocked(name string) (ProcessInfo, bool) {
	config, hasConfig := m.configs[name]
	p, started := m.processes[name]
	_, gated := m.startup.gated[name]
	if !started && !(hasConfig && gated) {
		return ProcessInfo{}, false
	}

	var info ProcessInfo
	if started {
		info = ProcessInfo{
			Name:      name,
			Command:   p.CommandString(),
			PID:       p.PID(),
			Status:    p.GetStatus(),
			StartTime: p.StartTime(),
			ExitCode:  p.ExitCode(), // Always include exit code (-1 for running processes)
		}
	} else {
		info = ProcessInfo{
			Name:     name,
			Command:  strings.TrimSpace(config.Command + " " + strings.Join(config.Args, " ")),
			PID:      -1,
			ExitCode: -1,
		}
	}
	// Add config fields if available
	if hasConfig {
		info.Type = config.Type
		info.Description = config.Description
		info.URL = config.URL
		info.Interval = config.Interval
		info.Status = recurringStatus(info.Status, config.Interval, info.ExitCode)
		info.DependsOn = config.DependsOn
		if config.Healthcheck != nil {
			info.Healthcheck = config.Healthcheck.String()
		}
	}
	m.applyStartup(&info)
	return info, true
}

// ShutdownSignals are the signals that stop Running Man and everything it
// manages. Every handler uses this list, so they cannot disagree.
//
// SIGHUP is among them because it is what closing the terminal sends -- the
// window, or the tmux session. It was missing: SIGHUP's default action ended
// Running Man without stopping anything it had started, and in testing nine
// processes survived two runs in a tmux session that was killed.
var ShutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// setupSignalHandlers stops every process on any of ShutdownSignals.
func (m *Manager) setupSignalHandlers() {
	signal.Notify(m.sigChan, ShutdownSignals...)

	go func() {
		select {
		case sig := <-m.sigChan:
			termout.Errorf("\n[running-man] Received %v, stopping all processes...\n", sig)
			if err := m.Stop(); err != nil {
				termout.Errorf("[running-man] Error stopping processes on signal: %v\n", err)
			}
		case <-m.ctx.Done():
			// Cleanup on manager shutdown
			signal.Stop(m.sigChan)
			return
		}
	}()
}
