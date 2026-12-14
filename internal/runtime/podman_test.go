package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Compile-time check: a freshly constructed *Podman must satisfy the
// Runtime interface. Repeating this assertion in the test file guards
// against accidental signature drift between interface and implementation.
// The same assertion lives at the bottom of podman.go; both compile
// independently so an interface breakage fails two checks at once.
var _ Runtime = (*Podman)(nil)

// --- Unit tests: JSON fixture -> runtime.Container. -----------------------

func TestPodmanSummaryToContainer(t *testing.T) {
	raw := []byte(`{
		"Id": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"Names": ["/signsite-db"],
		"Image": "docker.io/library/postgres:16",
		"State": "running",
		"Created": 1700000000,
		"Labels": {
			"com.docker.compose.project": "signsite",
			"com.docker.compose.service": "db"
		}
	}`)
	var s podmanContainerSummary
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := podmanSummaryToContainer(s)
	want := Container{
		ID:          "0123456789ab",
		Name:        "signsite-db",
		ServiceName: "db",
		ProjectName: "signsite",
		Image:       "docker.io/library/postgres:16",
		State:       "running",
		Created:     1700000000,
	}
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestPodmanInspectToContainer(t *testing.T) {
	raw := []byte(`{
		"Id": "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		"Name": "/signsite-web",
		"Image": "ghcr.io/anomalyco/signsite:latest",
		"Created": "2025-09-30T12:00:00Z",
		"State": {
			"Status": "exited",
			"ExitCode": 137
		},
		"Config": {
			"Labels": {
				"com.docker.compose.project": "signsite",
				"com.docker.compose.service": "web"
			}
		}
	}`)
	var inf podmanContainerInspect
	if err := json.Unmarshal(raw, &inf); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := podmanInspectToContainer(inf)
	want := Container{
		ID:          "abcdef012345",
		Name:        "signsite-web",
		ServiceName: "web",
		ProjectName: "signsite",
		Image:       "ghcr.io/anomalyco/signsite:latest",
		State:       "exited",
		Exit:        137,
	}
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestShortID(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"short", "short"},
		{"0123456789abcdef0123", "0123456789ab"},
	}
	for _, c := range cases {
		got := shortID(c.in)
		if got != c.want {
			t.Errorf("shortID(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// --- Tests of the compose-CLI discovery path. ------------------------------

func TestPodmanFindComposeCommand_MissingBinary(t *testing.T) {
	t.Setenv("PATH", "/this/path/should/never/exist")
	if _, err := podmanFindComposeCommand(context.Background()); err == nil {
		t.Fatal("expected an error when neither podman nor podman-compose is on PATH")
	}
}

// --- Unit tests for the dispatch layer added in this branch. --------------
//
// These cover the parts of Podman that are pure Go and do not require
// a live podman socket:
//   - containerEventFromWire — the wire -> ContainerEvent bridge
//   - Podman.Close — idempotent, as the dispatch relies on
//
// Tests against a fake of podman's API are in podman_api_test.go; slower ones,
// and those against a real podman, are tagged `integration`.

// TestContainerEventFromWire_DieAction ensures actions other than start
// map through unchanged. Restart / die / stop / kill all funnel into the
// same ContainerEvent.Type field; the supervisor reads Type == "start"
// for attach and any non-start for stop-side cleanup, so the field
// must round-trip.
func TestContainerEventFromWire_DieAction(t *testing.T) {
	for _, action := range []string{"die", "stop", "kill", "restart", "create", "destroy"} {
		got := (&Podman{}).containerEventFromWire(Event{Action: action}, "proj")
		if got.Type != action {
			t.Errorf("action %q delivered as Type %q", action, got.Type)
		}
	}
}

// TestPodman_Close_Idempotent verifies Close is safe to call twice, and
// on a Podman that never made a request.
func TestPodman_Close_Idempotent(t *testing.T) {
	p := NewPodman()
	if err := p.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestPodman_Endpoint_StableAcrossCalls checks that the socket path
// is resolved once and surfaced consistently across repeated reads,
// so the TUI and the REST API see the same value. A real podman
// machine is optional — when none is reachable the discovery path
// produces an empty endpoint, which is the stable form.
//
// We also enforce the prefix contract: every non-empty Endpoint must
// start with `unix://` so a caller that logs the value can tell it
// apart from the docker-side `docker://` shape.
func TestPodman_Endpoint_StableAcrossCalls(t *testing.T) {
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

// TestPodman_LogOpts_TailString fixtures pin the LogOpts.TailString
// contract: zero means "all" expressed on the wire as empty; non-zero
// becomes a digit string. Both docker and podman pass this through
// to the engine.
func TestPodman_LogOpts_TailString(t *testing.T) {
	cases := []struct {
		tail int
		want string
	}{
		{0, ""},
		{1, "1"},
		{200, "200"},
	}
	for _, c := range cases {
		got := LogOpts{Tail: c.tail}.TailString()
		if got != c.want {
			t.Errorf("LogOpts{Tail: %d}.TailString() = %q, want %q", c.tail, got, c.want)
		}
	}
}

// TestPodman_ContainerTTY_RoundTripEmptyJSON ensures that an inspect
// response without a `Tty` field produces a Container with TTY=false
// rather than panicking on a missing JSON field. We do not have a
// happy-path test for TTY=true here; the docker-side dice already
// covers Tty=true via the moby code path.
func TestPodman_ContainerTTY_RoundTripEmptyJSON(t *testing.T) {
	raw := []byte(`{
		"Id": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"Name": "/signsite-web",
		"Image": "ghcr.io/anomalyco/signsite:latest",
		"State": {"Status": "exited", "ExitCode": 0},
		"Config": {"Labels": {}}
	}`)
	var inf podmanContainerInspect
	if err := json.Unmarshal(raw, &inf); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := podmanInspectToContainer(inf)
	if got.TTY {
		t.Error("TTY = true on a record missing the Tty field; want false")
	}
}

// TestPodman_ContainerTTY_RoundTripTrueJSON covers the side where
// podman reports the container is a TTY (Compose's `tty: true`).
func TestPodman_ContainerTTY_RoundTripTrueJSON(t *testing.T) {
	raw := []byte(`{
		"Id": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"Name": "/signsite-tty",
		"Image": "alpine",
		"State": {"Status": "running", "ExitCode": 0},
		"Config": {"Tty": true, "Labels": {}}
	}`)
	var inf podmanContainerInspect
	if err := json.Unmarshal(raw, &inf); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := podmanInspectToContainer(inf)
	if !got.TTY {
		t.Error("TTY = false on a record with the Tty field set; want true")
	}
}

// TestPodman_LongIDShortened covers that Container.ID is the 12-char
// prefix. Long IDs are returned by podman at full sha256 length; the
// supervisor code uses ID everywhere, so a future change that omits
// the prefix breaks the TUI's display.
func TestPodman_LongIDShortened(t *testing.T) {
	cs := []Container{{ID: shortID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")}, {ID: shortID("short")}}
	if cs[0].ID != "0123456789ab" {
		t.Errorf("64-char id shortened to %q, want 0123456789ab", cs[0].ID)
	}
	if cs[1].ID != "short" {
		t.Errorf("5-char id preserved as %q, want short", cs[1].ID)
	}
}
