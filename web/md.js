/* md.js — the page's one markdown door.

   The transcript renders model prose through Vditor, vendored under
   web/vendor/vditor at the version mockups/vendor/fetch.sh pins (3.10.4).
   This file is first-party code and obeys the app's rules: it never assigns
   a node's markup property itself — it hands the raw text to Vditor.preview,
   which renders with Lute's sanitizer on, and every node it adds to a
   rendered block (table wrappers) is built with createElement and
   textContent.

   It loads as a classic deferred script before the app module, and its whole
   contract is one global: window.renderMarkdown(el, text). Where Vditor is
   missing — the Node harnesses that run app.js load only app.js — the app
   falls back to textContent on its own and never calls in here. */

(function () {
  "use strict";

  // The package root of the vendored tree, served from web/vendor/vditor.
  // Vditor builds every runtime URL as cdn + "/dist/..." — the lute engine,
  // the i18n bundle, the icons, the highlight theme, KaTeX, mermaid — so
  // this string carries no "/dist" of its own; adding it asks the server for
  // /vendor/vditor/dist/dist/... and every one of those fetches 404s. The
  // tree mirrors the npm package, so bumping Vditor means re-vendoring and
  // changing this one string.
  const vditorCdn = "/vendor/vditor";

  // The two highlight themes the vendored subset carries, one per colour
  // theme: ember's code wells are dark on warm black (native), monokai's
  // match the class names it is named for. Colour only — which theme is
  // picked never changes a box.
  const hljsStyles = {ember: "native", monokai: "monokai"};

  // The id Vditor's own addStyle gives the highlight stylesheet, and the id
  // it then looks the link up by: once a link of that id exists, Vditor never
  // loads another. The page claims it first (index.html ships ember's file
  // under this id) and moves it when the theme changes, which is the only way
  // a theme switch repaints code that is already on screen.
  const hljsStyleId = "vditorHljsStyle";

  function applyHighlightTheme(name) {
    const style = hljsStyles[name] || hljsStyles.ember;
    const href = vditorCdn + "/dist/js/highlight.js/styles/" + style + ".css";
    let link = document.getElementById(hljsStyleId);
    if (!link) {
      link = document.createElement("link");
      link.id = hljsStyleId;
      link.rel = "stylesheet";
      link.type = "text/css";
      (document.head || document.body).appendChild(link);
    }
    if (link.getAttribute("href") !== href) link.setAttribute("href", href);
    return style;
  }

  // The options handed to Vditor.preview for every transcript block. The
  // app is dark on both themes, math is KaTeX (the engine fetch.sh vendored,
  // and the one that needs no multi-megabyte MathJax runtime), and markdown
  // sanitize is true: Lute drops scripts, live event handlers, and dangerous
  // URLs before the HTML ever reaches the DOM. The Go test
  // TestMarkdownSanitizerStripsModelAuthoredHandlers feeds this very option
  // object's sanitize flag through the very lute binary shipped in
  // web/vendor and judges the output for a fixture of hostile payloads.
  function vdOptions() {
    const theme = document.documentElement.getAttribute("data-theme");
    return {
      cdn: vditorCdn,
      mode: "dark",
      theme: "dark",
      lang: "en_US",
      icon: "material",
      hljs: {
        enable: true,
        style: applyHighlightTheme(theme),
        lineNumber: false,
        defaultLang: "text",
      },
      markdown: {
        sanitize: true,
        autoSpace: true,
        codeBlockPreview: true,
        fixTermTypo: false,
        footnotes: true,
        linkDef: true,
        mathBlockPrefix: "$$",
        toc: false,
      },
      math: {
        engine: "KaTeX",
        inlineDigit: false,
        mathJaxOptions: {},
      },
      mermaid: {
        theme: "dark",
      },
      preview: {
        actions: ["copy"],
        hljsDefaultLang: "text",
        maxWidth: 900,
      },
    };
  }

  // Vditor's own mermaid pass initializes Mermaid with
  // securityLevel:"loose" and flowchart:{htmlLabels:true} — HTML node
  // labels, which is a second injection surface beside markdown and the
  // one the sanitizer does not cover. The mockups' design draws flow
  // labels as plain SVG text, so this is where the app bends the vendor:
  // window.mermaid is intercepted as the lazy vendor script assigns it,
  // and its initialize is wrapped to force strict security and
  // htmlLabels:false no matter what the vendor asks for afterwards.
  (function guardMermaid() {
    let target = null;
    try {
      Object.defineProperty(window, "mermaid", {
        configurable: true,
        get: function () {
          return target;
        },
        set: function (value) {
          target = value;
          if (value && typeof value.initialize === "function") {
            const real = value.initialize.bind(value);
            value.initialize = function (config) {
              const forced = config || {};
              forced.securityLevel = "strict";
              forced.flowchart = Object.assign({}, forced.flowchart, {
                htmlLabels: false,
              });
              return real(forced);
            };
          }
        },
      });
    } catch (err) {
      // A browser that refuses the property is a browser without mermaid
      // diagrams here; nothing renders unsanitized either way.
    }
  })();

  // Lute's sanitizer drops scripts and live event handlers, but it leaves
  // behind a residue that is not prose: an empty iframe, a body tag, a
  // javascript: value resting inert in an action or background attribute
  // until some submit, click or old-engine quirk gives it meaning. A second
  // sweep walks the rendered subtree and removes it: whole tags that were
  // never prose to begin with, and any attribute that starts with on or
  // holds a scripting URL. Every removal is a DOM call; nothing is built
  // from markup, so the sweep itself obeys the app's one rule.
  // Buttons and inputs stay off this list: the renderer's own copy affordance
  // is one, and a control with no form and no handler behind it is decoration,
  // not a payload. Everything here either fetches, frames, styles the page, or
  // submits somewhere.
  const bannedTags = "script, iframe, object, embed, form, body, link, style, base, meta";

  function defang(el) {
    for (const node of el.querySelectorAll(bannedTags)) {
      node.remove();
    }
    for (const node of el.querySelectorAll("*")) {
      for (const attr of Array.from(node.attributes || [])) {
        const name = attr.name.toLowerCase();
        const value = String(attr.value).replace(/[\s\u0000-\u001f]+/g, "").toLowerCase();
        if (
          name.startsWith("on") ||
          value.startsWith("javascript:") ||
          value.startsWith("vbscript:") ||
          value.startsWith("data:text/html")
        ) {
          node.removeAttribute(attr.name);
        }
      }
    }
  }

  // Tables and diagrams are wide; the page must never scroll sideways for
  // one, so each table rides a block that scrolls inside the message and
  // each mermaid box gets the class the sheet scrolls by. Built with DOM
  // calls only: this is first-party code under the markup-assignment ban
  // scripts/check holds over web/.
  function wrapWideBlocks(el) {
    const tables = el.querySelectorAll("table");
    for (const table of tables) {
      if (table.parentElement && table.parentElement.classList.contains("md-table-wrap")) {
        continue;
      }
      const wrap = document.createElement("div");
      wrap.className = "md-table-wrap";
      if (table.parentElement) {
        table.parentElement.insertBefore(wrap, table);
      }
      wrap.appendChild(table);
    }
    for (const box of el.querySelectorAll(".mermaid")) {
      box.classList.add("md-mermaid");
    }
  }

  // The transcript is rebuilt whole on every streaming delta, and every
  // settled message in it comes back through this door with the very same
  // text. Re-rendering those through Vditor would re-run Lute, highlight.js
  // and mermaid per delta just to produce the same markup again — real CPU
  // on a phone, for a picture the page already drew. So the first render of
  // a text pays for Vditor and its swept children are remembered, and every
  // later render of the identical text clones them.
  //
  // A clone carries attributes but not listeners, which is exactly right
  // here: the sweep has just stripped every handler the renderer left behind,
  // so cached markup and freshly rendered markup behave the same — which is
  // to say, not at all. Colour is not baked in either: hljs emits class
  // names and the theme's stylesheet paints them, so a theme switch repaints
  // cloned blocks with the rest of the page. The cache holds a couple of
  // hundred blocks and forgets the oldest; long transcripts stay fast without
  // the page holding every word it ever drew.
  const renderCacheLimit = 200;
  const renderCache = new Map(); // source text -> the swept children of its first render

  function remember(text, el) {
    if (renderCache.has(text)) return;
    if (renderCache.size >= renderCacheLimit) {
      // A Map iterates in insertion order, so the first key is the block
      // this page has been longest without asking for.
      const oldest = renderCache.keys().next();
      if (!oldest.done) renderCache.delete(oldest.value);
    }
    renderCache.set(text, Array.from(el.children));
  }

  function paintFromCache(el, children) {
    el.classList.add("md-body");
    // Vditor adds its own reset class to every element it paints, and the
    // sheet hangs its typography on .md-body.vditor-reset together. A clone
    // arrives at an element that has never met Vditor, so the class goes on
    // here — for the cache to skip the renderer and not the renderer's look.
    el.classList.add("vditor-reset");
    el.textContent = "";
    for (const node of children) el.appendChild(node.cloneNode(true));
  }

  // The one entry point: render text into el, skipping work when el already
  // holds exactly that text, and serving text this door has already rendered
  // from the cache. The app's streaming path calls on every delta, and both
  // checks are what keep a re-render of settled prose free.
  //
  // Vditor.preview is asynchronous: it fetches the lute engine, then parses,
  // then writes the block's markup. So the sweep and the table wrappers hang
  // on that promise — run before it settles and they walk an empty node, the
  // sanitizer's work is unbent and no table gets its scroll box. Each branch
  // checks the text is still the one el was asked to hold, because a streaming
  // block is re-rendered while an earlier render is still in flight.
  function renderMarkdown(el, text) {
    if (el.dataset.md === text) return;
    el.dataset.md = text;
    const cached = renderCache.get(text);
    if (cached) {
      paintFromCache(el, cached);
      return;
    }
    if (window.Vditor && typeof window.Vditor.preview === "function") {
      el.classList.add("md-body");
      const stillThisRender = function () {
        return el.dataset.md === text;
      };
      try {
        const rendered = window.Vditor.preview(el, text, vdOptions());
        if (rendered && typeof rendered.then === "function") {
          rendered.then(
            function () {
              if (!stillThisRender()) return;
              defang(el);
              wrapWideBlocks(el);
              remember(text, el);
            },
            function () {
              if (!stillThisRender()) return;
              el.textContent = text;
            },
          );
          return;
        }
        // A Vditor that rendered synchronously still gets swept.
        defang(el);
        wrapWideBlocks(el);
        remember(text, el);
        return;
      } catch (err) {
        // A renderer that throws must not eat the message: the text itself
        // is still worth reading, unstyled.
      }
    }
    el.textContent = text;
  }

  window.renderMarkdown = renderMarkdown;
  // The other half of the contract: the app flips <html>'s data-theme and
  // tells this file, which moves the code stylesheet Vditor will not load
  // twice. Takes a theme name, returns the highlight style it settled on.
  window.setMarkdownTheme = applyHighlightTheme;
})();
