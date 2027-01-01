# hub UI — mockups

Three takes on the same screen: a drawer of machines and chats, one chat, and a composer that
sends to `pi`. They exist to settle the design before any of it is real — there is no transport,
no session store and no pi behind them.

**`c-ember-drawer.html` is the one that was chosen.** It is the reference for the UI work; A and B
are kept because they are how the choice was made.

    index.html            the three, with what differs
    a-graphite-drawer.html   quiet and neutral; no renderer vendored — the plain baseline
    b-slate-drawer.html      soft and carded; A's header with a model:effort pill
    c-ember-drawer.html      dense and technical — the chosen design
    probe-mobile.html        a bare composer bar with a readout of the browser's viewport numbers

## Viewing them

Serve the directory; do not open the files directly.

    cd mockups && python3 -m http.server 8098

Vditor loads markdown-it, mermaid, KaTeX and highlight.js out of `vendor/vditor/dist` at runtime,
and `file://` blocks those fetches — from a file the chat pane comes up half-rendered, which looks
like a bug in the mockup and is not one.

The renderer is not committed (21MB of dist). Fetch the exact version with:

    ./vendor/fetch.sh

## What is already decided in the markup

- **Drawer, not a rail:** hamburger slides over the chat; machines are collapsible nodes with their
  chats indented. Above 900px it becomes a permanent rail. Close by ✕, by the scrim, or by swiping
  right.
- **Composer:** one line, growing to five, then scrolling. Enter inserts a newline — the button is
  the only submit, plus ⌘/Ctrl+Enter for keyboards. While the message is one line the send button
  shares the field's edge as a single shape; when it wraps, the button takes its own full-width row
  under the field. An empty box dims the button and the chevron together.
- **Two dispositions, pi's words:** `send` (injects between model turns) and `follow-up` (delivered
  when the turn is finished). They only differ while a turn is running, so the split button exists
  only then.
- **Markdown is rendered, never trusted:** Vditor sanitises, and a model-authored `onerror`/`onload`
  never reaches the DOM. Tables scroll sideways; fenced code scrolls rather than wraps; diagrams are
  mermaid; math is KaTeX.
- **Offline is read-only:** an unreachable machine still lists its chats from the hub's mirror, with
  a banner, and the composer is disabled — never a queued message that pretends to be waiting.

## Themes

Two, and the contract is an attribute — no picker, no stored preference, nothing on the server:

    <html data-theme="ember">    the default; no attribute means this
    <html data-theme="monokai">  the second

`?theme=monokai` on the URL sets it, so a theme can be looked at before there is any interface for
choosing one. That query parameter is a preview hook, not a feature.

**A theme changes colour and nothing else.** Every palette value is a custom property on `:root`;
`--r`, `--tap` and `--mono` — radius, tap target, type — sit in a separate `:root` block outside the
themes, so shape cannot drift with a palette even by accident. Components take their colours from
tokens (`--code-bg`, `--code-text`, `--text-strong` included), and the rule for a third theme is one
block of colours.

Monokai also brings its own code tokens, because syntax colour is part of a palette: pink keywords,
yellow strings, purple numbers, green functions, cyan types. Ember keeps Vditor's native theme, which
is the one that was reviewed.

## Things that cost time, written down so they cost it once

- `body.menu` collided with a `.menu` dropdown: opening the drawer set `display:none` on `<body>` and
  the whole page went black. Namespace state classes.
- A `textarea` with `height: 1.45em` under `border-box` has ~5px of content box: the glyphs get
  sliced. The height must include the padding.
- `align-items: stretch` in a flex row overrides a textarea's own height. A grid row does not.
- `calc(100dvh - Npx)` plus a sticky composer puts the composer under the fold on a phone. A flex
  column with `min-height: 0` on the scrolling pane cannot.
- DOMPurify removes `<style>` and `<foreignObject>` from SVG, so mermaid labels vanish unless labels
  are SVG text (`htmlLabels: false`) and the theme comes from your own CSS.
- Vditor adds `vditor-reset` to the element you hand it, so its overrides are `.md.vditor-reset`, not
  descendants. Its copy button holds a `<textarea>` that becomes visible under a custom `pre`.
- A literal `</script>` inside a `<script type="text/markdown">` block ends the block early; the rest
  of the sample becomes page text.
