package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Tests of the podman adapter against a fake of podman's REST API. They need
// no podman and no PATH shim, so they run in the core suite; the wire shapes
// they serve were read off a real podman 6.2 (docker-compatible API 1.44).

// multiplexFrame returns the 8-byte header + payload that Docker and
// podman use to encode stdout/stderr in a multiplexed log stream.
// stream=1 is stdout, stream=2 is stderr. The func lives next to the
// tests that need it.
func multiplexFrame(stream byte, payload []byte) []byte {
	hdr := []byte{stream, 0, 0, 0, 0, 0, 0, byte(len(payload))}
	return append(hdr, payload...)
}

// listenUnix listens on a fresh unix-domain socket and returns its path.
func listenUnix(t *testing.T) (net.Listener, string) {
	t.Helper()
	f, err := os.CreateTemp("", "rm-podman-test-*.sock")
	if err != nil {
		t.Fatalf("create sock file: %v", err)
	}
	path := f.Name()
	_ = f.Close()
	_ = os.Remove(path)

	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	return lis, path
}

// newPodmanSocketServer serves an arbitrary http.Handler on a fresh
// unix-domain socket.
func newPodmanSocketServer(t *testing.T, h http.Handler) (string, func()) {
	t.Helper()
	lis, path := listenUnix(t)
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = lis
	srv.Start()

	return path, func() {
		srv.Close()
		_ = os.Remove(path)
	}
}

// podmanAt returns a Podman whose socket is already resolved to path, so no
// test here runs the podman CLI.
func podmanAt(t *testing.T, path string) *Podman {
	t.Helper()
	p := &Podman{socket: path}
	p.socketOnce.Do(func() {})
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// fakePodman returns a Podman talking to h.
func fakePodman(t *testing.T, h http.Handler) *Podman {
	t.Helper()
	path, stop := newPodmanSocketServer(t, h)
	t.Cleanup(stop)
	return podmanAt(t, path)
}

const fullID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// eventLine is one record of podman's /events stream, as podman sends it for
// a Compose container.
func eventLine(action string) string {
	return fmt.Sprintf(`{"Type":"container","Action":%q,"Actor":{"ID":%q,"Attributes":{`+
		`"name":"proj-api-1","image":"docker.io/library/alpine:3.20",`+
		`"com.docker.compose.project":"proj","com.docker.compose.service":"api"}},"time":1700000000}`+"\n",
		action, fullID)
}

// The bug: the adapter passed on only an event's action and container ID. The
// watcher ignores an event for a service it is not watching, and an event
// naming no service is one, so a container that started or restarted after
// Running Man attached was never streamed.
func TestPodman_StartEventNamesItsService(t *testing.T) {
	p := fakePodman(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// What podman sends for one `podman compose restart`.
		for _, action := range []string{"restart", "die", "init", "start"} {
			_, _ = w.Write([]byte(eventLine(action)))
		}
	}))

	var got []ContainerEvent
	if err := p.WatchEvents(context.Background(), "proj", func(e ContainerEvent) { got = append(got, e) }); err != nil {
		t.Fatal(err)
	}

	// init is not one of the lifecycle events the watcher is told about.
	var types []string
	for _, e := range got {
		types = append(types, e.Type)
	}
	if want := []string{"restart", "die", "start"}; !reflect.DeepEqual(types, want) {
		t.Fatalf("events delivered: %v, want %v", types, want)
	}
	start := got[len(got)-1]
	want := ContainerEvent{
		Type: "start", ContainerID: fullID[:12], Name: "proj-api-1",
		ServiceName: "api", Image: "docker.io/library/alpine:3.20",
	}
	if start != want {
		t.Errorf("start event = %+v, want %+v", start, want)
	}

	// And so the watcher attaches it.
	w := NewWatcher(p, "proj", []string{"api"}, time.Hour, nil, nil)
	w.startedAt = func(context.Context, string) (time.Time, error) { return time.Unix(1000, 0), nil }
	opened := 0
	w.open = func(Container, time.Time, []string) (stream, error) { opened++; return &fakeStream{}, nil }
	w.onEvent(start)
	if opened != 1 {
		t.Errorf("the start event opened %d streams, want 1", opened)
	}
}

// The bug: the filter went out as `filter%3Dtype%3Dcontainer`, a parameter
// podman does not know, so it sent every event on the machine. Checked
// against a real podman: an unrelated `podman run` arrived on a stream opened
// for one Compose project.
func TestPodman_EventsAsksForItsProjectOnly(t *testing.T) {
	var mu sync.Mutex
	var filters string
	p := fakePodman(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		filters = r.URL.Query().Get("filters")
	}))
	_ = p.WatchEvents(context.Background(), "proj", func(ContainerEvent) {})

	mu.Lock()
	defer mu.Unlock()
	var got map[string][]string
	if err := json.Unmarshal([]byte(filters), &got); err != nil {
		t.Fatalf("filters parameter %q is not the JSON map the API takes: %v", filters, err)
	}
	want := map[string][]string{
		"type":  {"container"},
		"label": {"com.docker.compose.project=proj"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("filters = %v, want %v", got, want)
	}
}

// The bug: discovery returned every container of the project, stopped ones
// included. A stopped stack then looked up, the offer to start it was skipped,
// and log streams were attached to containers that were not running.
func TestPodman_DiscoverIsRunningContainersInServiceOrder(t *testing.T) {
	p := fakePodman(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
			{"Id":"db1","Names":["/proj-db-1"],"State":"running","Labels":{"com.docker.compose.project":"proj","com.docker.compose.service":"db"}},
			{"Id":"old","Names":["/proj-api-0"],"State":"exited","Labels":{"com.docker.compose.project":"proj","com.docker.compose.service":"api"}},
			{"Id":"api1","Names":["/proj-api-1"],"State":"running","Labels":{"com.docker.compose.project":"proj","com.docker.compose.service":"api"}},
			{"Id":"x","Names":["/other-api-1"],"State":"running","Labels":{"com.docker.compose.project":"other","com.docker.compose.service":"api"}}
		]`))
	}))

	got, err := p.DiscoverContainersInProject(context.Background(), "proj", []string{"api", "db"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range got {
		names = append(names, c.Name)
	}
	if want := []string{"proj-api-1", "proj-db-1"}; !reflect.DeepEqual(names, want) {
		t.Errorf("discovered %v, want %v: running containers only, in the order of the services asked for", names, want)
	}
}

// logServer fakes the three calls a log healthcheck makes: list, inspect and
// the log stream. since receives the log request's `since` parameter.
func logServer(tty bool, since *atomic.Value, logs func(w http.ResponseWriter, r *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.40/containers/json":
			_, _ = w.Write([]byte(`[{"Id":"abc","Names":["/proj-api-1"],"State":"running","Labels":{"com.docker.compose.project":"proj","com.docker.compose.service":"api"}}]`))
		case r.URL.Path == "/v1.40/containers/abc/json":
			_, _ = fmt.Fprintf(w, `{"Id":"abc","Name":"/proj-api-1","State":{"Status":"running","StartedAt":"2023-11-14T22:13:20.5Z"},"Config":{"Tty":%t}}`, tty)
		case strings.HasSuffix(r.URL.Path, "/logs"):
			if since != nil {
				since.Store(r.URL.Query().Get("since"))
			}
			logs(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// stillRunning holds a log stream open until the client goes away, as the
// stream of a running container is.
func stillRunning(w http.ResponseWriter, r *http.Request) {
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func waitLog(t *testing.T, p *Podman) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return p.WaitServiceLog(ctx, "proj", "api", "READY")
}

// The bug: the check read the log to its end before looking at whether the
// text had appeared, and a running container's log has no end. A service that
// said it was ready and kept running -- every service -- failed its
// healthcheck at the deadline.
func TestPodman_WaitServiceLogPassesWhileTheContainerRuns(t *testing.T) {
	var since atomic.Value
	p := fakePodman(t, logServer(false, &since, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(multiplexFrame(1, []byte("booting\n")))
		_, _ = w.Write(multiplexFrame(1, []byte("READY api\n")))
		stillRunning(w, r)
	}))

	if err := waitLog(t, p); err != nil {
		t.Fatalf("the container said READY and is still running: %v", err)
	}
	// From the current run's start, as the Docker side reads it: a previous
	// run having said READY says nothing about this one.
	if got := since.Load(); got != "1700000000.500000000" {
		t.Errorf("log read since %q, want the container's start, 1700000000.500000000", got)
	}
}

// A multiplexed frame boundary is not a line boundary.
func TestPodman_WaitServiceLogMatchesAcrossFrames(t *testing.T) {
	p := fakePodman(t, logServer(false, nil, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(multiplexFrame(1, []byte("REA")))
		_, _ = w.Write(multiplexFrame(1, []byte("DY\n")))
		stillRunning(w, r)
	}))
	if err := waitLog(t, p); err != nil {
		t.Fatalf("READY arrived in two frames: %v", err)
	}
}

// A TTY container's log is raw output with no frame headers.
func TestPodman_WaitServiceLogReadsATTYContainer(t *testing.T) {
	p := fakePodman(t, logServer(true, nil, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("READY on a tty\r\n"))
		stillRunning(w, r)
	}))
	if err := waitLog(t, p); err != nil {
		t.Fatalf("a TTY container said READY: %v", err)
	}
}

// The bug: every request built its own transport, with no idle timeout, so
// every request left a connection to the socket open for good. A healthcheck
// polls; it leaked one or two descriptors each time round.
func TestPodman_ReusesItsConnection(t *testing.T) {
	lis, path := listenUnix(t)
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	srv.Listener.Close()
	srv.Listener = lis
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	p := podmanAt(t, path)
	for range 5 {
		if _, err := p.List(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := conns.Load(); n != 1 {
		t.Errorf("5 requests opened %d connections, want 1", n)
	}
}

func TestPodman_EndpointNamesATCPHostAsTCP(t *testing.T) {
	t.Setenv("CONTAINER_HOST", "tcp://127.0.0.1:8888")
	if got := NewPodman().Endpoint(); got != "tcp://127.0.0.1:8888" {
		t.Errorf("Endpoint() = %q, want tcp://127.0.0.1:8888", got)
	}
}

// podman 6.2 on macOS prints the socket as a URL,
// `unix:///run/user/501/podman/podman.sock`; earlier releases print a path.
func TestSocketPathFromInfo(t *testing.T) {
	for in, want := range map[string]string{
		"/run/user/1000/podman/podman.sock\n":       "/run/user/1000/podman/podman.sock",
		"unix:///run/user/501/podman/podman.sock\n": "/run/user/501/podman/podman.sock",
		`"/run/podman/podman.sock"`:                 "/run/podman/podman.sock",
		"\n":                                        "",
	} {
		if got := socketPathFromInfo(in); got != want {
			t.Errorf("socketPathFromInfo(%q) = %q, want %q", in, got, want)
		}
	}
}
