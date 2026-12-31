// The localhost subscription smoke, as close to a browser as a container
// without one gets.
//
// What runs for real: the mux serve itself builds, over a real localhost
// HTTP server, driven by the page's own subscription code — api,
// urlBase64ToUint8Array and subscribeToPush are extracted verbatim from the
// embedded web/app.js and executed by Node, not re-typed here. What stands
// in for the browser is the push service and the PushManager: the mock
// generates its subscription keys with Node's WebCrypto — the same P-256
// primitive Chromium's PushManager sits on — and hands back an endpoint of
// the shape a push service hands out. So the run covers everything from the
// page calling subscribe (and decoding the server's VAPID key on the way in)
// to the row landing in push_subscriptions.json — and stands in only for
// the part no container can carry: a real browser's registration with a
// real push service. The README says exactly that, and the manual
// Chromium/Android pass it replaces.
//
// The state-changing write arrives through the extracted api(), which is the
// page's own fetch helper — so the CSRF header the subscribe carries is the
// header the page actually sends, not one this test adds.

package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"orc.man/internal/authz"
	"orc.man/internal/compact"
	"orc.man/internal/config"
	"orc.man/internal/push"
)

// TestReadmeRecordsTheHandPass holds the README to the promise the tests here
// cannot keep: that the browser half gets run by hand, and that whoever runs
// it is told everything they need in one place. The container this suite runs
// in has no browser and no way to install one, so the pass is an operator's
// job — and the thing that makes it runnable is a document that names the
// origin, the permission states, the two config keys, and the files to look
// at. Each of those has a way to be quietly lost: the permission state is the
// one that makes a re-run do nothing at all, and the config keys are the ones
// a deployment has to set before a browser can subscribe.
func TestReadmeRecordsTheHandPass(t *testing.T) {
	body, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	const head = "## Receiving notifications (Web Push)"
	at := strings.Index(string(body), head)
	if at < 0 {
		t.Fatalf("README.md has no %q section", head)
	}
	section := string(body)[at:]
	if next := strings.Index(section[len(head):], "\n## "); next >= 0 {
		section = section[:len(head)+next]
	}
	// README is written at 100 columns, so a phrase the test is looking for
	// may sit across a line break. Whitespace is what it is: flatten it and
	// search for what the document says rather than for how it wrapped.
	section = strings.Join(strings.Fields(section), " ")

	for _, want := range []string{
		"push.vapid_key_file",   // where the pair lives, and the override
		"push.subject",          // the contact a push service can reach
		"http://localhost:8090", // the secure context that needs no certificate
		"default",               // the three permission states, named…
		"granted",
		"denied",
		"Turn on notifications for new offers", // …and what the page shows in each
		"push_subscriptions.json",              // the row to look for
		"0600",                                 // the mode it must be in
		"Apple shows nothing",                  // the platform that will not work
		"no browser",                           // and the honest note that none ran here
	} {
		if !strings.Contains(section, want) {
			t.Errorf("the push section of README.md does not say %q", want)
		}
	}
}

// nodeHarness is the browser stand-in. It extracts the three named functions
// from the app.js source, builds a mock PushManager on WebCrypto P-256 keys,
// runs the page's subscribeToPush against serverURL, and prints what landed.
const nodeHarness = `
const fs = require("node:fs");
const [serverURL, appPath] = process.argv.slice(2);

// extract is the shipped function's text, brace scan and all: the harness
// runs the page's code, not a paraphrase of it.
function extract(name) {
  let at = app.indexOf("function " + name + "(");
  if (at < 0) throw new Error("app.js has no function " + name);
  // The async keyword rides ahead of the name; dropping it would turn an
  // async function's body into top-level await.
  if (app.slice(Math.max(0, at - 6), at) === "async ") at -= 6;
  let depth = 0, quote = null;
  for (let i = app.indexOf("{", at); i < app.length; i++) {
    const c = app[i];
    if (quote) { if (c === "\\") i++; else if (c === quote) quote = null; continue; }
    if (c === '"' || c === "'" || c === String.fromCharCode(96)) { quote = c; continue; }
    if (c === "/" && app[i + 1] === "/") { while (i < app.length && app[i] !== "\n") i++; continue; }
    if (c === "/" && app[i + 1] === "*") { i = app.indexOf("*/", i) + 1; continue; }
    if (c === "{") depth++;
    else if (c === "}" && --depth === 0) return app.slice(at, i + 1);
  }
  throw new Error("unbalanced function " + name);
}
const app = fs.readFileSync(appPath, "utf8");
const code = ["api", "urlBase64ToUint8Array", "subscribeToPush"].map(extract).join("\n");

const b64url = (bytes) =>
  Buffer.from(bytes).toString("base64").replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");

// The stand-in browser: a worker registration whose PushManager mints real
// P-256 subscription keys, and a fetch that resolves the page's root-relative
// paths against the localhost server under test.
(async () => {
  const pair = await crypto.subtle.generateKey({name: "ECDH", namedCurve: "P-256"}, true, ["deriveBits"]);
  const rawPub = new Uint8Array(await crypto.subtle.exportKey("raw", pair.publicKey));
  const auth = crypto.getRandomValues(new Uint8Array(16));
  const endpoint = "https://push.example/fm/localhost-smoke";

  let keyBytes = 0, keyFirst = -1;
  const navigator = {
    serviceWorker: {
      ready: Promise.resolve({
        pushManager: {
          getSubscription: async () => null,
          subscribe: async (opts) => {
            const seen = new Uint8Array(opts.applicationServerKey);
            keyBytes = seen.byteLength;
            keyFirst = seen[0];
            return {endpoint, toJSON: async () => ({
              endpoint,
              expirationTime: null,
              keys: {p256dh: b64url(rawPub), auth: b64url(auth)},
            })};
          },
        },
      }),
    },
  };

  const fetch_ = (path, init) => globalThis.fetch(serverURL + path, init);
  const run = new Function("navigator", "fetch",
    code + "\nreturn subscribeToPush();");
  const subscription = await run(navigator, fetch_);

  if (keyBytes !== 65 || keyFirst !== 4) {
    throw new Error("applicationServerKey reached PushManager as " + keyBytes +
      " bytes starting " + keyFirst + ", want an uncompressed P-256 point");
  }
  if (subscription.endpoint !== endpoint) {
    throw new Error("subscribeToPush returned endpoint " + subscription.endpoint);
  }
  process.stdout.write(JSON.stringify({endpoint, p256dh: b64url(rawPub)}));
})().catch((err) => {
  process.stderr.write(String(err && err.stack || err) + "\n");
  process.exit(1);
});
`

// TestSubscriptionSmokeThroughThePageScript runs that harness against the
// real mux and holds the result to what the browser path promises: the VAPID
// key left the server as a P-256 point, the subscription's JSON reached
// /v1/push/subscribe with the page's headers, and the registry persisted
// exactly that endpoint and key.
func TestSubscriptionSmokeThroughThePageScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the browser stand-in for this smoke is Node's WebCrypto")
	}

	dataDir := t.TempDir()
	cfg := config.Default()
	cfg.Server.DataDir = dataDir
	pushKeys, err := push.LoadOrCreateKeys(cfg.Push.VapidKeyFile, dataDir)
	if err != nil {
		t.Fatalf("LoadOrCreateKeys: %v", err)
	}
	mc, err := modelClient(cfg)
	if err != nil {
		t.Fatalf("modelClient: %v", err)
	}
	strategy, err := compact.NewStrategy(cfg.Compaction.Method, mc)
	if err != nil {
		t.Fatalf("compaction strategy: %v", err)
	}
	h, _, _, _, _ := newMux(cfg, dataDir, mc, authz.NewTokens(dataDir), strategy, "", pushKeys, nil)
	srv := httptest.NewServer(h)
	defer srv.Close()

	app, err := fs.ReadFile(webFS, "web/app.js")
	if err != nil {
		t.Fatalf("read the embedded app.js: %v", err)
	}
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.js")
	harnessPath := filepath.Join(dir, "harness.cjs")
	if err := os.WriteFile(appPath, app, 0o600); err != nil {
		t.Fatalf("stage app.js: %v", err)
	}
	if err := os.WriteFile(harnessPath, []byte(nodeHarness), 0o600); err != nil {
		t.Fatalf("stage the harness: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, harnessPath, srv.URL, appPath).CombinedOutput()
	if err != nil {
		t.Fatalf("the page's subscription code failed against the live mux: %v\n%s", err, out)
	}

	var got struct {
		Endpoint string `json:"endpoint"`
		P256dh   string `json:"p256dh"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("harness output is not the JSON it promises: %v\n%s", err, out)
	}

	stored, err := os.ReadFile(filepath.Join(dataDir, "push_subscriptions.json"))
	if err != nil {
		t.Fatalf("the smoke subscription never reached the data dir: %v", err)
	}
	if !strings.Contains(string(stored), got.Endpoint) || !strings.Contains(string(stored), got.P256dh) {
		t.Errorf("push_subscriptions.json does not hold the endpoint and p256dh the page sent:\n%s", stored)
	}
}

// clearBellHarness runs the shipped clearQuestionBell — extracted from
// web/app.js, not retyped — against four browsers, and reports what each one
// saw. The browser stands in for one thing only: a service-worker registration
// with an active worker whose postMessage a test can read.
//
// There is deliberately no fetch in this sandbox. Opening a conversation clears
// the row in the browser that is showing it, and a function that reached the
// network to do it would raise a ReferenceError here rather than pass quietly —
// which is the difference between "the phone stops saying 1 waiting" happening
// now and happening after a round trip that may not be on the way.
const clearBellHarness = `
const fs = require("node:fs");
const app = fs.readFileSync(process.argv[2], "utf8");

function extract(name) {
  let at = app.indexOf("function " + name + "(");
  if (at < 0) throw new Error("app.js has no function " + name);
  if (app.slice(Math.max(0, at - 6), at) === "async ") at -= 6;
  let depth = 0, quote = null;
  for (let i = app.indexOf("{", at); i < app.length; i++) {
    const c = app[i];
    if (quote) { if (c === "\\") i++; else if (c === quote) quote = null; continue; }
    if (c === '"' || c === "'" || String.fromCharCode(96) === c) { quote = c; continue; }
    if (c === "/" && app[i + 1] === "/") { while (i < app.length && app[i] !== "\n") i++; continue; }
    if (c === "/" && app[i + 1] === "*") { i = app.indexOf("*/", i) + 1; continue; }
    if (c === "{") depth++;
    else if (c === "}" && --depth === 0) return app.slice(at, i + 1);
  }
  throw new Error("unbalanced function " + name);
}
const code = extract("clearQuestionBell");

const warns = [];
const console_ = {warn: (m) => warns.push(String(m))};

// browser runs the page's clear against one engine's service-worker situation
// and reports what that engine's active worker was told and whether anything was
// thrown. registration builds the ready promise — and the posts array its
// active worker writes into — so each case gets a worker to itself.
async function browser(id, registration) {
  const posts = [];
  const network = [];
  const nav = registration === null ? {} : {serviceWorker: {ready: registration(posts)}};
  let threw = null;
  try {
    // fetch is a parameter, so the page cannot reach Node's real one: a clear
    // that asked the server first would land here, be counted, and fail — which
    // is the ticket's "no push round trip when opening a conversation" read as a
    // fact about the network rather than as an opinion about latency.
    // It resolves rather than throwing, so a page that asked the server gets to
    // finish and the test says the sharp thing — "you asked the server to take a
    // row down" — instead of reporting a crash this browser would never have had.
    const fetch_ = (url) => {
      network.push(String(url));
      return Promise.resolve({ok: true, status: 200, json: async () => ({})});
    };
    await new Function("navigator", "console", "fetch",
      code + "\nreturn clearQuestionBell(" + JSON.stringify(id) + ");")(nav, console_, fetch_);
    // A rejected ready promise is answered a microtask later; give the page's
    // own catch a turn before reading what it had to say.
    await new Promise((resolve) => setTimeout(resolve, 0));
  } catch (err) {
    threw = String(err && err.message || err);
  }
  return {posts, threw, network};
}

const withWorker = (posts) =>
  Promise.resolve({active: {postMessage: (m) => posts.push(m)}});
const withoutActiveWorker = () => Promise.resolve({});
const neverReady = () => Promise.reject(new Error("registration failed"));

(async () => {
  process.stdout.write(JSON.stringify({
    withWorker: await browser("m3Kp9xR2wQ", withWorker),
    emptyId: await browser("", withWorker),
    noActiveWorker: await browser("m3Kp9xR2wQ", withoutActiveWorker),
    noWorkerSupport: await browser("m3Kp9xR2wQ", null),
    readyRejects: await browser("m3Kp9xR2wQ", neverReady),
    warns,
  }));
})().catch((err) => {
  process.stderr.write(String(err && err.stack || err) + "\n");
  process.exit(1);
});
`

// TestOpeningAConversationClearsTheBellInTheBrowser is the page's half of the
// ticket's local clear: the shipped function tells the worker which
// conversation the person opened, by message and not by network, and a browser
// that cannot hear it — no worker, no registration, a registration that never
// settled — loses a bell and nothing else. The worker's half, including that it
// closes one tag and leaves events standing, is in sw_push_test.go.
func TestOpeningAConversationClearsTheBellInTheBrowser(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: this runs the shipped page function under Node")
	}
	app, err := fs.ReadFile(webFS, "web/app.js")
	if err != nil {
		t.Fatalf("read the embedded app.js: %v", err)
	}
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.js")
	harnessPath := filepath.Join(dir, "clear.cjs")
	if err := os.WriteFile(appPath, app, 0o600); err != nil {
		t.Fatalf("stage app.js: %v", err)
	}
	if err := os.WriteFile(harnessPath, []byte(clearBellHarness), 0o600); err != nil {
		t.Fatalf("stage the harness: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, harnessPath, appPath).CombinedOutput()
	if err != nil {
		t.Fatalf("the page's clear failed under Node: %v\n%s", err, out)
	}

	// oneCase is one browser's answer: what its active worker was told, and
	// whether the page threw while telling it.
	type oneCase struct {
		Posts   []map[string]any `json:"posts"`
		Threw   string           `json:"threw"`
		Network []string         `json:"network"`
	}
	var got struct {
		WithWorker      oneCase  `json:"withWorker"`
		EmptyId         oneCase  `json:"emptyId"`
		NoActiveWorker  oneCase  `json:"noActiveWorker"`
		NoWorkerSupport oneCase  `json:"noWorkerSupport"`
		ReadyRejects    oneCase  `json:"readyRejects"`
		Warns           []string `json:"warns"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("harness output is not the JSON it promises: %v\n%s", err, out)
	}

	if got.WithWorker.Threw != "" {
		t.Errorf("clearing a bell threw in a browser that has a worker: %s", got.WithWorker.Threw)
	}
	if len(got.WithWorker.Network) != 0 {
		t.Errorf("clearing a bell asked the server to do it: %v — the row is the browser's to take down, now, with no round trip",
			got.WithWorker.Network)
	}
	for name, c := range map[string]oneCase{
		"empty id": got.EmptyId, "no active worker": got.NoActiveWorker,
		"no worker support": got.NoWorkerSupport, "ready rejected": got.ReadyRejects,
	} {
		if len(c.Network) != 0 {
			t.Errorf("clearing in the %s case reached the network: %v", name, c.Network)
		}
	}
	if len(got.WithWorker.Posts) != 1 {
		t.Fatalf("the active worker received %d messages, want the one naming this conversation: %v",
			len(got.WithWorker.Posts), got.WithWorker.Posts)
	}
	if id, _ := got.WithWorker.Posts[0]["openedConversation"].(string); id != "m3Kp9xR2wQ" {
		t.Errorf("the worker was told %v, want {openedConversation: \"m3Kp9xR2wQ\"}: the tag it closes is built from this id",
			got.WithWorker.Posts[0])
	}

	if len(got.EmptyId.Posts) != 0 {
		t.Errorf("an empty conversation id cleared something: %v", got.EmptyId.Posts)
	}
	if len(got.NoActiveWorker.Posts) != 0 || got.NoActiveWorker.Threw != "" {
		t.Errorf("a registration with no active worker gave %v / %q, want nothing posted and nothing thrown",
			got.NoActiveWorker.Posts, got.NoActiveWorker.Threw)
	}
	if len(got.NoWorkerSupport.Posts) != 0 || got.NoWorkerSupport.Threw != "" {
		t.Errorf("a browser with no service worker gave %v / %q, want it ignored",
			got.NoWorkerSupport.Posts, got.NoWorkerSupport.Threw)
	}
	if got.ReadyRejects.Threw != "" {
		t.Errorf("a service worker that never became ready threw %q: a page that cannot clear a bell is still a page",
			got.ReadyRejects.Threw)
	}
	if len(got.ReadyRejects.Posts) != 0 {
		t.Errorf("a rejected registration still posted %v", got.ReadyRejects.Posts)
	}
	if len(got.Warns) == 0 {
		t.Error("the failure to clear a bell left no line: a silent question bell is the bug this page is meant to make visible")
	}
}
