// Tests for the orc.ai operator endpoint client: the handshake, the tool
// list, the two guardrails (refused locally, with the real names, and with no
// byte sent), the no-retry rule around every failure, and the prose every
// outcome arrives as.
package orcai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubEndpoint is a stand-in MCP operator endpoint: it answers the handshake,
// lists a fixed command set with a catalog behind it, and answers tools/call
// from a table a test writes. Every request is recorded, so a refusal that
// must not reach the network can be PROVEN not to have, and a failed call can
// be counted exactly once.
type stubEndpoint struct {
	t *testing.T

	mu       sync.Mutex
	handlers map[string]func(params map[string]any) (result any, rpcErr string)
	calls    map[string]func(name string, args map[string]any) (result any, toolErr string)

	requests []stubRequest
	sse      bool // answer every POST as one event-stream event
	slow     time.Duration

	// listFails, when set, is the error tools/list answers with: a test for the state where
	// the endpoint is up but its command list cannot be read.
	listFails string

	// session is the Mcp-Session-Id this stub minted at initialize, and what it
	// demands on every request afterwards. orc.ai is a stateful endpoint and answers
	// a method call that names no session with "invalid during session
	// initialization"; a stub that answers anyway is not a stub of that endpoint, it
	// is a hint that the client may skip the id - which is precisely how a client
	// that dropped it passed this file.
	session string
}

type stubRequest struct {
	method  string // the JSON-RPC method
	call    string // for tools/call: the command named
	auth    string // the Authorization header as sent
	proto   string // the MCP-Protocol-Version header as sent
	session string // the Mcp-Session-Id header as sent (empty is a bug after initialize)
	id      any    // the JSON-RPC id as received (number or absent)
}

func newStub(t *testing.T) *stubEndpoint {
	st := &stubEndpoint{
		t:        t,
		handlers: map[string]func(params map[string]any) (any, string){},
		calls:    map[string]func(name string, args map[string]any) (any, string){},
	}
	st.calls["projects"] = func(string, map[string]any) (any, string) {
		return map[string]any{"structuredContent": map[string]any{"projects": []string{"orc.man", "other.proj"}}}, ""
	}
	// Two shapes on purpose. orc.man answers the way the live endpoint does - one name per
	// line of text, nothing else - because a client tested only against structured content
	// has never met the answer it will get; other.proj keeps the structured shape so the
	// reader that accepts both is not proven on one and trusted for the other.
	st.calls["agents"] = func(_ string, args map[string]any) (any, string) {
		switch args["project"] {
		case "orc.man":
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "coder\nreviewer\n"}}}, ""
		case "other.proj":
			return map[string]any{"structuredContent": map[string]any{"agents": []string{"packager"}}}, ""
		}
		return nil, "unknown project"
	}
	return st
}

// defaultTools is the command list the stub answers tools/list with, written
// the way MCP writes it — the endpoint's own inputSchema, raw, is what must
// reappear in the turn's tool declaration unchanged.
func defaultTools() []map[string]any {
	obj := func(props map[string]any, required ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			m["required"] = required
		}
		return m
	}
	return []map[string]any{
		{"name": "projects", "description": "List the projects you operate",
			"inputSchema": obj(nil)},
		{"name": "agents", "description": "List the agents a project runs",
			"inputSchema": obj(map[string]any{"project": map[string]any{"type": "string"}})},
		{"name": "task_list", "description": "List the open tickets of a project",
			"inputSchema": obj(map[string]any{"project": map[string]any{"type": "string"}}, "project")},
		{"name": "task_create", "description": "Open a ticket",
			"inputSchema": obj(map[string]any{
				"project": map[string]any{"type": "string"},
				"title":   map[string]any{"type": "string"},
				"agent":   map[string]any{"type": "string"},
			}, "project", "title")},
		{"name": "task_assign", "description": "Name the agent a ticket belongs to",
			"inputSchema": obj(map[string]any{
				"id":      map[string]any{"type": "string"},
				"project": map[string]any{"type": "string"},
				"agent":   map[string]any{"type": "string"},
			}, "id")},
		{"name": "complete", "description": "Move a ticket to done and merge it",
			"inputSchema": obj(map[string]any{"id": map[string]any{"type": "string"}}, "id")},
		{"name": "task_remove", "description": "Delete a ticket",
			"inputSchema": obj(map[string]any{"id": map[string]any{"type": "string"}}, "id")},
	}
}

func (st *stubEndpoint) server() *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(st.serve))
	st.t.Cleanup(srv.Close)
	return srv
}

func (st *stubEndpoint) serve(w http.ResponseWriter, r *http.Request) {
	if st.slow > 0 {
		time.Sleep(st.slow)
	}
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		st.t.Errorf("stub: request body does not parse: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var params map[string]any
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &params)
	}
	sr := stubRequest{method: req.Method, auth: r.Header.Get("Authorization"),
		proto: r.Header.Get("MCP-Protocol-Version"), session: r.Header.Get("Mcp-Session-Id"), id: req.ID}
	if req.Method == "tools/call" {
		sr.call, _ = params["name"].(string)
	}
	st.mu.Lock()
	st.requests = append(st.requests, sr)
	st.mu.Unlock()

	// The session gate: initialize mints the id, everything after has to name it. A
	// server that has stopped tracking a session says so with 404, and so does this
	// one, which is what lets a test expire one and watch what the client does.
	if req.Method == "initialize" {
		st.mu.Lock()
		st.session = fmt.Sprintf("stub-session-%d", len(st.requests))
		minted := st.session
		st.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", minted)
	} else {
		st.mu.Lock()
		want := st.session
		st.mu.Unlock()
		if want == "" || sr.session != want {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, mustJSON(st.t, map[string]any{"error": "unknown or expired session"}))
			return
		}
	}

	// A notification carries no id: the answer is "accepted", nothing else.
	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	var result any
	var rpcErr string
	switch req.Method {
	case "initialize":
		result = map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{},
			"serverInfo":      map[string]any{"name": "stub-operator"},
		}
	case "tools/list":
		st.mu.Lock()
		boom := st.listFails
		st.mu.Unlock()
		if boom != "" {
			rpcErr = boom
		} else {
			result = map[string]any{"tools": defaultTools()}
		}
	case "tools/call":
		if fn, ok := st.calls[sr.call]; ok {
			var errStr string
			result, errStr = fn(sr.call, argsOf(params))
			if errStr != "" {
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": errStr}},
					"isError": true,
				}
			}
		} else {
			rpcErr = "unknown tool: " + sr.call
		}
	default:
		if fn, ok := st.handlers[req.Method]; ok {
			result, rpcErr = fn(params)
		} else {
			rpcErr = "method not found: " + req.Method
		}
	}

	body := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != "" {
		body["error"] = map[string]any{"code": -32601, "message": rpcErr}
	} else {
		body["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	if st.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", mustJSON(st.t, body))
		return
	}
	fmt.Fprint(w, mustJSON(st.t, body))
}

// TestEveryRequestAfterTheHandshakeNamesTheSession holds the bug that shipped: the
// client sent initialize, notifications/initialized and tools/list in the right
// order and dropped the Mcp-Session-Id the endpoint handed back, so every request
// after the handshake arrived at a stateful orc.ai as an uninitialised stranger and
// tools/list was refused with "invalid during session initialization".
//
// The suite could not see it while the stub answered a session-less tools/list. A
// stub that accepts more than the real endpoint does does not test the client, it
// grades it against a friendlier world - which is the same mistake as a Dockerfile
// flag no daemon has ever been asked to honour.
func TestEveryRequestAfterTheHandshakeNamesTheSession(t *testing.T) {
	st := newStub(t)
	st.calls["task_list"] = func(string, map[string]any) (any, string) {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "7c4e: fix the header row (active)"}}}, ""
	}
	c := connectStub(t, st, nil)

	if out := c.Call(context.Background(), "task_list", `{"project":"orc.man"}`); !strings.Contains(out, "7c4e") {
		t.Fatalf("the call never reached the endpoint: %q", out)
	}

	reqs := st.seen()
	if len(reqs) < 4 {
		t.Fatalf("the stub saw %d requests: want the handshake, the notification, the tool list, the catalog and the call", len(reqs))
	}
	for _, r := range reqs {
		if r.method == "initialize" {
			continue // the request that mints the id cannot name one
		}
		if r.session == "" {
			t.Errorf("%s reached the endpoint with no Mcp-Session-Id, which a stateful server answers as an uninitialised call", r.method)
		}
	}
}

// TestALostSessionIsRefusedOnceAndReShakenForward draws the line the no-retry rule
// implies for sessions: a call that met a session the server stopped recognising
// failed, says so, and is not sent again — while the client must not go on quoting a
// dead id for the rest of the process either.
//
// So the expired session costs exactly the one call that met it, the prose names
// what happened and tells the model not to send it again, and the next call shakes
// hands fresh.
func TestALostSessionIsRefusedOnceAndReShakenForward(t *testing.T) {
	st := newStub(t)
	var (
		gate      sync.Mutex
		delivered int
	)
	st.calls["complete"] = func(string, map[string]any) (any, string) {
		gate.Lock()
		delivered++
		gate.Unlock()
		return map[string]any{"structuredContent": map[string]any{"id": "7c4e", "merged": true}}, ""
	}
	// The forward witness: a read that answers with text, so "it worked again" is a
	// sentence from the endpoint rather than the absence of an error.
	st.calls["task_list"] = func(string, map[string]any) (any, string) {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "7c4e: fix the header row (active)"}}}, ""
	}
	c := connectStub(t, st, nil)

	st.expire()
	out := c.Call(context.Background(), "complete", `{"id":"7c4e"}`)

	gate.Lock()
	got := delivered
	gate.Unlock()
	if got != 0 {
		t.Errorf("complete reached the tool handler %d time(s) against an expired session: a request the endpoint refused must never be delivered", got)
	}
	lower := strings.ToLower(out)
	if !strings.Contains(lower, "session") || !strings.Contains(out, "not retried") {
		t.Errorf("the answer is %q: it has to name the lost session and say the call was not retried", out)
	}

	if next := c.Call(context.Background(), "task_list", `{"project":"orc.man"}`); !strings.Contains(next, "7c4e") {
		t.Errorf("after the loss the next call got %q, want a fresh handshake and an answer from the endpoint", next)
	}
	if n := st.handshakes(); n != 2 {
		t.Errorf("initialize ran %d time(s), want twice: once at Connect and once to replace the session that was lost", n)
	}
}

func argsOf(params map[string]any) map[string]any {
	if a, ok := params["arguments"].(map[string]any); ok {
		return a
	}
	return map[string]any{}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("stub body: %v", err)
	}
	return string(b)
}

// failLists makes tools/list answer an error, which is how a test arranges "the endpoint is up
// and the command list cannot be read" without tearing the server down.
func (st *stubEndpoint) failLists(msg string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.listFails = msg
}

// expire stops recognising the session it issued, which is what a server does when
// it stops tracking one: the id in the client's header becomes a stranger's id.
func (st *stubEndpoint) expire() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.session = ""
}

// handshakes counts the initialize requests it saw, so a test can say whether the
// client shook hands again after a loss or kept quoting a dead id.
func (st *stubEndpoint) handshakes() int {
	n := 0
	for _, r := range st.seen() {
		if r.method == "initialize" {
			n++
		}
	}
	return n
}

func (st *stubEndpoint) seen() []stubRequest {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]stubRequest, len(st.requests))
	copy(out, st.requests)
	return out
}

// callsMade counts the tools/call requests, all of them or the ones naming
// one command.
func (st *stubEndpoint) callsMade(name string) int {
	n := 0
	for _, r := range st.seen() {
		if r.method == "tools/call" && (name == "" || r.call == name) {
			n++
		}
	}
	return n
}

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("s3cret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func connectStub(t *testing.T, st *stubEndpoint, tweak func(*Config)) *Client {
	t.Helper()
	return connectStubAt(t, st.server().URL, st, tweak)
}

func connectStubAt(t *testing.T, url string, st *stubEndpoint, tweak func(*Config)) *Client {
	t.Helper()
	cfg := Config{BaseURL: url, TokenFile: tokenFile(t), Timeout: 2 * time.Second}
	if st != nil {
		cfg.Warn = func(string, ...any) {}
	}
	if tweak != nil {
		tweak(&cfg)
	}
	c, err := Connect(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return c
}

// The handshake: initialize, the initialized notification, the tool list, and
// nothing else. Connect does not read the projects or the agents of every
// project on the machine to be ready: the agent list is read for the project a
// call names, and project names are orc.ai's to refuse. Every
// request carries the bearer token, and the tool declarations come out
// named and ordered the way the endpoint named them.
func TestConnectHandshakeAndCatalog(t *testing.T) {
	st := newStub(t)
	st.calls["task_list"] = func(string, map[string]any) (any, string) {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "7c4e: fix header row (active)"}}}, ""
	}
	c := connectStub(t, st, nil)

	wantOrder := []string{"agents", "complete", "projects", "task_assign", "task_create", "task_list", "task_remove"}
	var got []string
	for _, tool := range c.Tools() {
		got = append(got, tool.Function.Name)
	}
	if !reflect.DeepEqual(got, wantOrder) {
		t.Errorf("Tools() = %v, want the endpoint's names sorted: %v", got, wantOrder)
	}
	if p := c.Tools()[3].Function.Parameters; p.Type != "object" || p.Properties["project"].Type != "string" {
		t.Errorf("the endpoint's inputSchema did not survive into the declaration: %+v", p)
	}
	if !c.IsTicketTool("complete") || c.IsTicketTool("set_timer") {
		t.Error("IsTicketTool does not follow the endpoint's list")
	}
	reqs := st.seen()
	if len(reqs) == 0 || reqs[0].method != "initialize" {
		t.Fatalf("first request = %+v, want initialize", reqs)
	}
	if len(reqs) < 2 || reqs[1].method != "notifications/initialized" {
		t.Fatalf("second request = %+v, want the initialized notification", reqs)
	}
	wants := []string{"tools/list"}
	var gotSeq []string
	for _, r := range reqs[2:] {
		if r.method == "tools/call" {
			gotSeq = append(gotSeq, "tools/call:"+r.call)
		} else {
			gotSeq = append(gotSeq, r.method)
		}
	}
	if !reflect.DeepEqual(gotSeq, wants) {
		t.Errorf("catalog reads = %v, want %v", gotSeq, wants)
	}
	for _, r := range reqs {
		if r.auth != "Bearer s3cret-token" {
			t.Errorf("request %s carried %q, want the bearer token", r.method, r.auth)
		}
	}
}

// An endpoint with no `agents` command cannot have its agent names checked, which is the one
// guardrail no server-side refusal substitutes for - a ticket sent to an agent nobody runs sits in
// active/ with nothing wrong printed about it. So Connect refuses to drive such an endpoint at all
// rather than offer tools whose arguments it cannot check. It says which command is missing, and
// does not pretend the projects are the problem: they were never this client's list to hold.
func TestConnectRefusesAnEndpointWithNoAgentsCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"%s"}}`, req["id"], protocolVersion)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"tools":[{"name":"task_list"}]}}`, req["id"])
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{}}`, req["id"])
		}
	}))
	defer srv.Close()

	_, err := Connect(context.Background(), Config{BaseURL: srv.URL, TokenFile: tokenFile(t), Warn: func(string, ...any) {}})
	if err == nil || !strings.Contains(err.Error(), "agents") {
		t.Fatalf("Connect error = %v, want a refusal naming the missing agents command", err)
	}
	if strings.Contains(err.Error(), "projects") {
		t.Errorf("Connect complained about projects, which this client does not list: %v", err)
	}

	// An endpoint that offers agents and nothing else is drivable: it answers the
	// handshake, lists one read and one agents command, and gets a client.
	agents := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"%s"}}`, req["id"], protocolVersion)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"tools":[{"name":"agents"},{"name":"status"}]}}`, req["id"])
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{}}`, req["id"])
		}
	}))
	defer agents.Close()
	if _, err := Connect(context.Background(), Config{BaseURL: agents.URL, TokenFile: tokenFile(t), Warn: func(string, ...any) {}}); err != nil {
		t.Errorf("Connect refused an endpoint that offers agents and no project list: %v", err)
	}
}

// The config checks: the address, and the token file's existence, privacy
// and content. An empty base URL passes — that is orc.ai not configured,
// which is not a mistake anybody has to edit.
func TestCheckConfig(t *testing.T) {
	if err := CheckConfig("", ""); err != nil {
		t.Errorf("unset orcai must pass CheckConfig, got %v", err)
	}
	if err := CheckConfig("orc.ai", tokenFile(t)); err == nil || !strings.Contains(err.Error(), "orcai.base_url") {
		t.Errorf("schemeless base_url error = %v, want one naming orcai.base_url", err)
	}
	if err := CheckConfig("https://orc.ai/mcp", ""); err == nil || !strings.Contains(err.Error(), "orcai.token_file") {
		t.Errorf("missing token_file error = %v, want one naming orcai.token_file", err)
	}

	dir := t.TempDir()
	missing := filepath.Join(dir, "gone")
	if err := CheckConfig("https://orc.ai/mcp", missing); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("missing file error = %v, want one naming the file", err)
	}

	loose := filepath.Join(dir, "loose")
	if err := os.WriteFile(loose, []byte("tok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := CheckConfig("https://orc.ai/mcp", loose)
	if err == nil || !strings.Contains(err.Error(), "0600") || !strings.Contains(err.Error(), "0644") {
		t.Errorf("group-readable file error = %v, want one naming mode 0644 and the 0600 it wants", err)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckConfig("https://orc.ai/mcp", empty); err == nil || !strings.Contains(err.Error(), "no token") {
		t.Errorf("empty file error = %v, want one saying it holds no token", err)
	}
}

// Each ticket command, answered through the client against the stub: what
// the model reads is prose, never JSON, and for `complete` the first word is
// the verdict.
func TestCallEveryCommandRendersProse(t *testing.T) {
	st := newStub(t)
	st.calls["task_list"] = func(string, map[string]any) (any, string) {
		return map[string]any{"content": []map[string]any{
			{"type": "text", "text": "7c4eacc0 fix header row (active)"},
			{"type": "text", "text": "91bd0 open: ship the mailbox (backlog)"},
		}}, ""
	}
	st.calls["task_create"] = func(string, map[string]any) (any, string) {
		return map[string]any{
			"structuredContent": map[string]any{
				"id": "a11ce", "title": "water the plants", "project": "orc.man",
				"summary": "Opened", "next": "the runner picks it up when a lane is free",
			},
		}, ""
	}
	st.calls["task_assign"] = func(string, map[string]any) (any, string) {
		return map[string]any{
			"structuredContent": map[string]any{
				"id": "a11ce", "project": "orc.man", "agent": "coder",
				"summary": "Assigned to coder",
			},
		}, ""
	}
	st.calls["complete"] = func(string, map[string]any) (any, string) {
		return map[string]any{
			"structuredContent": map[string]any{
				"id": "7c4eacc0", "title": "fix header row",
				"merged": true, "from": "active", "to": "complete",
				"next": "the runner pushes the branch",
			},
		}, ""
	}
	st.calls["task_remove"] = func(string, map[string]any) (any, string) {
		return map[string]any{
			"structuredContent": map[string]any{"id": "91bd0", "summary": "Removed"},
		}, ""
	}
	c := connectStub(t, st, nil)

	cases := []struct {
		name, args, want string
		start            string // a required first word, when there is one
	}{
		{"task_list", `{"project":"orc.man"}`, "fix header row", ""},
		{"task_create", `{"project":"orc.man","title":"water the plants"}`, "Opened.", "Opened."},
		{"task_assign", `{"id":"a11ce","project":"orc.man","agent":"coder"}`, "Assigned to coder.", "Assigned to coder."},
		{"complete", `{"id":"7c4eacc0"}`, "Merged.", "Merged."},
		{"task_remove", `{"id":"91bd0"}`, "Removed.", "Removed."},
	}
	for _, tc := range cases {
		out := c.Call(context.Background(), tc.name, tc.args)
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s prose %q lacks %q", tc.name, out, tc.want)
		}
		if tc.start != "" && !strings.HasPrefix(out, tc.start) {
			t.Errorf("%s prose = %q, want it to start with %q", tc.name, out, tc.start)
		}
		if strings.Contains(out, "{") || strings.Contains(out, "structuredContent") {
			t.Errorf("%s prose carries JSON: %q", tc.name, out)
		}
	}

	// The merged task's line names what moved and from where to where, and
	// closes with what orc.ai does next.
	out := c.Call(context.Background(), "complete", `{"id":"7c4eacc0"}`)
	for _, want := range []string{"task 7c4eacc0", "moved active → complete", "Next: the runner pushes the branch"} {
		if !strings.Contains(out, want) {
			t.Errorf("complete prose %q lacks %q", out, want)
		}
	}
}

// complete is the one command whose result is a fork, and the prose starts
// at the fork both ways: merged, or stopped by the project's checks with the
// checks' own reason under it.
func TestCompleteLeadsWithTheVerdict(t *testing.T) {
	st := newStub(t)
	st.calls["complete"] = func(string, map[string]any) (any, string) {
		return map[string]any{
			"structuredContent": map[string]any{
				"id": "7c4eacc0", "title": "fix header row",
				"merged": false, "checks": "the build failed: go vet complains about tickets.go",
			},
		}, ""
	}
	c := connectStub(t, st, nil)
	out := c.Call(context.Background(), "complete", `{"id":"7c4eacc0"}`)
	want := "Not merged: the project's checks stopped it — the build failed: go vet complains about tickets.go."
	if !strings.HasPrefix(out, want) {
		t.Errorf("complete prose = %q, want it to start with %q", out, want)
	}
}

// A project nobody operates is orc.ai's to refuse, and this client's job is to hand its answer on
// as it came: the endpoint names the projects that do exist, and the call was made once.
//
// It used to be refused here, from a local copy of the list. That copy is gone: it could agree
// with the server or lag behind it, and lagging meant a project added minutes earlier was refused
// by a stale cache while the process holding the true answer was one request away.
func TestUnknownProjectIsRefusedByOrcAiAndTheRefusalSurvives(t *testing.T) {
	st := newStub(t)
	st.calls["task_remove"] = func(_ string, args map[string]any) (any, string) {
		// The live sentence, copied off fwd1's :8766 rather than invented, so this test drifts
		// when the endpoint's prose drifts instead of agreeing with a guess about it.
		if p, _ := args["project"].(string); p != "orc.man" && p != "other.proj" {
			return nil, `"` + p + `" is not a project this machine serves. server.projects was checked and holds 2:
  orc.man  /srv/orc.man
  other.proj  /srv/other.proj
Name one of those - the name, or the whole path.`
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "gone"}}}, ""
	}
	c := connectStub(t, st, nil)

	out := c.Call(context.Background(), "task_remove", `{"id":"91bd0","project":"someone.elses.repo"}`)
	if !strings.Contains(out, "someone.elses.repo") {
		t.Errorf("refusal %q must name the project that was tried", out)
	}
	if !strings.Contains(out, "is not a project this machine serves") || !strings.Contains(out, "other.proj") {
		t.Errorf("refusal %q must carry orc.ai's own sentence and the list inside it", out)
	}
	if got := st.callsMade("task_remove"); got != 1 {
		t.Errorf("task_remove was sent %d times, want exactly 1: a refusal is an answer, not a reason to resend", got)
	}
}

// The agent guardrail is the one that survives locally, because a wrong agent is not a refusal
// anywhere: `task send` to an agent a project never configured leaves a ticket in active/ with
// nothing wrong printed about it. So the name is checked against that project's own list before
// the write is sent, and the command the person was trying to run never goes out.
//
// The read of `agents` that makes the check possible does go out - it is a read, and it happens
// before the write, so nothing about the no-retry rule is bent by it.
func TestUnknownAgentRefusedLocally(t *testing.T) {
	st := newStub(t)
	c := connectStub(t, st, nil)

	out := c.Call(context.Background(), "task_assign", `{"id":"a11ce","project":"orc.man","agent":"ghost"}`)
	if !strings.Contains(out, `"ghost"`) ||
		!strings.Contains(out, "coder") || !strings.Contains(out, "reviewer") {
		t.Errorf("refusal %q must name the attempted agent and the project's real ones", out)
	}
	if !strings.Contains(out, "orc.man") {
		t.Errorf("refusal %q must name the project the agent list belongs to", out)
	}
	if got := st.callsMade("task_assign"); got != 0 {
		t.Errorf("refused agent still sent task_assign %d times, want it never sent", got)
	}
	if got := st.callsMade(AgentsCommand); got == 0 {
		t.Error("the agent check was made without reading the endpoint's own list, which is a guess")
	}
}

// A tool result marked failed comes back as orc.ai's own reason in prose —
// and the call was made exactly once. Nothing in this client retries, least
// of all a `complete` or a `task_remove` that may have landed anyway.
func TestErrorReplyIsProseAndNeverRetried(t *testing.T) {
	st := newStub(t)
	st.calls["complete"] = func(string, map[string]any) (any, string) {
		return nil, "7c4eacc0 is blocked behind review"
	}
	c := connectStub(t, st, nil)

	out := c.Call(context.Background(), "complete", `{"id":"7c4eacc0"}`)
	if !strings.Contains(out, "blocked behind review") {
		t.Errorf("failed call prose %q must carry orc.ai's reason", out)
	}
	if !strings.Contains(out, "not retried") {
		t.Errorf("failed call prose %q must tell the model not to repeat it", out)
	}
	if got := st.callsMade("complete"); got != 1 {
		t.Errorf("complete was sent %d times, want exactly 1", got)
	}
}

// A JSON-RPC error (not a tool result) is the same: prose, orc.ai's words,
// one attempt.
func TestRPCErrorIsProse(t *testing.T) {
	st := newStub(t)
	c := connectStub(t, st, nil)
	out := c.Call(context.Background(), "task_remove", `{"id":"nope"}`) // no handler: RPC error
	if !strings.Contains(out, "unknown tool") {
		t.Errorf("RPC error prose %q must carry the endpoint's message", out)
	}
	if got := st.callsMade("task_remove"); got != 1 {
		t.Errorf("task_remove was sent %d times, want exactly 1", got)
	}
}

// An endpoint that answers HTTP 500 with a sentence: the sentence arrives,
// once. (The 500 page is flattened rather than pasted.)
func TestHTTPFailureOnceWithReason(t *testing.T) {
	var hits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["id"] == nil { // the initialized notification: accepted, and done
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch req["method"] {
		case "initialize", "tools/list":
			w.Header().Set("Content-Type", "application/json")
			if req["method"] == "initialize" {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"%s"}}`, req["id"], protocolVersion)
			} else {
				b := mustJSON(t, map[string]any{"tools": defaultTools()})
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":%s}`, req["id"], b)
			}
			return
		case "tools/call":
			if n, _ := req["params"].(map[string]any)["name"].(string); n == "projects" || n == "agents" {
				w.Header().Set("Content-Type", "application/json")
				res := `{"projects":["orc.man"]}`
				if n == "agents" {
					res = `{"agents":["coder"]}`
				}
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"structuredContent":%s}}`, req["id"], res)
				return
			}
		}
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "<html><body>   operator down for maintenance   </body></html>")
	}))
	defer srv.Close()

	c := connectStubAt(t, srv.URL, nil, nil)
	out := c.Call(context.Background(), "task_remove", `{"id":"91bd0"}`)
	if !strings.Contains(out, "operator down for maintenance") {
		t.Errorf("failure prose %q must carry the endpoint's own words", out)
	}
	if strings.Contains(out, "<html>") {
		t.Errorf("failure prose %q carries raw markup", out)
	}
	if strings.Contains(out, "{") {
		t.Errorf("failure prose %q carries JSON", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Errorf("the failing call was attempted %d times, want exactly 1", hits)
	}
}

// An endpoint that stops answering is not called again either: the timeout
// is a failure like any other, told once, in prose.
func TestTimeoutIsProseAndNeverRetried(t *testing.T) {
	st := newStub(t)
	st.calls["complete"] = func(string, map[string]any) (any, string) {
		time.Sleep(120 * time.Millisecond)
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "late"}}}, ""
	}
	c := connectStub(t, st, func(cfg *Config) { cfg.Timeout = 40 * time.Millisecond })

	out := c.Call(context.Background(), "complete", `{"id":"7c4eacc0"}`)
	if !strings.Contains(out, "not retried") {
		t.Errorf("timeout prose %q must tell the model not to repeat the call", out)
	}
	if got := st.callsMade("complete"); got != 1 {
		t.Errorf("complete was sent %d times across a timeout, want exactly 1", got)
	}
}

// Connect against an address where nothing listens fails with a sentence a
// startup line can use — and a caller that degrades past it still serves
// chat (the startup tests in package main drive that half).
func TestConnectDown(t *testing.T) {
	dead := httptest.NewServer(nil)
	url := dead.URL
	dead.Close()

	_, err := Connect(context.Background(), Config{BaseURL: url, TokenFile: tokenFile(t),
		Timeout: time.Second, Warn: func(string, ...any) {}})
	if err == nil {
		t.Fatal("Connect to a closed port must fail")
	}
	if strings.Contains(err.Error(), "s3cret-token") {
		t.Errorf("the token leaked into the error: %v", err)
	}
}

// The agent list ages with the tool set: an agent the project gained becomes usable once the
// window has passed, and a refresh that fails keeps the tool set read at the last success
// standing, says so once, and goes on checking agents - rather than refusing real names because
// one round trip was unlucky.
func TestAgentListAgesWithTheToolSet(t *testing.T) {
	st := newStub(t)
	var mu sync.Mutex
	added := false
	st.calls["agents"] = func(_ string, args map[string]any) (any, string) {
		p, _ := args["project"].(string)
		mu.Lock()
		later := added
		mu.Unlock()
		names := "coder"
		if later {
			names = "coder\nmover"
		}
		switch p {
		case "orc.man", "other.proj":
			return map[string]any{"content": []map[string]any{{"type": "text", "text": names + "\n"}}}, ""
		}
		return nil, "unknown project"
	}
	st.calls["task_assign"] = func(string, map[string]any) (any, string) {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "sent to mover"}}}, ""
	}
	// The clock and the warn sink are wired through the Config, so the age the client reads is
	// the test's and a window costs no real minutes.
	var warns []string
	stubClock := &fakeNow{t: time.Now()}
	c := connectStub(t, st, func(cfg *Config) {
		cfg.RefreshAfter = time.Minute
		cfg.Now = stubClock.Now
		cfg.Warn = func(f string, v ...any) { warns = append(warns, fmt.Sprintf(f, v...)) }
	})

	const toMover = `{"id":"x","project":"orc.man","agent":"mover"}`
	if out := c.Call(context.Background(), "task_assign", toMover); !strings.Contains(out, "not one of the agents project") {
		t.Fatalf("mover must be refused while the list says coder only: %q", out)
	}
	readFirst := st.callsMade(AgentsCommand)
	if readFirst != 1 {
		t.Errorf("agents was read %d times for one project in one window, want once: the list is cached", readFirst)
	}
	// A second call in the same window is checked against the cached list, unread again.
	c.Call(context.Background(), "task_assign", toMover)
	if got := st.callsMade(AgentsCommand); got != readFirst {
		t.Errorf("agents was read %d times, want the cached list used inside the window", got)
	}

	mu.Lock()
	added = true
	mu.Unlock()

	stubClock.advance(2 * time.Minute)
	c.RefreshIfStale(context.Background())
	if out := c.Call(context.Background(), "task_assign", toMover); !strings.Contains(out, "sent to mover") {
		t.Errorf("after the window the agent the project gained must be usable, got %q", out)
	}
	if got := st.callsMade(AgentsCommand); got != readFirst+1 {
		t.Errorf("agents was read %d times after a refresh, want the cache aged out and re-read once", got)
	}
	if len(warns) != 0 {
		t.Errorf("a good refresh said: %v", warns)
	}

	// A refresh that fails keeps the tool set standing and is said once. The agent guardrail
	// does not go with it: the check is against the endpoint, which is still answering.
	st.failLists("operator is busy")
	stubClock.advance(2 * time.Minute)
	c.RefreshIfStale(context.Background())
	if len(warns) != 1 || !strings.Contains(warns[0], "the names read at the last success stand") {
		t.Errorf("failed refresh warns = %v, want one line saying the last good read stands", warns)
	}
	if out := c.Call(context.Background(), "task_assign", toMover); strings.Contains(out, "offers no command of that name") {
		t.Errorf("a failed refresh emptied the tool set, which the warning promises it will not: %q", out)
	}
}

type fakeNow struct{ t time.Time }

func (f *fakeNow) Now() time.Time          { return f.t }
func (f *fakeNow) advance(d time.Duration) { f.t = f.t.Add(d) }

// The streamable transport may answer a POST as one event-stream event; the
// client reads that shape too — connect, list and call all through it.
func TestEventStreamResponses(t *testing.T) {
	st := newStub(t)
	st.sse = true
	st.calls["task_create"] = func(string, map[string]any) (any, string) {
		return map[string]any{"structuredContent": map[string]any{"id": "b7", "summary": "Opened"}}, ""
	}
	c := connectStub(t, st, nil)
	if out := c.Call(context.Background(), "task_create", `{"project":"orc.man","title":"x"}`); !strings.Contains(out, "Opened") {
		t.Errorf("event-stream call = %q", out)
	}
}

// A name the endpoint never listed is refused in prose without a request,
// and arguments that are not a JSON object likewise.
func TestUnknownNameAndBadArguments(t *testing.T) {
	st := newStub(t)
	c := connectStub(t, st, nil)
	before := st.callsMade("")

	out := c.Call(context.Background(), "drop_database", `{}`)
	if !strings.Contains(out, "offers no command of that name") || !strings.Contains(out, "drop_database") {
		t.Errorf("unknown name prose = %q", out)
	}
	out = c.Call(context.Background(), "task_remove", `[1,2]`)
	if !strings.Contains(out, "not a JSON object") {
		t.Errorf("bad arguments prose = %q", out)
	}
	if got := st.callsMade(""); got != before {
		t.Errorf("refused name or bad arguments still sent %d requests, want none", got-before)
	}
}

// A result carrying neither facts nor text is said plainly, in prose, and no
// non-text block is passed through as data.
func TestResultsWithNothingToRead(t *testing.T) {
	st := newStub(t)
	st.calls["task_remove"] = func(string, map[string]any) (any, string) {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "   "}}}, ""
	}
	st.calls["task_assign"] = func(string, map[string]any) (any, string) {
		return map[string]any{"content": []map[string]any{{"type": "image", "text": "iVBORw0KGgo="}}}, ""
	}
	c := connectStub(t, st, nil)
	if out := c.Call(context.Background(), "task_remove", `{"id":"91bd0"}`); out != "task_remove: orc.ai accepted the call and returned no result to read." {
		t.Errorf("empty result = %q", out)
	}
	out := c.Call(context.Background(), "task_assign", `{"id":"a11ce"}`)
	if strings.Contains(out, "iVBORw0KGgo") {
		t.Errorf("image bytes leaked into prose: %q", out)
	}
	if !strings.Contains(out, "[image not shown]") {
		t.Errorf("non-text block not named: %q", out)
	}
}
