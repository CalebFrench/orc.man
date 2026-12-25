package main

// The embedded site, read from the real embed rather than a test stand-in:
// what the shipped binary hands the browser when it asks for the installed
// app. internal/server's static_test.go pins the routing and the content
// types over a MapFS wearing the same shape; TestBuiltBinaryServesTheEmbed-
// dedPage runs the built binary and asks it for the names over HTTP. What
// lives here are the facts about the files themselves — that the manifest is
// a manifest, that the service worker passes its fetches through, that the
// page and the worker know each other's names, and that nothing but the
// plain files the tickets named ever arrived in web/.

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
)

// TestEmbeddedManifestIsValid reads the real web/manifest.webmanifest and
// holds it to what an install needs: a name, a start_url of "/" and a display
// of standalone — the trio that turns a tab into an app window — and at least
// one icon that the embed actually carries. Installability itself also wants
// a non-localhost secure origin, which is deploy-on-vps-e7121242; localhost
// is already a secure context, so everything asserted here is checkable today
// at http://localhost:8090.
func TestEmbeddedManifestIsValid(t *testing.T) {
	body, err := fs.ReadFile(webFS, "web/manifest.webmanifest")
	if err != nil {
		t.Fatalf("read the embedded manifest: %v", err)
	}

	var doc struct {
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
		StartURL  string `json:"start_url"`
		Scope     string `json:"scope"`
		Display   string `json:"display"`
		Icons     []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
			Type  string `json:"type"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("the manifest is not JSON: %v\n%s", err, body)
	}
	if doc.Name == "" {
		t.Error(`manifest has no "name"`)
	}
	if doc.ShortName == "" {
		t.Error(`manifest has no "short_name"`)
	}
	if doc.StartURL != "/" {
		t.Errorf(`start_url = %q, want "/"`, doc.StartURL)
	}
	if doc.Scope != "" && doc.Scope != "/" {
		t.Errorf(`scope = %q, want "/" or absent — the app is the whole origin`, doc.Scope)
	}
	if doc.Display != "standalone" {
		t.Errorf(`display = %q, want "standalone"`, doc.Display)
	}
	if len(doc.Icons) == 0 {
		t.Fatalf(`manifest has no "icons"; an install asks for one`)
	}
	for _, icon := range doc.Icons {
		if !strings.HasPrefix(icon.Src, "/") {
			t.Errorf("icon src %q is not an absolute path from the site root", icon.Src)
			continue
		}
		if icon.Sizes == "" || icon.Type == "" {
			t.Errorf("icon %q carries sizes=%q type=%q; both are installable-manifest facts",
				icon.Src, icon.Sizes, icon.Type)
		}
		// The manifest promises the file; the embed is where it lives.
		if _, err := fs.Stat(webFS, "web"+icon.Src); err != nil {
			t.Errorf("icon %q is not in the embed: %v", icon.Src, err)
		}
	}
}

// TestServiceWorkerPassesFetchThrough is the version promise made of sw.js,
// read as shipped: the worker registers a fetch handler and does nothing in
// it. Not calling respondWith is the pass-through, and touching no Cache API
// is the "no offline caching" half — a worker that cached the site would
// quietly make the page's truth the cache's, and the store is not. These are
// greps of the file the binary serves because the behaviour they hold is the
// absence of behaviour: nothing a request can observe today distinguishes it,
// which is exactly the point.
func TestServiceWorkerPassesFetchThrough(t *testing.T) {
	body, err := fs.ReadFile(webFS, "web/sw.js")
	if err != nil {
		t.Fatalf("read the embedded service worker: %v", err)
	}
	text := string(body)

	if !strings.Contains(text, `addEventListener("fetch"`) {
		t.Error(`sw.js registers no "fetch" listener; the shell promised one`)
	}
	// Strip comments before the absence checks: a comment about caching is
	// not a cache call. (The file's own documentation is full of the words.)
	code := stripJSComments(text)
	for _, forbidden := range []string{"respondWith", "caches", "cache("} {
		if strings.Contains(code, forbidden) {
			t.Errorf("sw.js contains %q — this version passes fetches through and caches nothing:\n%s",
				forbidden, code)
		}
	}
}

// TestChatPageWiresTheShell pins the names the page and the shell promise
// each other across files: the page links the manifest at the name the server
// hand-serves, loads the script as the module it is, and registers the worker
// at the root path whose default scope is the whole site; the script asks
// for the streamed turn and reads it a chunk at a time. A rename on either
// side of any of these pairs the page with nothing, and only a test that
// reads both files sees it.
func TestChatPageWiresTheShell(t *testing.T) {
	page, err := fs.ReadFile(webFS, "web/index.html")
	if err != nil {
		t.Fatalf("read the embedded page: %v", err)
	}
	app, err := fs.ReadFile(webFS, "web/app.js")
	if err != nil {
		t.Fatalf("read the embedded script: %v", err)
	}

	for _, want := range []string{
		`<link rel="manifest" href="/manifest.webmanifest">`,
		`<script type="module" src="/app.js"></script>`,
	} {
		if !strings.Contains(string(page), want) {
			t.Errorf("index.html does not contain %q", want)
		}
	}
	for _, want := range []string{
		`register("/sw.js"`, // the root name: its default scope is "/"
		`{scope: "/"}`,
		`stream: true`, // the turn arrives as ndjson, not as a waited whole
		`getReader`,    // read off response.body as the chunks land
	} {
		if !strings.Contains(string(app), want) {
			t.Errorf("app.js does not contain %q", want)
		}
	}
}

// TestConversationOpensYieldToTheLatestOne pins the page's own rule about its
// screen — the conversation shown is the one asked for last — onto both of the
// opens that can write it: the switch's GET and the new chat's POST. Each must
// claim the token before it asks, so a click made while the other is in flight
// is the one that wins, and each must hold the token again before it writes the
// screen or the failure line, because the network may answer two opens out of
// order and localStorage rides along with whichever wrote last.
//
// It is a reading of the shipped source rather than a run of it: the gate's
// toolchain is Go alone — no node, no browser, nothing that executes web/ — so
// what a Go test can hold here is the shape that makes the rule true. The
// behaviour itself was checked against the same two races in a throwaway DOM
// harness outside the repo, one that fails loudly on the shape this test
// describes as broken: a new chat whose POST lands after somebody clicked a
// conversation chip took the screen and the stored id out from under the switch.
func TestConversationOpensYieldToTheLatestOne(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	for _, name := range []string{"selectConversation", "newConversation"} {
		body := jsFunctionBody(t, app, name)

		const guard = "token !== selectToken"
		claimed := strings.Index(body, "++selectToken")
		asked := strings.Index(body, "await ")
		if claimed < 0 {
			t.Errorf("%s claims no select token, so an open of its own can land on top of a later one", name)
			continue
		}
		if asked >= 0 && claimed > asked {
			t.Errorf("%s claims its select token after the request: a conversation opened while that request "+
				"is in flight is the later ask, and the older open would still take the screen", name)
		}
		first, applied := strings.Index(body, guard), strings.Index(body, "state.id =")
		if applied >= 0 && (first < 0 || first > applied) {
			t.Errorf("%s writes state.id without holding the token — the last open won, and this one "+
				"overwrites it", name)
		}
		if n := strings.Count(body, guard); n < 2 {
			t.Errorf("%s holds the token %d time(s), want at least twice: once over the result and once "+
				"over its failure line, or a failure that arrives late is reported on a screen that has "+
				"moved on", name, n)
		}
	}
}

// TestFailedConversationOpenSaysSo is the failure rule read at its weakest
// link. Both opens name a failed one in the transcript, and must render it
// themselves: loadConversations refreshes the row and renders only when the
// list call succeeds, and a failed open is exactly the moment the list is
// likely to fail with it — the same server, the next request. A failure line
// left to that call is the one turn that can go quiet, which is what this page
// promises never to do.
func TestFailedConversationOpenSaysSo(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	for _, name := range []string{"selectConversation", "newConversation"} {
		body := jsFunctionBody(t, app, name)

		catch := strings.Index(body, "catch")
		if catch < 0 {
			t.Errorf("%s has no catch at all: a failed open would leave nothing on the screen", name)
			continue
		}
		block, ok := jsBlock(body, catch)
		if !ok {
			t.Fatalf("%s has an unbalanced catch block", name)
		}
		named, drew := strings.Index(block, "state.failure ="), strings.Index(block, "render()")
		if named < 0 {
			t.Errorf("%s's catch does not name the failure in state.failure", name)
			continue
		}
		if drew < 0 {
			t.Errorf("%s's catch names the failure but leaves the drawing to loadConversations, which "+
				"renders only when the list call succeeds — a failed open and a failed list at once, and "+
				"the screen says nothing", name)
		}
		if drew >= 0 && drew < named {
			t.Errorf("%s's catch renders before it names the failure: the line reaches the screen one "+
				"render late, if it gets there", name)
		}
	}
}

// readSiteFile reads one file of the embedded site, failing the test rather
// than handing back empty text a grep would read as an absence.
func readSiteFile(t *testing.T, name string) string {
	t.Helper()
	body, err := fs.ReadFile(webFS, name)
	if err != nil {
		t.Fatalf("read the embedded %s: %v", name, err)
	}
	return string(body)
}

// jsFunctionBody returns the text between the braces of the named function.
func jsFunctionBody(t *testing.T, src, name string) string {
	t.Helper()
	at := strings.Index(src, "function "+name+"(")
	if at < 0 {
		t.Fatalf("app.js has no function %s; the rule this test pins lives in it", name)
	}
	body, ok := jsBlock(src, at)
	if !ok {
		t.Fatalf("function %s has no balanced body", name)
	}
	return body
}

// jsBlock returns the text inside the first { … } at or after from, and
// jsBraces is its scanner: braces inside a string literal do not count, and a
// comment's text is dropped rather than counted, so what a caller greps is the
// code. That is a reading of app.js's own style, not a JavaScript parser — a
// regex literal would need more than this, and the functions asked about here
// carry none. A body this cannot find is the test's error to report, never a
// pass it hands out for nothing.
func jsBlock(src string, from int) (string, bool) {
	open := strings.IndexByte(src[from:], '{')
	if open < 0 {
		return "", false
	}
	var out strings.Builder
	depth := 0
	for i, end := from+open, len(src); i < end; i++ {
		switch c := src[i]; c {
		case '{':
			depth++
			if depth > 1 {
				out.WriteByte(c)
			}
		case '}':
			depth--
			if depth == 0 {
				return out.String(), true
			}
			out.WriteByte(c)
		case '"', '\'', '`':
			j := i + 1
			for j < end {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == c {
					break
				}
				j++
			}
			// Copy the literal whole, closing quote included: a caller that runs
			// a second scan over the result must still see a closed literal, not
			// one running to the end of the text.
			if j < end {
				out.WriteString(src[i : j+1])
				i = j
			} else {
				out.WriteString(src[i:end])
				i = end - 1 // the loop's i++ is what ends the scan
			}
		case '/':
			// A comment's text is dropped: it says what the code below does,
			// and a test of the code must not find that instead of the code.
			if strings.HasPrefix(src[i:], "//") {
				if nl := strings.IndexByte(src[i:], '\n'); nl >= 0 {
					i += nl
				} else {
					i = end
				}
			} else if strings.HasPrefix(src[i:], "/*") {
				if stop := strings.Index(src[i+2:], "*/"); stop >= 0 {
					i += 2 + stop + 1
				} else {
					i = end
				}
			} else {
				out.WriteByte(c)
			}
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), false
}

// TestEmbeddedSiteIsPlainFiles keeps web/ what the tickets made it: the plain
// files, no dependencies. No node_modules, no package.json, no bundler
// configuration — the embed takes the whole directory, so a stray tree in
// there ships in the binary, and `devenv shell check` has to stay passable
// with nothing but the Go toolchain present. The list is explicit rather
// than a pattern on purpose: a new file is an edit to this test with a
// reason, the same way a new route is.
func TestEmbeddedSiteIsPlainFiles(t *testing.T) {
	want := map[string]bool{
		"web/index.html":           true,
		"web/app.css":              true,
		"web/app.js":               true,
		"web/manifest.webmanifest": true,
		"web/sw.js":                true,
		"web/icon.svg":             true,
	}

	err := fs.WalkDir(webFS, "web", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !want[path] {
			t.Errorf("web/ carries %s, which is not one of the site's plain files "+
				"(no node_modules, no bundler, no npm — see pwa-chat-shell-2a6fd54c)", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the embedded site: %v", err)
	}
	for name := range want {
		if _, err := fs.Stat(webFS, name); err != nil {
			t.Errorf("the site should carry %s: %v", name, err)
		}
	}
}

// stripJSComments drops // line comments and /* block */ comments from JS
// source well enough for a grep of absences: it does not parse strings, so a
// URL inside a string literal could lose its "//" to it. Nothing in sw.js is
// asked of the result except the words above, and a comment marker inside a
// string in a file with no strings is a problem this cannot cause.
func stripJSComments(src string) string {
	var out strings.Builder
	for len(src) > 0 {
		switch {
		case strings.HasPrefix(src, "//"):
			if nl := strings.IndexByte(src, '\n'); nl >= 0 {
				src = src[nl:]
				continue
			}
			src = ""
		case strings.HasPrefix(src, "/*"):
			end := strings.Index(src[2:], "*/")
			if end < 0 {
				src = ""
			} else {
				src = src[2+end+2:]
			}
		default:
			out.WriteByte(src[0])
			src = src[1:]
		}
	}
	return out.String()
}
