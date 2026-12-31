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
	const head = "## Receiving offers (Web Push)"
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
