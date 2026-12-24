// healthcheck_test.go covers the mode the container's HEALTHCHECK runs: the same binary,
// pointed at the address its config names, asking that server /health and reporting the
// answer as an exit status.

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"orc.man/internal/config"
)

func TestHealthCheckPassesAgainstAListeningServer(t *testing.T) {
	clearEnv(t)
	srv := httptest.NewServer(newMuxWithModel(t, config.Default(), t.TempDir()))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	if err := healthCheck(addr); err != nil {
		t.Fatalf("healthCheck(%s) = %v, want the running server to pass", addr, err)
	}
}

func TestHealthCheckFailsWhenNothingAnswers(t *testing.T) {
	clearEnv(t)
	addr := freeAddr(t)

	if err := healthCheck(addr); err == nil {
		t.Fatalf("healthCheck(%s) reported no error for a port nothing holds", addr)
	} else if !strings.Contains(err.Error(), addr) {
		t.Errorf("error %q does not name the address %s it tried", err, addr)
	}
}

func TestHealthCheckFailsOnAnyStatusButOK(t *testing.T) {
	clearEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	err := healthCheck(strings.TrimPrefix(srv.URL, "http://"))
	if err == nil {
		t.Fatal("healthCheck accepted a 503")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("error %q does not report the status it got", err)
	}
}

func TestHealthURLAsksTheConfiguredAddress(t *testing.T) {
	tests := map[string]string{
		// A wildcard binds loopback too, and loopback is the address the check can
		// always reach without knowing the container's IP or reading /etc/hosts.
		"0.0.0.0:8090":   "http://127.0.0.1:8090/health",
		":8090":          "http://127.0.0.1:8090/health",
		"[::]:8090":      "http://127.0.0.1:8090/health",
		"127.0.0.1:8090": "http://127.0.0.1:8090/health",
		"[::1]:8090":     "http://[::1]:8090/health",
		"localhost:8090": "http://localhost:8090/health",
		// Something specific is asked where it listens: a check that reached a
		// different server would be a check of the wrong one.
		"10.0.3.7:9000": "http://10.0.3.7:9000/health",
	}
	for listen, want := range tests {
		got, err := healthURL(listen)
		if err != nil {
			t.Errorf("healthURL(%q): %v", listen, err)
			continue
		}
		if got != want {
			t.Errorf("healthURL(%q) = %q, want %q", listen, got, want)
		}
	}

	for _, listen := range []string{"8090", "", "http://127.0.0.1:8090"} {
		if _, err := healthURL(listen); err == nil {
			t.Errorf("healthURL(%q) reported no error for an address with no port", listen)
		}
	}
}

// The check is a guest in the running server's data dir, which is to say it is not there
// at all: it opens no data dir and takes no lock, so it can run beside the server it
// checks instead of refusing to start because that server holds the lock.
func TestRunHealthcheckOpensNoDataDir(t *testing.T) {
	clearEnv(t)
	dir := filepath.Join(t.TempDir(), "data")
	path := writeConfig(t, "server:\n  data_dir: "+dir+"\n")

	srv := httptest.NewServer(newMuxWithModel(t, config.Default(), t.TempDir()))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	if err := run([]string{"-config", path, "-listen", addr, "-healthcheck"}); err != nil {
		t.Fatalf("run -healthcheck = %v, want the running server to pass", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("-healthcheck created or opened the data dir %s: %v", dir, err)
	}
}

// A failed check still says why, in the exit status main turns an error into.
func TestRunHealthcheckReportsAServerThatIsNotThere(t *testing.T) {
	clearEnv(t)
	dir := filepath.Join(t.TempDir(), "data")
	path := writeConfig(t, "server:\n  data_dir: "+dir+"\n")
	addr := freeAddr(t)

	err := run([]string{"-config", path, "-listen", addr, "-healthcheck"})
	if err == nil {
		t.Fatalf("run -healthcheck on %s = nil, want an error naming the failed probe", addr)
	}
	if !strings.Contains(err.Error(), "health check") {
		t.Errorf("error %q does not say it came from the health check", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("-healthcheck created or opened the data dir %s: %v", dir, err)
	}
}
