package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"orc.man/internal/authz"
	"orc.man/internal/compact"
	"orc.man/internal/config"
	"orc.man/internal/delivery"
)

// clearEnv leaves no source of configuration but the one a test names - and the
// router is a source. Left alone it is the built-in default, which is an address on
// this machine that another process may be holding, and a test then passes or fails
// on what the host happens to run. So every test starts with the router answered by
// nothing it did not choose, and a test that wants answers names a fake of its own.
func clearEnv(t *testing.T) {
	t.Helper()
	t.Setenv(config.EnvConfig, "")
	t.Setenv(config.EnvListen, "")
	t.Setenv(config.EnvRouterBaseURL, noRouter(t))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", t.TempDir())
}

// noRouter returns a router address that answers nothing, and holds the port for the
// length of the test: the silence is then a fact of the test rather than an absence
// in the host. Connections are accepted and closed unread, so the model question
// fails the way it fails with no router at all - an UpstreamError with no status,
// which CheckAtStart is written to let past.
func noRouter(t *testing.T) string {
	t.Helper()
	hold, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("bind a port to be the router that is not there: %v", err)
	}
	t.Cleanup(func() { hold.Close() })
	go func() {
		for {
			conn, err := hold.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	return "http://" + hold.Addr().String() + "/v1"
}

// evalSymlinks resolves a path the way openDataDir does, so a test comparing the
// path it returns compares contents rather than spellings.
func evalSymlinks(t *testing.T, path string) string {
	t.Helper()
	got, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks %s: %v", path, err)
	}
	return got
}

// freeAddr returns a loopback address nothing holds. Something else could take
// the port in the gap before a test binds it; the tests below stop at once if it
// does, rather than waiting on a server that never starts.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release the free port: %v", err)
	}
	return addr
}

// awaitHealth polls addr until /health answers and returns the body. done carries
// the error from the server under test, so a server that gave up fails the test
// with its reason instead of with a timeout.
func awaitHealth(t *testing.T, addr string, done <-chan error) string {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("the server on %s stopped before answering: %v", addr, err)
		default:
		}
		resp, err := client.Get("http://" + addr + "/health")
		if err == nil {
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read the /health body: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /health status = %d, want 200", resp.StatusCode)
			}
			return string(body)
		}
		if time.Now().After(deadline) {
			t.Fatalf("no answer from %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// lockIn is the path the lock for dir has to be at, resolved the same way the
// server resolves it.
func lockIn(t *testing.T, dir string) string {
	t.Helper()
	return filepath.Join(evalSymlinks(t, dir), lockName)
}

// The whole chain, for listen: flag, then environment, then file, then default.
func TestListenPrecedence(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "orc.man.yaml")
	if err := os.WriteFile(path, []byte("server:\n  listen: 127.0.0.1:1111\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	absent := filepath.Join(t.TempDir(), "absent.yaml")

	t.Run("built-in default", func(t *testing.T) {
		got, err := resolveConfig(absent, "")
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if got.Server.Listen != "127.0.0.1:8090" {
			t.Errorf("listen = %q, want the built-in 127.0.0.1:8090", got.Server.Listen)
		}
	})

	t.Run("file over default", func(t *testing.T) {
		got, err := resolveConfig(path, "")
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if got.Server.Listen != "127.0.0.1:1111" {
			t.Errorf("listen = %q, want the file's 127.0.0.1:1111", got.Server.Listen)
		}
	})

	t.Run("environment over file", func(t *testing.T) {
		t.Setenv(config.EnvListen, "127.0.0.1:2222")
		got, err := resolveConfig(path, "")
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if got.Server.Listen != "127.0.0.1:2222" {
			t.Errorf("listen = %q, want the environment's 127.0.0.1:2222", got.Server.Listen)
		}
	})

	t.Run("flag over environment over file", func(t *testing.T) {
		t.Setenv(config.EnvListen, "127.0.0.1:2222")
		got, err := resolveConfig(path, "127.0.0.1:3333")
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if got.Server.Listen != "127.0.0.1:3333" {
			t.Errorf("listen = %q, want the flag's 127.0.0.1:3333", got.Server.Listen)
		}
	})

	t.Run("flag over environment over default", func(t *testing.T) {
		t.Setenv(config.EnvListen, "127.0.0.1:2222")
		got, err := resolveConfig(absent, "127.0.0.1:3333")
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if got.Server.Listen != "127.0.0.1:3333" {
			t.Errorf("listen = %q, want the flag's 127.0.0.1:3333", got.Server.Listen)
		}
	})

	t.Run("config file named by the environment", func(t *testing.T) {
		t.Setenv(config.EnvConfig, path)
		got, err := resolveConfig("", "")
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if got.Server.Listen != "127.0.0.1:1111" {
			t.Errorf("listen = %q, want the file's 127.0.0.1:1111", got.Server.Listen)
		}
	})
}

// A bad key in the file has to stop the server, not be logged and skipped.
func TestResolveConfigReportsUnknownKey(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "orc.man.yaml")
	if err := os.WriteFile(path, []byte("model:\n  defualt: Qwen3.8-Flash-Next\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := resolveConfig(path, ""); err == nil {
		t.Fatal("resolveConfig with an unknown key succeeded")
	} else if !strings.Contains(err.Error(), "defualt") {
		t.Errorf("error %q does not name the key", err)
	}
}

// What used to be the non-loopback warning — "no login yet, whoever can reach
// this is the one user" — is a refusal to start now, and its tests live beside
// the login itself in auth_login_test.go: the same table of bind addresses, plus
// the proxy-trust case the bind address cannot see.

// The flags land where the ticket says they land: -config names the file the
// other values come from, -listen overrides everything below it.
func TestConfigFromFlags(t *testing.T) {
	clearEnv(t)
	// What these cases compare against is the built-in default, and clearEnv now
	// names a router of the test's own so nothing inherits the host's. For a test
	// about the defaults themselves, that layer has to be absent too.
	t.Setenv(config.EnvRouterBaseURL, "")
	path := writeConfig(t, "server:\n  listen: 127.0.0.1:1111\n  data_dir: ./from-file\n"+
		"model:\n  default: FileModel-1\n")

	t.Run("no flags, no file: the defaults", func(t *testing.T) {
		got, healthcheck, err := configFromFlags(nil)
		if err != nil {
			t.Fatalf("configFromFlags: %v", err)
		}
		if healthcheck {
			t.Error("with no flags the process is asked to serve, not to check")
		}
		if !reflect.DeepEqual(got, config.Default()) {
			t.Errorf("config = %+v, want the defaults %+v", got, config.Default())
		}
	})

	t.Run("-config supplies the rest", func(t *testing.T) {
		got, _, err := configFromFlags([]string{"-config", path})
		if err != nil {
			t.Fatalf("configFromFlags: %v", err)
		}
		want := config.Config{
			Server: config.Server{Listen: "127.0.0.1:1111", DataDir: "./from-file"},
			Router: config.Router{BaseURL: config.DefaultRouterBaseURL},
			Model: config.Model{
				Default: "FileModel-1",
				// A file that says nothing about the timeout leaves the default on
				// the shelf to be picked up, like every other key.
				Timeout: config.DefaultTimeout,
			},
			// And so compaction.method: the file that never mentions it gets the method the
			// application was written with, which is the difference between a deployment that
			// chose `text` and one that has never thought about it.
			Compaction: config.Compaction{Method: config.DefaultCompactionMethod},
			// And so delivery.attempts: the file that never mentions it gets the six
			// retries the ladder is written with — seven attempts, the last of them at
			// 945 seconds after the answer — held after which a person can force another.
			Delivery: config.Delivery{Attempts: config.AttemptsOf(config.DefaultDeliveryAttempts)},
			// And so push.subject: the contact a VAPID token carries, which the
			// file that never mentions push still gets — push works out of the
			// box, with the keypair minted into the data dir.
			Push: config.Push{Subject: config.DefaultPushSubject},
			// And so approvals.ask_expiry: the file that never mentions the gate
			// still gets its half hour — an ask nobody answers dies on that.
			Approvals: config.Approvals{AskExpiry: config.DefaultAskExpiry},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("config = %+v, want %+v", got, want)
		}
	})

	t.Run("-listen wins over the environment and the file", func(t *testing.T) {
		t.Setenv(config.EnvListen, "127.0.0.1:2222")
		got, _, err := configFromFlags([]string{"-listen", "127.0.0.1:3333", "-config", path})
		if err != nil {
			t.Fatalf("configFromFlags: %v", err)
		}
		if got.Server.Listen != "127.0.0.1:3333" {
			t.Errorf("listen = %q, want the flag's 127.0.0.1:3333", got.Server.Listen)
		}
		if got.Model.Default != "FileModel-1" {
			t.Errorf("model.default = %q, want the file's FileModel-1", got.Model.Default)
		}
	})

	t.Run("a bad file named by -config is an error, not a default", func(t *testing.T) {
		if _, _, err := configFromFlags([]string{"-config", writeConfig(t, "model:\n  defualt: X-1\n")}); err == nil {
			t.Fatal("configFromFlags accepted a file with an unknown key")
		}
	})
}

// The repo's ./config.yaml belongs to the orc.ai harness. Through the whole
// chain, not just the loader that implements it, starting in a directory that
// holds that file has to change nothing.
func TestHarnessConfigInTheWorkingDirectoryIsIgnored(t *testing.T) {
	clearEnv(t)
	// Same reason as TestConfigFromFlags: the assertion is that nothing was taken,
	// measured against the defaults, so no layer of the test's own may stand in it.
	t.Setenv(config.EnvRouterBaseURL, "")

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

			got, _, err := configFromFlags(nil)
			if err != nil {
				t.Fatalf("configFromFlags with %s present: %v (%s)", filepath.Join(repo, "config.yaml"), err, tc.why)
			}
			if !reflect.DeepEqual(got, config.Default()) {
				t.Errorf("the server took values from the harness's ./config.yaml: %+v, want the defaults %+v",
					got, config.Default())
			}
		})
	}
}

func TestHealthReportsDataDirAndModel(t *testing.T) {
	cfg, err := config.Load(writeConfig(t, "model:\n  default: TestModel-2\n"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	dataDir := "/var/lib/orc.man"

	rec := httptest.NewRecorder()
	newMuxWithModel(t, cfg, dataDir).ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "ok") {
		t.Errorf("body %q does not start with ok, which the curl check greps for", body)
	}
	if !strings.Contains(body, "data_dir="+dataDir) {
		t.Errorf("body %q does not report the data dir %s", body, dataDir)
	}
	if !strings.Contains(body, "model=TestModel-2") {
		t.Errorf("body %q does not report the default model", body)
	}
}

// The /v1 API is the server package's routing; main's job is to hand it the
// mux and the opened data dir. This checks that hand-off only: what the
// endpoints themselves owe is internal/server's test suite.
func TestV1APIIsWiredToTheDataDir(t *testing.T) {
	dataDir := t.TempDir()
	mux := newMuxWithModel(t, config.Default(), dataDir)

	rec := httptest.NewRecorder()
	newConv := httptest.NewRequest("POST", "/v1/conversations", strings.NewReader(`{}`))
	newConv.Header.Set("X-Requested-With", "fetch") // the page's header; see login.go
	mux.ServeHTTP(rec, newConv)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/conversations = %d %s, want 201", rec.Code, rec.Body)
	}
	// The untitled create is answered with a generated name — three lowercase
	// words, drawn by internal/naming — which the row below must carry.
	var created struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode the create reply %s: %v", rec.Body, err)
	}
	if !regexp.MustCompile(`^[a-z]+ [a-z]+ [a-z]+$`).MatchString(created.Title) {
		t.Errorf("untitled create came back titled %q, want three lowercase words", created.Title)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/conversations", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"`+created.ID+`"`) || !strings.Contains(body, `"`+created.Title+`"`) {
		t.Errorf("GET /v1/conversations = %d %s, want 200 with the new row — id %s under its name %q",
			rec.Code, body, created.ID, created.Title)
	}

	// The conversation landed under the data dir the process actually opened.
	if _, err := os.Stat(filepath.Join(dataDir, "conversations")); err != nil {
		t.Errorf("no conversations dir under the data dir: %v", err)
	}
}

// "/" is the embedded chat page, "/nope" is nothing, and an escaping path is
// refused rather than cleaned into something served. The page's contents are
// the browser's contract; what they must contain is checked against the real
// embed by TestBuiltBinaryServesTheEmbeddedPage, and the routing rules here
// are the ones internal/server's static_test.go pins down end to end.
func TestRootAndUnknownPaths(t *testing.T) {
	h := newMuxWithModel(t, config.Default(), t.TempDir())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("GET / status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("GET / Content-Type = %q, want text/html; charset=utf-8", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, "<!DOCTYPE html>") ||
		!strings.Contains(body, "/app.js") {
		t.Errorf("GET / body is not the chat page: %.200q", body)
	}

	for _, path := range []string{"/nope", "/../../etc/passwd", "/../app.css"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d (Location %q), want 404", path, rec.Code,
				rec.Header().Get("Location"))
		}
	}
}

// The page is embedded, so the binary alone is the deployment. This builds the
// binary the way the Dockerfile builds it and runs it from a directory holding
// nothing at all — no web/, no config, no data dir yet — on loopback. The page
// and all of its assets arrive from the binary itself: no file beside it, no
// network. A router sits at nothing here, which CheckAtStart lets past on
// purpose; this test opens the page, it does not post a message.
func TestBuiltBinaryServesTheEmbeddedPage(t *testing.T) {
	if testing.Short() {
		t.Skip("building and running the shipped binary, and -short means something fast")
	}
	// Built before the environment is sandboxed: go build writes a module
	// cache under HOME when HOME says otherwise, and a t.TempDir that held one
	// cannot be removed — the read-only files inside it are the toolchain's.
	binary, _ := buildShippedBinary(t)
	clearEnv(t)

	dir := t.TempDir() // the whole world the process starts in: empty
	addr := freeAddr(t)

	// The server's own lines go to a file, not a pipe into a buffer this test
	// would read while its writer goroutine still writes: a failure quotes
	// the file, and the race detector sees no shared memory either way.
	errLog := filepath.Join(dir, "server.log")
	lf, err := os.Create(errLog)
	if err != nil {
		t.Fatalf("open the server log: %v", err)
	}

	cmd := exec.Command(binary, "-listen", addr)
	cmd.Dir = dir
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		lf.Close()
		t.Fatalf("start %s: %v", binary, err)
	}

	// One Wait for one process: the goroutine owns it, and the way out kills
	// and then waits for that single Wait to report back.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		// Kill first: by the way out a clean exit and a live server are both
		// possible, and neither is a failure worth reporting from a cleanup.
		_ = cmd.Process.Kill()
		select {
		case werr := <-done:
			if werr != nil && !strings.Contains(werr.Error(), "signal: killed") {
				t.Errorf("the server exited oddly: %v", werr)
			}
		case <-time.After(10 * time.Second):
			t.Error("the server outlived the kill")
		}
		if cerr := lf.Close(); cerr != nil {
			t.Errorf("close the server log: %v", cerr)
		}
	}()

	awaitHealth(t, addr, done)

	client := &http.Client{Timeout: 2 * time.Second}
	tests := []struct {
		path     string
		wantType string
		wantIn   string
	}{
		{"/", "text/html; charset=utf-8", "<!DOCTYPE html>"},
		{"/app.css", "text/css; charset=utf-8", "prefers-color-scheme"},
		{"/app.js", "text/javascript; charset=utf-8", "renderEntry"},
		// The installed shell: the manifest with the type no sniffer knows,
		// the worker at the root name whose default scope is the whole site,
		// and the icon the manifest promises.
		{"/manifest.webmanifest", "application/manifest+json", `"start_url": "/"`},
		{"/sw.js", "text/javascript; charset=utf-8", `addEventListener("fetch"`},
		{"/icon.svg", "image/svg+xml", "<svg"},
	}
	for _, tt := range tests {
		resp, err := client.Get("http://" + addr + tt.path)
		if err != nil {
			body, _ := os.ReadFile(errLog)
			t.Fatalf("GET %s from the running binary: %v\nserver said:\n%s", tt.path, err, body)
		}
		got, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			t.Fatalf("read %s: %v", tt.path, rerr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", tt.path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != tt.wantType {
			t.Errorf("GET %s Content-Type = %q, want %q", tt.path, ct, tt.wantType)
		}
		if !strings.Contains(string(got), tt.wantIn) {
			t.Errorf("GET %s body does not contain %q: %.200q", tt.path, tt.wantIn, got)
		}
	}

	// The data dir is the one the working directory names, created in a place
	// that held nothing until this process arrived.
	if _, err := os.Stat(filepath.Join(dir, "data")); err != nil {
		t.Errorf("the server started from %q left no data dir: %v", dir, err)
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "orc.man.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestOpenDataDirCreatesItPrivate(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data")

	got, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("openDataDir: %v", err)
	}
	defer release()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory", dir)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("%s mode = %#o, want 0700", dir, perm)
	}
	if want := evalSymlinks(t, dir); got != want {
		t.Errorf("openDataDir returned %q, want the resolved absolute path %q", got, want)
	}
	lock, err := os.Stat(filepath.Join(dir, lockName))
	if err != nil {
		t.Fatalf("no lock file: %v", err)
	}
	if perm := lock.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("lock mode = %#o, want nothing readable by group or other", perm)
	}
}

func TestOpenDataDirIsIdempotentOnThePathAndReleasedOnExit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")

	_, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("openDataDir: %v", err)
	}
	release()
	if _, err := os.Stat(filepath.Join(dir, lockName)); !os.IsNotExist(err) {
		t.Errorf("lock left behind after release: %v", err)
	}
	// The directory stays: it holds the conversations.
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("data dir removed on release: %v", err)
	}
	// Releasing twice is fine; the deferred release runs after an explicit one.
	release()

	_, release2, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("second server after a clean exit: %v", err)
	}
	release2()
}

// A second server on the same data dir refuses to start and says whose it is.
func TestSecondServerOnTheSameDataDirRefuses(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")

	_, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("openDataDir: %v", err)
	}
	defer release()

	_, release2, err := openDataDir(dir)
	if err == nil {
		release2()
		t.Fatal("second openDataDir on the same data dir succeeded")
	}
	if release2 == nil {
		t.Fatal("release func is nil on the refusal path")
	}
	release2() // must be safe, and must not remove the other server's lock
	if _, err := os.Stat(filepath.Join(dir, lockName)); err != nil {
		t.Errorf("the refusal removed the running server's lock: %v", err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Errorf("error %q does not report the pid holding the lock (%d)", err, os.Getpid())
	}
	if want := evalSymlinks(t, dir); !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not name the data dir %s", err, want)
	}
}

// The lock guards a directory, not a spelling of it. Two paths to one data dir —
// a symlink, a volume mounted twice — must be one lock, or two servers write the
// same conversations, which is the corruption the lock exists to prevent.
func TestSymlinkedDataDirTakesTheSameLock(t *testing.T) {
	root := evalSymlinks(t, t.TempDir())
	dir := filepath.Join(root, "data")
	link := filepath.Join(root, "link-to-data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}

	got, release, err := openDataDir(link)
	if err != nil {
		t.Fatalf("openDataDir through the symlink: %v", err)
	}
	defer release()
	if got != dir {
		t.Errorf("openDataDir through the symlink reported %q, want the directory itself %q", got, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, lockName)); err != nil {
		t.Fatalf("no lock in the directory itself: %v", err)
	}

	_, release2, err := openDataDir(dir)
	if err == nil {
		release2()
		t.Fatal("openDataDir locked the same directory twice, once per path to it")
	}
	release2() // must not remove the running server's lock
	if _, err := os.Stat(filepath.Join(dir, lockName)); err != nil {
		t.Errorf("the refusal removed the lock through the other path: %v", err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Errorf("error %q does not report the pid holding the lock (%d)", err, os.Getpid())
	}
}

// A lock left behind by a killed server is not a reason to keep the data dir shut. Nobody
// holds it — the kernel says so, which is the whole difference between this file and one a
// running server has — so the start takes it over rather than waiting for a human to read
// a file and remove it. The pid the dead process wrote is still the thing worth reporting:
// it says which server stopped holding the directory, and it is a number a report can
// quote. It goes in the log line, because there is no longer a refusal to put it in.
func TestAbandonedLockIsTakenOverAndItsPidIsReported(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, lockName), []byte("4242\n"), 0o600); err != nil {
		t.Fatalf("write lock: %v", err)
	}
	logs := captureLog(t)

	_, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("openDataDir refused a lock no process holds: %v", err)
	}
	defer release()

	if got := lockPIDOf(lockIn(t, dir)); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("after the takeover the lock names pid %q, want this process (%d)", got, os.Getpid())
	}
	line := logs.String()
	if !strings.Contains(line, "took over") || !strings.Contains(line, "4242") {
		t.Errorf("the takeover logged %q, want a line saying it took the lock over and naming "+
			"pid 4242: without it a reader of the log cannot tell this from a clean start", line)
	}
}

// A lock a process died halfway through writing has no pid in it. It is nobody's lock all
// the same, so it is taken over all the same; what it cannot do is tell anyone which server
// abandoned it, so the line says "pid unknown" rather than inventing a number or staying
// quiet about a file it removed.
func TestEmptyAbandonedLockIsTakenOverToo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, lockName), nil, 0o600); err != nil {
		t.Fatalf("write lock: %v", err)
	}
	logs := captureLog(t)

	_, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("an empty lock names no holder and holds nothing: %v", err)
	}
	defer release()

	if got := lockPIDOf(lockIn(t, dir)); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("after the takeover the lock names pid %q, want this process (%d)", got, os.Getpid())
	}
	if line := logs.String(); !strings.Contains(line, "pid unknown") {
		t.Errorf("the takeover logged %q, want the words the refusal uses for the same "+
			"half-written file: pid unknown", line)
	}
}

// A lock file whose contents are not a pid — one written by hand, a filesystem that filled
// mid-write — is an abandoned lock too. What makes a lock someone's is the advisory lock on
// an open descriptor, and text has none.
func TestLockWrittenByHandIsTakenOver(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, lockName), []byte("not a pid\n"), 0o600); err != nil {
		t.Fatalf("write lock: %v", err)
	}
	captureLog(t)

	_, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("openDataDir refused a lock nobody holds: %v", err)
	}
	defer release()
}

// An existing data dir that is already there opens like a new one, and the only
// thing openDataDir adds to it is the lock.
func TestOpenDataDirOnAnExistingDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0c0ffee.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write a conversation: %v", err)
	}

	got, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("openDataDir: %v", err)
	}
	defer release()
	if want := evalSymlinks(t, dir); got != want {
		t.Errorf("openDataDir returned %q, want %q", got, want)
	}

	lock := lockIn(t, dir)
	if info, err := os.Stat(lock); err != nil {
		t.Fatalf("no lock at %s: %v", lock, err)
	} else if info.Mode().Perm()&0o077 != 0 {
		t.Errorf("lock mode = %#o, want nothing readable by group or other", info.Mode().Perm())
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	if want := []string{"0c0ffee.jsonl", lockName}; !slices.Equal(names, want) {
		t.Errorf("%s holds %v after openDataDir, want %v", dir, names, want)
	}
}

// A relative data_dir is still reported as one absolute directory: /health and
// the lock must not depend on how the path happened to be written, and resolving
// symlinks alone leaves a relative path relative.
func TestRelativeDataDirIsReportedAbsolutely(t *testing.T) {
	root := evalSymlinks(t, t.TempDir())
	t.Chdir(root)

	got, release, err := openDataDir("data")
	if err != nil {
		t.Fatalf("openDataDir: %v", err)
	}
	defer release()

	want := filepath.Join(root, "data")
	if got != want {
		t.Errorf("openDataDir(\"data\") = %q, want the absolute %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(want, lockName)); err != nil {
		t.Errorf("no lock where the absolute data dir is: %v", err)
	}

	// The same directory by another relative spelling is the same lock.
	if _, release2, err := openDataDir("./data"); err == nil {
		release2()
		t.Error("openDataDir(\"./data\") took a second lock next to the running one")
	}
}

// The lifecycle the code is built around: the server opens the data dir, answers
// on the address it was given, and hands the lock back when the context is done
// — including to a second server on the same data dir.
func TestServeServesAndReleasesTheLockOnCancel(t *testing.T) {
	clearEnv(t)
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeAddr(t)

	cfg := config.Default()
	cfg.Server.Listen = addr
	cfg.Server.DataDir = dir
	cfg.Router.BaseURL = noRouter(t) // serve() takes this config as given: no env layer to clear

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg) }()

	body := awaitHealth(t, addr, done)
	if !strings.HasPrefix(body, "ok") {
		t.Errorf("/health body %q does not start with ok", body)
	}
	if want := "data_dir=" + evalSymlinks(t, dir); !strings.Contains(body, want) {
		t.Errorf("/health body %q does not report the opened data dir %q", body, want)
	}
	if !strings.Contains(body, "model="+config.DefaultModel) {
		t.Errorf("/health body %q does not report the default model", body)
	}

	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer resp.Body.Close()
	root, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the / body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(root), "<!DOCTYPE html>") {
		t.Errorf("GET / = %d %.200q, want 200 and the chat page", resp.StatusCode, root)
	}

	// While this server runs, the data dir is not available to another.
	if _, _, err := openDataDir(dir); err == nil {
		t.Fatal("a second server took the data dir of one that is running")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve after cancel = %v, want a clean stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not return after cancel")
	}

	if _, err := os.Stat(lockIn(t, dir)); !os.IsNotExist(err) {
		t.Errorf("lock left behind after cancel: %v", err)
	}
	_, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("a server after the clean stop: %v", err)
	}
	release()
}

// Wiring a server that cannot answer a message is a config mistake, and the
// person who has to fix it should be told at start, by the name of the key to
// edit, rather than watch the first message somebody posts fail. Nothing is opened
// on the way to that answer: no data dir, no lock, no port.
func TestServeRefusesAConfigThatCannotCallTheRouter(t *testing.T) {
	clearEnv(t)

	for _, tc := range []struct {
		name  string
		tweak func(*config.Config)
		want  string
	}{
		{
			name:  "no router address",
			tweak: func(c *config.Config) { c.Router.BaseURL = "" },
			want:  "router.base_url",
		},
		{
			name:  "no default model",
			tweak: func(c *config.Config) { c.Model.Default = "" },
			want:  "model.default",
		},
		{
			name:  "no timeout",
			tweak: func(c *config.Config) { c.Model.Timeout = 0 },
			want:  "model.timeout",
		},
		{
			name:  "an address with no host in it",
			tweak: func(c *config.Config) { c.Router.BaseURL = "/not/a/url" },
			want:  "router.base_url",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Server.Listen = freeAddr(t)
			cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
			tc.tweak(&cfg)

			err := serve(context.Background(), cfg)
			if err == nil {
				t.Fatal("serve started on a config that cannot call the router")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err, tc.want)
			}
			if _, err := os.Stat(cfg.Server.DataDir); !os.IsNotExist(err) {
				t.Errorf("a start that refused still made the data dir: %v", err)
			}
		})
	}
}

// compaction.method is refused the same way, for the same reason: a method nobody wrote is
// not a key that gets to run as some other method, and the person who has to edit the file
// should read it once, at startup, rather than find out which of the two a deployment has
// been running from the shape of a handoff weeks later. The data dir is not made and no
// port is opened, because this is a mistake in a file and not a router that is down.
func TestServeRefusesAnUnrecognisedCompactionMethod(t *testing.T) {
	clearEnv(t)

	for _, tc := range []struct {
		name   string
		method string
		want   []string
	}{
		{
			name:   "a method that does not exist",
			method: "summarise",
			want:   []string{"compaction.method", "summarise", compact.MethodTool, compact.MethodText},
		},
		{
			name:   "a method right except for its case",
			method: "Tool",
			want:   []string{"compaction.method", "Tool"},
		},
		{
			name:   "a method that is a method's description",
			method: "force the compact tool",
			want:   []string{"compaction.method"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Server.Listen = freeAddr(t)
			cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
			cfg.Compaction.Method = tc.method

			err := serve(context.Background(), cfg)
			if err == nil {
				t.Fatalf("serve started with compaction.method %q", tc.method)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %s", err, want)
				}
			}
			if _, err := os.Stat(cfg.Server.DataDir); !os.IsNotExist(err) {
				t.Errorf("a start that refused still made the data dir: %v", err)
			}
		})
	}

	// Both real values start. The router is the fake, because a method that resolves has to
	// get as far as the model check to prove it resolved.
	for _, method := range compact.Methods() {
		t.Run("it starts on "+method, func(t *testing.T) {
			fake := httptest.NewServer(modelListOnly(t))
			defer fake.Close()

			cfg := config.Default()
			cfg.Server.Listen = freeAddr(t)
			cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
			cfg.Router.BaseURL = fake.URL + "/v1"
			cfg.Model.Default = startupModel
			cfg.Compaction.Method = method

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- serve(ctx, cfg) }()

			if body := awaitHealth(t, cfg.Server.Listen, done); !strings.Contains(body, "model="+startupModel) {
				t.Errorf("/health said %q, wanting the server up on %s", body, startupModel)
			}
			cancel()
			if err := <-done; err != nil {
				t.Errorf("serve: %v", err)
			}
		})
	}
}

// delivery.attempts is refused the same way and for the same reason, and here the two
// bounds are worth their own refusal: a negative count is not a ladder at all, and a
// count past the ceiling is a schedule of days that doubling would otherwise have run
// quietly, attempt by attempt, for weeks. What it does not refuse is 0, which is a
// thing a file can ask for — the immediate try and then held — and MaxAttempts itself,
// which is the ceiling rather than past it. As with the other keys, the data dir is not
// made and no port is opened: this is a mistake in a file, not a router that is down.
func TestServeRefusesAnAttemptCountItWillNotRun(t *testing.T) {
	clearEnv(t)

	for _, tc := range []struct {
		name  string
		count int
		want  []string
	}{
		{
			name:  "a count below the first retry",
			count: -1,
			want:  []string{"delivery.attempts", "-1"},
		},
		{
			name:  "a count one past the ceiling",
			count: delivery.MaxAttempts + 1,
			want:  []string{"delivery.attempts", strconv.Itoa(delivery.MaxAttempts + 1)},
		},
		{
			// The count the ticket names as the reason for a ceiling: doubling from 15s
			// twenty-odd times is a ladder whose last wait is longer than a working week.
			name:  "a count whose ladder would outlast the deployment",
			count: 300,
			want:  []string{"delivery.attempts", "300"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Server.Listen = freeAddr(t)
			cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
			cfg.Delivery.Attempts = config.AttemptsOf(tc.count)

			err := serve(context.Background(), cfg)
			if err == nil {
				t.Fatalf("serve started with delivery.attempts %d", tc.count)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %s", err, want)
				}
			}
			if _, err := os.Stat(cfg.Server.DataDir); !os.IsNotExist(err) {
				t.Errorf("a start that refused still made the data dir: %v", err)
			}
		})
	}

	// The bounds themselves start. 0 is the one that could have been lost by a wiring
	// reading an unset count out of an int, and MaxAttempts is the last count the ladder
	// will run, so refusing it would refuse the ceiling rather than what is past it.
	for _, count := range []int{0, 1, delivery.DefaultAttempts, delivery.MaxAttempts} {
		t.Run(fmt.Sprintf("it starts on %d", count), func(t *testing.T) {
			fake := httptest.NewServer(modelListOnly(t))
			defer fake.Close()

			cfg := config.Default()
			cfg.Server.Listen = freeAddr(t)
			cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
			cfg.Router.BaseURL = fake.URL + "/v1"
			cfg.Model.Default = startupModel
			cfg.Delivery.Attempts = config.AttemptsOf(count)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- serve(ctx, cfg) }()

			if body := awaitHealth(t, cfg.Server.Listen, done); !strings.Contains(body, "model="+startupModel) {
				t.Errorf("/health said %q, wanting the server up on %s", body, startupModel)
			}
			cancel()
			if err := <-done; err != nil {
				t.Errorf("serve: %v", err)
			}
		})
	}
}

// startupModel is the model the fake upstream below lists, at a length no model was loaded
// with.
const startupModel = "StartupModel-2"

// modelListOnly answers the one question serve asks the router at start and serves nothing
// else, so a test that expects a refusal cannot be answered by an accident.
func modelListOnly(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"`+startupModel+
			`","object":"model","meta":{"n_ctx":8192}}]}`)
	})
}

// What the router says about the default model is checked before the server takes
// a lock or opens a port, because an entry with no context length is a config
// mistake and the entry's name is what fixes it. What it does not do is refuse to
// start on silence: a router that has not come up yet is not a mistake in a file,
// and the same question is asked again of every call.
func TestServeRefusesARouterWhoseModelHasNoContextLength(t *testing.T) {
	clearEnv(t)

	for _, tc := range []struct {
		name  string
		model string
		entry string
		want  []string
		start bool
	}{
		{
			name:  "an entry with no meta.n_ctx",
			model: "NoCtxModel-1",
			entry: `{"id":"NoCtxModel-1","object":"model","meta":{"n_vocab":151643}}`,
			want:  []string{"NoCtxModel-1", "n_ctx"},
		},
		{
			name:  "an entry whose n_ctx is zero",
			model: "ZeroCtxModel-1",
			entry: `{"id":"ZeroCtxModel-1","object":"model","meta":{"n_ctx":0}}`,
			want:  []string{"ZeroCtxModel-1", "n_ctx"},
		},
		{
			name:  "a router that does not carry the default model",
			model: "NamedModel-7",
			entry: `{"id":"SomeOtherModel-1","object":"model","meta":{"n_ctx":4096}}`,
			want:  []string{"NamedModel-7"},
		},
		{
			name:  "an entry with a length on it",
			model: "NamedModel-7",
			entry: `{"id":"NamedModel-7","object":"model","meta":{"n_ctx":4096}}`,
			start: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := http.NewServeMux()
			upstream.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"object":"list","data":[`+tc.entry+`]}`)
			})
			fake := httptest.NewServer(upstream)
			defer fake.Close()

			cfg := config.Default()
			cfg.Server.Listen = freeAddr(t)
			cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
			cfg.Router.BaseURL = fake.URL + "/v1"
			cfg.Model.Default = tc.model

			if !tc.start {
				err := serve(context.Background(), cfg)
				if err == nil {
					t.Fatal("serve started on a router whose entry gives no context length")
				}
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not name %s", err, want)
					}
				}
				if _, err := os.Stat(cfg.Server.DataDir); !os.IsNotExist(err) {
					t.Errorf("a refused start still made the data dir: %v", err)
				}
				return
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- serve(ctx, cfg) }()
			awaitHealth(t, cfg.Server.Listen, done)
		})
	}
}

// A router that is not there when the server starts is a router that is starting
// too, or one the operator will bring up next. The server comes up and answers for
// itself; a message posted while the router is down fails as a failed turn, which
// is a thing that can be retried.
func TestServeStartsWhileTheRouterIsStillDown(t *testing.T) {
	clearEnv(t)

	cfg := config.Default()
	cfg.Server.Listen = freeAddr(t)
	cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.Router.BaseURL = "http://127.0.0.1:1" // nothing listens there

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg) }()

	if body := awaitHealth(t, cfg.Server.Listen, done); !strings.Contains(body, cfg.Model.Default) {
		t.Errorf("/health = %s, want it to name the model it will call", body)
	}
}

// newMuxWithModel is newMux with the model wiring and the compaction strategy main
// builds from the same config. The tests that use it never post a message, so neither
// is ever called; they are here because a mux is now built with the thing that answers
// and with whatever compaction.method resolved to, and building one without them is not
// something main does.
func newMuxWithModel(t *testing.T, cfg config.Config, dataDir string) http.Handler {
	t.Helper()
	mc, err := modelClient(cfg)
	if err != nil {
		t.Fatalf("modelClient for %+v: %v", cfg, err)
	}
	strategy, err := compact.NewStrategy(cfg.Compaction.Method, mc)
	if err != nil {
		t.Fatalf("compaction strategy for %q: %v", cfg.Compaction.Method, err)
	}
	// The notifier newMux wires is left unstarted: these tests ask the surface
	// questions and never run the delivery loop. The tests that do drive deliveries
	// start it themselves and say so.
	h, _, _, _, _ := newMux(cfg, dataDir, mc, authz.NewTokens(dataDir), strategy, "", nil, nil)
	return h
}

// A server that could not bind still gives the lock back: the next one must not
// need to know that this one gave up.
func TestServeReleasesTheLockWhenTheListenFails(t *testing.T) {
	clearEnv(t)
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeAddr(t)

	hold, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("take the port %s: %v", addr, err)
	}
	defer hold.Close()

	cfg := config.Default()
	cfg.Server.Listen = addr
	cfg.Server.DataDir = dir
	cfg.Router.BaseURL = noRouter(t) // the refusal wanted here is about the port, not the router

	err = serve(context.Background(), cfg)
	if err == nil {
		t.Fatal("serve reported no error for a port already in use")
	}
	if !strings.Contains(err.Error(), addr) {
		t.Errorf("error %q does not name the address %s", err, addr)
	}
	if _, err := os.Stat(lockIn(t, dir)); !os.IsNotExist(err) {
		t.Errorf("lock left behind after a failed listen: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("data dir removed after a failed listen: %v", err)
	}
}

// run is what the process does: the flags, the warning for an address beyond
// loopback, the lock, and the release when the box tells the server to stop.
func TestRunStopsOnSIGTERMAndReleasesTheLock(t *testing.T) {
	clearEnv(t)
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeAddr(t)
	path := writeConfig(t, "server:\n  data_dir: "+dir+"\nmodel:\n  default: SignalModel-1\n")

	done := make(chan error, 1)
	go func() { done <- run([]string{"-config", path, "-listen", addr}) }()

	// By the time /health answers, run is past signal.NotifyContext, so the
	// SIGTERM below is one the server handles instead of one that kills the test.
	body := awaitHealth(t, addr, done)
	if !strings.Contains(body, "model=SignalModel-1") {
		t.Errorf("/health body %q does not report the model from -config's file", body)
	}
	lock := lockIn(t, dir)
	held, err := os.ReadFile(lock)
	if err != nil {
		t.Fatalf("the running server holds no lock at %s: %v", lock, err)
	}
	if pid := strings.TrimSpace(string(held)); pid != strconv.Itoa(os.Getpid()) {
		t.Errorf("the lock holds pid %q, want this process %d", pid, os.Getpid())
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run after SIGTERM = %v, want a clean stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after SIGTERM")
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Errorf("lock left behind after SIGTERM: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("data dir removed on exit: %v", err)
	}
}

// The other half of a graceful stop is that you can see it happen. `docker stop` signals the
// process and waits ten seconds before it kills it, and `docker logs` is the only place a
// reader can tell the two apart, so the shutdown says so when it starts and again when the
// drain finishes - and says so well inside the container's grace, not at the end of it.
func TestRunLogsAPromptShutdown(t *testing.T) {
	clearEnv(t)
	dir := filepath.Join(t.TempDir(), "data")
	addr := freeAddr(t)
	path := writeConfig(t, "server:\n  data_dir: "+dir+"\n")
	logged := captureLog(t)

	done := make(chan error, 1)
	go func() { done <- run([]string{"-config", path, "-listen", addr}) }()
	awaitHealth(t, addr, done)

	signalled := time.Now()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run after SIGTERM = %v, want a clean stop", err)
		}
		// Two seconds, not docker's ten: a stopped server with nothing in flight
		// returns as soon as the listener closes, and an operator should not have to
		// watch a container sit at the kill timer to find out it had shut down.
		if took := time.Since(signalled); took > 2*time.Second {
			t.Errorf("run took %s to return after SIGTERM, want a stop prompt enough to sit "+
				"inside a container manager's grace", took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after SIGTERM")
	}

	text := logged.String()
	if !strings.Contains(text, "orc.man shutting down") {
		t.Errorf("the log after SIGTERM does not say the signal reached the process:\n%s", text)
	}
	if !strings.Contains(text, "orc.man stopped in ") {
		t.Errorf("the log after SIGTERM does not say the drain finished:\n%s", text)
	}
	// The order is the point: a reader who sees the first line and not the second is
	// looking at a shutdown that was killed rather than completed.
	if start, end := strings.Index(text, "shutting down"), strings.Index(text, "stopped in"); end < start {
		t.Errorf("the log reports the completed drain before the signal:\n%s", text)
	}
}

// logCapture is where a test sends the standard logger while it wants to read what the
// process logged rather than have it join the test output.
type logCapture struct {
	mu   sync.Mutex
	body strings.Builder
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body.Write(p)
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body.String()
}

// captureLog points the standard logger at a capture until the test ends.
func captureLog(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{}
	out := log.Writer()
	log.SetOutput(c)
	t.Cleanup(func() { log.SetOutput(out) })
	return c
}
