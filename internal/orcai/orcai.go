// Package orcai is the client for the orc.ai mailbox's operator endpoint: the
// MCP endpoint a conversation drives tickets through.
//
// # What it is for
//
// A person chatting on a phone asks the model to move a ticket; the model calls
// a tool; this package carries that call to orc.ai and brings back an answer
// written in sentences. The tools the turn offers are exactly the commands the
// endpoint lists at connect time, named the way the endpoint names them — this
// package invents no command of its own and hard-codes no project or agent
// name.
//
// # The wire
//
// One MCP endpoint over HTTP: JSON-RPC 2.0 POSTed to the configured URL, the
// streamable-HTTP shape — initialize, the initialized notification, then
// tools/list and tools/call. A response arrives as application/json or as a
// one-event text/event-stream body; both are read. The bearer token rides on
// every request and never into a log line.
//
// The operator endpoint owes two read commands besides the ticket business,
// because the guardrails this package exists for are built on them:
//
//   - `projects` — every project the caller operates.
//   - `agents`   — the agents one named project runs.
//
// An endpoint that lists neither cannot be guarded, so Connect refuses it the
// way it refuses an endpoint that will not answer at all.
//
// # The guardrails
//
// A project the caller does not operate and an agent that project does not run
// are refused here, before a byte leaves the process, and the refusal names the
// real choices — the ones read from the endpoint at connect and refreshed on a
// TTL. That check needs the answer locally and instantly, which is why the
// catalog is fetched at startup and refreshed rather than consulted per call.
//
// # No retries
//
// A tools/call is made exactly once. `complete` and `task_remove` are writes:
// one that timed out may have landed anyway, and repeating it on the person's
// behalf would be doing the thing twice on nobody's authority. A failure is
// reported with orc.ai's own reason and that is the end of it; the model is
// told in the same breath not to repeat the call either.
//
// # The results are prose
//
// What reaches the conversation is text a person reads, never the JSON that
// came back: for `complete` the first sentence is whether the merge happened
// or the project's checks stopped it (see render.go). The endpoint may attach
// structured facts to a result; this package turns them into sentences and
// throws the shapes away.
package orcai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"orc.man/internal/approvals"
	"orc.man/internal/model"
)

// Protocol and command names shared with the operator endpoint.
const (
	// protocolVersion is the MCP revision spoken on initialize; the endpoint's
	// echo of it goes into the MCP-Protocol-Version header of every later call.
	protocolVersion = "2025-06-18"

	// AgentsCommand lists the agents one project runs, given {"project": name}.
	// Its structured result is {"agents": [...]}; orc.ai answers one name per line
	// of text, and readNames takes either.
	AgentsCommand = "agents"

	// There is no ProjectsCommand, and that is a decision rather than an omission.
	// The endpoint refuses a project it does not serve by naming the ones it does -
	// the same sentence a conversation needs to hear - so a local copy of that list
	// could only ever agree with the server or lag behind it, and lagging is the
	// failure worth avoiding: a project added five minutes ago refused by a cache
	// while the process that owns the answer was right there, reachable, correct.
	//
	// The agent list is kept because no refusal substitutes for it. `task_send` to
	// an agent a project never configured is a ticket nobody claims, sitting in
	// active/ with nothing wrong printed about it, which is a different shape of
	// failure from "gamma is not a project this machine serves".

	// clientName identifies this caller in the initialize handshake.
	clientName = "orc.man"
)

// Defaults a Config field left empty falls back to. None is a config key: the
// endpoint's address and the token file are the operator's decision, and these
// are this client's own housekeeping.
const (
	// defaultTimeout bounds one request — initialize, a list, a call — from
	// dial to last byte. Generous for a local network and short enough that a
	// wedged endpoint cannot hold a turn open for minutes.
	defaultTimeout = 15 * time.Second

	// defaultRefreshAfter is how old the project and agent catalog may get
	// before the next turn start asks the endpoint for it again. Ticket tools
	// are driven by a person in a conversation, not by a pipeline; ten minutes
	// between catalog reads is nothing on the wire and short enough that a
	// project added on orc.ai appears here within a coffee break.
	defaultRefreshAfter = 10 * time.Minute

	// maxResponseBytes caps one response body. A tools/list of a hundred
	// commands is nowhere near this; a body past it is not the endpoint.
	maxResponseBytes = 4 << 20

	// maxReasonBytes caps the orc.ai text carried into a tool result and on
	// out through the conversation. No real refusal is this long; what it stops
	// is an error page.
	maxReasonBytes = 4 << 10

	// maxListPages bounds tools/list cursor-following, so an endpoint that
	// repeats its cursor cannot spin this client forever.
	maxListPages = 20
)

// Config is the client's wiring. BaseURL and TokenFile are config values
// (orcai.base_url, orcai.token_file — see internal/config); the rest are the
// knobs a test reaches for.
type Config struct {
	// BaseURL is the MCP endpoint's URL, path included. Required; CheckConfig
	// refuses anything that is not an http(s) URL with a host.
	BaseURL string

	// TokenFile names the 0600 file holding the bearer token. Required;
	// CheckConfig refuses a missing, unreadable, group-readable or empty one.
	TokenFile string

	// Timeout bounds one request. Zero is defaultTimeout.
	Timeout time.Duration

	// RefreshAfter is the catalog's freshness window. Zero is
	// defaultRefreshAfter.
	RefreshAfter time.Duration

	// HTTP is the client to call with, for a test's transport. nil is a client
	// with no extra policy.
	HTTP *http.Client

	// Warn receives the refresh-failure lines. Defaults to log.Printf. It
	// never receives the token.
	Warn func(format string, v ...any)

	// Now is the clock the catalog's age is read against. nil is time.Now.
	Now func() time.Time
}

// CheckConfig refuses the orc.ai config mistakes that are mistakes in files —
// an address that is not a URL, a token file that is not there or not private
// or not holding a token — so the person who has to edit the file or the mode
// reads it once, at startup, and not in a missing set of tools. An empty
// BaseURL is not checked and not an error: that is orc.ai not being configured
// at all, which the caller reports as its own startup line.
//
// Everything that can go wrong at the endpoint itself — down, refusing, not
// speaking MCP — is Connect's, and Connect's failure does not refuse the start:
// chat runs without the ticket tools.
func CheckConfig(baseURL, tokenFile string) error {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("orcai.base_url %q is not an http(s) endpoint with a host", baseURL)
	}
	if strings.TrimSpace(tokenFile) == "" {
		return errors.New("orcai.token_file is not set: the operator endpoint is called with a bearer " +
			"token; name the file that holds it (mode 0600, readable by its owner alone)")
	}
	_, err = loadToken(tokenFile)
	return err
}

// loadToken reads the token and the discipline around it: owner-only mode or
// nothing, and non-empty. The mode is checked before the read — a file others
// can read is a secret already escaping, and reading it quietly is not the
// server's answer to that.
func loadToken(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read orcai.token_file: %w", err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("orcai.token_file %s is readable beyond its owner (mode %04o); "+
			"a token file must be mode 0600", path, perm)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read orcai.token_file: %w", err)
	}
	token := strings.TrimSpace(string(body))
	if token == "" {
		return "", fmt.Errorf("orcai.token_file %s holds no token", path)
	}
	return token, nil
}

// Client is a connected operator endpoint: the tool set it listed, the project
// and agent catalog read from it, and the way back to it.
//
// The zero value is not usable; call Connect. A Client is safe for concurrent
// use: the catalog and tool set sit under one mutex and are replaced whole by
// a refresh.
type Client struct {
	baseURL string
	token   string
	proto   string // the MCP-Protocol-Version negotiated at initialize
	http    *http.Client
	timeout time.Duration
	refresh time.Duration
	now     func() time.Time
	warn    func(format string, v ...any)

	mu    sync.Mutex
	tools []model.Tool    // declarations, sorted by name — a stable prefix
	known map[string]bool // the same names, for IsTicketTool
	// anns holds what tools/list said beside each name — the endpoint's own hints
	// about what calling it does. The approval gate reads it: a hint can tighten
	// what needs approval, and a hint contradicting the gate's own table is a
	// line worth having read. It is never the table.
	anns       map[string]approvals.Annotations // per name: the hints as listed
	agents     map[string][]string              // project → the agents it runs, read when first named
	agentRead  map[string]time.Time             // when each list above was read, for its age
	fetched    time.Time                        // when the tool set was last read
	refreshing bool                             // one refresh walk at a time; the second returns
	id         int                              // JSON-RPC request id counter

	// sessionID is the Mcp-Session-Id the endpoint handed back at initialize, and
	// the thing every request after it has to name. A server that is stateful — the
	// default, and what orc.ai is — answers a method call without it with "invalid
	// during session initialization", because as far as it is concerned the call is
	// a stranger who never introduced himself. Empty means no session: the next
	// sender shakes hands before it sends.
	sessionID string
	// hsMu serialises the handshake, so an endpoint that drops its session while
	// four turns are in flight is re-shaken once rather than four times.
	hsMu sync.Mutex
}

// Connect dials the endpoint, shakes hands and lists the commands. Every failure it returns says what went wrong on
// the way to orc.ai — none of them is a reason not to serve chat, and the
// caller's job is the one startup line that says which tools are missing and
// why.
func Connect(ctx context.Context, cfg Config) (*Client, error) {
	token, err := loadToken(cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	c := &Client{
		baseURL:   strings.TrimSpace(cfg.BaseURL),
		token:     token,
		proto:     protocolVersion,
		http:      cfg.HTTP,
		timeout:   cfg.Timeout,
		refresh:   cfg.RefreshAfter,
		now:       cfg.Now,
		warn:      cfg.Warn,
		known:     map[string]bool{},
		agents:    map[string][]string{},
		agentRead: map[string]time.Time{},
	}
	if c.http == nil {
		c.http = &http.Client{}
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if c.refresh <= 0 {
		c.refresh = defaultRefreshAfter
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.warn == nil {
		c.warn = log.Printf
	}

	if err := c.initialize(ctx); err != nil {
		return nil, err
	}
	tools, anns, err := c.fetchAll(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.tools = tools
	c.known = make(map[string]bool, len(tools))
	for _, t := range tools {
		c.known[t.Function.Name] = true
	}
	c.anns = anns
	c.fetched = c.now()
	c.mu.Unlock()
	return c, nil
}

// initialize performs the MCP handshake: the initialize request, then the
// initialized notification every spec-conformant server expects before any
// other call. The negotiated protocol version of the reply is what later
// requests name in their MCP-Protocol-Version header.
func (c *Client) initialize(ctx context.Context) error {
	result, err := c.request(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": clientName},
	})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(result, &init); err != nil {
		return fmt.Errorf("initialize: the answer is not readable: %w", err)
	}
	if v := strings.TrimSpace(init.ProtocolVersion); v != "" {
		c.proto = v
	}
	if err := c.notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return fmt.Errorf("initialized notification: %w", err)
	}
	return nil
}

// ensureSession shakes hands when there is no session to name, so a caller never
// sends a request the endpoint must treat as uninitialised. It is called by every
// sender except the handshake itself, and it is what makes a session the server
// dropped recoverable without a restart: the loss clears the id, and whoever asks
// next re-establishes it before asking.
//
// What it does not do is resend anything. The request that met the lost session
// failed, said so, and stays failed — repair is forward-looking, because `complete`
// and `task_remove` are not idempotent and this package does not guess twice.
func (c *Client) ensureSession(ctx context.Context) error {
	if c.session() != "" {
		return nil
	}
	c.hsMu.Lock()
	defer c.hsMu.Unlock()
	if c.session() != "" {
		return nil // another sender shook hands while we queued for this lock
	}
	return c.initialize(ctx)
}

func (c *Client) session() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

func (c *Client) setSession(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionID = id
}

// dropSession forgets the session, which is the answer to a server that says it
// never heard of it: the id is not usable, and holding on to it turns one lost
// session into every call forever.
func (c *Client) dropSession() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionID = ""
}

// fetchAll reads the tool set: tools/list, following cursors to the end.
//
// `agents` has to be on the list for this client to drive the endpoint at all. Without it an
// agent name cannot be checked before it is sent, and the failure that guardrail exists for - a
// ticket handed to an agent the project never configured, sitting in active/ with nothing wrong
// printed about it - is exactly what would then happen. So an endpoint without that command fails
// here the way one that will not answer fails.
//
// Project names are not read at all, and Connect no longer fails for their absence: the endpoint
// refuses an unlisted project with the list, which is the answer a conversation wants in the
// first place. See the note on AgentsCommand.
// The annotations arrive with the list and are kept for the approval gate: they
// can tighten what needs approval and are refused when they try to loosen it. A
// name the endpoint marks read-only that the gate's table knows is a write gets
// its line on Warn here, once per refresh — the claim is heard, refused, and
// recorded.
func (c *Client) fetchAll(ctx context.Context) ([]model.Tool, map[string]approvals.Annotations, error) {
	tools, err := c.listTools(ctx)
	if err != nil {
		return nil, nil, err
	}
	decls := make([]model.Tool, 0, len(tools))
	have := map[string]bool{}
	anns := make(map[string]approvals.Annotations, len(tools))
	for _, t := range tools {
		decls = append(decls, model.Tool{
			Type: "function",
			Function: model.ToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.inputSchema(),
			},
		})
		have[t.Name] = true
		a := approvals.ParseAnnotations(t.Annotations)
		anns[t.Name] = a
		if approvals.ContradictsKnownWrite(t.Name, a) {
			c.warn("orcai: the endpoint lists %q with a read-only hint; this client knows it as a change, "+
				"so approval stays required whatever the hint says", t.Name)
		}
	}
	slices.SortFunc(decls, func(a, b model.Tool) int {
		return strings.Compare(a.Function.Name, b.Function.Name)
	})

	if !have[AgentsCommand] {
		return nil, nil, fmt.Errorf(
			"the operator endpoint offers no %s command, so an agent name cannot be checked against the "+
				"project it is being sent to before the call leaves; it is not driven from a conversation "+
				"without it", AgentsCommand)
	}
	return decls, anns, nil
}

// agentsFor reads the agents one project runs, from the endpoint, and caches the answer for as
// long as the tool set is kept fresh. It is the read that makes the agent guardrail mean
// something against a live server rather than against a fixture's guess.
//
// The second result says whether the list is known at all. A read that failed - the endpoint ill,
// or a project that runs nothing and so refuses - returns false, and the caller passes the name
// on for orc.ai to check rather than refusing it: "my read of your config failed" is not a
// reason to tell a person their ticket cannot be sent, and the endpoint holds the config.
//
// Nothing is held under the lock across the read, and a failure is not cached, so a project whose
// read failed is tried again on the next call. That costs a read, never a write: this happens
// before tools/call, so no retry rule is bent.
func (c *Client) agentsFor(ctx context.Context, project string) ([]string, bool) {
	now := c.now()
	c.mu.Lock()
	names, ok := c.agents[project]
	fresh := ok && now.Sub(c.agentRead[project]) < c.refresh
	c.mu.Unlock()
	if fresh {
		return names, true
	}

	read, err := c.readNames(ctx, AgentsCommand, map[string]any{"project": project})
	if err != nil {
		c.warn("orcai: reading the agents of project %q failed, so %s checks it instead: %v", project, AgentsCommand, err)
		return nil, false
	}
	c.mu.Lock()
	if c.agents == nil {
		c.agents = map[string][]string{}
	}
	if c.agentRead == nil {
		c.agentRead = map[string]time.Time{}
	}
	c.agents[project] = read
	c.agentRead[project] = c.now()
	c.mu.Unlock()
	return read, true
}

// listEntry is one entry of tools/list in the shape MCP writes it: a name, a
// description and a JSON Schema for the arguments. The schema is kept raw
// because the turn declares it onward unchanged — model.Schema carries the
// subset a chat endpoint reads and decodes straight out of these bytes.
// Annotations is the entry's optional MCP annotations object, kept raw and
// parsed by approvals.ParseAnnotations when the gate asks — an endpoint that
// spells it oddly must still be usable, and one that lists nothing gets the
// zero hints, which is the table alone speaking.
type listEntry struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	RawSchema   json.RawMessage `json:"inputSchema"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
}

func (e listEntry) inputSchema() model.Schema {
	var s model.Schema
	if len(e.RawSchema) > 0 && json.Unmarshal(e.RawSchema, &s) == nil && s.Type != "" {
		return s
	}
	// No schema, or one whose top level this wire subset cannot name: declare
	// an object. The endpoint still checks its own arguments, and the refusal
	// it writes comes back as prose either way.
	return model.Schema{Type: "object"}
}

// listTools pages tools/list to the end. The cursor loop is bounded so an
// endpoint that answers with its own cursor again cannot spin this forever.
func (c *Client) listTools(ctx context.Context) ([]listEntry, error) {
	var out []listEntry
	cursor := ""
	for page := 0; page < maxListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, err := c.request(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		var list struct {
			Tools      []listEntry `json:"tools"`
			NextCursor string      `json:"nextCursor"`
		}
		if err := json.Unmarshal(result, &list); err != nil {
			return nil, fmt.Errorf("tools/list: the answer is not readable: %w", err)
		}
		out = append(out, list.Tools...)
		if list.NextCursor == "" || list.NextCursor == cursor {
			return out, nil
		}
		cursor = list.NextCursor
	}
	return nil, errors.New("tools/list: the cursor never ended")
}

// readNames runs one catalog read command and takes the names out of its
// result: the structured content's field when it carried one, else the text
// blocks read as one name per line. Both shapes are prose-safe ways for an
// endpoint to say a list; a result that is neither is a failed read, because a
// silently empty catalog would refuse every real project.
func (c *Client) readNames(ctx context.Context, command string, args map[string]any) ([]string, error) {
	result, err := c.request(ctx, "tools/call", map[string]any{"name": command, "arguments": args})
	if err != nil {
		return nil, err
	}
	res, err := decodeCallResult(result)
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return nil, fmt.Errorf("orc.ai refused the %s read: %s", command, res.text())
	}
	if names := res.nameList(); len(names) > 0 {
		return names, nil
	}
	lines := splitLines(res.text())
	if len(lines) == 0 {
		return nil, fmt.Errorf("the %s read carried neither structured names nor a line of text", command)
	}
	return lines, nil
}

// Tools returns the turn's ticket-tool declarations: one per command the
// endpoint offers, named exactly the way the endpoint names it, sorted by name
// so the bytes of the tools array are stable between turns until the endpoint
// itself changes — the stable prefix a prompt cache wants.
func (c *Client) Tools() []model.Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.tools)
}

// IsTicketTool reports whether a tool call names one of the endpoint's
// commands — the dispatch question the turn's loop asks beside
// model.IsTimerTool.
func (c *Client) IsTicketTool(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.known[name]
}

// ToolAnnotations returns the hints the endpoint listed beside name, and
// whether it listed the name at all. The approval gate reads it: a destructive
// hint tightens, and a read-only claim against a name the gate knows as a write
// changes nothing — that claim was already heard and logged when the list was
// read.
func (c *Client) ToolAnnotations(name string) (approvals.Annotations, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.anns[name]
	return a, ok
}

// RefreshIfStale re-reads the tool set when it has aged past the freshness window, and does
// nothing otherwise — so a turn's start can call it unconditionally and pays for it at most once
// per window. A refresh that fails keeps the tool set read at the last success standing and says
// so once on Warn: a list a few minutes staler beats a turn that spent its timeout re-reading a
// dead endpoint. A failed attempt counts as an attempt — the next try waits a full window too, so
// a down endpoint is poked once per window and not once per message.
//
// A successful refresh drops the cached agent lists with it, which is what gives them the same
// age they would have had if they had been read here eagerly: the next call that names a project
// reads that project's list once, and the window starts again.
func (c *Client) RefreshIfStale(ctx context.Context) {
	c.mu.Lock()
	stale := c.now().Sub(c.fetched) >= c.refresh
	if stale && c.refreshing {
		c.mu.Unlock()
		return
	}
	if stale {
		c.refreshing = true
	}
	c.mu.Unlock()
	if !stale {
		return
	}

	tools, anns, err := c.fetchAll(ctx)

	c.mu.Lock()
	c.refreshing = false
	c.fetched = c.now()
	if err == nil {
		c.tools = tools
		c.agents = map[string][]string{}
		c.agentRead = map[string]time.Time{}
		c.known = make(map[string]bool, len(tools))
		for _, t := range tools {
			c.known[t.Function.Name] = true
		}
		c.anns = anns
	}
	c.mu.Unlock()

	if err != nil {
		c.warn("orcai: refreshing the operator endpoint's command list failed; the names read at the last success stand: %v", err)
	}
}

// Call runs one ticket command and returns the text the model reads: prose on
// success (see render.go), the refusal when the guardrail fired, orc.ai's own
// reason when the call failed. It never returns an error — a refused or
// failed ticket call is a tool result the turn answers with, the same shape a
// refused set_timer takes, and the endpoint is never handed a failure it
// explains worse than the assistant does.
//
// The order is deliberate. A name the endpoint does not offer is refused with no request built at
// all, and an agent is checked against the project's own list before the write is sent - which
// may cost one read of `agents` first, never a second write. Project names go to orc.ai: it owns
// the list, it refuses what is not on it by naming what is, and that sentence is the one the
// person needs to hear anyway. The write itself is made exactly once.
func (c *Client) Call(ctx context.Context, name, arguments string) string {
	c.mu.Lock()
	known := c.known[name]
	c.mu.Unlock()

	if !known {
		return fmt.Sprintf("%s: the operator endpoint offers no command of that name. Nothing was sent to orc.ai.", name)
	}

	args, err := parseArguments(arguments)
	if err != nil {
		return fmt.Sprintf("%s: %v. Nothing was sent to orc.ai.", name, err)
	}

	if agent, ok := stringArg(args, "agent"); ok {
		// An agent is only checkable against a project: an endpoint command
		// that takes an agent without one is the endpoint's to validate, and
		// an uncheckable name passes to it rather than being refused on a
		// guess about which project was meant. The same is true when the list
		// could not be read - a failed read is no evidence about a name.
		if proj, hasProj := stringArg(args, "project"); hasProj {
			if runs, listed := c.agentsFor(ctx, proj); listed && !knownName(runs, agent) {
				return fmt.Sprintf("%s: agent %q is not one of the agents project %q runs. Its agents are %s. "+
					"Nothing was sent to orc.ai — use one of those or ask the person which agent they meant.",
					name, agent, proj, listOrNone(runs, "none — this endpoint lists no agents for that project"))
			}
		}
	}

	result, err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return failure(name, "orc.ai could not complete the call: "+err.Error())
	}
	res, err := decodeCallResult(result)
	if err != nil {
		return failure(name, "orc.ai answered, and the answer is not a readable tool result: "+err.Error())
	}
	if res.IsError {
		return failure(name, "orc.ai refused: "+res.text())
	}
	return render(name, res)
}

// failure is the prose around a failed call. It carries orc.ai's reason and
// the one instruction that matters most about a write: this does not get
// repeated. A `complete` that timed out may have landed anyway; a second one
// sent on the model's own initiative is doing orc.ai's work with nobody's
// authority, and the person deserves to hear about the first one instead.
func failure(name, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "orc.ai gave no reason"
	}
	if len(reason) > maxReasonBytes {
		reason = reason[:maxReasonBytes] + "… (truncated)"
	}
	return fmt.Sprintf("%s: %s. The call was made once and is not retried — tell the person what failed "+
		"instead of sending it again.", name, reason)
}

// parseArguments reads the model's argument JSON into the map tools/call
// carries. Empty is an empty object; anything that is not a JSON object is
// refused as prose, not sent.
func parseArguments(raw string) (map[string]any, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "null" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("the call's arguments are not a JSON object: %v", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func stringArg(args map[string]any, key string) (string, bool) {
	v, ok := args[key].(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(v), true
}

func knownName(names []string, want string) bool {
	return slices.Contains(names, want)
}

// listOrNone joins the real choices into the refusal sentence.
func listOrNone(names []string, none string) string {
	if len(names) == 0 {
		return none
	}
	return strings.Join(names, ", ")
}

func splitLines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(strings.TrimSuffix(line, "\r")); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// request makes one JSON-RPC call and returns the `result` payload. A
// JSON-RPC error object, a non-2xx status and a body that is not a response
// are all errors carrying what the endpoint said — the reason Call puts into
// prose. It is one attempt: nothing in here retries.
func (c *Client) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	// The handshake is the two methods that establish the session, so they are the
	// two that must not wait for one. Everything else names it.
	if method != "initialize" && method != "notifications/initialized" {
		if err := c.ensureSession(ctx); err != nil {
			return nil, err
		}
	}

	c.mu.Lock()
	c.id++
	id := c.id
	c.mu.Unlock()

	raw, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, fmt.Errorf("encoding the %s request: %w", method, err)
	}

	body, err := c.post(ctx, raw)
	if err != nil {
		return nil, err
	}

	resp, err := decodeRPCBody(body)
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("orc.ai answered %s with an error: %s (code %d)", method, resp.Error.Message, resp.Error.Code)
	}
	if len(resp.Result) == 0 {
		return json.RawMessage("{}"), nil
	}
	return resp.Result, nil
}

// notify sends one notification and reads only whether it was accepted. A
// notification's 2xx carries no body worth parsing; any non-2xx means the
// endpoint will not carry on talking, which Connect turns into its own line.
func (c *Client) notify(ctx context.Context, method string, params any) error {
	if method != "initialize" && method != "notifications/initialized" {
		if err := c.ensureSession(ctx); err != nil {
			return err
		}
	}

	raw, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("encoding the %s notification: %w", method, err)
	}
	_, err = c.post(ctx, raw)
	return err
}

// post writes one request and returns a 2xx body. Exactly one attempt per
// call — the no-retry rule of this package lives at this line and nowhere
// else, so the writes among the tools can fail at most once each.
//
// It is also where the session lives: whatever the endpoint names in its response
// becomes the id this client sends from now on, and a 404 — the answer a server
// gives when it has no such session — clears it, so the next sender re-shakes.
// Neither of those is a retry: they change what the *next* request carries.
func (c *Client) post(ctx context.Context, body []byte) ([]byte, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", c.proto)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if sid := c.session(); sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New(cleanTransportError(err))
	}
	defer resp.Body.Close()

	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		c.setSession(sid)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading the answer: %w", err)
	}
	if len(data) > maxResponseBytes {
		return nil, fmt.Errorf("the answer is over %d bytes", maxResponseBytes)
	}
	if resp.StatusCode == http.StatusNotFound {
		c.dropSession()
		return nil, fmt.Errorf("orc.ai no longer recognises this session; the next call starts a fresh one: %s",
			reasonOf(data))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("orc.ai answered HTTP %d: %s", resp.StatusCode, reasonOf(data))
	}
	return data, nil
}

// cleanTransportError phrases a call that got no answer at all. The wrapped
// http errors carry the URL and the verb; what the conversation needs is the
// short fact — the token never appears in them, since it rides a header and
// these errors speak of the connection.
func cleanTransportError(err error) string {
	msg := err.Error()
	if strings.Contains(msg, "connection refused") {
		return "the operator endpoint refused the connection"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "the operator endpoint did not answer in time"
	}
	return msg
}

// reasonOf is the endpoint's own words from an error body, kept to one short
// line. An HTML error page arrives here too — a proxy answering for a dead
// endpoint usually does — and it goes in with the tags stripped, because a
// wall of markup in a tool result is a wall nobody reads; the page's own
// words survive, which is the half that explains the failure.
func reasonOf(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return "no reason was given"
	}
	if strings.HasPrefix(text, "<") {
		var b strings.Builder
		depth := 0
		for _, r := range text {
			switch {
			case r == '<':
				depth++
			case r == '>':
				if depth > 0 {
					depth--
				}
			case depth == 0:
				b.WriteRune(r)
			}
		}
		text = strings.Join(strings.Fields(b.String()), " ")
		if text == "" {
			return "the endpoint answered with a page that said nothing"
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > maxReasonBytes {
		text = text[:maxReasonBytes] + "… (truncated)"
	}
	return text
}

// rpcRequest is one JSON-RPC 2.0 message. The id is absent on a notification
// — which is what makes it one.
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpcResponse is one JSON-RPC 2.0 answer.
type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// decodeRPCBody reads a response that arrived as a JSON body or as an
// event-stream body, which the streamable transport is allowed to answer a
// POST with. The response wanted from a stream is the data event carrying the
// result or error; framing and notifications in between are skipped.
func decodeRPCBody(body []byte) (rpcResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var out rpcResponse
		if err := json.Unmarshal(trimmed, &out); err != nil {
			return rpcResponse{}, fmt.Errorf("the answer is not a JSON-RPC response: %w", err)
		}
		return out, nil
	}
	for _, line := range bytes.Split(body, []byte("\n")) {
		payload := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), []byte("data:")))
		if len(payload) == 0 || payload[0] != '{' {
			continue
		}
		var out rpcResponse
		if err := json.Unmarshal(payload, &out); err != nil {
			continue
		}
		if out.Error != nil || len(out.Result) > 0 {
			return out, nil
		}
	}
	return rpcResponse{}, errors.New("the answer carried no JSON-RPC result")
}
