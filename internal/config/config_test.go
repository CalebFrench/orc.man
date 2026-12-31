package config

import (
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"orc.man/internal/compact"
	"orc.man/internal/delivery"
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
	if !reflect.DeepEqual(got, Default()) {
		t.Errorf("missing file gave %+v, want the defaults %+v", got, Default())
	}
}

func TestNoConfigPathAnywhereIsNotAnError(t *testing.T) {
	clearEnv(t)

	got, err := Load("")
	if err != nil {
		t.Fatalf("Load with no path named: %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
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
  api_key: sk-from-the-file
model:
  default: SomeModel-4
  system_prompt: Be brief.
  timeout: 45s
  max_context_tokens: 8000
compaction:
  method: text
delivery:
  attempts: 3
push:
  vapid_key_file: /etc/orc.man/vapid.json
  subject: mailto:ops@example.org
approvals:
  ask_expiry: 45m
  never_grantable:
    - project_archive
`)

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Server: Server{Listen: "127.0.0.1:9000", DataDir: "/var/lib/orc.man"},
		Router: Router{BaseURL: "http://router.internal:8000", APIKey: "sk-from-the-file"},
		Model: Model{
			Default:          "SomeModel-4",
			SystemPrompt:     "Be brief.",
			Timeout:          Duration(45 * time.Second),
			MaxContextTokens: 8000,
		},
		Compaction: Compaction{Method: "text"},
		Delivery:   Delivery{Attempts: AttemptsOf(3)},
		Push:       Push{VapidKeyFile: "/etc/orc.man/vapid.json", Subject: "mailto:ops@example.org"},
		Approvals:  Approvals{AskExpiry: Duration(45 * time.Minute), NeverGrantable: []string{"project_archive"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load gave %+v, want %+v", got, want)
	}
}

// The push half of the defaults: a deployment that never mentions push still
// has a subject worth minting into a VAPID token, and an empty
// vapid_key_file means "the data dir" rather than "no file" — the pair's
// location is internal/push's rule, not something a config can turn off.
func TestPushKeysDefaultAndMerge(t *testing.T) {
	clearEnv(t)

	if Default().Push.Subject != DefaultPushSubject {
		t.Errorf("default push.subject = %q, want %q", Default().Push.Subject, DefaultPushSubject)
	}
	if Default().Push.VapidKeyFile != "" {
		t.Errorf("default push.vapid_key_file = %q, want empty: the data dir is the default, not a named file", Default().Push.VapidKeyFile)
	}

	got, err := Load(writeConfig(t, "push:\n  subject: mailto:me@mine.example\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Push.Subject != "mailto:me@mine.example" {
		t.Errorf("push.subject = %q", got.Push.Subject)
	}
	if got.Push.VapidKeyFile != "" {
		t.Errorf("push.vapid_key_file = %q, want it left unset", got.Push.VapidKeyFile)
	}

	got, err = Load(writeConfig(t, "push:\n  vapid_key_file: /srv/keys/vapid.json\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Push.VapidKeyFile != "/srv/keys/vapid.json" {
		t.Errorf("push.vapid_key_file = %q", got.Push.VapidKeyFile)
	}
	if got.Push.Subject != DefaultPushSubject {
		t.Errorf("push.subject = %q, want the default standing", got.Push.Subject)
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
			if !reflect.DeepEqual(got, Default()) {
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
		// The retry window this config used to have is gone rather than repurposed, so
		// a file that still sets it meets the fate of every other key nobody knows:
		// named, and the server does not start on a setting it is not reading.
		"the window that is gone": {"delivery:\n  window: 15m\n", "window"},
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
			if !reflect.DeepEqual(got, Default()) {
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

// The defaults are what the application starts with when nothing else speaks, and
// every one of them is now load-bearing: a server with no config file has a router
// to call, a model to call it with and a deadline to give up by. Pinning them here
// is what makes a change to one a deliberate act rather than an edit somewhere a
// reader would not look.
func TestTheDefaultsAreWhatTheApplicationStartsWith(t *testing.T) {
	got := Default()

	for _, tc := range []struct {
		name string
		got  any
		want any
	}{
		{"server.listen", got.Server.Listen, DefaultListen},
		{"server.data_dir", got.Server.DataDir, DefaultDataDir},
		{"router.base_url", got.Router.BaseURL, DefaultRouterBaseURL},
		{"model.default", got.Model.Default, DefaultModel},
		{"model.timeout", got.Model.Timeout.Std(), 60 * time.Second},
		{"model.max_context_tokens", got.Model.MaxContextTokens, 0},
		// A conversation that outgrows its window is carried on, and by default the
		// handoff is asked for as one forced tool call rather than as prose.
		{"compaction.method", got.Compaction.Method, DefaultCompactionMethod},
		// An answered offer gets six retries after its immediate first attempt — the
		// ladder of 15s, 30s, 60s, 120s, 240s and 480s — and then holds for a manual
		// retry.
		{"delivery.attempts", got.Delivery.Attempts.Retries(), DefaultDeliveryAttempts},
		// And the count is spelled as a count: a default that loaded as "unset" would
		// be a wiring guessing at it later.
		{"delivery.attempts named", got.Delivery.Attempts.Written(), true},
		// The key is the one value that is a secret, so the default is that
		// there is none: no header, no credential in a file nobody wrote.
		{"router.api_key", got.Router.APIKey, ""},
		{"model.system_prompt", got.Model.SystemPrompt, ""},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}

	// The default router address is an API root with its path, not a bare host and
	// port: the calls are {base_url}/chat/completions and {base_url}/models, so a
	// default that stops at the port is one whose every turn answers 404 — a failure
	// nobody sees until the first message somebody posts fails.
	if u, err := url.Parse(DefaultRouterBaseURL); err != nil || strings.Trim(u.Path, "/") == "" {
		t.Errorf("DefaultRouterBaseURL %q is not an endpoint with a path to append to: %v", DefaultRouterBaseURL, err)
	}
}

// A timeout is written however a person writes one, and a value that is not one is
// refused naming the key: a timeout that quietly became zero is a model call that
// never gives up, which is the opposite of what the setting is for.
func TestModelTimeoutAcceptsTheWaysItIsWritten(t *testing.T) {
	for _, tc := range []struct {
		body string
		want time.Duration
	}{
		{"timeout: 45s", 45 * time.Second},
		{"timeout: 1m30s", 90 * time.Second},
		{"timeout: \"2m\"", 2 * time.Minute},
		{"timeout: 90", 90 * time.Second},
		{"timeout: 0.5s", 500 * time.Millisecond},
		// Zero is not a way of writing a duration here; it is the absence of one,
		// and what the default does with an absence is its own test.
	} {
		clearEnv(t)
		path := writeConfig(t, "model:\n  "+tc.body+"\n")

		got, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%s): %v", tc.body, err)
		}
		if got.Model.Timeout.Std() != tc.want {
			t.Errorf("%s gave %v, want %v", tc.body, got.Model.Timeout, tc.want)
		}
	}
}

func TestModelTimeoutRefusesWhatIsNotATimeout(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "model:\n  timeout: soon\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("a timeout of `soon` loaded")
	}
	if !strings.Contains(err.Error(), "model.timeout") {
		t.Errorf("error %q does not name model.timeout", err)
	}
}

// A key written as zero is a key that says nothing, which is how every other key
// of this loader behaves and why the defaults are hard to lose: the way to wait
// longer is to write a longer number, and the way to have no working window is to
// write none — which is also what zero means, since zero tokens is no window.
func TestZeroMeansTheDefaultAsEverywhereElseInThisLoader(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "model:\n  timeout: 0\n  max_context_tokens: 0\n")

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Model.Timeout.Std() != 60*time.Second {
		t.Errorf("timeout = %v, want the 60s default to stand under a written zero", got.Model.Timeout)
	}
	if got.Model.MaxContextTokens != 0 {
		t.Errorf("max_context_tokens = %d, want no window", got.Model.MaxContextTokens)
	}
}

// An empty value leaves the default standing, so no file can clear a built-in one.
// Pinned here because internal/model refuses a wiring whose router address or model
// name is empty at start, and it is tempting — the ticket asks for exactly that
// refusal — to believe writing `base_url:` with nothing after it reaches it. It does
// not: the built-in address survives, and what the refusal catches is an empty value
// assembled in code. Dropping the built-in defaults is the change that would let a
// file say "there is no router", and it changes what `devenv shell run` does.
func TestAnEmptyValueCannotClearABuiltInDefault(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "router:\n  base_url: \"\"\nmodel:\n  default: \"\"\n")

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Router.BaseURL != DefaultRouterBaseURL {
		t.Errorf("router.base_url = %q, want the built-in %q to stand: an empty value is no value", got.Router.BaseURL, DefaultRouterBaseURL)
	}
	if got.Model.Default != DefaultModel {
		t.Errorf("model.default = %q, want the built-in %q to stand", got.Model.Default, DefaultModel)
	}
}

// The router key is optional in the strongest sense: a file without it loads, the
// value stays empty, and a second document or a partial file cannot invent one.
func TestRouterAPIKeyIsOptionalAndOnlyComesFromItsKey(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, "router:\n  base_url: http://router.internal:8000\n")

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load without a key: %v", err)
	}
	if got.Router.APIKey != "" {
		t.Errorf("api_key = %q, want empty when the file names none", got.Router.APIKey)
	}

	clearEnv(t)
	path = writeConfig(t, "router:\n  api_key: sk-abc123\n")
	got, err = Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Router.APIKey != "sk-abc123" {
		t.Errorf("api_key = %q, want sk-abc123", got.Router.APIKey)
	}
	if got.Router.BaseURL != DefaultRouterBaseURL {
		t.Errorf("base_url = %q, want the default beside a key of its own", got.Router.BaseURL)
	}
}

// compaction.method has a key, a default, and no opinion of its own about which values
// are legal: Load reports what the file said and serve refuses a method nobody wrote at
// startup, naming the key and the two values it takes (see main_test.go). What is checked
// here is the one thing config cannot delegate — that the default it hands on is a method
// internal/compact actually implements. The default is written as a string in this package
// rather than imported from there, because compact imports the model client and the model
// client's real-router check imports this package; this test is what stops the two ends of
// that decision drifting apart.
func TestCompactionMethodHasAKeyAndADefault(t *testing.T) {
	if Default().Compaction.Method != "tool" {
		t.Errorf("compaction.method default = %q, want tool", Default().Compaction.Method)
	}

	for _, method := range compact.Methods() {
		clearEnv(t)
		got, err := Load(writeConfig(t, "compaction:\n  method: "+method+"\n"))
		if err != nil {
			t.Fatalf("Load compaction.method %s: %v", method, err)
		}
		if got.Compaction.Method != method {
			t.Errorf("compaction.method = %q, want %q", got.Compaction.Method, method)
		}
		if _, err := compact.NewStrategy(method, nil); err != nil {
			t.Errorf("a file can say compaction.method %q but compact refuses it: %v", method, err)
		}
	}

	clearEnv(t)
	got, err := Load(writeConfig(t, "compaction:\n  method: \"\"\n"))
	if err != nil {
		t.Fatalf("Load an empty compaction.method: %v", err)
	}
	if got.Compaction.Method != DefaultCompactionMethod {
		t.Errorf("compaction.method = %q, want the built-in %q to stand: an empty value is no value",
			got.Compaction.Method, DefaultCompactionMethod)
	}
}

// delivery.attempts is spelled the way the compaction default is: a key, a default
// written in this package, and the package that acts on the value holding its own copy
// of the same number — internal/delivery runs the ladder, and this test is what keeps
// "six retries" meaning seven attempts in both. A file can shorten the ladder or lengthen
// it, and one empty value leaves the default standing like every other key's.
//
// What it does not do is treat a written 0 as an empty value, because here 0 is a thing
// to say: one immediate attempt and then held. See Attempts for the arithmetic that
// keeps that promise without a pointer.
func TestDeliveryAttemptsHasAKeyAndADefault(t *testing.T) {
	if Default().Delivery.Attempts.Retries() != delivery.DefaultAttempts {
		t.Errorf("delivery.attempts default = %d, want the notifier's own %d",
			Default().Delivery.Attempts.Retries(), delivery.DefaultAttempts)
	}
	if got := Default().Delivery.Attempts; !got.Written() {
		t.Errorf("delivery.attempts default = %q, want the default count itself rather than a wiring guessing it later", got)
	}

	clearEnv(t)
	got, err := Load(writeConfig(t, "delivery:\n  attempts: 2\n"))
	if err != nil {
		t.Fatalf("Load delivery.attempts: %v", err)
	}
	if got.Delivery.Attempts.Retries() != 2 || !got.Delivery.Attempts.Written() {
		t.Errorf("delivery.attempts = %q, want the two retries the file wrote", got.Delivery.Attempts)
	}

	// The empty value, which is what every other key of this loader calls no value:
	// the built-in six stays.
	clearEnv(t)
	got, err = Load(writeConfig(t, "delivery:\n  attempts:\n"))
	if err != nil {
		t.Fatalf("Load an empty delivery.attempts: %v", err)
	}
	if got.Delivery.Attempts.Retries() != DefaultDeliveryAttempts {
		t.Errorf("delivery.attempts = %q, want the built-in %d to stand: an empty value is no value",
			got.Delivery.Attempts, DefaultDeliveryAttempts)
	}

	// And the number zero is not that: it is the shortest ladder there is.
	clearEnv(t)
	got, err = Load(writeConfig(t, "delivery:\n  attempts: 0\n"))
	if err != nil {
		t.Fatalf("Load delivery.attempts 0: %v", err)
	}
	if got.Delivery.Attempts.Retries() != 0 || !got.Delivery.Attempts.Written() {
		t.Errorf("delivery.attempts = %q, want 0 and written: no retries is a thing a file can ask for",
			got.Delivery.Attempts)
	}
	if got.Delivery.Attempts.RetriesOrDefault() != 0 {
		t.Errorf("RetriesOrDefault = %d, want the 0 the file wrote rather than the default",
			got.Delivery.Attempts.RetriesOrDefault())
	}

	// A file whose entire content is that zero still counts as a file that said
	// something — mergeFile refuses a document equal to the zero Config, and an int
	// field would have made this one look empty (attempts.go).
	clearEnv(t)
	got, err = Load(writeConfig(t, "delivery:\n  attempts: 0\n---\ndelivery:\n  attempts: 1\n"))
	if err == nil {
		t.Errorf("a second document that sets attempts loaded as nothing: %v", got)
	}

	// A count that is not a count is named, key and value, the way a timeout that is
	// not a timeout is: six retries and no retries are far enough apart that nobody
	// should find out which one they wrote from a delivery that never happens.
	for _, body := range []string{
		"delivery:\n  attempts: -1\n",
		"delivery:\n  attempts: soon\n",
		"delivery:\n  attempts: 1.5\n",
	} {
		clearEnv(t)
		_, err := Load(writeConfig(t, body))
		if err == nil {
			t.Fatalf("Load %q succeeded; want it refused", body)
		}
		if !strings.Contains(err.Error(), "delivery.attempts") {
			t.Errorf("Load %q gave %q, want the message to name delivery.attempts", body, err)
		}
	}
	// The negative names its value as well, since that is the part a person has to
	// go and change.
	clearEnv(t)
	if _, err := Load(writeConfig(t, "delivery:\n  attempts: -3\n")); err == nil ||
		!strings.Contains(err.Error(), "-3") {
		t.Errorf("a negative count gave %v, want a message naming -3", err)
	}

	// How large a count the ladder will run is internal/delivery's bound and serve's
	// refusal, not this package's opinion — the same division as compaction.method, so
	// a big count loads here untouched and is refused where it is acted on.
	clearEnv(t)
	got, err = Load(writeConfig(t, "delivery:\n  attempts: 500\n"))
	if err != nil {
		t.Fatalf("Load a large delivery.attempts: %v", err)
	}
	if got.Delivery.Attempts.Retries() != 500 {
		t.Errorf("delivery.attempts = %q, want 500 reported as written, for startup to refuse", got.Delivery.Attempts)
	}
}

// auth.password in any shape — a value, an empty string, a bare key with
// nothing after it — is refused, not ignored: a config that carries a clear
// password has to be edited before the server starts, and a loader that said
// nothing about the key would leave one sitting in a file its owner believes
// is hashed. The refusal names all three keys and the tool, so the edit needed
// is in the message.
func TestAuthPasswordKeyIsRefusedInAnyShape(t *testing.T) {
	clearEnv(t)

	tests := map[string]string{
		"a value":        "auth:\n  password: hunter2\n",
		"an empty value": "auth:\n  password: \"\"\n",
		"a bare key":     "auth:\n  password:\n",
		"beside the hash": "auth:\n  password_hash: $2b$12$" +
			"abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqr\n  password: hunter2\n",
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, body))
			if err == nil {
				t.Fatalf("Load of %q succeeded; auth.password must never load", body)
			}
			msg := err.Error()
			for _, want := range []string{"auth.password", "auth.password_hash", "auth.password_hash_file", "orc.man passwd"} {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q does not name %q", msg, want)
				}
			}
		})
	}
}

// The two keys the login does take, and the proxy flag beside them: the hash
// lands in the struct whether written inline or named by file — the file is
// serve's to read, Load only carries the name — and trust_proxy_headers is
// false until a file says true.
func TestAuthHashKeysAndTrustProxyHeaders(t *testing.T) {
	if d := Default(); d.Auth.PasswordHash != "" || d.Auth.PasswordHashFile != "" ||
		d.Server.TrustProxyHeaders {
		t.Errorf("the defaults carry a login: %+v", d.Auth)
	}

	clearEnv(t)
	got, err := Load(writeConfig(t, "auth:\n  password_hash: $2b$12$xyz\n"))
	if err != nil {
		t.Fatalf("Load auth.password_hash: %v", err)
	}
	if got.Auth.PasswordHash != "$2b$12$xyz" {
		t.Errorf("auth.password_hash = %q", got.Auth.PasswordHash)
	}

	clearEnv(t)
	got, err = Load(writeConfig(t, "auth:\n  password_hash_file: /etc/orc.man/passwd.hash\n"+
		"server:\n  trust_proxy_headers: true\n"))
	if err != nil {
		t.Fatalf("Load auth.password_hash_file: %v", err)
	}
	if got.Auth.PasswordHashFile != "/etc/orc.man/passwd.hash" {
		t.Errorf("auth.password_hash_file = %q", got.Auth.PasswordHashFile)
	}
	if !got.Server.TrustProxyHeaders {
		t.Error("server.trust_proxy_headers: true did not land")
	}
}
