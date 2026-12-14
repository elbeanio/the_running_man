package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elbeanio/the_running_man/internal/process"
	"github.com/elbeanio/the_running_man/internal/termout"
)

// runFromConfig loads a config holding one process and runs it as Running Man
// would, returning what it printed. The whole path, because a command is only
// right if both halves are: what the config hands over, and what the shell
// then makes of it.
func runFromConfig(t *testing.T, command string, args ...string) string {
	t.Helper()
	t.Cleanup(termout.Silence())

	var yaml strings.Builder
	fmt.Fprintf(&yaml, "processes:\n  - name: p\n    command: %q\n", command)
	if len(args) > 0 {
		yaml.WriteString("    args:\n")
		for _, a := range args {
			fmt.Fprintf(&yaml, "      - %q\n", a)
		}
	}
	path := filepath.Join(t.TempDir(), "running-man.yml")
	if err := os.WriteFile(path, []byte(yaml.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	var (
		mu    sync.Mutex
		lines []string
	)
	p := cfg.ToProcessConfigs()[0]
	w := process.New(p.Name, p.Command, p.Args, p.Shell, func(_, line string, _ time.Time, _ bool) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
	})
	if err := w.Start(); err != nil {
		t.Fatalf("start %q: %v", command, err)
	}
	if err := w.Wait(); err != nil {
		t.Fatalf("%q: %v", command, err)
	}
	mu.Lock()
	defer mu.Unlock()
	return strings.Join(lines, "\n")
}

// Running Man expanded variables in a command itself before handing it to the
// shell, and anything the environment did not define became "": the shell's
// own parameters and every variable a command set for itself. `awk '{print
// $2}'` printed the whole line, a loop printed nothing, and none of it was
// reported. The shell that runs the command expands it now.
func TestCommand_ShellVariablesReachTheShell(t *testing.T) {
	t.Setenv("RM_T_MODE", "production")
	t.Setenv("RM_T_PORT", "9001")

	for _, tc := range []struct {
		name    string
		command string
		args    []string
		want    string
	}{
		{name: "a field in awk", command: `echo "a b c" | awk '{print $2}'`, want: "b"},
		{name: "a loop variable", command: `for f in a b; do echo "item-$f"; done`, want: "item-a\nitem-b"},
		{
			name:    "a counter",
			command: `i=1; while [ $i -le 3 ]; do echo "n$i"; i=$((i+1)); done`,
			want:    "n1\nn2\nn3",
		},
		{name: "the last exit status", command: `sh -c 'exit 3'; echo "status=$?"`, want: "status=3"},
		{name: "positional parameters", command: `set -- x y; echo "$2 of $#"`, want: "y of 2"},
		{name: "a dollar before a digit", command: `echo 'cost: $5'`, want: "cost: $5"},

		// What the docs promise still holds, now by the shell's doing.
		{name: "an environment variable", command: `echo $RM_T_MODE`, want: "production"},
		{name: "braces", command: `echo ${RM_T_MODE}`, want: "production"},
		{name: "a default, variable set", command: `echo ${RM_T_PORT:-8000}`, want: "9001"},
		{name: "a default, variable unset", command: `echo ${RM_T_UNSET:-8000}`, want: "8000"},
		{name: "an unset variable", command: `echo "[${RM_T_UNSET}]"`, want: "[]"},
		{name: "in args", command: "echo", args: []string{"--port", "${RM_T_UNSET:-8000}"}, want: "--port 8000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFromConfig(t, tc.command, tc.args...); got != tc.want {
				t.Errorf("%s\n got %q\nwant %q", tc.command, got, tc.want)
			}
		})
	}
}

// `$$` was looked up as an environment variable named "$" and became "".
func TestCommand_ShellPIDReachesTheShell(t *testing.T) {
	got := runFromConfig(t, `echo "pid=$$"`)
	if !regexp.MustCompile(`^pid=\d+$`).MatchString(got) {
		t.Errorf("got %q, want the shell's pid", got)
	}
}
