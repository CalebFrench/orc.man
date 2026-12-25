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

// TestConversationListHasADeleteControl pins the delete onto the list in the shape
// the ticket demands: every row carries its own control, the control is a real
// button beside the chip and never the chip itself (clicking a conversation opens
// it — that must stay true), it asks with window.confirm before anything is sent,
// because the server keeps nothing, and a success is answered on the screen
// without a reload. Deleting the conversation on screen clears the transcript and
// goes through newConversation, the "new" control's own path, and only after the
// screen and localStorage have let go of the dead id — a stored id pointing at a
// deleted conversation must not come back on the next load.
//
// Read from the shipped source, as the other page rules here are: the gate's
// toolchain is Go alone.
func TestConversationListHasADeleteControl(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	render := jsFunctionBody(t, app, "renderConversations")
	wantIn(t, "renderConversations", render,
		`tab.addEventListener("click", () => selectConversation(row.id))`, // the chip still opens
		`del.className = "conversation-delete"`,                           // its own control, its own class
		`del.addEventListener("click", () => deleteConversation(row.id))`, // and only it deletes
		`aria-label`, // and a screen reader learns which conversation it names
	)
	if strings.Contains(render, `del.addEventListener("click", () => selectConversation`) {
		t.Error("the delete control selects the conversation; it must only delete")
	}
	if got := strings.Count(render, `createElement("button")`); got < 2 {
		t.Errorf("renderConversations makes %d button(s) per row, want two: the chip and its delete", got)
	}

	del := jsFunctionBody(t, app, "deleteConversation")
	wantIn(t, "deleteConversation", del,
		`window.confirm(`, // the ask comes first: there is no undo
		`api("DELETE", "/v1/conversations/" + encodeURIComponent(id))`, // the endpoint, id quoted
		`state.conversations = state.conversations.filter(`,            // the row leaves the list data
		`catch`,                // and a refusal is said, not swallowed
		`state.failure =`,      // said in the transcript,
		`loadConversations();`, // with the list re-read against the store.
	)
	if confirmed, asked := strings.Index(del, "window.confirm("), strings.Index(del, `api("DELETE"`); confirmed < 0 || asked < 0 || confirmed > asked {
		t.Error("deleteConversation asks the person after, or without, sending the DELETE; the confirmation " +
			"must come before the request, because nothing on the server can undo it")
	}

	// The current-conversation path: let go of the dead id — screen and stored —
	// before the new conversation is opened, so neither a slow create nor a reload
	// can show or resume a conversation that no longer exists.
	cleared, stored, opened := strings.Index(del, `state.id = ""`), strings.Index(del, "localStorage.removeItem"), strings.Index(del, "await newConversation")
	if cleared < 0 || stored < 0 || opened < 0 {
		t.Errorf("deleteConversation must clear state.id, drop the stored id and await newConversation, got %d/%d/%d",
			cleared, stored, opened)
	} else if !(cleared < opened && stored < opened) {
		t.Error("deleteConversation opens the replacement before the dead id is let go; the transcript " +
			"or localStorage could keep a conversation that was just destroyed")
	}

	// The control is styled, not merely present: the same focus idiom every other
	// button on the page has, from the shared button rules plus its own class.
	if css := readSiteFile(t, "web/app.css"); !strings.Contains(css, ".conversation-delete") {
		t.Error("app.css styles no .conversation-delete: an unstyled control beside a chip reads as part of it")
	}
}

// TestOfferIsOneBlockPerOfferID pins the rule that keeps a question off the screen
// twice. An offer is two entries — the choice that asks and the user entry whose
// answer_to names it — and the transcript on the model's side poses that question
// again inside ask_user's arguments, so a client that rendered one node per entry
// would say it twice. renderTranscript therefore files the entries by offer id before
// it makes a single node, draws the choice entry as its block, and draws the answer
// entry nowhere at all: it is the second half of that block. An answer naming no
// offer on screen keeps its own line, because text the store holds is never dropped
// for being unexpected.
func TestOfferIsOneBlockPerOfferID(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	render := jsFunctionBody(t, app, "renderTranscript")
	wantIn(t, "renderTranscript", render,
		"groupOffers(",                   // the filing happens before any node exists
		`entry.role === "choice"`,        // the offer is the block
		"offers.get(entry.answer_to)",    // and its answer belongs inside that block
		"group.offer",                    // skipped only when that block really is on the screen
		"continue",                       // so the answer produces no line of its own
		"renderEntry(entry, offers.get(", // the block is built with its group in hand
	)
	if strings.Contains(render, "map(renderEntry)") {
		t.Error("renderTranscript maps renderEntry over the entries, which is one node per entry " +
			"and an offer drawn twice")
	}

	wantIn(t, "groupOffers", jsFunctionBody(t, app, "groupOffers"),
		"new Map",                    // one entry per offer id, whatever the log's shape
		"entry.offer_id || entry.id", // filed by the offer's own id
		"entry.answer_to",            // with the answer found by the id it names
		"group.superseded =",         // and which question is live read off the same pass
	)

	// The prompt reaches the DOM exactly once per offer, whatever else the block holds.
	if n := strings.Count(jsFunctionBody(t, app, "renderOffer"), "offer.prompt"); n != 1 {
		t.Errorf("renderOffer reads offer.prompt %d times, want once: a block that quotes the "+
			"question twice is the duplicate this ticket refuses", n)
	}

	// renderEntry still owns every line, choice included, so the one place text meets
	// the document stays the one place it is.
	wantIn(t, "renderEntry", jsFunctionBody(t, app, "renderEntry"),
		`entry.role === "choice"`,
		"renderOffer(",
		"body.textContent",
	)

	if drew := strings.Index(jsFunctionBody(t, app, "render"), "renderTranscript("); drew < 0 {
		t.Error("render does not draw through renderTranscript, so the grouping the offer " +
			"block depends on is bypassed")
	}
}

// TestOfferButtonsAreRealAndAnsweredOnce is the click contract. Each option is a real
// <button type="button"> — Tab reaches it and Enter activates it without a handler
// inventing either — showing the name with the detail as its secondary line, and a
// click posts the answer exactly once: `answering` is claimed before the request goes
// out, so the second click finds one on its way and does nothing. What then appears is
// the entry the server returned, never a local guess: an answer this page invented
// would be a choice the log does not hold and the next projection would read as one.
func TestOfferButtonsAreRealAndAnsweredOnce(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	option := jsFunctionBody(t, app, "optionButton")
	wantIn(t, "optionButton", option,
		`document.createElement("button")`,
		`button.type = "button"`, // a submit button in the composer would be a send
		"option.name",
		"option.detail",
		".textContent =",
		"postAnswer(group.offer.offer_id, option.id)",
	)
	if strings.Contains(option, "addEventListener(") && !strings.Contains(option, `"click"`) {
		t.Error("optionButton listens to something other than click")
	}
	if strings.Contains(option, "preventDefault") {
		t.Error("optionButton interferes with the key defaults that make Enter activate a button")
	}

	answer := jsFunctionBody(t, app, "postAnswer")
	wantIn(t, "postAnswer", answer,
		"answering ||", // one answer on its way at a time
		"answering = offerID",
		`"/answers"`,
		"offer_id: offerID, option_id: optionID",
		"state.entries.push(out.entry)", // the store's entry, not an optimistic one
	)
	claimed, asked := strings.Index(answer, "answering = offerID"), strings.Index(answer, "await ")
	if asked >= 0 && claimed > asked {
		t.Error("postAnswer claims the in-flight flag after the request: two clicks could both post")
	}
	if strings.Contains(answer, "optimistic") || strings.Contains(answer, `role: "user", author: "app"`) {
		t.Error("postAnswer pushes a line of its own making alongside the entry the server returned")
	}
}

// TestAnsweringAnOfferNeverCallsTheModel is the half of the ticket the buttons must
// not get wrong. A source's offer with reply false ends at the record; an offer the
// model asked through its own ask_user waits for the person's next message too, which
// is when the completed pair goes back (stream-assistant-replies-7e8bc4e8). So the
// click path posts to /answers and to nothing else: no message post, no send(), and no
// turn marked in flight — no spinner, no guess, no silent send.
func TestAnsweringAnOfferNeverCallsTheModel(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	for _, name := range []string{"postAnswer", "redeliver"} {
		body := jsFunctionBody(t, app, name)
		for _, forbidden := range []string{"/messages", "send(", "state.sending = true", "state.streaming"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("%s mentions %q: answering is a record, not a turn, and the page must not "+
					"ask the model or pretend one is running", name, forbidden)
			}
		}
	}

	// And the answered block leaves nothing to click a second time: the store takes one
	// answer per offer, so a control that stayed would only earn a 409.
	render := jsFunctionBody(t, app, "renderOffer")
	answered := jsBranch(t, "renderOffer's answered branch", render, "if (group.answer) {")
	wantIn(t, "renderOffer's answered branch", answered, "pickedName(", `" — answered"`)
	if strings.Contains(answered, "optionButton(") {
		t.Error("the answered block still builds option buttons: an answered offer has no way to " +
			"change it and must not offer one")
	}
	if at := strings.Index(render, "optionButton("); at >= 0 && at < strings.Index(render, "} else {") {
		t.Error("renderOffer builds its buttons before the answered test, so an answered offer " +
			"would still show a row of them")
	}

	// The pick's name is read off the offer by option_id — the same read the server made
	// when it stored the answer — with the answer's own content behind it.
	wantIn(t, "pickedName", jsFunctionBody(t, app, "pickedName"),
		"group.answer.option_id",
		"group.answer.content",
	)
}

// TestSupersededOfferIsDimmedNotDismissed pins the difference between ignoring an offer
// and dismissing it. A replaced question stays on the screen, readable, saying a later
// question took its place, with its buttons disabled rather than absent — so the person
// can still read what was asked and sees that the answer is no longer reachable rather
// than hunting for buttons that vanished.
func TestSupersededOfferIsDimmedNotDismissed(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	css := readSiteFile(t, "web/app.css")

	render := jsFunctionBody(t, app, "renderOffer")
	wantIn(t, "renderOffer", render,
		`row.classList.add("offer--superseded")`,
		"replaced by a later question",
	)
	wantIn(t, "optionButton", jsFunctionBody(t, app, "optionButton"),
		"group.superseded", // the reason it is disabled
		"button.disabled = true",
	)
	// Which question is live is the store's answer read off meta, not an inference from
	// which entry came last: meta.live_offer is the one pointer the answer endpoint refuses
	// every other offer with, and it is the only one. The log carries no field naming what
	// replaced an offer — store.Entry has none and nothing in internal/ writes one — so a
	// block that consulted one would be reading a story the store does not tell, and going
	// quiet about it when the story turned out to be missing.
	group := jsFunctionBody(t, app, "groupOffers")
	wantIn(t, "groupOffers", group,
		"state.liveOffer",
		"group.superseded = !group.answer && id !== state.liveOffer",
	)
	if strings.Contains(group, "superseded_to") {
		t.Error("groupOffers reads a superseded_to field that no entry carries: liveness is " +
			"meta.live_offer, full stop")
	}
	if n := strings.Count(app, `state.liveOffer = (doc.meta && doc.meta.live_offer) || "";`); n < 3 {
		t.Errorf("app.js reads meta.live_offer %d time(s), want at least 3: the resume, the switch "+
			"and the re-read all open a conversation and all have to know which offer answers", n)
	}
	// Disabled, not absent: nothing in the block's button branch is conditioned on
	// superseded-ness, so a replaced offer builds its buttons and turns them off.
	if strings.Contains(render, "if (!group.superseded)") {
		t.Error("renderOffer hides a superseded offer's buttons instead of disabling them")
	}

	for _, selector := range []string{".offer {", ".offer--superseded", ".offer--answered", "button:disabled"} {
		if !strings.Contains(css, selector) {
			t.Errorf("app.css has no %s rule: the offer's three states need their look, and the "+
				"disabled buttons that say so", selector)
		}
	}
	if !strings.Contains(css, "opacity") {
		t.Error("app.css dims nothing: a superseded offer has to read replaced at a glance")
	}
}

// TestStreamTailKeepsTheNewOfferLive is the model's own ask_user question arriving the only
// way a browser ever sees it: the streamed turn's terminal {"offer": …} line. stream.go's
// noteTurn points meta.live_offer at that offer in the same breath as it writes the line,
// and groupOffers reads liveness off state.liveOffer alone — so the tail that stores the
// entry has to store the pointer with it. A page that pushed the offer and left the pointer
// on the previous one renders the fresh question dimmed, "replaced by a later question",
// every button disabled, and it stays dead across later turns because only opening a
// conversation re-reads meta. The gate has no JS runtime, so what a Go test can hold here is
// the assignment's place in the terminal branch; the behaviour was walked in a throwaway DOM
// harness outside the repo, which says the block is live with this line and dead without it.
func TestStreamTailKeepsTheNewOfferLive(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	branch := jsBranch(t, "send's terminal line branch", jsFunctionBody(t, app, "send"),
		"if (line.entry || line.offer) {")
	wantIn(t, "send's terminal line branch", branch,
		"const stored = line.entry || line.offer;",
		"state.entries.push(stored)",
		"if (line.offer)",
		"state.liveOffer = stored.offer_id",
	)
	// Liveness is learned from the offer line and from no other: an ordinary reply entry
	// says nothing about which question waits, and clearing the pointer over one would dim
	// a source's question that is still open. One write, under the offer test.
	if n := strings.Count(branch, "state.liveOffer"); n != 1 {
		t.Errorf("the terminal branch writes state.liveOffer %d times, want once and only for an "+
			"offer line: a reply entry has no liveness to change", n)
	}
	guarded, learned := strings.Index(branch, "if (line.offer)"), strings.Index(branch, "state.liveOffer")
	if learned >= 0 && guarded >= 0 && learned < guarded {
		t.Error("the terminal branch updates liveness before it knows the line was an offer, so " +
			"an ordinary reply would clear the question a source is still waiting on")
	}
	// The pointer and the entry are read from the same stored line, so the block on screen
	// and the id a click posts cannot name two different offers.
	if !strings.Contains(branch, "stored.offer_id") {
		t.Error("the terminal branch names the live offer from somewhere other than the entry it stored")
	}
}

// TestOfferBadgeNamesTheSourceAndOnlyTheSource is the authorship rule on the block. A
// source's question carries its name with store.TokenAuthorPrefix dropped, because the
// prefix is how the log says "a source" and not part of the name. An offer authored app
// is the model's own ask_user call: the same block with no badge, because the assistant
// is the one asking and there is no source behind it to name.
func TestOfferBadgeNamesTheSourceAndOnlyTheSource(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	if !strings.Contains(app, `const tokenPrefix = "token:";`) {
		t.Fatal("app.js does not name the token author prefix the store writes")
	}
	wantIn(t, "sourceName", jsFunctionBody(t, app, "sourceName"),
		"startsWith(tokenPrefix)",
		"tokenPrefix.length", // the prefix dropped, not stripped from the middle
	)

	render := jsFunctionBody(t, app, "renderOffer")
	badge := jsBranch(t, "renderOffer's badge branch", render, "if (source)")
	wantIn(t, "renderOffer's badge branch", badge, `badge.className = "source"`, "badge.textContent = source")
	if strings.Contains(badge, "|| ") {
		t.Error("the badge falls back to invented words: an offer with no source gets no badge at all")
	}
	// One block for both askers: the badge is the only difference, so the shape is built
	// once and the source only adds to it.
	if strings.Count(render, `row.className = "entry choice offer"`) != 1 {
		t.Error("renderOffer builds the block more than once: a source's question and the model's " +
			"own are one shape differing by the badge")
	}

	// The block calls itself a question, and the table naming the roles on an ordinary
	// line holds no word for a choice: the one role that is not a line has one name, not
	// two with the second unreachable.
	if !strings.Contains(render, `who.textContent = "question"`) {
		t.Error("renderOffer's who line does not call the block a question")
	}
	if strings.Contains(app, "choice: ") {
		t.Error("roleLabels still names a choice, a role that no longer reaches an ordinary " +
			"line: the block calls itself a question, and one thing needs one name")
	}
}

// TestNewOfferIsAnnouncedOnce is the screen reader's share of the ticket. The offer's
// question reaches the live region the first time it comes on screen and never again:
// a streamed turn rebuilds the whole transcript once per delta, and a region rewritten
// on every rebuild would interrupt somebody's sentence a hundred times over one
// question. An answered or superseded offer is not news — the transcript already holds
// what became of it — so it is not said at all.
func TestNewOfferIsAnnouncedOnce(t *testing.T) {
	page := readSiteFile(t, "web/index.html")
	app := readSiteFile(t, "web/app.js")

	at := strings.Index(page, `id="announce"`)
	if at < 0 {
		t.Fatal(`index.html has no #announce region`)
	}
	if end := strings.Index(page[at:], ">"); end < 0 || !strings.Contains(page[at:at+end], "aria-live") {
		t.Errorf("#announce is not an aria-live region: %s", page[at:])
	}
	if !strings.Contains(page, "visually-hidden") {
		t.Error("#announce is not visually hidden: an announcement is for a screen reader, not a second copy of the question")
	}
	if !strings.Contains(readSiteFile(t, "web/app.css"), ".visually-hidden") {
		t.Error("app.css has no .visually-hidden rule for #announce")
	}

	announce := jsFunctionBody(t, app, "announceOffer")
	said := strings.Index(announce, "announceEl.textContent")
	seen, added := strings.Index(announce, "announced.has(id)"), strings.Index(announce, "announced.add(id)")
	if seen < 0 || added < 0 || said < 0 {
		t.Fatalf("announceOffer does not gate the live region on a tally of offer ids: %s", announce)
	}
	if said < added {
		t.Error("announceOffer says the question before it records having said it, so every rebuild says it again")
	}
	if !strings.Contains(announce, "group.answer || group.superseded") {
		t.Error("announceOffer announces offers that are already answered or replaced")
	}
	if !strings.Contains(jsFunctionBody(t, app, "render"), "announced.clear()") {
		t.Error("render never resets the tally: opening a second conversation would leave its " +
			"question unannounced because another conversation's offer shared the id")
	}
}

// TestAnsweredOfferReloadsOnConflict is the two-window case. The store takes one answer
// per offer and only one offer is live at a time, so a click on a screen that has moved
// on comes back 409: answered elsewhere, or replaced while this page sat open. The
// answer to that is not a button that does nothing forever — it is to re-read the
// conversation, so what is on screen is what is stored, and the block that comes back
// already says what happened to the click.
func TestAnsweredOfferReloadsOnConflict(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	answer := jsFunctionBody(t, app, "postAnswer")
	conflict := jsBranch(t, "postAnswer's 409 branch", answer, "if (err.status === 409)")
	wantIn(t, "postAnswer's 409 branch", conflict, "refreshConversation()")
	if strings.Contains(conflict, "disabled") {
		t.Error("postAnswer's 409 branch fiddles with the button where it should re-read the " +
			"conversation and let the block that comes back say what happened to the click")
	}
	// The refusal itself is not a failure line — the refreshed block says it better — but
	// a reload that fails is, because then the screen really is a screen that has moved on.
	reload := jsBranch(t, "postAnswer's reload failure", conflict, "catch")
	if !strings.Contains(reload, "state.failure") {
		t.Error("postAnswer's 409 branch lets a failed reload go quiet")
	}

	// The re-read is not an open, so it claims no select token — that would let a reload
	// the page started for its own reasons take the screen from a switch somebody asked
	// for. What it holds instead is the conversation it set out from and the open count at
	// that moment, and it yields when either moved: a 409 reload that lands after a switch
	// would otherwise write the old transcript — its entries, its live offer, its delivery
	// records — onto the conversation now on screen.
	refresh := jsFunctionBody(t, app, "refreshConversation")
	wantIn(t, "refreshConversation", refresh,
		`"GET"`,
		"/v1/conversations/",
		"state.entries =",
		"render()",
		"const conversation = state.id;",
		"opened !== selectToken",
	)
	if strings.Contains(refresh, "++selectToken") {
		t.Error("refreshConversation claims a select token: an automatic re-read would then win " +
			"the screen from a conversation switch asked for while it was in flight")
	}
	captured, asked, yielded := strings.Index(refresh, "const conversation = state.id;"),
		strings.Index(refresh, "await "), strings.Index(refresh, "state.id !== conversation")
	if asked >= 0 && captured > asked {
		t.Error("refreshConversation records its conversation after the request: a switch made " +
			"while that request was in flight is the one the re-read then overwrites")
	}
	if yielded >= 0 && asked >= 0 && yielded < asked {
		t.Error("refreshConversation checks the conversation before the request, which checks " +
			"nothing: the switch it has to yield to happens during the await")
	}
	// And a reload that fails after a switch is not said on the conversation that took
	// over — the line belongs to a transcript nobody is looking at any more.
	if !strings.Contains(conflict, "if (state.id === conversation) state.failure") {
		t.Error("postAnswer's reload failure names itself on whatever conversation is on screen " +
			"when it lands, including one opened since the click")
	}

	// Any other failure still gets said: the page never goes quiet, and a POST that
	// reached nothing is a click whose answer is not in the log.
	catch := strings.Index(answer, "} else {")
	if catch < 0 || !strings.Contains(answer[catch:], "could not record the answer") {
		t.Error("postAnswer leaves a failed answer unnamed: a click that stored nothing has to say so")
	}
}

// TestAnswerDeliveryShowsAndAHeldOneSendsAgain is the delivery state on the screen,
// which deliver-choice-answers-0099577f made real: meta.deliveries is the notifier's
// record of how each answer got back — pending on its ladder, delivered, or held
// with its retries spent — the page reads it with the conversation, and a held
// answer comes with the one control that helps: a button posting to
// /v1/offers/{id}/redeliver. The path is built from the offer id alone and encodes
// it; the outcome shown after the POST is the store's re-read, not an assumption;
// and a record naming none of the three states — internal/sources' `superseded`
// note, say — is not a delivery and renders nothing.
func TestAnswerDeliveryShowsAndAHeldOneSendsAgain(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	// The endpoint, named the way the server registers it, with the id encoded: a
	// gate left over from the ticket's absence is the same dead button wearing
	// different clothes.
	if !strings.Contains(app, `"/v1/offers/" + encodeURIComponent(offerID) + "/redeliver"`) {
		t.Error("redeliverPath does not build /v1/offers/<encoded id>/redeliver: the route " +
			"the server registers, with an id that cannot escape its path segment")
	}
	delivery := jsFunctionBody(t, app, "renderDelivery")
	if strings.Contains(delivery, "redeliverPath") {
		t.Error("renderDelivery still consults redeliverPath as a gate: the endpoint exists, " +
			"and the state has to reach the screen on the record's own words")
	}

	// The three states and the one way out of a held answer.
	for _, want := range []string{"pending:", "delivered:", "held:", `"send to "`, `" again"`} {
		if !strings.Contains(app, want) {
			t.Errorf("app.js does not name the delivery state %q", want)
		}
	}
	wantIn(t, "renderDelivery", delivery,
		"state.deliveries[group.offer.offer_id]", // the record, read by the offer's id
		"deliveryWords[record && record.status]", // spelled, and quiet when unspellable
		`record.status === "held"`,
		"redeliver(",
	)

	// The retry posts once at a time, and what it shows afterwards is the record
	// read back: the POST is the server's to record, so the page re-reads rather
	// than declaring the answer delivered because it asked.
	again := jsFunctionBody(t, app, "redeliver")
	wantIn(t, "redeliver", again,
		"redelivering ||", // one retry on its way at a time
		"redelivering = offerID",
		"redeliverPath(offerID)",
		"refreshConversation()", // the state after is the store's, not this page's
	)
	claimed, asked := strings.Index(again, "redelivering = offerID"), strings.Index(again, "await ")
	if asked >= 0 && claimed > asked {
		t.Error("redeliver claims the in-flight flag after the request: two clicks could both post")
	}

	// The record is read from meta, so the state shown is the store's — every open
	// of a conversation carries it in.
	if n := strings.Count(app, "state.deliveries = (doc.meta && doc.meta.deliveries) || {};"); n < 3 {
		t.Errorf("app.js reads meta.deliveries %d time(s), want at least 3: the resume, the switch "+
			"and the re-read all open a conversation and all have to carry its delivery records", n)
	}
}

// TestOfferBranchKeepsTheInnerHTMLBan is the renderer's rule read at the newest branch.
// scripts/check greps web/ for the HTML-assignment alternative and fails the build, and
// that gate is what makes this branch safe at all: an offer's prompt and option labels
// arrive from a source, or from a model inventing a button, and are stored raw exactly as
// a typed message is. This is the same promise read where it is easiest to break — every
// piece of an offer reaches a node through textContent, and the branch creates elements
// rather than markup.
func TestOfferBranchKeepsTheInnerHTMLBan(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	for _, name := range []string{"renderEntry", "renderTranscript", "groupOffers", "renderOffer", "optionButton", "pickedName", "announceOffer", "renderDelivery"} {
		body := jsFunctionBody(t, app, name)
		for _, forbidden := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "createContextualFragment", "document.write"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("the choice branch %s contains %q: offer text is raw, and it reaches the DOM "+
					"through textContent like everything else", name, forbidden)
			}
		}
	}

	for _, name := range []string{"renderOffer", "optionButton", "renderDelivery", "announceOffer"} {
		body := jsFunctionBody(t, app, name)
		if !strings.Contains(body, ".textContent") {
			t.Errorf("the choice branch %s puts no text through textContent", name)
		}
		if !strings.Contains(body, "createElement") && strings.Contains(body, "append") {
			t.Errorf("%s appends nodes it did not create", name)
		}
	}
}

// jsBranch returns the block that opens with the first occurrence of the needle, and
// fails the test by name when the branch is gone: an assertion about a branch that does
// not exist is worth a louder answer than a substring search returning -1 and a scanner
// handed a negative offset.
func jsBranch(t *testing.T, what, src, needle string) string {
	t.Helper()
	at := strings.Index(src, needle)
	if at < 0 {
		t.Fatalf("app.js has no %s (no %q):\n%s", what, needle, src)
	}
	block, ok := jsBlock(src, at)
	if !ok {
		t.Fatalf("%s is not a balanced block:\n%s", what, src[at:])
	}
	return block
}

// wantIn fails the test for every needle the named piece of the shipped script is
// missing, so one assertion reports every absence rather than the first.
func wantIn(t *testing.T, what, body string, needles ...string) {
	t.Helper()
	for _, want := range needles {
		if !strings.Contains(body, want) {
			t.Errorf("%s does not contain %q:\n%s", what, want, body)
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
		"web/login.html":           true,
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

// TestConversationRowShowsTheNameOnly pins the row's whole content: the
// conversation's name, and nothing lifted from the transcript. The name is
// fixed at creation — generated three words, or the title its caller asked
// for — so it can stand alone in the row; the old `title — last message`
// suffix made every untitled chat read as an ellipsis over the newest
// sentence. `last` stays in the GET /v1/conversations JSON for whatever else
// wants it; the row stops printing it.
func TestConversationRowShowsTheNameOnly(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	body := jsFunctionBody(t, app, "renderConversations")
	wantIn(t, "renderConversations", body, "tab.textContent = row.title;")
	for _, ban := range []string{"row.last", "snippet", `" — "`} {
		if strings.Contains(body, ban) {
			t.Errorf("renderConversations reads %q: the row shows the name and nothing from the transcript", ban)
		}
	}
}

// TestNewConversationsAreNamedByTheServer pins that the page stopped naming
// its chats: neither open posts {title: "general"}, because the title field
// is authoritative only when a caller actually brings one. An empty body is
// how the page says "no title", and the server's generated three words come
// back in the reply — which both opens then carry into state.title, the
// header and the status line.
func TestNewConversationsAreNamedByTheServer(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	if strings.Contains(app, `{title: "general"}`) {
		t.Error(`app.js still posts {title: "general"}: the server names untitled conversations, the page should not`)
	}
	for _, name := range []string{"openConversation", "newConversation"} {
		body := jsFunctionBody(t, app, name)
		wantIn(t, name, body,
			`api("POST", "/v1/conversations", {})`,
			"state.title = created.title",
		)
	}
}

// TestTranscriptHeaderNamesTheConversation pins the agreement between the
// page and its row: a heading between the conversation list and the
// transcript, filled by render from state.title — the stored name every open
// reads from meta.title or takes from the create reply, the same three words
// the list row shows.
func TestTranscriptHeaderNamesTheConversation(t *testing.T) {
	html := readSiteFile(t, "web/index.html")
	at, section := strings.Index(html, `id="chat-title"`), strings.Index(html, `<section id="transcript"`)
	if at < 0 {
		t.Fatal(`index.html has no #chat-title element above the transcript`)
	}
	if section < 0 {
		t.Fatal(`index.html has no transcript section`)
	}
	if at > section {
		t.Error("#chat-title sits after the transcript: the name belongs above it, where the chat is")
	}

	app := readSiteFile(t, "web/app.js")
	wantIn(t, "app.js", app, `document.getElementById("chat-title")`)
	wantIn(t, "render", jsFunctionBody(t, app, "render"), "chatTitleEl.textContent = state.title;")
}
