package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfig_ValidFile(t *testing.T) {
	// Create temp config file
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "test-config.yml")

	content := `
processes:
  - name: web
    command: npm start
  - name: api
    command: go run main.go
retention: 1h
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	// Load config
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	// Verify contents
	if len(cfg.Processes) != 2 {
		t.Errorf("expected 2 processes, got %d", len(cfg.Processes))
	}
	if cfg.Processes[0].Name != "web" {
		t.Errorf("expected process name 'web', got '%s'", cfg.Processes[0].Name)
	}
}

func TestLoadConfig_FileNotFound(t *testing.T) {
	_, err := LoadConfig("/nonexistent/path/config.yml")
	if err == nil {
		t.Fatal("expected error for nonexistent file")
	}
	if !os.IsNotExist(err) && err.Error() == "" {
		t.Errorf("expected 'not found' error, got: %v", err)
	}
}

func TestLoadConfig_InvalidYAML(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "invalid.yml")

	content := `
processes:
  - name: web
    command: npm start
    invalid_indent
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	_, err := LoadConfig(configPath)
	if err == nil {
		t.Fatal("expected error for invalid YAML")
	}
}

func TestLoadConfig_InvalidConfig(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "invalid-config.yml")

	// Config with duplicate process names (invalid)
	content := `
processes:
  - name: web
    command: npm start
  - name: web
    command: npm run dev
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	_, err := LoadConfig(configPath)
	if err == nil {
		t.Fatal("expected validation error for duplicate process names")
	}
}

func TestLoadConfig_EmptyPath(t *testing.T) {
	// Create running-man.yml in temp dir
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, DefaultConfigFileName)

	content := `
processes:
  - name: test
    command: echo hello
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	// Change to temp dir
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	defer os.Chdir(oldDir)

	if err = os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to change directory: %v", err)
	}

	// Load config with empty path (should find running-man.yml)
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if len(cfg.Processes) != 1 {
		t.Errorf("expected 1 process, got %d", len(cfg.Processes))
	}
}

func TestFindConfig_InCurrentDir(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, DefaultConfigFileName)

	// Create config file
	if err := os.WriteFile(configPath, []byte("processes: []"), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	// Change to temp dir
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	defer os.Chdir(oldDir)

	if err = os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to change directory: %v", err)
	}

	// Find config
	found := FindConfig()
	if found == "" {
		t.Fatal("expected to find config in current directory")
	}

	// Resolve symlinks for comparison (macOS /var -> /private/var)
	foundResolved, _ := filepath.EvalSymlinks(found)
	configResolved, _ := filepath.EvalSymlinks(configPath)
	if foundResolved != configResolved {
		t.Errorf("expected path %s, got %s", configResolved, foundResolved)
	}
}

func TestFindConfig_InParentDir(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, DefaultConfigFileName)
	subDir := filepath.Join(tmpDir, "subdir")

	// Create config in parent dir
	if err := os.WriteFile(configPath, []byte("processes: []"), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	// Create subdirectory
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatalf("failed to create subdirectory: %v", err)
	}

	// Change to subdirectory
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	defer os.Chdir(oldDir)

	if err := os.Chdir(subDir); err != nil {
		t.Fatalf("failed to change directory: %v", err)
	}

	// Find config (should find in parent)
	found := FindConfig()
	if found == "" {
		t.Fatal("expected to find config in parent directory")
	}

	// Resolve symlinks for comparison (macOS /var -> /private/var)
	foundResolved, _ := filepath.EvalSymlinks(found)
	configResolved, _ := filepath.EvalSymlinks(configPath)
	if foundResolved != configResolved {
		t.Errorf("expected path %s, got %s", configResolved, foundResolved)
	}
}

func TestFindConfig_NotFound(t *testing.T) {
	tmpDir := t.TempDir()

	// Change to temp dir with no config
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	defer os.Chdir(oldDir)

	if err = os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to change directory: %v", err)
	}

	// Find config (should not find anything)
	found := FindConfig()
	if found != "" {
		t.Errorf("expected empty string, got %s", found)
	}
}

func TestLoadConfigOrDefault_ExplicitPath(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "custom-config.yml")

	content := `
processes:
  - name: test
    command: echo test
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	// Load with explicit path
	cfg, err := LoadConfigOrDefault(configPath)
	if err != nil {
		t.Fatalf("LoadConfigOrDefault failed: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected config, got nil")
	}
	if len(cfg.Processes) != 1 {
		t.Errorf("expected 1 process, got %d", len(cfg.Processes))
	}
}

func TestLoadConfigOrDefault_ExplicitPath_NotFound(t *testing.T) {
	// Explicit path that doesn't exist should return error
	_, err := LoadConfigOrDefault("/nonexistent/config.yml")
	if err == nil {
		t.Fatal("expected error for nonexistent explicit path")
	}
}

func TestLoadConfigOrDefault_Search_Found(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, DefaultConfigFileName)

	content := `
processes:
  - name: test
    command: echo test
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	// Change to temp dir
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	defer os.Chdir(oldDir)

	if err = os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to change directory: %v", err)
	}

	// Load with empty path (should search and find)
	cfg, err := LoadConfigOrDefault("")
	if err != nil {
		t.Fatalf("LoadConfigOrDefault failed: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected config, got nil")
	}
}

func TestLoadConfigOrDefault_Search_NotFound(t *testing.T) {
	tmpDir := t.TempDir()

	// Change to temp dir with no config
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	defer os.Chdir(oldDir)

	if err = os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to change directory: %v", err)
	}

	// Load with empty path (should return nil, no error)
	cfg, err := LoadConfigOrDefault("")
	if err != nil {
		t.Fatalf("LoadConfigOrDefault returned error: %v", err)
	}
	if cfg != nil {
		t.Errorf("expected nil config, got %+v", cfg)
	}
}

func TestLoadConfig_WithDockerCompose(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yml")

	content := `
docker_compose: docker-compose.yml
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if got := cfg.DockerCompose.PrimaryFile(); got != "docker-compose.yml" {
		t.Errorf("expected docker_compose 'docker-compose.yml', got '%s'", got)
	}
}

// Running Man expands variables in the values it uses itself. A process's
// command and args it hands to the shell as written: see
// TestCommand_ShellVariablesReachTheShell for what the shell makes of them.
func TestLoadConfig_EnvVarExpansion(t *testing.T) {
	t.Setenv("BUILD_MODE", "development")
	t.Setenv("PORT", "3000")
	t.Setenv("SHELL_PATH", "/bin/bash")
	t.Setenv("COMPOSE_FILE", "docker-compose.dev.yml")

	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yml")

	content := `
processes:
  - name: web
    command: npm run ${BUILD_MODE}
    args:
      - "--port"
      - "${PORT}"
  - name: api
    command: go run main.go --env $BUILD_MODE
docker_compose: ${COMPOSE_FILE}
shell: ${SHELL_PATH}
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if got := cfg.DockerCompose.PrimaryFile(); got != "docker-compose.dev.yml" {
		t.Errorf("expected docker_compose 'docker-compose.dev.yml', got '%s'", got)
	}

	if cfg.Shell != "/bin/bash" {
		t.Errorf("expected shell '/bin/bash', got '%s'", cfg.Shell)
	}

	// Left for the shell.
	if cfg.Processes[0].Command != "npm run ${BUILD_MODE}" {
		t.Errorf("expected command 'npm run ${BUILD_MODE}', got '%s'", cfg.Processes[0].Command)
	}

	if len(cfg.Processes[0].Args) != 2 || cfg.Processes[0].Args[1] != "${PORT}" {
		t.Errorf("expected args ['--port', '${PORT}'], got %v", cfg.Processes[0].Args)
	}

	if cfg.Processes[1].Command != "go run main.go --env $BUILD_MODE" {
		t.Errorf("expected command 'go run main.go --env $BUILD_MODE', got '%s'", cfg.Processes[1].Command)
	}
}

func TestLoadConfig_EnvVarExpansion_Undefined(t *testing.T) {
	// Where Running Man does the expanding, an undefined variable becomes the
	// empty string: here, no shell given, so the default one.
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yml")

	content := `
processes:
  - name: test
    command: echo hello
shell: ${UNDEFINED_VAR}
`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.Shell != "" {
		t.Errorf("expected shell '', got '%s'", cfg.Shell)
	}
	if got := cfg.GetShell(); got != DefaultShell {
		t.Errorf("expected the default shell '%s', got '%s'", DefaultShell, got)
	}
}

// docs/configuration.md documents ${VAR:-default}. Under os.ExpandEnv it never
// worked: "DOCKER_COMPOSE_PATH:-./docker-compose.yml" was read as one variable
// name, and the config did not load. For the same syntax in a command, which
// the shell expands, see TestCommand_ShellVariablesReachTheShell.
func TestLoadConfig_EnvVarDefaults(t *testing.T) {
	content := `
processes:
  - name: backend
    command: python server.py
docker_compose: ${DOCKER_COMPOSE_PATH:-./docker-compose.yml}
shell: ${RM_TEST_SHELL:-/bin/sh}
`
	for _, tc := range []struct {
		name           string
		env            map[string]string
		compose, shell string
	}{
		{
			name:    "unset uses the default",
			compose: "./docker-compose.yml", shell: "/bin/sh",
		},
		{
			name:    "empty uses the default, as in the shell",
			env:     map[string]string{"DOCKER_COMPOSE_PATH": "", "RM_TEST_SHELL": ""},
			compose: "./docker-compose.yml", shell: "/bin/sh",
		},
		{
			name:    "set uses the value",
			env:     map[string]string{"DOCKER_COMPOSE_PATH": "stack.yml", "RM_TEST_SHELL": "/bin/bash"},
			compose: "stack.yml", shell: "/bin/bash",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"DOCKER_COMPOSE_PATH", "RM_TEST_SHELL"} {
				t.Setenv(k, "") // registers restore
				os.Unsetenv(k)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			configPath := filepath.Join(t.TempDir(), "config.yml")
			if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(configPath)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}

			for _, c := range []struct{ field, got, want string }{
				{"docker_compose", cfg.DockerCompose.PrimaryFile(), tc.compose},
				{"shell", cfg.Shell, tc.shell},
			} {
				if c.got != c.want {
					t.Errorf("%s = %q, want %q", c.field, c.got, c.want)
				}
			}
		})
	}
}

// Unknown keys were ignored, so a misspelt key, or one the docs invented, did
// nothing and said nothing: the docs carried a per-process `shell`, `no_tui:`
// and `tracing_port:` for months. Each is now a startup error naming the key
// and its line.
func TestLoadConfig_RejectsUnknownKeys(t *testing.T) {
	cases := []struct{ name, yaml, key, line string }{
		{"top level", "processes:\n  - name: a\n    command: x\nno_tui: true\n", "no_tui", "line 4"},
		{"process", "processes:\n  - name: a\n    command: x\n    shell: /bin/bash\n", "shell", "line 4"},
		{"tracing", "processes:\n  - name: a\n    command: x\ntracing:\n  portt: 4321\n", "portt", "line 5"},
		{"healthcheck", "processes:\n  - name: a\n    command: x\n    healthcheck:\n      prot: 8000\n", "prot", "line 5"},
		{"docker_compose mapping", "docker_compose:\n  files: [a.yml]\n  profile: dev\n", "profile", "line 3"},
		{"compose healthchecks", "docker_compose:\n  files: [a.yml]\n  healthchecks:\n    db:\n      prot: 5432\n", "prot", "line 5"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "running-man.yml")
			if err := os.WriteFile(path, []byte(c.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(path)
			if err == nil || !strings.Contains(err.Error(), c.key) || !strings.Contains(err.Error(), c.line) {
				t.Errorf("err = %v; want a refusal naming %q at %s", err, c.key, c.line)
			}
		})
	}
}

// The repository's own example has to load under the stricter rule.
func TestLoadConfig_RepositoryExampleLoads(t *testing.T) {
	if _, err := LoadConfig("../../running-man.yml"); err != nil {
		t.Errorf("running-man.yml: %v", err)
	}
}
