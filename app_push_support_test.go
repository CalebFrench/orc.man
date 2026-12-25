// The page's own gate on push, run under Node.
//
// web/app.js asks nothing about push until pushSupported() says it may: the
// silent re-subscribe at boot, the button, the permission prompt. That one
// function therefore decides whether a browser is asked for something it
// cannot give — and the interesting cases are the browsers where it must say
// no: plain http to a LAN address (not a secure context, so Chromium does not
// even expose Notification), and an engine with no notifications at all,
// where reaching past an absent Notification is a boot-time error for no
// behaviour. Neither is reachable here in the browser it would show up in, so
// both are run against the shipped text of the function.
//
// The function is extracted from the embedded web/app.js rather than retyped,
// the way push_smoke_test.go extracts the subscription path: a test of a
// paraphrase proves the paraphrase, not the page.

package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// pushSupportHarness feeds pushSupported four mock globals and reports what
// it answered. The mocks are built per case, so each run sees exactly one
// browser: an absent Notification really is absent, not undefined-but-present.
const pushSupportHarness = `
const fs = require("node:fs");
const app = fs.readFileSync(process.argv[2], "utf8");

function extract(name) {
  let at = app.indexOf("function " + name + "(");
  if (at < 0) throw new Error("app.js has no function " + name);
  let depth = 0, quote = null;
  for (let i = app.indexOf("{", at); i < app.length; i++) {
    const c = app[i];
    if (quote) { if (c === "\\") i++; else if (c === quote) quote = null; continue; }
    if (c === '"' || c === "'" || c === String.fromCharCode(96)) { quote = c; continue; }
    if (c === "/" && app[i + 1] === "/") { while (i < app.length) { i++; if (app[i] === "\n") break; } continue; }
    if (c === "/" && app[i + 1] === "*") { i = app.indexOf("*/", i) + 1; continue; }
    if (c === "{") depth++;
    else if (c === "}" && --depth === 0) return app.slice(at, i + 1);
  }
  throw new Error("unbalanced function " + name);
}

// PushManager belongs on self, because that is where the page looks for it
// ("PushManager" in self) — a parameter of its own would make the gate answer
// yes to a browser that has no PushManager at all.
const build = new Function("self", "navigator", "Notification",
  extract("pushSupported") + "\nreturn pushSupported();");

const worker = {serviceWorker: {}};
const pushStack = {isSecureContext: true, PushManager: function PushManager() {}};
const cases = [
  {name: "secure context with a push stack", want: true, args:
    [pushStack, worker, {permission: "default"}]},
  {name: "plain http to a LAN address", want: false, args:
    [{isSecureContext: false}, worker, undefined]},
  {name: "secure context, engine with no Notification", want: false, args:
    [pushStack, worker, undefined]},
  {name: "Notification with no static permission", want: false, args:
    [pushStack, worker, {}]},
  {name: "no service worker registration possible", want: false, args:
    [pushStack, {}, {permission: "granted"}]},
];

const out = cases.map((c) => {
  try {
    return {name: c.name, got: build(...c.args)};
  } catch (err) {
    return {name: c.name, got: "threw: " + (err && err.message)};
  }
});
process.stdout.write(JSON.stringify(out));
`

func TestPushSupportedGateFollowsTheShippedPage(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: this gate is the page's own pushSupported(), run under Node")
	}

	app, err := fs.ReadFile(webFS, "web/app.js")
	if err != nil {
		t.Fatalf("read the embedded app.js: %v", err)
	}
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.js")
	harnessPath := filepath.Join(dir, "gate.cjs")
	if err := os.WriteFile(appPath, app, 0o600); err != nil {
		t.Fatalf("stage app.js: %v", err)
	}
	if err := os.WriteFile(harnessPath, []byte(pushSupportHarness), 0o600); err != nil {
		t.Fatalf("stage the harness: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, harnessPath, appPath).CombinedOutput()
	if err != nil {
		t.Fatalf("the page's push gate failed to run: %v\n%s", err, out)
	}

	var got []struct {
		Name string `json:"name"`
		Got  any    `json:"got"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("harness output is not the JSON it promises: %v\n%s", err, out)
	}
	if len(got) != 5 {
		t.Fatalf("the harness answered %d cases, want 5:\n%s", len(got), out)
	}
	// The wanted answers are keyed by the case's own name, so a failure names
	// the browser instead of an index into a table kept in two places — and a
	// case whose function threw compares as a string against a bool, which is
	// its own failure message.
	want := map[string]bool{
		"secure context with a push stack":            true,
		"plain http to a LAN address":                 false,
		"secure context, engine with no Notification": false,
		"Notification with no static permission":      false,
		"no service worker registration possible":     false,
	}
	for _, c := range got {
		w, ok := want[c.Name]
		if !ok {
			t.Errorf("the harness ran a case nobody named: %q", c.Name)
			continue
		}
		if c.Got != w {
			t.Errorf("pushSupported() answered %v for %q, want %v", c.Got, c.Name, w)
		}
	}
}
