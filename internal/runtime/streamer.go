package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"

	"github.com/elbeanio/the_running_man/internal/termout"
)

// LineHandler is called for each line of output from a container
type LineHandler func(source string, line string, timestamp time.Time, isStderr bool)

// StreamEndHandler is called when a container's log stream ends, once per
// output stream, after its last line. It lets the parser release a traceback
// it is still holding: a container gets no exit report, so nothing else would
// ever close it.
type StreamEndHandler func(source string, isStderr bool)

// maxContainerLineBytes caps a single line, matching the cap the process
// wrapper applies. A line longer than this is cut and marked rather than held
// in memory indefinitely.
const maxContainerLineBytes = 1024 * 1024

// ContainerStreamer streams logs from a Docker or podman container.
//
// The streamer holds a Runtime rather than a *Client because the same
// multiplexing-and-tail pattern applies to both runtimes; the runtime
// caller's `Logs()` and `Inspect()` adapt the wire shape and the
// streamer's consume() handles the multiplex demux uniformly.
type ContainerStreamer struct {
	runtime     Runtime
	containerID string
	name        string
	handler     LineHandler
	onEnd       StreamEndHandler
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup

	// history is how far back to replay when attaching. Zero replays nothing.
	history time.Duration

	// from, when set, replaces history as the replay start; see ReplayFrom.
	from time.Time

	// quiet stops lines being echoed to the terminal; see Quiet.
	quiet bool

	// What this stream last delivered, for a stream that takes over from it,
	// and what to drop because the stream it took over from delivered it. See
	// Delivered and SkipDelivered.
	deliveredMu sync.Mutex
	lastAt      time.Time
	lastLines   []string
	skipAt      time.Time
	skip        []string
}

// NewContainerStreamer creates a new streamer for the given container.
//
// history is how much of the container's existing log to replay on attach.
// Replaying is useful -- what happened just before attaching is often the
// point -- but it is bounded to the retention window, because replayed lines
// arrive now and would otherwise be held for a full retention period however
// old they were.
func NewContainerStreamer(rt Runtime, containerID, name string, handler LineHandler, history time.Duration) *ContainerStreamer {
	ctx, cancel := context.WithCancel(context.Background())

	return &ContainerStreamer{
		runtime:     rt,
		containerID: containerID,
		name:        name,
		handler:     handler,
		ctx:         ctx,
		cancel:      cancel,
		history:     history,
	}
}

// OnStreamEnd registers fn to be called as the log stream ends. It must be
// called before Start.
func (s *ContainerStreamer) OnStreamEnd(fn StreamEndHandler) {
	s.onEnd = fn
}

// ReplayFrom replays the container's log from t rather than from the history
// window. Used when reattaching to a restarted container: its log still holds
// the previous run, which was captured the first time round. It must be
// called before Start.
func (s *ContainerStreamer) ReplayFrom(t time.Time) {
	s.from = t
}

// Quiet stops this stream echoing lines to the terminal. For a stream that
// only reads a log -- a readiness check -- while another stream already shows
// it. It must be called before Start.
func (s *ContainerStreamer) Quiet() {
	s.quiet = true
}

// Start begins streaming logs from the container
func (s *ContainerStreamer) Start() error {
	// A TTY container's log stream is the raw output, with none of the
	// multiplex headers. Treating it as multiplexed read the first 8 bytes of
	// real output as a header: "hello world" decodes to a frame of about
	// 1.8 GB, which was allocated, and the read then waited forever for it. So
	// the container is inspected first. If inspection fails it is assumed not to
	// be a TTY, which is Compose's default.
	tty := false
	if info, err := s.runtime.Inspect(s.ctx, s.containerID); err == nil {
		tty = info.TTY
	}

	logStream, err := s.runtime.Logs(s.ctx, s.containerID, LogOpts{
		Follow:     true,
		Timestamps: true,
		Since:      s.since(),
	})
	if err != nil {
		return fmt.Errorf("failed to attach to container logs: %w", err)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer logStream.Close()
		s.consume(logStream, tty)
	}()

	return nil
}

// since renders the Since option: from ReplayFrom when set, else the history
// window.
func (s *ContainerStreamer) since() string {
	if !s.from.IsZero() {
		// Fractional seconds: a restart inside the same second as the
		// previous run's last line would otherwise replay that line.
		return fmt.Sprintf("%d.%09d", s.from.Unix(), s.from.Nanosecond())
	}
	return replaySince(s.history)
}

// replaySince renders the Since option for a replay window. It was "0" under
// the comment "Stream from now", but "0" is the Unix epoch: it replayed the
// container's entire history.
func replaySince(history time.Duration) string {
	if history <= 0 {
		// Now: replay nothing.
		return strconv.FormatInt(time.Now().Unix(), 10)
	}
	return strconv.FormatInt(time.Now().Add(-history).Unix(), 10)
}

// consume reads a container log stream until it ends, emitting one call to the
// handler per line.
//
// Split out from Start so the format handling is testable without a daemon.
func (s *ContainerStreamer) consume(stream io.Reader, tty bool) {
	stdout := &lineWriter{emit: func(line string) { s.emit(line, false) }}
	stderr := &lineWriter{emit: func(line string) { s.emit(line, true) }}
	// Deferred first so it runs last, after the partial lines are flushed.
	defer func() {
		if s.onEnd == nil {
			return
		}
		s.onEnd(s.name, false)
		if !tty {
			s.onEnd(s.name, true)
		}
	}()
	defer stdout.flush()
	defer stderr.flush()

	var err error
	if tty {
		// One raw stream. A TTY has no separate stderr.
		_, err = io.Copy(stdout, stream)
	} else {
		// stdcopy rather than the hand-rolled demultiplexer this replaced: it is
		// the Docker client's own implementation of the format, and it is
		// already in the module graph.
		_, err = stdcopy.StdCopy(stdout, stderr, stream)
	}
	if err != nil && !s.stopping(err) {
		termout.Errorf("[running-man] Error reading container logs for %s: %v\n", s.name, err)
	}
}

// emit passes one line to the handler, taking its time from the timestamp
// Docker prefixed it with.
func (s *ContainerStreamer) emit(line string, isStderr bool) {
	at, text, stamped := splitDockerTimestamp(line)
	if stamped && !s.deliver(at, text) {
		return
	}

	// Pass-through to terminal with container name prefix. Suppressed by
	// termout while the TUI owns the screen.
	switch {
	case s.quiet:
	case isStderr:
		termout.Errorf("[%s] %s\n", s.name, text)
	default:
		termout.Printf("[%s] %s\n", s.name, text)
	}

	if s.handler != nil {
		s.handler(s.name, text, at, isStderr)
	}
}

// splitDockerTimestamp separates the RFC3339Nano timestamp Docker prefixes to
// each line when Timestamps is requested. A line without one -- or with a
// prefix that does not parse -- is returned whole and stamped on arrival rather
// than mangled; stamped reports which, the runtime's time or the arrival.
func splitDockerTimestamp(line string) (at time.Time, text string, stamped bool) {
	if i := strings.IndexByte(line, ' '); i > 0 {
		if at, err := time.Parse(time.RFC3339Nano, line[:i]); err == nil {
			return at, line[i+1:], true
		}
	}
	return time.Now(), line, false
}

// lineWriter turns a byte stream into lines, holding a partial line until the
// rest of it arrives.
//
// Needed because a multiplexed frame boundary is not a line boundary: one line
// can span frames, and one frame can hold several lines.
type lineWriter struct {
	buf  []byte
	emit func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.emit(string(bytes.TrimSuffix(w.buf[:i], []byte{'\r'})))
		w.buf = w.buf[i+1:]
	}
	// A line with no end in sight is cut and marked, so one runaway writer
	// cannot hold an unbounded buffer.
	if len(w.buf) > maxContainerLineBytes {
		w.emit(string(w.buf[:maxContainerLineBytes]) +
			fmt.Sprintf(" [running-man: line truncated at %d bytes]", maxContainerLineBytes))
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

// flush emits whatever is left: output that ended without a newline.
func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.emit(string(w.buf))
		w.buf = nil
	}
}

// deliver records a line carrying the runtime's timestamp, and reports whether
// to pass it on: false for a line the previous stream delivered already.
func (s *ContainerStreamer) deliver(at time.Time, text string) bool {
	s.deliveredMu.Lock()
	defer s.deliveredMu.Unlock()

	if at.Equal(s.skipAt) {
		if i := slices.Index(s.skip, text); i >= 0 {
			// One for one: a line written twice at the same instant, and
			// delivered once, is still owed once.
			s.skip = slices.Delete(s.skip, i, i+1)
			return false
		}
	}
	if !at.Equal(s.lastAt) {
		s.lastAt, s.lastLines = at, nil
	}
	s.lastLines = append(s.lastLines, text)
	return true
}

// Delivered returns the runtime's timestamp on the last line this stream
// delivered, and every line it delivered carrying that timestamp -- one write
// of several lines gives them all the same one. The zero time if it delivered
// no line that carried a timestamp. Call it after Wait: until then another
// line may still arrive.
func (s *ContainerStreamer) Delivered() (time.Time, []string) {
	s.deliveredMu.Lock()
	defer s.deliveredMu.Unlock()
	return s.lastAt, slices.Clone(s.lastLines)
}

// SkipDelivered makes this stream drop the given lines if they arrive carrying
// the timestamp at: lines the stream it takes over from delivered already,
// which a replay from at will bring back. It must be called before Start.
//
// Replaying from just after at instead would be simpler, and is not possible:
// podman prints a line's time to the microsecond and filters on a finer one,
// so no time after at can be named that is known to exclude the line. And a
// later time could exclude a line that was never delivered.
func (s *ContainerStreamer) SkipDelivered(at time.Time, lines []string) {
	s.skipAt, s.skip = at, slices.Clone(lines)
}

// Stop stops streaming logs
func (s *ContainerStreamer) Stop() error {
	s.cancel()
	return nil
}

// Wait waits for the streaming to complete
func (s *ContainerStreamer) Wait() error {
	s.wg.Wait()
	return nil
}

// stopping reports whether a read error is just the stream being shut down.
//
// On quit the context is cancelled under a blocking read and the HTTP body
// fails with context.Canceled. Reported as an error, that printed a line per
// container after "Shutting down processes..." -- seven of them on a Compose
// stack, all saying nothing had gone wrong.
func (s *ContainerStreamer) stopping(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) {
		return true
	}
	// The context going away during the read is the same situation even when
	// the error does not say so: a cancelled request can surface as a transport
	// error of its own.
	return s.ctx.Err() != nil
}
