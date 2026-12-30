// The three ways a start meets orc.ai, each said once on the log and none
// of them stopping the chat: not configured, configured and unreachable,
// configured and put to use. The line matters because it is what the person
// reads later, wondering why the model cannot close a ticket — and what
// must NOT happen at any start is the mailbox failing to open because the
// ticket side of it is down.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"orc.man/internal/config"
)

// orcAIStub answers the operator endpoint's handshake, lists three commands
// behind the two catalog reads, and counts the calls so a test can see the
// handshake actually happened.
func orcAIStub(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	record := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, s)
	}
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("stub: unreadable request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		record(req.Method + "/" + req.Params.Name)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.ID == nil:
			w.WriteHeader(http.StatusAccepted)
		case req.Method == "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"stub"}}}`, req.ID)
		case req.Method == "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[`+
				`{"name":"projects","description":"List the projects you operate","inputSchema":{"type":"object"}},`+
				`{"name":"agents","description":"List the agents a project runs","inputSchema":{"type":"object"}},`+
				`{"name":"complete","description":"Move a ticket to done and merge it","inputSchema":{"type":"object"}}]}}`, req.ID)
		case req.Method == "tools/call" && req.Params.Name == "projects":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"structuredContent":{"projects":["orc.man","yard.work"]}}}`, req.ID)
		case req.Method == "tools/call" && req.Params.Name == "agents":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"structuredContent":{"agents":["coder"]}}}`, req.ID)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"no such" }}`, req.ID)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, snapshot
}

func startupTokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("stub-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// serveStartedWithOrcAI starts a server whose router is down — the ordinary
// "the model may still come up" start — with the given orc.ai config, waits
// for health, and returns the log the start produced.
func serveStartedWithOrcAI(t *testing.T, baseURL, tokenFile string) string {
	t.Helper()
	clearEnv(t)
	logs := captureLog(t)

	cfg := config.Default()
	cfg.Server.Listen = freeAddr(t)
	cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.Router.BaseURL = "http://127.0.0.1:1" // the chat is what this test is about
	cfg.OrcAI.BaseURL = baseURL
	cfg.OrcAI.TokenFile = tokenFile

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg) }()

	body := awaitHealth(t, cfg.Server.Listen, done)
	if !strings.Contains(body, cfg.Model.Default) {
		t.Errorf("/health = %s, want the model named even here", body)
	}
	return logs.String()
}

// No orcai section at all: an ordinary start, and one line saying the ticket
// tools are not on offer — the line a person looks for when the model later
// says it has no such tool.
func TestStartWithoutOrcAISaysSoOnceAndServes(t *testing.T) {
	logs := serveStartedWithOrcAI(t, "", "")

	if got := strings.Count(logs, "orc.ai not configured (orcai.base_url is unset): the ticket tools are not offered"); got != 1 {
		t.Errorf("startup log = %q, want exactly one not-configured line", logs)
	}
}

// Configured and unreachable: the start does not refuse, does not retry, and
// says once what it could not put to use. The mailbox still answers — the
// health check above is that assertion — and a phone is none the wiser
// except for the missing tools.
func TestStartWithUnreachableOrcAIServesChatAnyway(t *testing.T) {
	logs := serveStartedWithOrcAI(t, "http://127.0.0.1:1/mcp", startupTokenFile(t))

	if !strings.Contains(logs, "could not be put to use") ||
		!strings.Contains(logs, "http://127.0.0.1:1/mcp") ||
		!strings.Contains(logs, "the ticket tools are not offered") {
		t.Errorf("startup log = %q, want the unreachable line naming the address", logs)
	}
	if strings.Contains(logs, "stub-token") {
		t.Errorf("the token leaked into the log: %q", logs)
	}
}

// Configured and answered: the handshake happened, the commands were listed, and the log says how
// many tools the turn gained — under the endpoint's own names, since nothing here hard-codes them.
//
// What start does NOT do is read anything else. No project list, no agent per project: the first
// tool/call leaves here when a conversation names a project, not when the process boots. That is
// worth pinning in both directions, because the version this replaced cost two calls per boot for
// a catalog it then kept warm, and the projects were orc.ai's to name all along.
func TestStartWithReachableOrcAIOffersItsTools(t *testing.T) {
	stub, requests := orcAIStub(t)

	logs := serveStartedWithOrcAI(t, stub.URL, startupTokenFile(t))

	if !strings.Contains(logs, "3 ticket tools offered") {
		t.Errorf("startup log = %q, want the tool count the endpoint listed", logs)
	}
	if strings.Contains(logs, "projects: ") {
		t.Errorf("startup log = %q, want no project list: project_list answers that, at orc.ai", logs)
	}
	seen := requests()
	joined := strings.Join(seen, ",")
	for _, want := range []string{"initialize", "notifications/initialized", "tools/list"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the handshake the start performed = %v, want it to include %s", seen, want)
		}
	}
	if strings.Contains(joined, "tools/call") {
		t.Errorf("starting up read catalogs it does not need: %v", seen)
	}
}

// A token file the operator pointed at but cannot be trusted is not a reason
// to lose the chat either? It is: that is a config mistake with an answer,
// and serve refuses it before the listener opens, in config's own words —
// distinct from unreachable, which degrades. Checked here at the serve door
// so the refusal is main's and not some client's.
func TestStartRefusesAnUnprotectedTokenFile(t *testing.T) {
	clearEnv(t)
	deny := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(deny, []byte("stub-token\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Server.Listen = freeAddr(t)
	cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.Router.BaseURL = "http://127.0.0.1:1"
	cfg.OrcAI.BaseURL = "http://127.0.0.1:1/mcp"
	cfg.OrcAI.TokenFile = deny

	err := serve(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("serve with a 0644 token file = %v, want the mode refused", err)
	}
}
