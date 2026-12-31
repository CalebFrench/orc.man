// Package config is orc.man's own configuration: what to listen on, where
// conversations live, which router to call and which model to call by default.
//
// Values resolve in order of precedence: the command-line flag, the ORCMAN_*
// environment, the YAML file, the built-in defaults below. Load applies
// everything but the flag; main applies the flag on top of what Load returns.
//
// A file that does not exist is not an error. The defaults have to keep working
// until there is a reason to require a file, so `devenv shell run` starts the
// server with no config anywhere.
//
// The repo's own ./config.yaml belongs to the orc.ai harness, not to this
// application: the default path is per-user, never relative to the working
// directory, so that file is never read.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"gopkg.in/yaml.v3"
)

// Environment variables the application reads.
const (
	// EnvConfig names the config file, the way -config does.
	EnvConfig = "ORCMAN_CONFIG"
	// EnvListen names the listen address, the way -listen does.
	EnvListen = "ORCMAN_LISTEN"
	// EnvRouterBaseURL names router.base_url the way the file does. The router is
	// where this application leaves the machine, so the layer that says where it is
	// cannot be only a file: a deployment names it in the file it mounts, and a
	// caller with no file of its own - a test, a one-off container - says it here
	// rather than inherit a built-in default that is a guess about a network.
	EnvRouterBaseURL = "ORCMAN_ROUTER_BASE_URL"
)

// Built-in defaults: enough to run with no config file at all.
const (
	// DefaultListen is loopback because loopback is the only address a server
	// with no password may answer on: a bare start is one user at their own
	// machine, and anything reachable wants auth.password_hash — the refusal
	// main.go applies before binding (single-user-login-e5a40d7f).
	DefaultListen = "127.0.0.1:8090"
	// DefaultDataDir is relative to the working directory and gitignored.
	DefaultDataDir = "./data"
	// DefaultRouterBaseURL is local-router, which is a config value and not a
	// dependency. The path is part of it: the calls are {base_url}/chat/completions
	// and {base_url}/models, and an OpenAI-compatible router answers those under
	// /v1 — an address without the suffix is a default whose every call answers 404.
	// Same for any router a config names: router.base_url is the API root, path
	// included.
	DefaultRouterBaseURL = "http://127.0.0.1:8000/v1"
	// DefaultModel is the model a conversation gets when it names none.
	DefaultModel = "Qwen3.8-Flash-Next"
	// DefaultTimeout is how long one model call may take. A call with no timeout
	// at all can hold a request handler open forever, so there is one.
	DefaultTimeout = Duration(60 * time.Second)
)

// DefaultDeliveryAttempts is delivery.attempts: how many times an answered offer is
// retried back at its source after the immediate first attempt, so the default of 6
// is internal/delivery's seven-attempt ladder and 0 is one try and then `held`. The
// ladder's own shape — 15s, doubling, no wait over ten minutes — is not a config
// value; the count is the knob, and it is the knob a person reaches for when they want
// a failure to stop being chased sooner. The number mirrors delivery.DefaultAttempts on
// purpose and a test keeps the two from drifting (config_test.go), the way the
// compaction default is kept against compact's own list: this package names defaults
// and does not reach into the packages that act on them.
const DefaultDeliveryAttempts = 6

// DefaultMaxContextTokens is 0, which says there is no working window: a
// conversation gets the whole context the router reports for its model until
// somebody asks for less of it.
const DefaultMaxContextTokens = 0

// DefaultCompactionMethod is `tool`: one request, one function, and the handoff
// arrives in the field it was asked for rather than in whichever shape the model
// preferred. `text` is for a router whose model answers a forced tool call badly.
//
// The string is written here and not taken from internal/compact because that package
// imports the model client, and the model client's real-router check imports this one:
// a config that reached back would close the loop the check is built on. The default is
// checked against the methods compact actually offers — see TestDefaultCompactionMethod
// in config_test.go, which is what keeps the two from drifting apart.
const DefaultCompactionMethod = "tool"

// DefaultPushSubject is push.subject when a config names none: the RFC 8292
// `sub` contact a push service calls on when it has a complaint about the
// traffic a VAPID key is pushing. The example address is the RFC's own — a
// deployment that pushes in earnest replaces it with a mailbox someone
// reads, which is the entire point of the claim.
const DefaultPushSubject = "mailto:you@example.com"

// DefaultAskExpiry is approvals.ask_expiry: how long an unanswered ask to run a
// changing tool stays runnable. Long enough for a person who stepped away to
// come back and decide; short enough that a call nobody answered is not a
// landmine waiting on the next distracted click.
const DefaultAskExpiry = Duration(30 * time.Minute)

// Config is everything the server is told, in the shape of the YAML file.
type Config struct {
	Server     Server     `yaml:"server"`
	Auth       Auth       `yaml:"auth"`
	Router     Router     `yaml:"router"`
	Model      Model      `yaml:"model"`
	Compaction Compaction `yaml:"compaction"`
	Delivery   Delivery   `yaml:"delivery"`
	Push       Push       `yaml:"push"`
	OrcAI      OrcAI      `yaml:"orcai"`
	Approvals  Approvals  `yaml:"approvals"`
}

// Server is how the process faces its host.
type Server struct {
	Listen  string `yaml:"listen"`
	DataDir string `yaml:"data_dir"`

	// TrustProxyHeaders decides whether Forwarded and X-Forwarded-Proto are
	// read at all: with it false a client talking plain http cannot claim to
	// have arrived over https and get a Secure cookie or a scheme reported as
	// https. It is true for the deployment behind a reverse proxy, where the
	// proxy is the only writer of those headers and the bind address is
	// loopback — and a server whose proxy says so is a server the public
	// internet reaches, which is why trust without a password is refused at
	// start like a non-loopback listen is.
	//
	// The zero value is the default false, and a file cannot turn it back off
	// after another source turned it on: the loader's standing rule is that an
	// empty value leaves the default, and here the default and the off answer
	// are the same value.
	TrustProxyHeaders bool `yaml:"trust_proxy_headers"`
}

// Auth is the login: one user, and the password only ever as a hash.
//
// There is deliberately no key for the password itself. A file that carries
// `auth.password` is refused at start, naming the two keys below, so putting
// the clear text in the config is a refusal to read rather than a quiet
// mistake — `orc.man passwd` reads a password and prints the bcrypt hash to
// paste into password_hash.
type Auth struct {
	// PasswordHash is the bcrypt hash of the one user's password. Empty means
	// no login: the server stays as open as it was before this existed, which
	// is sound only while nothing beyond loopback can reach it — reach it out
	// of loopback, or turn on server.trust_proxy_headers, and the start is
	// refused until one of the two keys here has a value.
	PasswordHash string `yaml:"password_hash"`

	// PasswordHashFile names a file holding the same hash and nothing else,
	// for a deployment that keeps secrets out of the config file itself. The
	// file is read at start; one that cannot be read or holds no hash refuses
	// the start, naming it.
	PasswordHashFile string `yaml:"password_hash_file"`
}

// Router is the OpenAI-compatible endpoint model calls go through.
type Router struct {
	BaseURL string `yaml:"base_url"`
	// APIKey is the bearer token chat completions are authorised with. It is
	// optional and unset by default: with it empty no Authorization header is
	// sent at all. It is the one config value that is a secret, so it is never
	// logged and never echoed back (see internal/model).
	APIKey string `yaml:"api_key"`
}

// Model is the default model, the prompt every conversation starts with, and the
// two limits a model call is bounded by.
type Model struct {
	Default      string `yaml:"default"`
	SystemPrompt string `yaml:"system_prompt"`

	// Timeout bounds one model call, connect to last byte read.
	Timeout Duration `yaml:"timeout"`

	// MaxContextTokens is the working window: the slice of the context a
	// conversation is allowed to grow into. It is not an override of what the
	// model can hold — the router's own n_ctx is that — and when it is set the
	// smaller of the two decides. 0 means unset.
	MaxContextTokens int `yaml:"max_context_tokens"`
}

// Compaction is how a conversation that has filled its working window is carried on
// to a new one. The window decides when a conversation is compacted; this decides who
// writes the text the new conversation opens with.
type Compaction struct {
	// Method is `tool` or `text`. An unrecognised value is refused at startup, naming
	// this key and the two accepted values (internal/compact.NewStrategy, called by
	// serve), rather than falling back to the default: a deployment that asked for a
	// method it did not get should hear about it in the line the server refuses to
	// start with, not in the shape of a handoff weeks later.
	Method string `yaml:"method"`
}

// Delivery is how an answered offer's answer is retried back at the source's
// deliver_to. The retry loop and the shape of its ladder are internal/delivery's; the
// one thing a deployment gets to say is how many tries an answer gets.
type Delivery struct {
	// Attempts is the count of retries after the immediate first attempt: 6 is the
	// ladder of 15s, 30s, 60s, 120s, 240s and 480s waits, and 0 is one immediate try
	// and then `held`. A count outside what the ladder will run — negative, or past
	// internal/delivery's MaxAttempts, where doubling has the loop poking an endpoint
	// that refused every attempt for hours on end — is refused at startup
	// naming this key and the value it was given (delivery.CheckAttempts, called by
	// serve), the way a compaction.method nobody wrote is, rather than running a
	// shorter ladder than the file asked for. See the type for why a written 0 means
	// 0 here and nowhere else in this loader.
	Attempts Attempts `yaml:"attempts"`
}

// Push is the browser notification half: the identity offers are pushed
// under. The retry loop, the subscriptions and the wire format are
// internal/push's; these are the two things a deployment owns.
type Push struct {
	// VapidKeyFile names the file holding the VAPID key pair. Empty — the
	// default — means <data_dir>/vapid.json, generated at 0600 on first
	// start. Naming a file moves it: a deployment that backs its keys up, or
	// runs two containers that push with the same identity, keeps the pair
	// where it belongs rather than where the data dir happens to be.
	VapidKeyFile string `yaml:"vapid_key_file"`

	// Subject is the contact a push service reaches for when the pushing
	// needs a human to answer for it — the `sub` claim of every VAPID
	// assertion. An empty value leaves DefaultPushSubject standing.
	Subject string `yaml:"subject"`
}

// OrcAI is the orc.ai mailbox's operator endpoint: the MCP endpoint the ticket
// tools a conversation can use are served by. Both keys default to empty, and
// empty means orc.ai is not configured at all — which is not an error: the
// server starts, chats, and simply does not offer the ticket tools (the line
// it logs at start says so; internal/orcai is the client).
type OrcAI struct {
	// BaseURL is the MCP endpoint's URL, path included, as in
	// https://orc.ai/mcp: every JSON-RPC call is POSTed to exactly this URL.
	// A value that is not an http(s) URL with a host is refused at start,
	// naming the key.
	BaseURL string `yaml:"base_url"`

	// TokenFile names the file holding the bearer token the endpoint is
	// authorised with — nothing else. The file must be readable by nobody but
	// its owner (mode 0600; group or world bits set refuse the start naming the
	// file and its mode), must exist, and must hold a token: like the login's
	// hash file, these are mistakes in files, and files get fixed from the line
	// the server refuses to start with. A token in the config file itself is
	// refused outright (see clearTokenKeyError): this repo's config.yaml is
	// committed, and a secret that lands there is in git.
	TokenFile string `yaml:"token_file"`
}

// Approvals is the gate on tools that change anything: every ticket call that
// writes asks the person first, and these are the two dials the gate reads.
// What may never be granted for a chat is not a dial: complete and project_add
// are refused their grant by the gate itself; this section can add to that set
// and can take nothing from it.
type Approvals struct {
	// AskExpiry is how long an unanswered ask stays runnable. A Go duration
	// string or a number of seconds; unset is DefaultAskExpiry.
	AskExpiry Duration `yaml:"ask_expiry"`

	// NeverGrantable names extra tools no per-conversation grant may cover,
	// beside the built-in complete and project_add. The list replaces on merge,
	// which is what the built-ins survive: additions join them, they do not
	// replace them.
	NeverGrantable []string `yaml:"never_grantable"`
}

// Default is the built-in configuration: what Load returns when no source
// supplies a value.
func Default() Config {
	return Config{
		Server: Server{Listen: DefaultListen, DataDir: DefaultDataDir},
		Auth:   Auth{},
		Router: Router{BaseURL: DefaultRouterBaseURL},
		Model: Model{
			Default:          DefaultModel,
			Timeout:          DefaultTimeout,
			MaxContextTokens: DefaultMaxContextTokens,
		},
		Compaction: Compaction{Method: DefaultCompactionMethod},
		Delivery:   Delivery{Attempts: AttemptsOf(DefaultDeliveryAttempts)},
		Push:       Push{Subject: DefaultPushSubject},
		Approvals:  Approvals{AskExpiry: DefaultAskExpiry},
	}
}

// DefaultPath is the config file when no flag names it: $ORCMAN_CONFIG if it is
// set, else $XDG_CONFIG_HOME/orc.man/config.yaml, else
// ~/.config/orc.man/config.yaml. It is never relative to the working directory,
// so the orc.ai harness's ./config.yaml is not a candidate. It returns "" when
// no home directory can be resolved, which means there is no file to read.
func DefaultPath() string {
	if v := os.Getenv(EnvConfig); v != "" {
		return v
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "orc.man", "config.yaml")
}

// Load resolves the configuration from the file, then the environment, then the
// built-in defaults; the flags go on top in main.
//
// path names the file, and "" means DefaultPath. A missing file is not an
// error. A file that is there must be valid YAML, must be a single YAML
// document, and must use only the keys Config declares: a key nobody recognises
// is reported by name, because a typo in a model name is silent otherwise. An
// empty value for a key means "leave the default", not "set it to empty".
func Load(path string) (Config, error) {
	cfg := Default()

	if path == "" {
		path = DefaultPath()
	}
	if path != "" {
		if err := cfg.mergeFile(path); err != nil {
			return Config{}, err
		}
	}

	if v := os.Getenv(EnvListen); v != "" {
		cfg.Server.Listen = v
	}
	if v := os.Getenv(EnvRouterBaseURL); v != "" {
		cfg.Router.BaseURL = v
	}
	return cfg, nil
}

// mergeFile reads one config file over the receiver, leaving a field alone when
// the file does not give it a non-empty value.
//
// One config is one document. Everything after a `---` separator would otherwise
// be read and thrown away, which is the quiet failure this loader exists to
// avoid, so a second document carrying keys is an error. A trailing separator on
// its own has no keys and is left alone.
func (c *Config) mergeFile(path string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// No config yet: the defaults stand.
			return nil
		}
		return fmt.Errorf("config %s: %w", path, err)
	}

	// Before any of the file is taken in: a clear password is refused however
	// the rest of it reads, and before KnownFields would report the key as
	// merely unknown. See clearPasswordKeyError and clearTokenKeyError.
	if err := clearPasswordKeyError(path, body); err != nil {
		return err
	}
	if err := clearTokenKeyError(path, body); err != nil {
		return err
	}

	dec := yaml.NewDecoder(bytes.NewReader(body))
	dec.KnownFields(true)
	for doc := 1; ; doc++ {
		var f Config
		if err := dec.Decode(&f); err != nil {
			if errors.Is(err, io.EOF) {
				return nil // done: what the file never named keeps its default
			}
			return fmt.Errorf("config %s: %w", path, err)
		}
		// Deep-equal emptiness, not ==: Config carries a list now, and a
		// struct containing one cannot be compared at all — a compiler	aid
		// trap worth stepping around rather than dropping the check.
		if doc > 1 && !reflect.DeepEqual(f, Config{}) {
			return fmt.Errorf("config %s: document %d: orc.man reads one YAML document, "+
				"so the keys after the first `---` would be ignored; merge them into the first one",
				path, doc)
		}
		c.merge(f)
	}
}

// clearPasswordKeyError refuses a file that carries an auth.password key: a
// password in the clear is not a configuration this server knows how to keep,
// and the person who typed it needs to hear that in the key names, with the
// tool that turns the password into the accepted value. The scan reads the
// document tree rather than a decoded struct because a key is refused for
// being there at all — `password:` with no value after it is still someone
// reaching for the key that must never work — and a decoded field would make
// the null spelling mean "unset", like every other empty value here.
//
// A file that does not parse is not this check's to explain: the decode loop
// below reports the damage in its own words, so a scan failure passes quietly
// to it.
func clearPasswordKeyError(path string, body []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(body))
	for {
		var doc struct {
			Auth struct {
				Password yaml.Node `yaml:"password"`
			} `yaml:"auth"`
		}
		if err := dec.Decode(&doc); err != nil {
			return nil
		}
		if doc.Auth.Password.Kind != 0 {
			return fmt.Errorf("config %s: auth.password is a password in the clear, which this server never reads; "+
				"put its bcrypt hash in auth.password_hash, or in the file auth.password_hash_file names "+
				"(`orc.man passwd` reads a password and prints the hash)", path)
		}
	}
}

// clearTokenKeyError refuses a file that carries an orcai.token key: the
// operator endpoint's bearer token is a secret exactly like the login password,
// and a config file that lands in git is where a secret must never sit. The
// refusal is by key name, before any decoding — `token:` with no value after it
// is still someone reaching for the key that must never work — and it names
// the key that does work: orcai.token_file, pointing at a file only the owner
// can read. The scan shape and the pass-quietly-on-unparsable-YAML rule are
// clearPasswordKeyError's; one rule per secret, written twice because the two
// refusals name different files and tools.
func clearTokenKeyError(path string, body []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(body))
	for {
		var doc struct {
			OrcAI struct {
				Token yaml.Node `yaml:"token"`
			} `yaml:"orcai"`
		}
		if err := dec.Decode(&doc); err != nil {
			return nil
		}
		if doc.OrcAI.Token.Kind != 0 {
			return fmt.Errorf("config %s: orcai.token is a token in the clear, which this server never reads; "+
				"put the token in a file only its owner can read (mode 0600) and name that file in orcai.token_file",
				path)
		}
	}
}

// merge applies the non-empty values of one decoded document over the receiver.
//
// Which is also to say that a config file cannot clear a built-in default: a key
// written with nothing after it is an empty value, and an empty value leaves the
// default standing. Worth knowing next to the start-time refusal of an empty
// router.base_url, model.default or model.timeout (internal/model.New, called by
// serve before anything is opened): that refusal is real, and what reaches it is an
// empty value assembled in code, because `base_url:` in a file gives the built-in
// address rather than no address. Making "there is no router" something a file can
// say means dropping DefaultRouterBaseURL, which changes what a config-less start
// does and is a decision about this loader, not about the wiring.
func (c *Config) merge(f Config) {
	if f.Server.Listen != "" {
		c.Server.Listen = f.Server.Listen
	}
	if f.Server.DataDir != "" {
		c.Server.DataDir = f.Server.DataDir
	}
	if f.Server.TrustProxyHeaders {
		c.Server.TrustProxyHeaders = true
	}
	if f.Auth.PasswordHash != "" {
		c.Auth.PasswordHash = f.Auth.PasswordHash
	}
	if f.Auth.PasswordHashFile != "" {
		c.Auth.PasswordHashFile = f.Auth.PasswordHashFile
	}
	if f.Router.BaseURL != "" {
		c.Router.BaseURL = f.Router.BaseURL
	}
	if f.Model.Default != "" {
		c.Model.Default = f.Model.Default
	}
	if f.Model.SystemPrompt != "" {
		c.Model.SystemPrompt = f.Model.SystemPrompt
	}
	if f.Router.APIKey != "" {
		c.Router.APIKey = f.Router.APIKey
	}
	if f.Model.Timeout != 0 {
		c.Model.Timeout = f.Model.Timeout
	}
	if f.Model.MaxContextTokens != 0 {
		c.Model.MaxContextTokens = f.Model.MaxContextTokens
	}
	if f.Compaction.Method != "" {
		c.Compaction.Method = f.Compaction.Method
	}
	// The one key whose written zero is a value rather than an empty value, so the
	// test here is whether the document named it and not whether it came out nonzero.
	if f.Delivery.Attempts.Written() {
		c.Delivery.Attempts = f.Delivery.Attempts
	}
	if f.Push.VapidKeyFile != "" {
		c.Push.VapidKeyFile = f.Push.VapidKeyFile
	}
	if f.Push.Subject != "" {
		c.Push.Subject = f.Push.Subject
	}
	if f.OrcAI.BaseURL != "" {
		c.OrcAI.BaseURL = f.OrcAI.BaseURL
	}
	if f.OrcAI.TokenFile != "" {
		c.OrcAI.TokenFile = f.OrcAI.TokenFile
	}
	if f.Approvals.AskExpiry != 0 {
		c.Approvals.AskExpiry = f.Approvals.AskExpiry
	}
	if len(f.Approvals.NeverGrantable) > 0 {
		c.Approvals.NeverGrantable = f.Approvals.NeverGrantable
	}
}
