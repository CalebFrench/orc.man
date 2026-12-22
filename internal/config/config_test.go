package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// clearEnv leaves the environment with nothing that could supply a value, so
// each test says where every value comes from.
func clearEnv(t *testing.T) {
	t.Helper()
	t.Setenv(EnvConfig, "")
	t.Setenv(EnvListen, "")
	t.Setenv("XDG_CONFIG_HOME", "")
	// A home with no config in it: the per-user default resolves, and is absent.
	t.Setenv("HOME", t.TempDir())
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "orc.man.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestNoConfigFileIsNotAnError(t *testing.T) {
	clearEnv(t)

	got, err := Load(filepath.Join(t.TempDir(), "absent", "config.yaml"))
	if err != nil {
		t.Fatalf("Load of a missing file: %v", err)
	}
	if got != Default() {
		t.Errorf("missing file gave %+v, want the defaults %+v", got, Default())
	}
}

func TestNoConfigPathAnywhereIsNotAnError(t *testing.T) {
	clearEnv(t)

	got, err := Load("")
	if err != nil {
		t.Fatalf("Load with no path named: %v", err)
	}
	if got != Default() {
		t.Errorf("no path gave %+v, want the defaults %+v", got, Default())
	}
}

func TestFileSuppliesEveryKey(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, `
server:
  listen: 127.0.0.1:9000
  data_dir: /var/lib/orc.man
router:
  base_url: http://router.internal:8000
model:
  default: SomeModel-4
  system_prompt: Be brief.
`)

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Server: Server{Listen: "127.0.0.1:9000", DataDir: "/var/lib/orc.man"},
		Router: Router{BaseURL: "http://router.internal:8000"},
		Model:  Model{Default: "SomeModel-4", SystemPrompt: "Be brief."},
	}
	if got != want {
		t.Errorf("Load gave %+v, want %+v", got, want)
	}
}

func TestPartialFileLeavesTheOtherKeysAtTheirDefaults(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "server:\n  data_dir: ./scratch\n")

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Server.DataDir != "./scratch" {
		t.Errorf("data_dir = %q, want ./scratch", got.Server.DataDir)
	}
	if got.Server.Listen != DefaultListen {
		t.Errorf("listen = %q, want the default %q", got.Server.Listen, DefaultListen)
	}
	if got.Model.Default != DefaultModel {
		t.Errorf("model.default = %q, want the default %q", got.Model.Default, DefaultModel)
	}
}

func TestEmptyFileIsTheDefaults(t *testing.T) {
	clearEnv(t)

	for name, body := range map[string]string{"empty": "", "comment only": "# nothing yet\n"} {
		t.Run(name, func(t *testing.T) {
			got, err := Load(writeConfig(t, body))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got != Default() {
				t.Errorf("Load gave %+v, want the defaults %+v", got, Default())
			}
		})
	}
}

// A typo has to fail loudly: a wrong model name in a key nobody reads back is
// silent, and so is a key spelled just off.
func TestUnknownKeyIsAnErrorNamingTheKey(t *testing.T) {
	clearEnv(t)

	tests := map[string]struct{ body, key string }{
		"top level":  {"listen: 127.0.0.1:9000\n", "listen"},
		"server":     {"server:\n  listn: 127.0.0.1:9000\n", "listn"},
		"model":      {"model:\n  defualt: Qwen3.8-Flash-Next\n", "defualt"},
		"router":     {"router:\n  baseurl: http://localhost:8000\n", "baseurl"},
		"newer keys": {"server:\n  listen: 127.0.0.1:9000\nfeature_flags:\n  push: true\n", "feature_flags"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil {
				t.Fatalf("Load of %q succeeded; want an error naming %q", tc.body, tc.key)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("error %q does not name the key %q", err, tc.key)
			}
		})
	}
}

// One config is one YAML document. A loader that read the first and stopped
// would ignore the rest of the file without a word, which is the silence this
// loader exists to avoid.
func TestSecondYAMLDocumentIsAnError(t *testing.T) {
	clearEnv(t)

	tests := map[string]struct{ body, want string }{
		"a second document": {
			body: "server:\n  listen: 127.0.0.1:9000\n---\nmodel:\n  default: SecondDocModel-1\n",
			want: "document 2",
		},
		"a third one, after an empty second": {
			body: "model:\n  default: A-1\n---\n# a note to nobody\n---\nrouter:\n  base_url: http://elsewhere:8000\n",
			want: "document 3",
		},
		"an unknown key in a later document": {
			body: "model:\n  default: A-1\n---\nmodel:\n  defualt: B-2\n",
			want: "defualt",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			_, err := Load(path)
			if err == nil {
				t.Fatalf("Load of %q succeeded; want an error naming %q", tc.body, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("error %q does not name the file %s", err, path)
			}
		})
	}
}

// A separator with nothing after it carries no keys, so nothing is silently
// dropped and there is nothing to report.
func TestTrailingDocumentSeparatorIsNotAnError(t *testing.T) {
	clearEnv(t)

	got, err := Load(writeConfig(t, "server:\n  listen: 127.0.0.1:9000\n---\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Server.Listen != "127.0.0.1:9000" {
		t.Errorf("listen = %q, want the file's 127.0.0.1:9000", got.Server.Listen)
	}
}

func TestBadYAMLIsAnError(t *testing.T) {
	clearEnv(t)

	path := writeConfig(t, "server: [unclosed\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("Load of malformed YAML succeeded")
	}
	// The message has to point at the file, not just at "a config problem".
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error %q does not name the file %s", err, path)
	}
}

func TestUnreadableFileIsAnError(t *testing.T) {
	clearEnv(t)

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "config.yaml"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := Load(filepath.Join(dir, "config.yaml")); err == nil {
		t.Fatal("Load of a directory named config.yaml succeeded")
	}
}

func TestEnvironmentOverridesTheFileForListen(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "server:\n  listen: 127.0.0.1:9000\n")
	t.Setenv(EnvListen, "127.0.0.1:9999")

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Server.Listen != "127.0.0.1:9999" {
		t.Errorf("listen = %q, want the environment's 127.0.0.1:9999", got.Server.Listen)
	}
}

func TestDefaultListenIsLoopback(t *testing.T) {
	clearEnv(t)

	got, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Server.Listen != "127.0.0.1:8090" {
		t.Errorf("default listen = %q, want 127.0.0.1:8090", got.Server.Listen)
	}
}

func TestDefaultPath(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		want string
	}{
		"xdg": {
			env:  map[string]string{"XDG_CONFIG_HOME": "/xdg", "HOME": "/home/p"},
			want: "/xdg/orc.man/config.yaml",
		},
		"home": {
			env:  map[string]string{"HOME": "/home/p"},
			want: "/home/p/.config/orc.man/config.yaml",
		},
		"env names the file": {
			env:  map[string]string{EnvConfig: "/elsewhere/c.yaml", "HOME": "/home/p"},
			want: "/elsewhere/c.yaml",
		},
		"no home, no env": {
			env:  map[string]string{"HOME": "", "XDG_CONFIG_HOME": ""},
			want: "",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got := DefaultPath(); got != tc.want {
				t.Errorf("DefaultPath() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The repo's own ./config.yaml is the orc.ai harness's project config. The
// loader must not read it, must not accept its keys, and must not report the
// values in it as the application's config.
func TestHarnessConfigInTheWorkingDirectoryIsIgnored(t *testing.T) {
	clearEnv(t)

	tests := map[string]struct {
		body string
		why  string
	}{
		"harness keys": {
			body: "# orc.ai harness project config\nagent: coder\nmodel: gpt-something\ntickets_dir: ./tickets\n",
			why:  "its keys are not orc.man's, so reading it would be an unknown-key error",
		},
		"keys orc.man also uses": {
			body: "server:\n  listen: 127.0.0.1:1234\n  data_dir: ./harness-state\nmodel:\n  default: HarnessModel-9\n",
			why:  "it would otherwise set the listen address, the data dir and the model",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			if err := os.WriteFile(filepath.Join(repo, "config.yaml"), []byte(tc.body), 0o600); err != nil {
				t.Fatalf("write ./config.yaml: %v", err)
			}
			t.Chdir(repo)

			got, err := Load("")
			if err != nil {
				t.Fatalf("Load with %s present in %s: %v (%s)", filepath.Join(repo, "config.yaml"), repo, err, tc.why)
			}
			if got != Default() {
				t.Errorf("Load took values from the harness's ./config.yaml: %+v, want the defaults %+v", got, Default())
			}
			if p := DefaultPath(); p == filepath.Join(repo, "config.yaml") || p == "config.yaml" {
				t.Errorf("DefaultPath() names the harness file: %q", p)
			}
		})
	}
}

// The file has to be reachable by its real name wherever it is put, including
// where the default path points.
func TestDefaultPathIsWhereLoadReads(t *testing.T) {
	clearEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	path := DefaultPath()
	if path == "" {
		t.Fatal("DefaultPath() is empty with a home set")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("model:\n  default: FromHomeDir-1\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Model.Default != "FromHomeDir-1" {
		t.Errorf("model.default = %q, want FromHomeDir-1 from %s", got.Model.Default, path)
	}
}
