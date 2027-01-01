package main

// One test, one question: does the markdown bridge actually work? Everything
// else in web_markdown_test.go reads source text, and source text is what a
// wrong bridge can be written in. This bridge's failure modes are invisible
// to a string search:
//
//   - the cdn string. Vditor builds every runtime URL as cdn + "/dist/...", so
//     a cdn that already ends in /dist asks the server for
//     /vendor/vditor/dist/dist/js/lute/lute.min.js and every asset 404s;
//   - the render is asynchronous. Vditor.preview returns a promise and writes
//     its element some turns later, so a sanitizer sweep and a table wrapper
//     run on the line after the call find an empty box and prove nothing;
//   - the render cache. Streaming re-renders the transcript per delta, and if
//     a settled message waits on the renderer every time, the cost is per
//     delta for text that cannot have changed — so the harness renders the
//     same text twice and asks whether the second paint was synchronous,
//     silent and byte-identical to the first, wrapper and all.
//
// So this runs the two files together — the page's md.js, the vendored Vditor,
// the vendored engine — against a DOM stub small enough to read, and judges
// what came out: the URLs the renderer asked for, the HTML the element ended up
// holding, and what the second sanitizer sweep found in it.
//
// Node is a development check and not a dependency, exactly as the other
// harnesses in this tree are: without it the test skips.

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// markdownBridgeHarness is the stub and its scenarios: CommonJS, one argument
// (the directory to serve), one JSON verdict on stdout.
const markdownBridgeHarness = `// The markdown bridge, end to end: the page's own md.js, the vendored Vditor,
// and a DOM stub small enough to read. What the stub is for is the one thing
// a string search of md.js cannot show — the URLs the renderer builds at
// runtime and the HTML it eventually writes. Node is a development check and
// not a dependency: without it the Go test that runs this skips.
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const docRoot = process.argv[2];
const requested = [];
const failures = [];
const sweep = {queries: 0, sawRenderedContent: false, removals: 0};
const byId = new Map();

class ClassList {
  constructor(el) { this.el = el; }
  get list() { return this.el.className ? this.el.className.split(/\s+/).filter(Boolean) : []; }
  set list(v) { this.el.className = v.filter(Boolean).join(" "); }
  contains(c) { return this.list.includes(c); }
  add(...c) { const l = this.list; c.forEach((x) => { if (!l.includes(x)) l.push(x); }); this.list = l; }
  remove(...c) { this.list = this.list.filter((x) => !c.includes(x)); }
  toggle(c, on) { if (on === undefined) on = !this.contains(c); on ? this.add(c) : this.remove(c); return on; }
}

const VOID = new Set(["img", "br", "hr", "input", "link", "meta", "source", "col"]);

// A tag-level parse, not a DOM: enough for the sanitizer sweep to see every
// element Lute emitted and every attribute it carries.
function parse(html, parent) {
  const stack = [parent];
  const re = /<!--[\s\S]*?-->|<!\[CDATA\[[\s\S]*?\]\]>|<!DOCTYPE[^>]*>|<\/([a-zA-Z][\w:-]*)\s*>|<([a-zA-Z][\w:-]*)((?:"[^"]*"|'[^']*'|[^>"'])*)>/g;
  let m;
  while ((m = re.exec(html))) {
    if (m[1]) {
      if (stack.length > 1 && stack[stack.length - 1].tagName.toLowerCase() === m[1].toLowerCase()) stack.pop();
      continue;
    }
    if (!m[2]) continue;
    const el = new El(m[2]);
    const attrRe = /([a-zA-Z:@][\w:.-]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'\x60=<>]+)))?/g;
    let a;
    while ((a = attrRe.exec(m[3] || ""))) el.setAttribute(a[1], a[2] ?? a[3] ?? a[4] ?? "");
    stack[stack.length - 1].appendChild(el);
    if (!VOID.has(m[2].toLowerCase())) stack.push(el);
  }
}

function serializeNode(n) {
  if (n.tagName === "#TEXT") return n._text;
  const tag = n.tagName.toLowerCase();
  let attrs = "";
  for (const [name, value] of Object.entries(n.attrs)) attrs += " " + name + '="' + value + '"';
  if (!n.children.length) return "<" + tag + attrs + "></" + tag + ">";
  return "<" + tag + attrs + ">" + n.children.map(serializeNode).join("") + "</" + tag + ">";
}

class El {
  constructor(tag) {
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this.parentNode = null;
    this.className = "";
    this.style = {cssText: "", setProperty(k, v) { this[k] = v; }};
    this.attrs = {};
    this.dataset = {};
    this._text = "";
    this._html = "";
    this.classList = new ClassList(this);
  }
  get id() { return this.attrs.id || ""; }
  set id(v) { this.setAttribute("id", v); }
  get attributes() { return Object.entries(this.attrs).map(([name, value]) => ({name, value})); }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k === "class") this.className = String(v);
    if (k === "id") byId.set(String(v), this);
    if (k.startsWith("data-")) {
      this.dataset[k.slice(5).replace(/-(\w)/g, (mm, c) => c.toUpperCase())] = String(v);
    }
  }
  getAttribute(k) {
    if (k === "class") return this.className || null;
    return Object.hasOwn(this.attrs, k) ? this.attrs[k] : null;
  }
  removeAttribute(k) { delete this.attrs[k]; }
  // A browser moves a node when it is put somewhere new: one parent at a
  // time. The table wrapper depends on exactly this — insert the scroll box,
  // then append the table into it — and a stub that only ever adds leaves
  // the table in two places, so a wrapper test asserts nothing.
  insertBefore(n, ref) {
    if (n.parentNode) n.parentNode.children = n.parentNode.children.filter((c) => c !== n);
    const at = ref ? this.children.indexOf(ref) : -1;
    n.parentNode = this;
    if (at < 0) this.children.push(n);
    else this.children.splice(at, 0, n);
    // A script or a stylesheet the page asks for is a request its server has
    // to answer: record it, and hand over the file or report it missing.
    if (n.tagName === "SCRIPT" && n.src) requested.push(n.src);
    if (n.tagName === "LINK" && n.href) requested.push(n.href);
    if ((n.tagName === "SCRIPT" && n.src) || (n.tagName === "LINK" && n.href)) serve(n);
    return n;
  }
  appendChild(n) { return this.insertBefore(n, null); }
  get parentElement() { return this.parentNode || null; }
  cloneNode(deep) {
    // What the render cache paints with: attributes and text travel, event
    // listeners never do — here exactly as in a browser.
    const copy = new El(this.tagName.toLowerCase());
    for (const [k, v] of Object.entries(this.attrs)) copy.setAttribute(k, v);
    // className is a plain field here, and first-party code (the table
    // wrapper) wears it through that property, not through the attribute —
    // so the property travels with the clone.
    copy.className = this.className;
    copy._text = this._text;
    copy._html = this._html;
    if (deep) for (const child of this.children) copy.appendChild(child.cloneNode(true));
    return copy;
  }
  remove() {
    sweep.removals++;
    if (this.parentNode) this.parentNode.children = this.parentNode.children.filter((c) => c !== this);
  }
  insertAdjacentHTML(_pos, html) {
    const holder = new El("div");
    holder.innerHTML = html;
    for (const node of holder.children.slice()) this.appendChild(node);
  }
  get textContent() {
    if (this.children.length) return this.children.map((c) => c.textContent).join("");
    return this._text;
  }
  set textContent(v) { this.children = []; this._html = ""; this._text = String(v); }
  get innerHTML() {
    // Serialize the tree as it stands: a sweep that removes a node has to
    // show it gone, which the stored string never would.
    if (!this.children.length) return this._html;
    return this.children.map(serializeNode).join("");
  }
  set innerHTML(v) {
    this.children = [];
    this._html = String(v);
    this._text = "";
    parse(this._html, this);
  }
  matches(sel) {
    return sel.split(",").map((x) => x.trim().toLowerCase()).some((one) => {
      const tag = one.replace(/[ >].*$/, "").split(/[.#]/)[0];
      if (one === "*") return this.tagName !== "#TEXT";
      if (one.startsWith(".")) return this.classList.contains(one.slice(1));
      if (one.startsWith("#")) return this.id === one.slice(1);
      if (tag !== this.tagName.toLowerCase()) return false;
      for (const cls of one.slice(tag.length).split(".").filter(Boolean)) {
        if (!this.classList.contains(cls)) return false;
      }
      return true;
    });
  }
  closest(sel) {
    for (let n = this; n; n = n.parentNode) if (n.matches && n.matches(sel)) return n;
    return null;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  querySelectorAll(sel) {
    sweep.queries++;
    if (this._html && /<(strong|table|h2|code)\b/.test(this._html)) sweep.sawRenderedContent = true;
    const out = [];
    for (const child of this.children) {
      if (child.matches && child.matches(sel)) out.push(child);
      if (typeof child.querySelectorAll === "function") out.push(...child.querySelectorAll(sel));
    }
    return out;
  }
  scrollIntoView() {}
  addEventListener() {}
  removeEventListener() {}
  focus() {}
  blur() {}
}

// A requested asset is a request the server answers with a file or a 404, and
// the renderer waits on both: its chain resolves on load and rejects on
// error, so the stub has to fire one of them or the thing under test hangs.
function serve(n) {
  if (n.dataset.served) return;
  n.dataset.served = "1";
  const url = n.tagName === "SCRIPT" ? n.src : n.href;
  const file = path.join(docRoot, String(url).replace(/^\/+/, "").split("?")[0]);
  if (!fs.existsSync(file)) {
    failures.push("the site serves no " + url);
    if (typeof n.onerror === "function") n.onerror(new Error(url));
    return;
  }
  if (n.tagName !== "SCRIPT") {
    if (typeof n.onload === "function") n.onload();
    return;
  }
  setTimeout(() => {
    try {
      (0, eval)(fs.readFileSync(file, "utf8"));
      if (typeof n.onload === "function") n.onload();
    } catch (e) {
      failures.push(url + ": " + String((e && e.message) || e));
      if (typeof n.onerror === "function") n.onerror(new Error(url));
    }
  }, 0);
}

const docEl = new El("html");
docEl.setAttribute("data-theme", "ember");
const headEl = new El("head");
const bodyEl = new El("body");
const doc = {
  documentElement: docEl,
  head: headEl,
  body: bodyEl,
  createElement: (t) => new El(t),
  createTextNode: (t) => {
    const node = new El("#text");
    node._text = String(t);
    return node;
  },
  getElementById: (id) => byId.get(String(id)) || null,
  getElementsByTagName: (tag) => {
    const want = String(tag).toUpperCase();
    const found = [];
    const walk = (node) => {
      if (typeof node.tagName === "string" && node.tagName === want) found.push(node);
      for (const child of node.children || []) walk(child);
    };
    walk(headEl);
    walk(bodyEl);
    return found;
  },
  querySelector: (sel) => {
    sweep.queries++;
    if (sel.startsWith("#")) return byId.get(sel.slice(1)) || null;
    if (sel === 'link[href$="content-theme/dark.css"]') return byId.get("darkThemeLink") || null;
    return null;
  },
  querySelectorAll: () => { sweep.queries++; return []; },
  addEventListener() {},
  removeEventListener() {},
};

globalThis.document = doc;
globalThis.self = globalThis;
globalThis.window = globalThis;
globalThis.localStorage = {getItem: () => null, setItem() {}, removeItem() {}};
globalThis.CustomEvent = class { constructor(t, o) { this.type = t; this.detail = o && o.detail; } };
globalThis.getComputedStyle = () => ({
  paddingTop: "0px", paddingBottom: "0px", borderTopWidth: "0px", borderBottomWidth: "0px",
  lineHeight: "22px", fontSize: "16px",
});
globalThis.fetch = async (url) => { requested.push(String(url)); return {ok: false, status: 404}; };
globalThis.matchMedia = () => ({matches: false, addEventListener() {}, addListener() {}});

// The vendored tree, evaluated for real: the engine, the renderer, the bridge.
const read = (rel) => fs.readFileSync(path.join(docRoot, rel), "utf8");
vm.runInThisContext(read("vendor/vditor/dist/js/lute/lute.min.js"));
if (typeof globalThis.Lute === "undefined") throw new Error("the vendored engine never exposed Lute");
vm.runInThisContext(read("vendor/vditor/dist/index.min.js"));
if (!globalThis.Vditor || typeof globalThis.Vditor.preview !== "function") {
  throw new Error("the vendored Vditor never exposed preview");
}
vm.runInThisContext(read("md.js"));
if (typeof globalThis.renderMarkdown !== "function") throw new Error("md.js exposed no renderMarkdown");

const settle = () => new Promise((r) => setTimeout(r, 2500));

async function main() {
  // What the page's own preload asks for, before any render: the engine's own
  // path, which is the path index.html says it is.
  // The assets index.html itself declares, in the order the page loads them:
  // the engine's preload and the code colours. They go in as real elements, so
  // the renderer sees the page the browser sees — and so a preload the page
  // forgot to ship, or one that 404s, shows up here.
  const markup = read("index.html");
  const declared = [];
  const tagRe = /<(script|link)\b([^>]*)>/g;
  let tag;
  while ((tag = tagRe.exec(markup))) {
    const src = /\b(?:src|href)="([^"]+)"/.exec(tag[2]);
    if (!src || !src[1].startsWith("/vendor/vditor/")) continue;
    const node = new El(tag[1]);
    const id = /\bid="([^"]+)"/.exec(tag[2]);
    if (id) node.setAttribute("id", id[1]);
    if (tag[1] === "script") node.src = src[1];
    else {
      node.setAttribute("rel", "stylesheet");
      node.href = src[1];
    }
    headEl.appendChild(node);
    declared.push(src[1]);
  }

  // A rendered block: heading, emphasis, table. The renderer writes the
  // element asynchronously, so anything asserted before it settles is a lie.
  const plain = "## Answer\n\nThe gate is **closed**.\n\n| tool | ran |\n| --- | --- |\n| task_new | yes |\n";
  const plainEl = new El("div");
  const untouched = plainEl.innerHTML;
  globalThis.renderMarkdown(plainEl, plain);
  const atCall = plainEl.innerHTML;
  await settle();
  const rendered = plainEl.innerHTML;
  // Not "a table is somewhere in the box": a table is in the box whether or
  // not the wrapping pass ever ran. The design's promise — a wide table
  // scrolls inside its own box and never drags the page sideways — is a fact
  // about the table's parent, so that is what is asked about.
  const tableNode = plainEl.querySelector("table");
  const tableWrapped = !!tableNode && !!tableNode.parentNode &&
    tableNode.parentNode.classList.contains("md-table-wrap");

  // The same text rendered again — which is what every streaming delta asks
  // for, because the transcript rebuilds every settled message through this
  // door with unchanged words. The render cache owes a synchronous paint
  // with no second trip through the engine, wrappers and all.
  const repeatEl = new El("div");
  const askedBeforeRepeat = requested.length;
  globalThis.renderMarkdown(repeatEl, plain);
  const repeatAtCall = repeatEl.innerHTML;
  await settle();
  const repeatRendered = repeatEl.innerHTML;
  const repeatTable = repeatEl.querySelector("table");

  // The hostile fixture, through the same door the transcript uses.
  const hostileEl = new El("div");
  const beforeSweep = sweep.removals;
  globalThis.renderMarkdown(hostileEl, read("fixtures/markdown-xss.md"));
  await settle();
  const safe = hostileEl.innerHTML;
  // What the second pass took out of the hostile render: under a sweep chained on the
  // render it is the banned tags Lute left inert; under a synchronous sweep it
  // is nothing, because the box was still empty when it ran.
  const sweptAway = sweep.removals - beforeSweep;

  // The code colours follow the colour theme: Vditor loads its highlight
  // stylesheet once and only looks the id up afterwards, so the page has to
  // move the link itself.
  const codeLink = byId.get("vditorHljsStyle");
  if (!codeLink) failures.push("no highlight stylesheet link reached the page");
  globalThis.setMarkdownTheme("monokai");
  const monokaiHref = codeLink ? codeLink.getAttribute("href") : "";
  globalThis.setMarkdownTheme("ember");
  const emberHref = codeLink ? codeLink.getAttribute("href") : "";

  // A renderer that never answers must still give up the words.
  globalThis.Vditor = {preview: () => Promise.reject(new Error("renderer down"))};
  const fallbackEl = new El("div");
  globalThis.renderMarkdown(fallbackEl, "raw **text**");
  await settle();

  process.stdout.write(JSON.stringify({
    failures,
    requested,
    declared,
    preloadedPath: requested.includes("/vendor/vditor/dist/js/lute/lute.min.js"),
    engineFetchedBy: requested.filter((u) => u.includes("lute.min.js")).length,
    doubleDist: requested.filter((u) => u.includes("/dist/dist/")),
    offOrigin: requested.filter((u) => /^https?:|^\/\//.test(u)),
    wroteNothingAtCallTime: atCall === untouched,
    renderedHeading: /<h2/.test(rendered),
    renderedStrong: /<strong/.test(rendered),
    renderedTable: tableWrapped,
    repeatPaintedAtCall: /<h2/.test(repeatAtCall) && /<table/.test(repeatAtCall),
    repeatMatchesFirst: repeatRendered === rendered,
    repeatAskedNothingNew: requested.length === askedBeforeRepeat,
    repeatTableWrapped: !!repeatTable && !!repeatTable.parentNode &&
      repeatTable.parentNode.classList.contains("md-table-wrap"),
    sweptRenderedContent: sweep.sawRenderedContent,
    sweptAway,
    safeRendered: safe.length > 0,
    noScriptTag: !/<script/i.test(safe),
    noLiveEventHandler: !/<[a-z][^>]*\s(onerror|onload|onmouseover|onfocus|ontoggle)\s*=/i.test(safe),
    noJavaScriptUrl: !/(href|src|action|background)\s*=\s*["']?\s*javascript:/i.test(safe),
    noIframe: !/<iframe/i.test(safe),
    noForm: !/<form/i.test(safe),
    monokaiHref,
    emberHref,
    fallbackKeptTheWords: fallbackEl.textContent === "raw **text**",
  }));
}

main().catch((e) => {
  process.stdout.write(JSON.stringify({error: String((e && e.stack) || e)}));
  process.exitCode = 1;
});
`

// stageSite copies the embedded site to disk. The renderer fetches its parts
// by URL, so the tree it runs against has to be the tree that ships, with
// nothing added to it and nothing missing from it.
func stageSite(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "web")
	err := fs.WalkDir(webFS, "web", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dest := filepath.Join(root, strings.TrimPrefix(path, "web"))
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		body, err := fs.ReadFile(webFS, path)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, body, 0o600)
	})
	if err != nil {
		t.Fatalf("stage the site for the bridge: %v", err)
	}
	return root
}

// markdownBridgeVerdict is what the harness reports, in the order it earns it.
type markdownBridgeVerdict struct {
	Error         string   `json:"error"`
	Failures      []string `json:"failures"`
	Declared      []string `json:"declared"`
	Requested     []string `json:"requested"`
	Preloaded     bool     `json:"preloadedPath"`
	EngineFetched int      `json:"engineFetchedBy"`
	DoubleDist    []string `json:"doubleDist"`
	OffOrigin     []string `json:"offOrigin"`
	AtCallTime    bool     `json:"wroteNothingAtCallTime"`
	Heading       bool     `json:"renderedHeading"`
	Strong        bool     `json:"renderedStrong"`
	Table         bool     `json:"renderedTable"`
	RepeatPainted bool     `json:"repeatPaintedAtCall"`
	RepeatMatches bool     `json:"repeatMatchesFirst"`
	RepeatAsked   bool     `json:"repeatAskedNothingNew"`
	RepeatTable   bool     `json:"repeatTableWrapped"`
	SweptContent  bool     `json:"sweptRenderedContent"`
	SweptAway     int      `json:"sweptAway"`
	SafeRendered  bool     `json:"safeRendered"`
	NoScript      bool     `json:"noScriptTag"`
	NoHandler     bool     `json:"noLiveEventHandler"`
	NoJavaURL     bool     `json:"noJavaScriptUrl"`
	NoIframe      bool     `json:"noIframe"`
	NoForm        bool     `json:"noForm"`
	MonokaiHref   string   `json:"monokaiHref"`
	EmberHref     string   `json:"emberHref"`
	Fallback      bool     `json:"fallbackKeptTheWords"`
}

func TestMarkdownBridgeRendersAndAsksOnlyForItsOwnFiles(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the markdown bridge runs through Node's script runner")
	}
	site := stageSite(t)
	harness := filepath.Join(t.TempDir(), "bridge.cjs")
	if err := os.WriteFile(harness, []byte(markdownBridgeHarness), 0o600); err != nil {
		t.Fatalf("stage the bridge harness: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, harness, site).CombinedOutput()
	if err != nil {
		t.Fatalf("the markdown bridge failed under Node: %v\n%s", err, out)
	}
	var got markdownBridgeVerdict
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("the bridge harness output is not the JSON it promises: %v\n%s", err, out)
	}
	if got.Error != "" {
		t.Fatalf("the bridge harness gave up: %s", got.Error)
	}

	// Every file the page declares and every file the renderer reaches for at
	// runtime has to be in the tree. This clause is the doubled /dist, the
	// missing i18n bundle, the renamed icon set — anything that would leave a
	// transcript half-drawn on a phone.
	if len(got.Failures) > 0 {
		t.Errorf("the page asked for files it does not ship:\n  %s", strings.Join(got.Failures, "\n  "))
	}
	if len(got.DoubleDist) > 0 {
		t.Errorf("these URLs carry a doubled /dist — cdn + \"/dist\" where the cdn is already the dist "+
			"directory: %s", strings.Join(got.DoubleDist, ", "))
	}
	if len(got.OffOrigin) > 0 {
		t.Errorf("the page reached outside its own origin for %s: a phone on a network of someone "+
			"else's choosing renders whatever a stranger answers with", strings.Join(got.OffOrigin, ", "))
	}
	for _, want := range []string{
		"/vendor/vditor/dist/index.css",
		"/vendor/vditor/dist/js/lute/lute.min.js",
		"/vendor/vditor/dist/index.min.js",
	} {
		if !strings.Contains(strings.Join(got.Declared, " "), want) {
			t.Errorf("index.html declares no %s, so the harness never loaded what the page loads", want)
		}
	}
	if !got.Preloaded {
		t.Error("the engine the page preloads is not the path Vditor builds for itself")
	}
	if got.EngineFetched != 1 {
		t.Errorf("the parsing engine was fetched %d times: the preload and the renderer must agree on "+
			"one request under one id, or the page downloads its own parser twice", got.EngineFetched)
	}

	// The render. Asserting the empty start is what makes the next three lines
	// mean "the asynchronous write happened" rather than "there was something
	// in the box all along".
	if !got.AtCallTime {
		t.Error("the element held markup the moment renderMarkdown returned: this is not the " +
			"asynchronous render the sanitizer sweep is chained on")
	}
	for _, part := range []struct {
		name string
		ok   bool
	}{{"heading", got.Heading}, {"emphasis", got.Strong}} {
		if !part.ok {
			t.Errorf("the renderer never wrote its %s: the block stayed the text it was handed", part.name)
		}
	}
	if !got.Table {
		t.Error("the rendered table has no .md-table-wrap parent: the scroll box that keeps a wide " +
			"table inside its message is never applied, so the page scrolls sideways for it")
	}

	// A streaming delta rebuilds the transcript, and every settled message
	// comes back through this door with unchanged words. The render cache is
	// what keeps that from re-running the whole engine on every settled block
	// for every arriving character — a hit paints synchronously, identically,
	// wrappers and all, and asks the server for nothing.
	if !got.RepeatPainted {
		t.Error("the second render of the same text waited on the renderer: every streaming delta " +
			"re-parses, re-highlights and re-diagrams every settled message")
	}
	if !got.RepeatMatches {
		t.Error("the render cache did not reproduce the markup the first render wrote")
	}
	if !got.RepeatAsked {
		t.Error("rendering cached text asked the server for files: a cache hit fetches nothing")
	}
	if !got.RepeatTable {
		t.Error("the cached repaint lost the table's .md-table-wrap scroll box")
	}
	if !got.SweptContent {
		t.Error("the second sanitizer sweep saw no rendered content: it is running against an empty " +
			"element, which is the synchronous sweep coming back")
	}
	// Counted, not hoped for: the sweep is what takes the banned tags out. A
	// sweep chained on the render removes them; a sweep on the line after the
	// call removes nothing, because nothing is there yet.
	if got.SweptAway == 0 {
		t.Error("the second sanitizer sweep removed nothing from the hostile render: it ran before the " +
			"renderer wrote the element")
	}

	// The hostile fixture through the same door the transcript uses. Lute's
	// sanitizer takes the live handlers and the scripting URLs; defang takes
	// the tags Lute leaves inert. Neither is trusted alone, and this is where
	// that is shown on the HTML a page would actually hold.
	if !got.SafeRendered {
		t.Error("the hostile fixture rendered to nothing: the words a person typed are missing")
	}
	for _, kept := range []struct {
		name string
		ok   bool
	}{{"a script tag", got.NoScript}, {"a live event handler", got.NoHandler},
		{"a javascript: URL", got.NoJavaURL}, {"an iframe", got.NoIframe}, {"a form", got.NoForm}} {
		if !kept.ok {
			t.Errorf("the rendered transcript still holds %s", kept.name)
		}
	}

	// The code colours follow the page theme. Vditor loads its highlight
	// stylesheet once and afterwards only looks the link up by id, so moving
	// that link is the page's job: nobody else will do it on a theme switch.
	if !strings.HasSuffix(got.MonokaiHref, "/styles/monokai.css") {
		t.Errorf("under monokai the code stylesheet is %q: the switch left the previous theme's colours up",
			got.MonokaiHref)
	}
	if !strings.HasSuffix(got.EmberHref, "/styles/native.css") {
		t.Errorf("back under ember the code stylesheet is %q", got.EmberHref)
	}

	// And the door that does not depend on the renderer answering at all.
	if !got.Fallback {
		t.Error("a renderer that rejected left no text behind")
	}
}
