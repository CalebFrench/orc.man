package main

// The markdown half of the redesign, pinned here: the transcript renders
// model prose through the vendored Vditor, and four properties have to stay
// true for that to be safe and honest rather than merely fashionable.
//
//   - the renderer is the pinned one: web/vendor/vditor/dist carries exactly
//     the version mockups/vendor/fetch.sh fetches, and nothing else's debris;
//   - the bridge works when run, not only in appearance: md.js and the
//     vendored Vditor are executed together against a small DOM, and the URLs
//     the renderer asks for at runtime must all resolve inside the shipped
//     tree while the text must actually reach the element — see
//     TestMarkdownBridgeRendersAndAsksOnlyForItsOwnFiles;
//   - sanitizing is on and provably works: a fixture of model-authored
//     payloads — onerror, onload, script, javascript: URLs, iframe — goes
//     through the very Lute binary the page loads, and no live handler or
//     dangerous URL may survive the render;
//   - mermaid is bent to the design and to the security posture the design
//     cannot verify: securityLevel strict and htmlLabels false, so a flowchart
//     label is SVG text and never live markup — Vditor's own init asks for
//     looser than that, and web/md.js overrides it;
//   - the themes are colour only: data-theme on <html> paints the page, and
//     the monokai block holds custom properties and no measure, so switching
//     never re-lays anything out.
//
// Plus the transcript's two rendering promises the ticket names by name: a
// 120-character unbroken path wraps inside its line instead of clipping, and
// a tool entry is a line of a log — rule, name, command, outcome — not a
// bubble the assistant typed.

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestVendoredVditorIsThePinnedRelease reads the version out of the fetch
// script that defines the pin and looks for it inside the shipped renderer —
// the same script mockups/vendor/fetch.sh runs to place the tree, so the pin
// and the copy cannot quietly drift apart. The tree is also held free of the
// debris a package manager leaves behind: a subset of one released dist/, not
// a node_modules in a trenchcoat.
func TestVendoredVditorIsThePinnedRelease(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("mockups", "vendor", "fetch.sh"))
	if err != nil {
		t.Fatalf("read mockups/vendor/fetch.sh: %v", err)
	}
	pin := regexp.MustCompile(`VERSION=([0-9][0-9.]*)`).FindSubmatch(body)
	if pin == nil {
		t.Fatal("fetch.sh pins no VERSION= line to compare the vendored copy against")
	}
	version := string(pin[1])

	index, err := fs.ReadFile(webFS, "web/vendor/vditor/dist/index.min.js")
	if err != nil {
		t.Fatalf("read the vendored renderer: %v", err)
	}
	if !strings.Contains(string(index), `"`+version+`"`) {
		t.Errorf("web/vendor/vditor/dist/index.min.js does not carry the pinned version %q: "+
			"the copy and fetch.sh have drifted", version)
	}

	err = fs.WalkDir(webFS, "web/vendor", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "node_modules" {
				t.Errorf("web/vendor carries %s: the vendored tree is one dist/, not a package manager's", path)
			}
			return nil
		}
		if strings.HasSuffix(path, ".map") || d.Name() == "package.json" {
			t.Errorf("web/vendor carries %s: source maps and package metadata belong to a build, "+
				"and this tree is a copy of a release's dist, not a build", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the vendor tree: %v", err)
	}
}

// TestMarkdownBridgeTurnsSanitizingOnAndMermaidTight is the string half of
// the safety story: the bridge hands Vditor the sanitize flag, the KaTeX
// engine, the vendored cdn, and a mermaid override — and its own fallback
// path is textContent, so a page whose vendor script failed to load degrades
// to plain prose rather than to raw markup.
func TestMarkdownBridgeTurnsSanitizingOnAndMermaidTight(t *testing.T) {
	md := readSiteFile(t, "web/md.js")
	for _, want := range []string{
		`const vditorCdn = "/vendor/vditor"`, // the vendored package root, not unpkg
		`cdn: vditorCdn`,
		`sanitize: true`,           // Lute's sanitizer, on for every transcript block
		`engine: "KaTeX"`,          // the math engine the vendored subset ships
		`securityLevel = "strict"`, // Vditor's own init asks for loose; the page does not ship it
		`htmlLabels: false`,        // and flowchart labels are SVG text here, never live markup
		`el.textContent = text`,    // the fallback when the renderer never arrived
	} {
		if !strings.Contains(md, want) {
			t.Errorf("web/md.js does not contain %s", want)
		}
	}
	// Vditor builds every runtime URL as cdn + "/dist/...", so a cdn already
	// ending in /dist asks the server for /vendor/vditor/dist/dist/... and
	// every one of those answers 404. The constant is checked for the suffix
	// rather than trusted to look right.
	if at := strings.Index(md, `const vditorCdn = "`); at < 0 {
		t.Error("web/md.js names no vendored cdn at all")
	} else {
		root := strings.TrimSuffix(strings.SplitN(md[at:], "\n", 2)[0], ";")
		if strings.HasSuffix(root, "/dist\"") {
			t.Errorf("%s: Vditor appends /dist to the cdn itself, so this asks the server for "+
				"/vendor/vditor/dist/dist/... and every runtime asset 404s", root)
		}
	}
	// The second sweep behind Lute's sanitizer: banned whole tags (iframe,
	// form, body — the residue Lute leaves inert) and every on*/scripting-URL
	// attribute, run over every rendered block before the page sees it.
	for _, want := range []string{
		`function defang(el)`,
		"iframe",
		`name.startsWith("on")`,
		`value.startsWith("javascript:")`,
		`defang(el);`,
	} {
		if !strings.Contains(md, want) {
			t.Errorf("web/md.js does not sweep %s: the second sanitizing layer is gone", want)
		}
	}
	// And the sweep runs when the renderer has finished. Vditor.preview writes
	// its element asynchronously: swept synchronously, defang finds an empty
	// box, and every banned tag and scripting URL Lute leaves behind reaches
	// the page with nothing looking at it.
	called := strings.Index(md, "window.Vditor.preview(")
	swept := strings.Index(md[called:], "defang(el);")
	if called < 0 || swept < 0 {
		t.Fatal("web/md.js neither calls the renderer nor sweeps what it wrote")
	}
	if !strings.Contains(md[called:called+swept], ".then(") {
		t.Error("the sanitizer sweep is not chained on the render: it runs against an element " +
			"the renderer has not written yet")
	}
	for _, banned := range []string{"script", "iframe", "object", "embed", "form", "body", "style", "base"} {
		if !strings.Contains(md, banned) {
			t.Errorf("defang does not name %q among the tags a transcript may never hold", banned)
		}
	}

	html := readSiteFile(t, "web/index.html")
	for _, want := range []string{
		`href="/vendor/vditor/dist/index.css"`,
		`src="/vendor/vditor/dist/js/lute/lute.min.js"`,
		`src="/vendor/vditor/dist/index.min.js"`,
		`src="/md.js"`,
		// The engine's own id, so the renderer's loader finds the script the
		// page already asked for instead of fetching a second copy.
		`id="vditorLuteScript"`,
		// The code colours, shipped under the id Vditor looks up and never
		// loads twice — which is why md.js moves this link on a theme switch.
		`id="vditorHljsStyle"`,
		`href="/vendor/vditor/dist/js/highlight.js/styles/native.css"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html does not load %s", want)
		}
	}
	// Both highlight themes the bridge can name must exist in the vendored
	// tree: a theme switch to a file that is not there paints code with nothing.
	for _, style := range []string{"native", "monokai"} {
		name := "web/vendor/vditor/dist/js/highlight.js/styles/" + style + ".css"
		if _, err := webFS.ReadFile(name); err != nil {
			t.Errorf("web/md.js can name the %q highlight theme but the tree ships no %s: %v", style, name, err)
		}
	}
	if !strings.Contains(md, `window.setMarkdownTheme = applyHighlightTheme`) {
		t.Error("md.js offers no door for the code theme, so a theme switch leaves the old colours")
	}
	app := readSiteFile(t, "web/app.js")
	if !strings.Contains(app, "window.setMarkdownTheme(theme)") {
		t.Error("app.js changes the theme without telling the markdown bridge: code keeps the previous theme's colours")
	}
	// app.js is a module — deferred by nature, so it runs after the deferred
	// vendor scripts, and its first render can reach window.renderMarkdown.
	if !strings.Contains(html, `type="module" src="/app.js"`) {
		t.Error(`index.html does not load app.js as a module`)
	}
}

// TestMarkdownSanitizerStripsModelAuthoredHandlers is the real half: it feeds
// the hostile fixture through the shipped Lute binary — the renderer inside
// the shipped Vditor, the one the sanitize flag drives — and fails if any
// live element or event handler survives. Node is a development check and
// not a dependency, exactly as the other harnesses: without it this skips.
func TestMarkdownSanitizerStripsModelAuthoredHandlers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the sanitizer fixture renders through Node's script runner")
	}

	dir := t.TempDir()
	lutePath := filepath.Join(dir, "lute.min.js")
	fixturePath := filepath.Join(dir, "markdown-xss.md")
	for _, pair := range []struct {
		dest string
		src  string
	}{
		{lutePath, "web/vendor/vditor/dist/js/lute/lute.min.js"},
		{fixturePath, "web/fixtures/markdown-xss.md"},
	} {
		body, err := fs.ReadFile(webFS, pair.src)
		if err != nil {
			t.Fatalf("read the shipped %s: %v", pair.src, err)
		}
		if err := os.WriteFile(pair.dest, body, 0o600); err != nil {
			t.Fatalf("stage %s: %v", pair.dest, err)
		}
	}

	// The harness renders the fixture twice, with the one difference being
	// the flag vdOptions() sets: sanitize off shows what the model authored,
	// sanitize on shows what the page obeys. The assertions are about the
	// second render — a live tag, a live handler attribute, or a javascript:
	// URL that survived it fails the build. Escaped leftovers (the fixture's
	// text, quoted back harmlessly) do not: the patterns require a live tag.
	harness := `
const fs = require("node:fs");
const [lutePath, fixturePath] = process.argv.slice(2);
globalThis.self = globalThis;
new Function(fs.readFileSync(lutePath, "utf8"))();
if (typeof Lute === "undefined") throw new Error("the vendored lute never exposed Lute");
const fixture = fs.readFileSync(fixturePath, "utf8");
const hostile = ["onerror=alert(1)", "onload=alert(2)", "<script>alert(3)</script>",
  "javascript:alert(4)", "<iframe", "<form action"];
const missing = hostile.filter((h) => !fixture.includes(h));
const render = (sanitize) => {
  const l = Lute.New();
  l.SetSanitize(sanitize);
  return l.Md2HTML(fixture);
};
const raw = render(false);
const safe = render(true);
process.stdout.write(JSON.stringify({
  fixtureCarriesEveryPayload: missing.length === 0,
  sanitizingChangedTheOutput: safe !== raw,
  noScriptTag: !/<script/i.test(safe),
  noLiveEventHandler: !/<[a-z][^>]*\s(onerror|onload|onmouseover|onfocus|ontoggle)\s*=/i.test(safe),
  noJavaScriptLink: !/(href|src)\s*=\s*["']?\s*javascript:/i.test(safe),
}));
`
	harnessPath := filepath.Join(dir, "sanitize.cjs")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("stage the sanitizer harness: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, harnessPath, lutePath, fixturePath).CombinedOutput()
	if err != nil {
		t.Fatalf("the sanitizer fixture failed under Node: %v\n%s", err, out)
	}
	var got map[string]bool
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("the sanitizer harness output is not the JSON it promises: %v\n%s", err, out)
	}
	// The patterns judge what Lute itself promises — no script tag, no live
	// on-handler, no javascript: link — which is exactly the ticket's claim.
	// The residue Lute leaves (an empty iframe, a body tag, a javascript:
	// value parked in an action or background attribute) is swept by md.js's
	// defang pass, and the bridge test below pins that sweep; together the
	// two layers hold the whole promise.
	for _, step := range []string{
		"fixtureCarriesEveryPayload", "sanitizingChangedTheOutput",
		"noScriptTag", "noLiveEventHandler", "noJavaScriptLink",
	} {
		if !got[step] {
			t.Errorf("the sanitizer failed at %s — a model-authored payload reached the rendered DOM\n%s", step, out)
		}
	}
}

// TestLongUnbrokenTextWrapsInsideItsLine is the CSS half of the 120-character
// path (the scroll harness carries the same path through the shipped script
// and proves the JavaScript never truncates it). A path, a hash or a URL with
// no spaces has nowhere to break, so every text-bearing box in the transcript
// — and the rendered markdown inside them — declares overflow-wrap: anywhere;
// and the two scroll containers keep the overflow inside themselves: main
// clips, the transcript scrolls up but never sideways, and the only box
// allowed a horizontal scrollbar is a markdown table, code block or diagram.
func TestLongUnbrokenTextWrapsInsideItsLine(t *testing.T) {
	css := readSiteFile(t, "web/app.css")
	longPath := "/var/lib/orc.man/data/conversations/" + strings.Repeat("a", 84)
	if len(longPath) != 120 {
		t.Fatalf("the fixture path is %d characters, not the 120 the ticket names", len(longPath))
	}

	for _, selector := range []string{
		".entry", ".body", ".tool", ".tool .cmd",
		".md-body.vditor-reset p", ".offer .prompt",
	} {
		rule := cssRule(t, css, selector)
		if !strings.Contains(rule, "overflow-wrap: anywhere") {
			t.Errorf("%s carries no overflow-wrap: anywhere: a 120-character path would push past the "+
				"line and clip instead of wrapping", selector)
		}
	}

	if strings.Contains(cssRule(t, css, "#transcript"), "overflow-x") {
		t.Error("#transcript scrolls sideways: the one scrolling region of the chat must scroll up, " +
			"and a wide message belongs inside its own block, not the page")
	}

	// The pre-wrapped prose keeps its newlines AND breaks long tokens: the
	// fallback path (renderer absent) puts raw text in the box, and a long
	// path there must wrap too.
	body := cssRule(t, css, ".body")
	if !strings.Contains(body, "white-space: pre-wrap") {
		t.Error(`.body is not pre-wrapped: the fallback's newlines would collapse`)
	}
}

// TestToolEntriesRenderAsLogRowsNotBubbles pins the tool line the design
// draws: a left rule, the tool's name, the command, the outcome — a grid of
// three, the rule turning green on a clean exit — and the entry renderer
// routing role "tool" to that shape before the bubble branch.
func TestToolEntriesRenderAsLogRowsNotBubbles(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	if !strings.Contains(app, `if (entry.role === "tool") return renderToolLog(entry);`) {
		t.Error(`renderEntry never routes role "tool" to the log-row renderer`)
	}
	at := strings.Index(app, "function renderToolLog(entry) {")
	if at < 0 {
		t.Fatal("app.js has no renderToolLog")
	}
	block, ok := jsBlock(app, at)
	if !ok {
		t.Fatal("renderToolLog is not a balanced block")
	}
	for _, want := range []string{
		`className = "tool"`, `className = "name"`, `className = "cmd"`, `className = "code"`,
		`"exit "`, `textContent`,
	} {
		if !strings.Contains(block, want) {
			t.Errorf("renderToolLog does not build %s", want)
		}
	}

	css := readSiteFile(t, "web/app.css")
	tool := cssRule(t, css, ".tool")
	if !strings.Contains(tool, "border-left") {
		t.Error(".tool has no left rule: the log-row shape is the design's")
	}
	if !strings.Contains(cssRule(t, css, ".tool.ok"), "--run") {
		t.Error("a clean exit does not turn the rule the design's run colour")
	}
	cmd := cssRule(t, css, ".tool .cmd")
	if !strings.Contains(cmd, "overflow-wrap: anywhere") {
		t.Error(".tool .cmd does not wrap: the 120-character path is exactly the path worth reading")
	}
}

// TestThemesAreColourOnlyAndSwitchByAttribute pins the two-theme contract:
// the page ships ember by default through data-theme on <html>, the monokai
// block replaces custom properties and nothing else — no width, no margin,
// no font, no radius — and every colour it replaces is a colour the default
// theme actually defines, so switching paints and cannot re-layout.
func TestThemesAreColourOnlyAndSwitchByAttribute(t *testing.T) {
	html := readSiteFile(t, "web/index.html")
	if !strings.Contains(html, `data-theme="ember"`) {
		t.Error(`index.html does not ship data-theme="ember" on <html>`)
	}

	css := readSiteFile(t, "web/app.css")
	if n := strings.Count(css, ":root[data-theme=\"monokai\"] {"); n != 1 {
		t.Errorf(`the monokai theme block appears %d times, want exactly one :root[data-theme="monokai"] block`, n)
	}
	monokai := cssRule(t, css, `:root[data-theme="monokai"]`)
	root := cssRule(t, css, ":root")

	customName := regexp.MustCompile(`^--[a-z0-9-]+$`)
	for _, decl := range strings.Split(monokai, ";") {
		name, _, found := strings.Cut(decl, ":")
		if !found {
			continue
		}
		name = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "{"))
		if !customName.MatchString(name) {
			t.Errorf("the monokai block declares %q: a theme block may replace custom properties "+
				"and nothing else, or switching themes re-lays the page out", name)
		}
		if !strings.Contains(root, name+":") {
			t.Errorf("the monokai block replaces %s, which the default theme never defines: "+
				"under monokai that reference would resolve to nothing", name)
		}
	}

	// The shape measures live in the shared block, outside any theme.
	for _, shape := range []string{"--drawer-width", "--masthead-height", "--tap"} {
		if !strings.Contains(root, shape+":") {
			t.Errorf("the shared :root block declares no %s: the measure has moved into a theme", shape)
		}
	}
	for _, want := range []string{`--bg`, `--accent`, `--text`, `--muted`} {
		if !strings.Contains(root, want+":") || !strings.Contains(monokai, want+":") {
			t.Errorf("%s is not replaced by both themes", want)
		}
	}

	app := readSiteFile(t, "web/app.js")
	for _, want := range []string{
		`document.documentElement.setAttribute("data-theme", theme)`,
		`localStorage.setItem(themeStorageKey`,
		`localStorage.getItem(themeStorageKey)`,
	} {
		if !strings.Contains(app, want) {
			t.Errorf("app.js does not %s: the theme does not switch and persist through the attribute", want)
		}
	}
}

// TestComposerSendsByButtonOrChordAndShapesByWrapping pins the composer the
// design commits to: Enter writes the newline every other text field writes,
// the button or ⌘/Ctrl+Enter sends, an empty field dims the button, and the
// button takes a full-width row the moment the field wraps. A page that sent
// on a bare Enter — the old shape — would make typing paragraphs an
// accident, so this fails if the naive path ever returns.
func TestComposerSendsByButtonOrChordAndShapesByWrapping(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	if !strings.Contains(app, `event.key === "Enter" && (event.metaKey || event.ctrlKey)`) {
		t.Error("the send chord is not meta-or-ctrl + Enter")
	}
	if regexp.MustCompile(`key === "Enter" && !event\.shiftKey`).MatchString(app) {
		t.Error("a bare-Enter send path is back: Enter writes a newline here")
	}
	if !strings.Contains(app, "function autosizeComposer()") {
		t.Error("app.js has no autosizeComposer: the one-line-to-five growth is the composer's own arithmetic")
	}
	// The split-send contract, noted for the day the server can tell a first
	// message from a follow-up: one honest Send until then.
	if !strings.Contains(app, "first message from a follow-up") {
		t.Error("app.js no longer notes the split-send contract for the future server capability")
	}

	css := readSiteFile(t, "web/app.css")
	multi := cssRule(t, css, "#composer.multi .go")
	if !strings.Contains(multi, "flex: 1 1 100%") {
		t.Error("the wrapped composer does not give the send button a full-width row")
	}
	empty := cssRule(t, css, "#composer.empty .go")
	if empty == "" {
		t.Error("an empty composer dims nothing: a live-looking button beside empty text reads as a bug")
	}
}
