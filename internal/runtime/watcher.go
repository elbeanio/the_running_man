package runtime

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/elbeanio/the_running_man/internal/termout"
)

// stream is what the watcher needs from a log stream: *ContainerStreamer, or a
// fake in tests.
type stream interface {
	Stop() error
	Wait() error
	Delivered() (time.Time, []string)
}

// Watcher keeps a log stream attached to every running container of the
// watched Compose services, including containers that start after Running Man
// attached.
//
// Without it, streams were attached once, at startup. A container's log stream
// ends when the container stops, and nothing attached a new one when it
// started again -- so a restart, a crash with a restart policy, or a
// `docker compose up` that recreated a container silently ended capture for
// it. Reproduced against a real container: after `docker compose restart`,
// Docker logged the new run and Running Man held none of it. A service that was
// not running at startup was never picked up either.
//
// The watcher holds a Runtime rather than a *Client; the same
// start/restart/die logic applies on both runtimes, and the watcher's
// only wire-specific call (the startedAt lookup) goes through a tiny
// `startedAtFn` field that takes a container id and returns the
// started-at time. Built-in default delegates to the runtime's Inspect.
type Watcher struct {
	runtime  Runtime
	project  string
	services map[string]bool
	history  time.Duration
	handler  LineHandler
	onEnd    StreamEndHandler

	// startedAt and open are fields so tests can stand in for them.
	startedAt func(ctx context.Context, id string) (time.Time, error)
	open      func(c Container, from time.Time, delivered []string) (stream, error)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	attached map[string]attachment // by container ID
}

// attachment is the stream for one run of one container.
type attachment struct {
	stream    stream
	startedAt time.Time
	container Container
}

// errStopped is returned by Attach once the watcher has been stopped.
var errStopped = errors.New("the container watcher is stopped")

// NewWatcher creates a watcher for the given Compose project and services.
// history is the replay window for a container seen for the first time; see
// NewContainerStreamer.
func NewWatcher(rt Runtime, project string, services []string, history time.Duration, handler LineHandler, onEnd StreamEndHandler) *Watcher {
	ctx, cancel := context.WithCancel(context.Background())
	w := &Watcher{
		runtime:  rt,
		project:  project,
		services: make(map[string]bool, len(services)),
		history:  history,
		handler:  handler,
		onEnd:    onEnd,
		ctx:      ctx,
		cancel:   cancel,
		attached: map[string]attachment{},
	}
	for _, s := range services {
		w.services[s] = true
	}
	w.startedAt = func(ctx context.Context, id string) (time.Time, error) {
		info, err := rt.Inspect(ctx, id)
		if err != nil {
			return time.Time{}, err
		}
		// The real start time, never a constant: Attach takes an unchanged
		// start time to mean the run it is already streaming, so a constant
		// here makes every restart look like nothing happened.
		return info.StartedAt, nil
	}
	w.open = func(c Container, from time.Time, delivered []string) (stream, error) {
		s := NewContainerStreamer(rt, c.ID, c.Name, w.handler, w.history)
		s.OnStreamEnd(w.onEnd)
		if !from.IsZero() {
			s.ReplayFrom(from)
			s.SkipDelivered(from, delivered)
		}
		if err := s.Start(); err != nil {
			return nil, err
		}
		return s, nil
	}
	return w
}

// Attach streams the container's logs, unless its current run is already
// being streamed.
//
// A container seen before is a restart -- the ID survives one -- so it is
// streamed from the new run's start, bounded by the retention window. The
// history window would replay the previous run, which was captured already.
func (w *Watcher) Attach(c Container) error {
	startedAt, err := w.startedAt(w.ctx, c.ID)
	if err != nil {
		return err
	}

	// Held across opening the stream, so two reports of the same run (startup
	// discovery and a start event) cannot both open one, and so Stop cannot
	// sweep between the check and the registration.
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.ctx.Err() != nil {
		return errStopped
	}
	prev, seen := w.attached[c.ID]
	if seen && prev.startedAt.Equal(startedAt) {
		return nil
	}

	var from time.Time
	var delivered []string
	if seen {
		from = startedAt
		// On Docker the previous stream is over already: it ends when the
		// container stops. On podman it is not. It carries on into the new
		// run, and has delivered that run's first lines by the time the start
		// event gets here, so replaying from the run's start would deliver
		// them twice. Stop it, wait until it has delivered its last line, and
		// replay from that line, dropping what it delivered at that instant.
		//
		// The wait is under the lock and is short: a stopped stream ends as
		// soon as its read is cancelled.
		_ = prev.stream.Stop()
		_ = prev.stream.Wait()
		// Compared to the second, because podman 5.7 stamps a line to the
		// second: a line of the new run can carry a time before the run's
		// start. A last line from the old run that passes this, written in
		// the second the new run started, is as good a place to resume: the
		// replay is of everything after what was delivered, either way.
		if last, lines := prev.stream.Delivered(); !last.Before(from.Truncate(time.Second)) {
			from, delivered = last, lines
		}
		if floor := time.Now().Add(-w.history); from.Before(floor) {
			from, delivered = floor, nil
		}
	}

	s, err := w.open(c, from, delivered)
	if err != nil {
		return err
	}
	w.attached[c.ID] = attachment{stream: s, startedAt: startedAt, container: c}
	return nil
}

// onEvent attaches a watched service's container when it starts.
func (w *Watcher) onEvent(e ContainerEvent) {
	if e.Type != "start" || !w.services[e.ServiceName] {
		return
	}
	c := Container{ID: e.ContainerID, Name: e.Name, ServiceName: e.ServiceName, ProjectName: w.project}
	if err := w.Attach(c); err != nil && !errors.Is(err, errStopped) {
		termout.Errorf("[running-man] Failed to attach to %s after it started: %v\n", e.Name, err)
	}
}

// Watch follows the project's container events until Stop, attaching each
// watched container that starts.
//
// If the event stream drops -- the daemon restarting, say -- it reconnects,
// then runs discover and attaches whatever is running, since starts during
// the gap were missed.
func (w *Watcher) Watch(discover func() ([]Container, error)) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		for {
			err := w.runtime.WatchEvents(w.ctx, w.project, w.onEvent)
			if w.ctx.Err() != nil {
				return
			}
			termout.Errorf("[running-man] Lost the runtime event stream (%v); reconnecting\n", err)
			select {
			case <-time.After(2 * time.Second):
			case <-w.ctx.Done():
				return
			}
			containers, err := discover()
			if err != nil {
				termout.Errorf("[running-man] Failed to rediscover containers: %v\n", err)
				continue
			}
			for _, c := range containers {
				if err := w.Attach(c); err != nil && !errors.Is(err, errStopped) {
					termout.Errorf("[running-man] Failed to attach to %s: %v\n", c.Name, err)
				}
			}
		}
	}()
}

// SourcesFor returns the log sources of the service's attached containers, in
// name order.
func (w *Watcher) SourcesFor(service string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var names []string
	for _, a := range w.attached {
		if a.container.ServiceName == service {
			names = append(names, a.container.Name)
		}
	}
	slices.Sort(names)
	return names
}

// Stop stops watching and stops every stream. Nothing is attached after it.
func (w *Watcher) Stop() {
	w.cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.attached {
		_ = a.stream.Stop()
	}
}

// Wait waits for the event loop and every stream to finish.
func (w *Watcher) Wait() {
	w.wg.Wait()
	w.mu.Lock()
	streams := make([]stream, 0, len(w.attached))
	for _, a := range w.attached {
		streams = append(streams, a.stream)
	}
	w.mu.Unlock()
	for _, s := range streams {
		_ = s.Wait()
	}
}
