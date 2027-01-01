/* md.js — the page's one markdown door.

   The transcript renders model prose through Vditor, vendored under
   /vendor/vditor/dist at the version mockups/vendor/fetch.sh pins (3.10.4).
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

  // The version vendored under /vendor/vditor/dist; the tree mirrors the
  // npm package (assets load from cdn + "/dist/..."), so bumping Vditor
  // means re-vendoring and changing this one string.
  const vditorCdn = "/vendor/vditor/dist";

  // The options handed to Vditor.preview for every transcript block. The
  // app is dark on both themes, math is KaTeX (the engine fetch.sh vendored,
  // and the one that needs no multi-megabyte MathJax runtime), and markdown
  // sanitize is true: Lute drops scripts, live event handlers, and dangerous
  // URLs before the HTML ever reaches the DOM. The Go test
  // TestMarkdownSanitizerStripsModelAuthoredHandlers feeds this very option
  // object's sanitize flag through the very lute binary shipped in
  // web/vendor and judges the output for a fixture of hostile payloads.
  function vdOptions() {
    return {
      cdn: vditorCdn,
      mode: "dark",
      theme: "dark",
      lang: "en_US",
      icon: "material",
      hljs: {
        enable: true,
        style: "github",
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

  // The one entry point: render text into el, skipping work when el already
  // holds exactly that text. The app's streaming path calls on every delta;
  // the equality check keeps a re-render of settled prose free.
  function renderMarkdown(el, text) {
    if (el.dataset.md === text) return;
    el.dataset.md = text;
    if (window.Vditor && typeof window.Vditor.preview === "function") {
      el.classList.add("md-body");
      try {
        window.Vditor.preview(el, text, vdOptions());
        defang(el);
        wrapWideBlocks(el);
        return;
      } catch (err) {
        // A renderer that throws must not eat the message: the text itself
        // is still worth reading, unstyled.
      }
    }
    el.textContent = text;
  }

  window.renderMarkdown = renderMarkdown;
})();
