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
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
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
		`stream: true`,               // the turn arrives as ndjson, not as a waited whole
		`getReader`,                  // read off response.body as the chunks land
		`timezone: deviceTimezone()`, // and the message says where its clock reads
	} {
		if !strings.Contains(string(app), want) {
			t.Errorf("app.js does not contain %q", want)
		}
	}
}

// The page tells the server where its clock reads. The zone is the browser's
// own answer through Intl — guarded, because a page that throws on Intl is a
// page that must still send messages — and it rides on every message, because
// a reminder's "9 pm" names nothing until a zone says which 9 pm, and the
// zone that decides must be the one on the person's wrist, never the one on
// the machine that answers.
func TestPageSendsItsClockZoneWithEveryMessage(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	if !strings.Contains(app, `Intl.DateTimeFormat().resolvedOptions().timeZone`) {
		t.Error("app.js does not read the browser's zone through Intl: the server would resolve reminders in the zone nobody is wearing")
	}
	if !strings.Contains(app, "function deviceTimezone() {") {
		t.Error("app.js has no function deviceTimezone; the zone is read in it and nowhere else")
	}
}

// A timer event is drawn as a card of its own, not as a bubble the assistant
// typed: app.js branches on the store's timer role, builds the card from the
// entry's envelope — the event word, the label, and the deadline read through
// Intl in the zone a reminder was set to be read in — and takes every piece of
// it into the DOM through textContent, which the innerHTML gate in
// scripts/check holds for the whole of web/. The branch on the role is also
// what keeps old logs honest: their plain "timer-up:" assistant lines carry no
// timer role and still render as the ordinary text they always were.
func TestTimerEventsRenderAsCardsNotBubbles(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	for _, want := range []string{
		`if (entry.role === "timer") return renderTimerEvent(entry);`,
		"function renderTimerEvent(entry) {",
		"function timerWhen(entry) {",
		"entry.timer_zone",
		"entry.timer_zone_source",
	} {
		if !strings.Contains(app, want) {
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
// It is a reading of the shipped source rather than a run of it: what this
// rule turns on is the order two answers arrive in, and the shape asserted
// here is what makes the later ask the one that writes. (Running web/ code
// is possible where Node is installed — the push tests do it, holding
// app.js's subscription path in push_smoke_test.go and the worker's push
// listeners in sw_push_test.go to a mock global — and those skip where Node
// is missing. Neither needs a browser, and neither does this: what is under
// test is which write lands, not what a DOM does with it.) The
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

// jsKeyStandalone reports whether key appears in src on its own — not as the
// front half of a longer name. It has to be that exact, because the bug it is here
// for is a rename on one side of the page/worker line: a plain substring test reads
// "openedConversationTab" as containing "openedConversation", and so passes a worker
// answering a message no page sends. The Node shelf tests catch the same rename by
// behaviour; this gets to name it as the mismatch it is.
func jsKeyStandalone(src, key string) bool {
	ident := func(c byte) bool {
		return c == '_' || c == '$' ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	for rest := src; ; {
		at := strings.Index(rest, key)
		if at < 0 {
			return false
		}
		freeBefore := at == 0 || !ident(rest[at-1])
		next := at + len(key)
		freeAfter := next >= len(rest) || !ident(rest[next])
		if freeBefore && freeAfter {
			return true
		}
		rest = rest[at+1:]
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
		"web/index.html":               true,
		"web/app.css":                  true,
		"web/app.js":                   true,
		"web/md.js":                    true,
		"web/login.html":               true,
		"web/manifest.webmanifest":     true,
		"web/sw.js":                    true,
		"web/icon.svg":                 true,
		"web/fixtures/markdown-xss.md": true,
	}

	// The one vendored library: Vditor, at the version mockups/vendor/fetch.sh
	// pins, vendored under web/vendor/vditor/dist because that is the tree the
	// npm package ships and the path its loader expects (assets load from
	// cdn + "/dist/..."). The ticket's rule still stands — no node_modules, no
	// bundler, no npm at build time — this is a copy of one released tarball's
	// dist/, subsetted to what the page loads (lute, mermaid, katex, the
	// highlight styles, icons, i18n), and TestVendoredVditorIsThePinnedRelease
	// is where the copy is checked against the pin. No other corner of web/
	// may hold a second file the plain list has never heard of.
	const vendorRoot = "web/vendor/vditor/dist/"

	vendored := 0
	err := fs.WalkDir(webFS, "web", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if rest, ok := strings.CutPrefix(path, vendorRoot); ok && rest != "" {
			vendored++
			return nil
		}
		if !want[path] {
			t.Errorf("web/ carries %s, which is not one of the site's plain files "+
				"(no node_modules, no bundler, no npm — see pwa-chat-shell-2a6fd54c; "+
				"the one sanctioned vendor tree is web/vendor/vditor/dist/)", path)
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
	if vendored == 0 {
		t.Error("web/vendor/vditor/dist carries nothing: the page loads its markdown renderer from there")
	}
	for _, rel := range []string{
		"index.min.js",
		"index.css",
		"js/lute/lute.min.js",
		"js/mermaid/mermaid.min.js",
		"js/katex/katex.min.js",
	} {
		if _, err := fs.Stat(webFS, vendorRoot+rel); err != nil {
			t.Errorf("the vendored Vditor should carry %s: %v", vendorRoot+rel, err)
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

// TestDrawerMarkupPinsTheHamburgerAndTheDrawer pins the shell of the moved
// list across the files the plan said it lives in: a real typed <button> in
// the top bar carrying aria-label and aria-expanded (the reader's record of
// whether the drawer is open rides the button), a <nav> drawer that starts
// aria-hidden and inert and holds #conversations inside it, and a backdrop
// element between the drawer and main for the click-outside path. The chat's
// own title heading still sits directly above the transcript — the drawer
// moved the list out of that column, nothing else in it.
func TestDrawerMarkupPinsTheHamburgerAndTheDrawer(t *testing.T) {
	html := readSiteFile(t, "web/index.html")

	menuAt := strings.Index(html, `id="menu"`)
	if menuAt < 0 {
		t.Fatal(`index.html has no #menu: the top bar lost its hamburger`)
	}
	tagStart := strings.LastIndex(html[:menuAt], "<button")
	if tagStart < 0 {
		t.Fatal("#menu is not on a <button>")
	}
	tag := html[tagStart : menuAt+strings.Index(html[menuAt:], ">")+1]
	for _, want := range []string{
		`type="button"`,         // not a submit button wearing an icon
		`aria-label=`,           // an icon alone names nothing to a reader
		`aria-expanded="false"`, // it starts collapsed, and the attribute says so
		`aria-controls="drawer"`,
	} {
		if !strings.Contains(tag, want) {
			t.Errorf("the hamburger tag %q does not carry %s", tag, want)
		}
	}

	drawerAt := strings.Index(html, `id="drawer"`)
	if drawerAt < 0 {
		t.Fatal(`index.html has no #drawer`)
	}
	navStart := strings.LastIndex(html[:drawerAt], "<nav")
	navTag := html[navStart : drawerAt+strings.Index(html[drawerAt:], ">")+1]
	for _, want := range []string{`aria-label="Conversations"`, `aria-hidden="true"`, `inert`, `tabindex="-1"`} {
		if !strings.Contains(navTag, want) {
			t.Errorf("the drawer tag %q does not carry %s: closed means hidden from the reader and out of the tab order", navTag, want)
		}
	}
	listAt := strings.Index(html, `id="conversations"`)
	navEnd := strings.Index(html, `</nav>`)
	if !(drawerAt < listAt && listAt < navEnd) {
		t.Error("#conversations does not sit inside the drawer: the ticket moved the list, not a second copy of it")
	}
	backdropAt := strings.Index(html, `id="backdrop"`)
	mainAt := strings.Index(html, "<main")
	if !(navEnd < backdropAt && backdropAt < mainAt) {
		t.Error("#backdrop is not between the drawer and main: the click-outside layer needs to cover the page, not the list")
	}
	if !strings.Contains(html[backdropAt:backdropAt+strings.Index(html[backdropAt:], ">")], "hidden") {
		t.Error("#backdrop is not hidden in the markup: it starts with the drawer closed")
	}
}

// TestDrawerCSSStacksVerticallyAtOneNamedBreakpoint pins the drawer's look to
// the ticket's demands: off-canvas by transform and slid in on a class, one
// row per conversation stacked vertically with the drawer itself scrolling,
// no sideways scroll anywhere on the page, the measures held in named custom
// properties rather than scattered numbers, the wide-viewport breakpoint
// stated by exactly one media query that hides the hamburger where the list
// stands open permanently, and the delete control still styled inside the row.
func TestDrawerCSSStacksVerticallyAtOneNamedBreakpoint(t *testing.T) {
	css := readSiteFile(t, "web/app.css")

	if n := strings.Count(css, "@media (min-width: 900px)"); n != 1 {
		t.Errorf("app.css states the wide-viewport breakpoint %d times, want exactly one media query", n)
	}
	at := strings.Index(css, "@media (min-width: 900px)")
	if at < 0 {
		t.Fatal("app.css has no wide-viewport media query")
	}
	wide, ok := jsBlock(css, at)
	if !ok {
		t.Fatal("the wide-viewport media query is not a balanced block")
	}
	wantIn(t, "the wide-viewport query", wide,
		".hamburger", // nothing to toggle where the list is permanent
		"display: none",
		"#drawer",
		"position: static", // a standing column, not a fixed overlay
		"transform: none",
	)

	wantIn(t, "app.css", css,
		"transform: translateX(-100%)", // off-canvas by default
		"transition: transform",        // and it slides
		"body.drawer-open #drawer",     // one class opens it
		"transform: translateX(0)",
		"overflow-y: auto",       // the drawer scrolls when a hundred chats outgrow the screen
		"flex-direction: column", // the rows stack, newest first
		"--drawer-width",         // its measure, named once
		"--masthead-height",      // and where it starts below the top bar, named once
		".backdrop",
		".conversation-delete", // the delete keeps its own look inside a drawer row
	)
	// The old horizontal strip is gone for good: nothing outside the rendered
	// markdown may ask for sideways scroll — with 100 conversations "no sideways
	// scroll anywhere" is the criterion, and an overflow-x on the list is how it
	// used to happen. The one exception the chosen design carves out is inside a
	// message: a wide table, code block or diagram scrolls inside itself (that
	// is what makes it readable), and only a rule whose selector names the
	// markdown body (.md-body …) may ask for it.
	for at := 0; ; {
		i := strings.Index(css[at:], "overflow-x")
		if i < 0 {
			break
		}
		i += at
		brace := strings.LastIndex(css[:i], "{")
		selStart := strings.LastIndex(css[:brace], "}")
		selector := css[selStart+1 : brace]
		if !strings.Contains(selector, "md-body") {
			t.Errorf("app.css scrolls %q sideways: only a markdown block may scroll inside itself",
				strings.TrimSpace(selector))
		}
		at = i + len("overflow-x")
	}
}

// TestTheDrawerHasExactlyOneSetter pins the state discipline the plan asked
// for: one drawerOpen in state, and one setDrawer that is the only writer of
// it and the only thing that mutates the DOM classes, attributes and storage
// the open/closed fact is made of — so the Escape, backdrop, button, row-tap
// and boot-restore paths cannot disagree. Every close returns focus to the
// hamburger; opening moves focus into the drawer.
func TestTheDrawerHasExactlyOneSetter(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	if !strings.Contains(app, "drawerOpen: false") {
		t.Error("state carries no drawerOpen: the open/closed fact lives somewhere setDrawer cannot own")
	}
	set := jsFunctionBody(t, app, "setDrawer")
	wantIn(t, "setDrawer", set,
		"state.drawerOpen = open",
		`document.body.classList.toggle("drawer-open", open)`,
		`menuBtn.setAttribute("aria-expanded", String(open))`,
		`drawerEl.setAttribute("aria-hidden", String(!shown))`,
		"drawerEl.inert = !shown",
		"for (const region of mainEl.children) region.inert = modal && region !== mastheadEl;",
		"backdropEl.hidden = !modal",
		"if (open) drawerEl.scrollTop = 0;", // the newest row is on screen on every open, not just the first
		`localStorage.setItem(drawerStorageKey, open ? "1" : "0")`,
		"const modal = open && !wide", // wide means the drawer is never modal, never a trap
	)
	if n := strings.Count(app, `"drawer-open"`); n != 1 {
		t.Errorf(`app.js names the "drawer-open" class %d times, want once, inside setDrawer — the one writer keeps every path honest`, n)
	}
	if n := strings.Count(app, "state.drawerOpen ="); n != 1 {
		t.Errorf("app.js writes state.drawerOpen %d times, want once, inside setDrawer", n)
	}

	wantIn(t, "closeDrawer", jsFunctionBody(t, app, "closeDrawer"), "setDrawer(false)", "menuBtn.focus()")
	wantIn(t, "openDrawer", jsFunctionBody(t, app, "openDrawer"), "setDrawer(true)", "drawerEl.focus()")
	wantIn(t, "toggleDrawer", jsFunctionBody(t, app, "toggleDrawer"), "closeDrawer()", "openDrawer()")
	wantIn(t, "the button and backdrop wiring", app,
		`menuBtn.addEventListener("click", toggleDrawer)`,
		`backdropEl.addEventListener("click", closeDrawer)`,
	)

	escAt := strings.Index(app, `document.addEventListener("keydown"`)
	if escAt < 0 {
		t.Fatal("nothing listens for Escape: the drawer would not close from the keyboard")
	}
	esc, ok := jsBlock(app, escAt)
	if !ok {
		t.Fatal("the Escape handler is not a balanced block")
	}
	wantIn(t, "the Escape path", esc,
		`event.key === "Escape"`,
		"state.drawerOpen", // only while it is open — with it closed Escape is left alone
		"closeDrawer()",    // and it closes through the closer that returns focus to the hamburger
	)
}

// TestTheHamburgerStaysLiveWhileTheDrawerIsOpen pins the one thing a DOM
// without hit-testing cannot see: inert covers the whole subtree it lands on,
// and #menu lives inside #masthead inside main — so the modal state must
// inert the chat region by region and never main as a whole, or the button
// that opened the drawer is swallowed by it and cannot close it on exactly
// the phone widths this drawer exists for. The top bar is the one region of
// main a tap must still reach while the drawer is up, which is what app.css
// promises where the drawer and the backdrop stop at --masthead-height.
func TestTheHamburgerStaysLiveWhileTheDrawerIsOpen(t *testing.T) {
	html := readSiteFile(t, "web/index.html")
	menuAt, headerAt := strings.Index(html, `id="menu"`), strings.Index(html, `<header id="masthead"`)
	if menuAt < 0 || headerAt < 0 {
		t.Fatal("the hamburger or the masthead is gone from the markup")
	}
	closeAt := strings.Index(html[headerAt:], "</header>")
	if closeAt < 0 || !(headerAt < menuAt && menuAt < headerAt+closeAt) {
		t.Error("#menu is not inside #masthead: the top bar the modal drawer leaves live would be some other element")
	}

	app := readSiteFile(t, "web/app.js")
	wantIn(t, "app.js", app, `const mastheadEl = document.getElementById("masthead");`)
	set := jsFunctionBody(t, app, "setDrawer")
	wantIn(t, "setDrawer", set,
		"for (const region of mainEl.children) region.inert = modal && region !== mastheadEl;",
	)
	if strings.Contains(set, "mainEl.inert =") {
		t.Error("setDrawer inerting main as a whole: #menu is inside it, so an open drawer would swallow its own hamburger")
	}
}

// TestTheOpenDrawerTrapsTabOnNarrowViewports pins the focus trap for the open
// state: Tab from the drawer's last control wraps to its first and Shift+Tab
// back, while the transcript behind is inert, so a keyboard reader cannot
// reach it. On a wide viewport the drawer is not modal and the trap stands
// down; crossing the breakpoint recomputes the whole state rather than
// leaving a stale backdrop or a stale inert.
func TestTheOpenDrawerTrapsTabOnNarrowViewports(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	trapAt := strings.Index(app, `drawerEl.addEventListener("keydown"`)
	if trapAt < 0 {
		t.Fatal("the drawer has no keydown listener: nothing keeps Tab inside it while it is open")
	}
	trap, ok := jsBlock(app, trapAt)
	if !ok {
		t.Fatal("the drawer's keydown handler is not a balanced block")
	}
	wantIn(t, "the drawer's Tab trap", trap,
		`event.key !== "Tab"`,
		"!state.drawerOpen",
		"wideViewport.matches",                     // wide: not modal, Tab walks the page
		`querySelectorAll("button:not([disabled])`, // every live control of every row, delete included
		"event.preventDefault()",
		"first.focus()",
		"last.focus()",
		"event.shiftKey", // the two wrap directions are told apart
	)
	// The trap listens on the drawer, not the document: a closed drawer must
	// not intercept Tab from the composer, and with it open focus is inside.
	if strings.Contains(app, `document.addEventListener("keydown", (event) => {\n  if (event.key !== "Tab"`) {
		t.Error("the Tab trap listens on the document: a closed drawer would intercept Tab from the page")
	}

	// The breakpoint is named once per side of the pair, and the pair is the
	// same width: CSS hides the hamburger and stands the list open at exactly
	// the width app.js stops treating the drawer as modal.
	if n := strings.Count(app, `"(min-width: 900px)"`); n != 1 {
		t.Errorf("app.js states the wide-viewport matchMedia query %d times, want one constant read by every path", n)
	}
	if !strings.Contains(readSiteFile(t, "web/app.css"), "@media (min-width: 900px)") {
		t.Error("app.css's breakpoint and app.js's matchMedia must name the same 900px")
	}
	wantIn(t, "the breakpoint recompute", app,
		`wideViewport.addEventListener("change", () => setDrawer(state.drawerOpen));`,
	)
}

// TestDrawerStateSurvivesReloadAndDirectLinksOpenClosed pins what a reload
// restores and what a link does: the conversation already persisted resumes
// (that was true before this ticket and still is), the drawer reopens open if
// that is how it was closed — the toggle rides localStorage beside the id —
// and a link naming a conversation (/?c=<id>) opens that conversation with
// the drawer closed, because the person following it came for one transcript.
func TestDrawerStateSurvivesReloadAndDirectLinksOpenClosed(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	wantIn(t, "app.js", app,
		`const drawerStorageKey = "orc.man.drawer";`,
		`const directLink = new URLSearchParams(window.location.search).get("c") || "";`,
		`if (directLink) localStorage.setItem(storageKey, directLink);`,
		`openConversation(directLink)`,
		`setDrawer(directLink === "" && localStorage.getItem(drawerStorageKey) === "1");`,
	)
	// The restore runs after the conversation resolved — the boot's finally —
	// so it cannot open the drawer onto a transcript that failed to load.
	boot := app[strings.Index(app, `openConversation(directLink)`):]
	resolved, restored := strings.Index(boot, ".finally("), strings.Index(boot, `setDrawer(directLink === ""`)
	if resolved < 0 || restored < resolved {
		t.Error("the drawer's restored state is applied before the boot's conversation settles")
	}

	// The resume opens the hint in place of the stored id, and only when there
	// is no hint does it read the stored one.
	if !strings.Contains(app, "async function openConversation(idHint)") {
		t.Error("openConversation takes no hint: a direct link has nowhere to hand its conversation")
	}
	wantIn(t, "openConversation", jsFunctionBody(t, app, "openConversation"),
		"const stored = idHint || localStorage.getItem(storageKey);",
	)
}

// TestOpeningAConversationPutsTheDrawerAway pins the row-tap path: a tap on a
// row opens that conversation and closes the drawer, a tap on the row already
// open only dismisses the drawer, and a new chat steps the drawer aside
// before the composer takes focus — the composer is one of main's inert
// regions behind a modal drawer, so the focus below the close is why the
// close comes first. A tap while a turn streams is still no open, but it is
// no longer a silent one: the drawer goes away and the status line says why.
// The row builder itself still wires only the chip to select and only the
// delete to delete.
func TestOpeningAConversationPutsTheDrawerAway(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	sel := jsFunctionBody(t, app, "selectConversation")
	if n := strings.Count(sel, "closeDrawer()"); n < 2 {
		t.Errorf("selectConversation closes the drawer %d time(s), want twice: the already-open row and the successful switch", n)
	}
	if wrote, closed := strings.Index(sel, "state.id = id"), strings.LastIndex(sel, "closeDrawer()"); closed >= 0 && closed < wrote {
		t.Error("selectConversation closes the drawer before the opened conversation is on the screen")
	}
	// While a turn streams the switch is refused, but the tap is answered: the
	// drawer steps aside like any other row tap and the small line says why.
	sendingAt := strings.Index(sel, "if (state.sending)")
	if sendingAt < 0 {
		t.Fatal("selectConversation no longer refuses to switch while a turn is in flight")
	}
	branch, ok := jsBlock(sel, sendingAt)
	if !ok {
		t.Fatal("the switch-while-sending branch is not a balanced block")
	}
	wantIn(t, "the switch-while-sending branch", branch, "closeDrawer()", "state.status =")

	nc := jsFunctionBody(t, app, "newConversation")
	wantIn(t, "newConversation", nc, "setDrawer(false)")
	if closed, focused := strings.Index(nc, "setDrawer(false)"), strings.Index(nc, "input.focus()"); focused >= 0 && closed > focused {
		t.Error("new chat focuses the composer while the drawer may still be modal over it: the composer is inert then, and the focus lands nowhere")
	}

	render := jsFunctionBody(t, app, "renderConversations")
	wantIn(t, "renderConversations", render,
		`tab.addEventListener("click", () => selectConversation(row.id))`,
		`del.addEventListener("click", () => deleteConversation(row.id))`,
	)
}

// TestAnEmptyDrawerSaysSoItIsEmpty: a list with nothing in it renders the
// stated empty state instead of a blank panel, through textContent like
// every other word on this page.
func TestAnEmptyDrawerSaysSoItIsEmpty(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	render := jsFunctionBody(t, app, "renderConversations")
	emptyAt := strings.Index(render, "drawer-empty")
	// The row map proper — the one that draws the conversation rows — not the
	// signature the function folds first to decide whether to redraw at all.
	mapAt := strings.Index(render, "state.conversations.map((row) => row)")
	if emptyAt < 0 || mapAt < 0 || !(emptyAt < mapAt) {
		t.Error("renderConversations has no empty-list branch ahead of the row map")
	}
	wantIn(t, "renderConversations", render,
		"state.conversations.length === 0",
		`className = "drawer-empty"`,
		"textContent =",
		"replaceChildren",
	)
	if css := readSiteFile(t, "web/app.css"); !strings.Contains(css, ".drawer-empty") {
		t.Error("app.css styles no .drawer-empty: the empty state is words the sheet has never heard of")
	}
}

// TestTheDeleteDialogIsNotAPageElementTheDrawerCouldCover pins the delete's
// ask in its new surroundings: it is still window.confirm — the browser's
// own dialog, drawn above every layer on the page — and never an element
// inside main that an open drawer could sit on top of. The control itself
// stays the delete ticket's: a sibling of the chip, its own aria-label, its
// click wired to the delete and not to the open.
func TestTheDeleteDialogIsNotAPageElementTheDrawerCouldCover(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	del := jsFunctionBody(t, app, "deleteConversation")
	wantIn(t, "deleteConversation", del, "window.confirm(")
	for _, banned := range []string{"showModal", `createElement("dialog")`} {
		if strings.Contains(app, banned) {
			t.Errorf("app.js builds %q: an in-page dialog would sit on the page the drawer covers, "+
				"and the confirm would be trapped behind it", banned)
		}
	}

	render := jsFunctionBody(t, app, "renderConversations")
	if strings.Contains(render, `tab.addEventListener("click", () => deleteConversation`) {
		t.Error("the chip deletes: it must only open, or the drawer hands out destructions on tap")
	}
	if !strings.Contains(render, `aria-label`) {
		t.Error("the row's delete lost its aria-label in the move: a screen reader cannot tell which chat it names")
	}
}

// TestTheConversationListBeatsWhileVisible pins the poll the ticket asked for
// onto the shape that makes its promises true. Read from the shipped source as
// every page rule here is. Two harnesses do run web/ under Node —
// push_smoke_test.go and sw_push_test.go — and each stands in for one browser
// object the push path leans on; the beat needs a document, a visibility state
// and a timer on top of those, which is why its rules are shape-checked here
// and run for real in a throwaway DOM harness outside the repo, one that fails
// loudly on the shapes these assertions describe as broken: a hidden tab
// sending nothing, ten hide/show cycles leaving one live timer, a shown tab
// beating on the spot, one refused request neither stopping the polling nor
// clearing the screen, one notification per new thing.
//
// The timer is the file's only setInterval, owned by the startBeat/stopBeat
// pair through one variable, and both sides of the pair are guarded: a guard
// tested against the one variable is what "exactly once each" means when a
// listener fires for the tenth hide and the tenth show. The listener itself is
// registered exactly once, because a re-registering listener is a
// double-refresh per event.
func TestTheConversationListBeatsWhileVisible(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	if !strings.Contains(app, "const beatMillis = ") {
		t.Error("app.js has no named beat interval constant: the period is an inline number with no stated reason")
	}
	if n := strings.Count(app, "setInterval("); n != 1 {
		t.Errorf("app.js calls setInterval %d times, want one, inside startBeat", n)
	}
	if n := strings.Count(app, "clearInterval("); n != 1 {
		t.Errorf("app.js calls clearInterval %d times, want one, inside stopBeat", n)
	}
	if n := strings.Count(app, "beatTimer = "); n != 3 {
		// declaration, startBeat's setInterval assignment, stopBeat's release;
		// the guard reads with === and never with a trailing space.
		t.Errorf("app.js writes beatTimer %d times, want three: the declaration, startBeat's assignment and "+
			"stopBeat's release — a third writer is a timer the pair cannot clear", n)
	}

	start := jsFunctionBody(t, app, "startBeat")
	wantIn(t, "startBeat", start,
		"if (beatTimer !== null) return;", // the exactly-once guard: a second start adds no second timer
		"beatTimer = setInterval(beat, beatMillis)",
	)
	stop := jsFunctionBody(t, app, "stopBeat")
	wantIn(t, "stopBeat", stop,
		"if (beatTimer === null) return;", // and stopping what is already stopped changes nothing
		"clearInterval(beatTimer)",
		"beatTimer = null", // the guard's variable is released, or a show after a hide could never re-arm
	)

	if n := strings.Count(app, `"visibilitychange"`); n != 1 {
		t.Errorf(`app.js registers a "visibilitychange" listener %d times, want once: a second listener is a second start and stop per event`, n)
	}
	at := strings.Index(app, `document.addEventListener("visibilitychange"`)
	if at < 0 {
		t.Fatal("nothing drives the beat off visibility: a backgrounded tab would keep polling, or a returning one would wait a beat")
	}
	handler, ok := jsBlock(app, at)
	if !ok {
		t.Fatal("the visibilitychange handler is not a balanced block")
	}
	wantIn(t, "the visibilitychange handler", handler,
		`document.visibilityState === "hidden"`,
		"stopBeat()",
		"startBeat()",
		"beat();", // returning refreshes on the spot rather than waiting a beat
	)
	// The hidden branch answers first and returns: "hidden" must not fall
	// through into the start, or a backgrounded tab arms a timer and sends.
	if hiddenAt := strings.Index(handler, `"hidden"`); hiddenAt >= 0 {
		branch, ok := jsBlock(handler, hiddenAt)
		if !ok {
			t.Fatal("the hidden branch is not a balanced block")
		}
		wantIn(t, "the hidden branch", branch, "stopBeat()", "return")
	}

	// A page that loads visible starts beating; one that loads in a
	// background tab starts on its first show, through the same listener —
	// and neither start is followed by an immediate request pair, because
	// boot has just read both of these things.
	wantIn(t, "app.js", app, `if (document.visibilityState !== "hidden") startBeat();`)
}

// TestTheBeatIsTwoRequestsAndNeverOverlaps counts the two requests a beat
// makes — the list, and the open conversation's meta — and pins the guard that
// keeps one pair off the heels of another: taken at the top of the beat, held
// across both awaits, released in a finally so a failure hands it back and the
// next beat runs anyway. A beat due while its predecessor is in flight returns
// at the guard, which is the "abandoned, never overlapped" of the ticket; the
// interval itself keeps its rhythm either way.
func TestTheBeatIsTwoRequestsAndNeverOverlaps(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	beat := jsFunctionBody(t, app, "beat")
	wantIn(t, "beat", beat, "if (beating) return;", "beating = true;")
	guard := strings.Index(beat, "if (beating) return;")
	first := strings.Index(beat, "await ")
	if guard >= 0 && first >= 0 && guard > first {
		t.Error("beat takes its guard after the first request: two beats can put two lists on the wire at once")
	}
	if n := strings.Count(beat, "await "); n != 2 {
		t.Errorf("beat awaits %d requests, want exactly two: the list and the open conversation's meta", n)
	}
	if strings.Contains(beat, "api(") {
		t.Error("beat builds a request of its own; the two it makes are the api() calls the page already has")
	}
	wantIn(t, "beat", beat, "await loadConversations();", "await refreshConversation();")

	if n := strings.Count(jsFunctionBody(t, app, "loadConversations"), "api("); n != 1 {
		t.Errorf("loadConversations makes %d requests, want the one the beat counts", n)
	}
	if n := strings.Count(jsFunctionBody(t, app, "refreshConversation"), "api("); n != 1 {
		t.Errorf("refreshConversation makes %d requests, want the one the beat counts", n)
	}

	// No conversation open — the first-run page, or one whose every chat was
	// deleted — asks for the list and stops: one cheap request, no second
	// one aimed at an empty id.
	open := strings.Index(beat, "if (!state.id) return;")
	meta := strings.Index(beat, "await refreshConversation();")
	if open < 0 || meta < 0 || !(open < meta) {
		t.Error("the beat asks for a conversation's meta before checking that a conversation is open")
	}

	fin := strings.Index(beat, "finally {")
	if fin < 0 {
		t.Fatal("beat has no finally: a failed beat would hold the guard and every later beat would return at it")
	}
	block, ok := jsBlock(beat, fin)
	if !ok {
		t.Fatal("beat's finally is not a balanced block")
	}
	wantIn(t, "beat's finally", block, "beating = false;")

	// A hung request is awaited to its end, never raced: the guard is the
	// whole overlap story, so the pair of awaits must be sequential rather
	// than two promises started together and joined.
	if strings.Contains(beat, "Promise.all") {
		t.Error("beat overlaps its two requests with Promise.all: the pair is one at a time, list first")
	}
}

// TestTheBeatSurvivesAFailure pins what one refused request is allowed to do:
// say a line in the console — the same place a failed list refresh says its
// own, and for the same reason — and nothing else. It does not clear the
// screen, because loadConversations keeps the stale rows standing on a failure
// of its own; it does not stop the interval; and it does not leave a rejection
// unhandled, which is what an awaited refreshConversation without a catch
// would do to a timer callback.
func TestTheBeatSurvivesAFailure(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	beat := jsFunctionBody(t, app, "beat")

	for _, banned := range []string{"clearInterval(", "stopBeat", "state.conversations = []", "state.entries = []"} {
		if strings.Contains(beat, banned) {
			t.Errorf("beat contains %q: a refused request is one dropped beat, not a stopped poll or a blanked screen", banned)
		}
	}
	if !strings.Contains(beat, "console.warn(") {
		t.Error("beat says nothing about a failure anywhere: the console is where bookkeeping failures belong")
	}
	// The meta refresh is the one awaited call that can throw through the
	// beat (loadConversations catches its own), so it is the one the beat
	// must wrap: a throw escaping a timer callback is an unhandled rejection
	// and a screen that stops being read.
	refresh := strings.Index(beat, "await refreshConversation();")
	if refresh < 0 {
		t.Fatal("beat does not refresh the open conversation at all")
	}
	asked, guarded := beat[:refresh], beat[refresh:]
	if !strings.Contains(asked, "try {") || !strings.Contains(guarded, "catch") {
		t.Error("the meta refresh is awaited outside a try/catch: one 502 becomes an unhandled rejection in the timer")
	}
}

// TestNewConversationAndNewOfferNotifyOnce pins the diff that makes "new" a
// fact about the response rather than about a timer: the previous set of
// conversation ids and the last-seen live offer are captured before either
// request rewrites state, and the notice only ever fires for what the response
// added. The same conversation appearing a second time is in the set, says the
// diff, and is silent; the conversation already on screen is excluded by name,
// because the person is looking at it; and a live offer that has not moved
// since the last beat is the offer the stream itself wrote, which is no news.
func TestNewConversationAndNewOfferNotifyOnce(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	beat := jsFunctionBody(t, app, "beat")
	wantIn(t, "beat", beat,
		"const seen = new Set(state.conversations.map((row) => row.id));",
		"const wasLive = state.liveOffer;",
	)
	if before := strings.Index(beat, "new Set(state.conversations.map"); before < 0 || before > strings.Index(beat, "await loadConversations();") {
		t.Error("the beat compares the list against a set captured after the request: every row would read as new, or none would")
	}

	notifyRow := jsBranch(t, "the new-row notice", beat, "for (const row of state.conversations)")
	wantIn(t, "the new-row notice", notifyRow,
		"if (seen.has(row.id) || row.id === state.id) continue;", // seen again is silence; on screen is silence
		"notifyConversation(row.id,",
	)

	// The offer notice requires the pointer to have moved to something live:
	// unchanged, empty, or answered-since are all silence, and a conversation
	// that changed under the beat owns its own news.
	offer := strings.Index(beat, "if (state.id === open && state.liveOffer && state.liveOffer !== wasLive)")
	if offer < 0 {
		t.Fatal("the beat does not condition the offer notice on the live pointer having moved to something live")
	}
	notice, ok := jsBlock(beat, offer)
	if !ok {
		t.Fatal("the offer notice branch is not a balanced block")
	}
	wantIn(t, "the offer notice", notice, "notifyConversation(state.id,")
}

// TestNotificationsRideTheWorkerRegistrationAndAskPermissionOnce pins the
// notice itself: produced through the service worker's registration rather
// than the page's own constructor — so the same call works installed and in a
// tab — carrying the conversation id in the notification's data for the click
// handler to resolve. Permission is asked the first time a notification is
// actually wanted, never on load, and never twice: the denied path returns
// before the ask, so a refused page shows nothing, asks nothing further and
// carries no rejection — the beat keeps running either way.
func TestNotificationsRideTheWorkerRegistrationAndAskPermissionOnce(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	if strings.Contains(stripJSComments(app), "new Notification(") {
		t.Error("app.js constructs a Notification on the page: notifications go through registration.showNotification")
	}
	notify := jsFunctionBody(t, app, "notifyConversation")
	wantIn(t, "notifyConversation", notify,
		`workerRegistration.showNotification(`,
		"data: {id}",
		`if (Notification.permission !== "granted") {`,
		`if (Notification.permission === "denied" || notificationAsked) return;`,
		"notificationAsked = true;",
		"Notification.requestPermission()",
		`answer !== "granted"`,
	)

	// Two call sites in the file, each answering for itself: this one, on the
	// first notice actually wanted, and enablePush's, which sits behind the
	// push button's click — the boot's enablePush(false) only re-news a
	// permission a person already granted, so it never prompts. A load-time ask
	// is a dialog in front of a page nobody has read yet, and neither of these
	// is one: the gesture is the only door to the prompt on either path.
	if n := strings.Count(stripJSComments(app), "Notification.requestPermission("); n != 2 {
		t.Errorf("app.js calls Notification.requestPermission %d times, want two: notifyConversation's on first "+
			"need and enablePush's behind the push button — a third is a prompt nobody asked for", n)
	}
	if n := strings.Count(notify, "Notification.requestPermission("); n != 1 {
		t.Errorf("notifyConversation calls Notification.requestPermission %d times, want the one guarded ask", n)
	}
	if boot := strings.Index(stripJSComments(app), "enablePush(false);"); boot < 0 {
		t.Error("app.js lost the silent boot re-news: every load would prompt for push")
	}

	// Nothing a refused notification can do reaches the screen: the worker
	// call is wrapped, and so is the ask a browser may reject outright.
	if asks := strings.Count(notify, "try {"); asks < 2 {
		t.Errorf("notifyConversation wraps %d calls in try, want the ask and the show: a rejection from either would surface unhandled", asks)
	}
	if !strings.Contains(notify, "if (!workerRegistration) return;") {
		t.Error("notifyConversation does not step aside without a registration: plain http on a LAN address would throw on every notice")
	}
}

// TestTheWorkerOpensTheConversationANotificationNamed closes the loop on the
// other side: the worker's notificationclick handler resolves the id out of
// the notification's own data and gets it to the page's existing select-the-
// row path — a message to a window that exists, since only the page can open
// a conversation the way the drawer does — and to a fresh /?c=<id> tab where
// none does. The pass-through stays the pass-through: this handler touches no
// fetch and no cache, which TestServiceWorkerPassesFetchThrough holds.
func TestTheWorkerOpensTheConversationANotificationNamed(t *testing.T) {
	sw := readSiteFile(t, "web/sw.js")
	at := strings.Index(sw, `addEventListener("notificationclick"`)
	if at < 0 {
		t.Fatal("sw.js has no notificationclick handler: a tapped notification would open nothing")
	}
	handler, ok := jsBlock(sw, at)
	if !ok {
		t.Fatal("the notificationclick handler is not a balanced block")
	}
	wantIn(t, "the notificationclick handler", handler,
		"event.notification.close()",
		"event.notification.data",
		`self.clients.matchAll({type: "window"`,
		"client.postMessage({conversation: id})",
		"client.focus()",
		`"/?c=" + encodeURIComponent(id)`,
	)
	// One handler answers both kinds of tap, and the id it reads has two names:
	// the push payload's conversationID (internal/push's own field, what the
	// push listener above puts on the notification) and the page's own id. A
	// second notificationclick listener would be two windows for one tap, so
	// there is one, and TestServiceWorkerClicksStillOpenTheConversation runs it
	// under Node against the payload the Go side marshals.
	if n := strings.Count(sw, `addEventListener("notificationclick"`); n != 1 {
		t.Errorf("sw.js registers notificationclick %d times, want once: two listeners answer one tap twice", n)
	}
	wantIn(t, "the notificationclick handler", handler, "data.conversationID")

	// The page answers that message with the row's own path, and opens the
	// drawer to show the row it just chose.
	app := readSiteFile(t, "web/app.js")
	wantIn(t, "app.js", app, `navigator.serviceWorker.addEventListener("message"`)
	messAt := strings.Index(app, `navigator.serviceWorker.addEventListener("message"`)
	message, ok := jsBlock(app, messAt)
	if !ok {
		t.Fatal("the worker message handler is not a balanced block")
	}
	wantIn(t, "the worker message handler", message,
		"event.data && event.data.conversation",
		"selectConversation(id)",
		"openDrawer",
	)

	// The id is one the worker can only have received from the page, and the
	// registration is the boot's own: the same pair both halves depend on.
	wantIn(t, "app.js", app, "workerRegistration = registration;")
}

// TestOpeningAConversationClearsItsQuestionBell pins the other message between
// the two halves — the one that goes the opposite way, page to worker, saying
// "this conversation is on a screen now, so take its row down".
//
// Three things are pinned, and the first is the reason this test sits beside the
// worker's own rather than in either file's: the key the page posts and the key
// the worker reads are read here out of the shipped sources, so a rename on one
// side is a failure here rather than a bell that outlives the conversation it
// stood for. Second, the clear is local — no api(), no fetch — because a row is
// the browser's to take down: it goes quiet with the transcript, on a phone whose
// request has not come back, with no push service anywhere in it and no
// dependence on a notification having been delivered. Third, both ways a
// conversation arrives on screen clear their own bell: the resumed open a
// notification's /?c=<id> link takes, and the row selection the drawer and the
// page's own notice go through.
func TestOpeningAConversationClearsItsQuestionBell(t *testing.T) {
	app := readSiteFile(t, "web/app.js")
	sw := readSiteFile(t, "web/sw.js")

	clear := jsFunctionBody(t, app, "clearQuestionBell")
	wantIn(t, "clearQuestionBell", clear,
		"navigator.serviceWorker.ready",
		`if (typeof id !== "string" || id === "") return;`,
		`if (!("serviceWorker" in navigator)) return;`,
	)
	if code := stripJSComments(clear); strings.Contains(code, "api(") || strings.Contains(code, "fetch(") {
		t.Error("clearQuestionBell reaches the server: opening a conversation clears its bell in the browser, " +
			"so no part of it waits on a round trip or on a push service that may be asleep")
	}

	// The key, read out of the page rather than restated here.
	posted := strings.Index(clear, "postMessage({")
	if posted < 0 {
		t.Fatal("clearQuestionBell sends no message to the worker: the row would stand until a retraction " +
			"or a swipe, and neither is a conversation being opened")
	}
	key := clear[posted+len("postMessage("):]
	if colon := strings.Index(key, ":"); colon > 0 {
		key = strings.TrimPrefix(key[:colon], "{")
	} else {
		t.Fatalf("clearQuestionBell's postMessage does not name its key: %q", key)
	}

	at := strings.Index(sw, `addEventListener("message"`)
	if at < 0 {
		t.Fatal("sw.js listens for no message: nothing the page says about an opened conversation arrives")
	}
	handler, ok := jsBlock(sw, at)
	if !ok {
		t.Fatal("the worker's message handler is not a balanced block")
	}
	if !jsKeyStandalone(handler, key) {
		t.Errorf("the page posts %q and the worker's message handler never reads it: the clear goes nowhere", key)
	}
	// What it closes is the conversation's question row, and only that: a fired
	// reminder keeps its own tag, and clearing the shelf because a conversation
	// was opened would be opening a conversation costing a person their bells.
	wantIn(t, "the worker's message handler", handler,
		"closeTag(questionTag(",
	)
	if strings.Contains(stripJSComments(handler), "getNotifications()") ||
		strings.Contains(stripJSComments(handler), "getNotifications({})") {
		t.Error("the opened-conversation clear reads the whole shelf: it names one conversation's tag, " +
			"which is what leaves the events standing")
	}
	if n := strings.Count(sw, `addEventListener("message"`); n != 1 {
		t.Errorf("sw.js registers message %d times, want once", n)
	}

	for _, fn := range []string{"openConversation", "selectConversation"} {
		body := stripJSComments(jsFunctionBody(t, app, fn))
		if n := strings.Count(body, "clearQuestionBell("); n != 1 {
			t.Errorf("%s clears the bell %d times, want once: the conversation it puts on screen is the "+
				"conversation whose row has nothing left to say", fn, n)
		}
	}
}

// scrollHarness is the Node stand-in for the browser: it loads the shipped
// page script whole and prints what the scroll positions were at each step.
// The scenario text lives in JavaScript because the thing under test is the
// page script; the Go side stages the file, runs node, and judges the JSON.
const scrollHarness = `
// The scroll harness: the shipped web/app.js, whole, under a stub DOM with a
// one-dimensional layout model, driving the paths that pin the composer and
// follow the transcript. Every assertion below is about a position — a
// scrollTop, an entry's span against the visible window — never about an
// absence of error.

const fs = require("node:fs");
const appSrc = fs.readFileSync(process.argv[2], "utf8");

// ── the element stand-in ──────────────────────────────────────────────────
// A leaf's height is one 20px line plus one per 40 characters of text it
// holds, so a streamed delta visibly grows the entry it is appended to; a
// container's height is the sum of its children's. The scroll box clamps
// scrollTop to [0, scrollHeight - clientHeight] and dispatches "scroll" on
// every change — the browser's own rule, the one the page's scroll listener
// reads the following flag from.

class El {
  constructor(tag, id) {
    this.tagName = String(tag).toUpperCase();
    this.id = id || "";
    this._classes = new Set();
    this.attrs = {};
    this.dataset = {};
    this.style = {};
    this.children = [];
    this.listeners = {};
    this._text = "";
    this.hidden = false;
    this.disabled = false;
    this.value = "";
    this.inert = false;
    this.focusCount = 0;
    this._scrollTop = 0;
    this.clientHeight = 0;
  }
  get classList() {
    const self = this;
    return {
      add: (c) => self._classes.add(c),
      remove: (c) => self._classes.delete(c),
      toggle: (c, on) => {
        const next = on === undefined ? !self._classes.has(c) : Boolean(on);
        if (next) self._classes.add(c); else self._classes.delete(c);
        return next;
      },
      contains: (c) => self._classes.has(c),
    };
  }
  set className(v) {
    this._classes = new Set(String(v).split(/\s+/).filter(Boolean));
  }
  get className() {
    return Array.from(this._classes).join(" ");
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
  append(...nodes) { for (const n of nodes) this.children.push(n); }
  replaceChildren(...nodes) {
    this.children = nodes.slice();
    // A browser clamps scrollTop when the content shrinks under it, and says
    // so with a scroll event; growth leaves the position alone.
    const max = Math.max(0, this.scrollHeight - this.clientHeight);
    if (this._scrollTop > max) {
      this._scrollTop = max;
      this.dispatch("scroll");
    }
  }
  addEventListener(name, fn) { (this.listeners[name] = this.listeners[name] || []).push(fn); }
  dispatch(name, event) { for (const fn of this.listeners[name] || []) fn(event || {}); }
  querySelectorAll() { return []; } // no CSS engine in a one-dimensional world
  focus() { this.focusCount += 1; }
  get textContent() {
    return this.children.length ? this.children.map((c) => c.textContent).join("") : this._text;
  }
  set textContent(v) { this.children = []; this._text = String(v); }
  get offsetHeight() {
    if (this.children.length) return this.children.reduce((h, c) => h + c.offsetHeight, 0);
    return 20 + 20 * Math.ceil(this._text.length / 40);
  }
  get scrollHeight() {
    return this.children.reduce((h, c) => h + c.offsetHeight, 0);
  }
  get scrollTop() { return this._scrollTop; }
  set scrollTop(v) {
    const max = Math.max(0, this.scrollHeight - this.clientHeight);
    const next = Math.min(Math.max(0, v), max);
    if (next !== this._scrollTop) {
      this._scrollTop = next;
      this.dispatch("scroll");
    }
  }
  // The box the entry occupies inside its scroll parent, in the same one
  // dimension everything else is measured in.
  spanIn(parent) {
    let top = 0;
    for (const child of parent.children) {
      if (child === this) return {top: top, bottom: top + child.offsetHeight};
      top += child.offsetHeight;
    }
    return null;
  }
}

// ── the page, bootable twice ──────────────────────────────────────────────
// Built in the shape index.html ships: main's column of masthead, title,
// transcript, announce, status, push, composer; the drawer beside it. And the
// whole stand-in is a function, because a page boots more than once: the
// draft scenario ends its first page and starts a second over the storage the
// first left behind, which is exactly what a reload is. What outlives a page
// therefore lives outside boot: storeMap is localStorage, convos is the
// store both pages read back, and the beat's captured interval waits there
// for a scenario to call it.

const storeMap = new Map();
storeMap.set("orc.man.conversation", "c1"); // resume a conversation with a history

// The field's line box and its chrome, in the numbers app.css declares for
// it: the scenario's composer arithmetic and the field's own box have to
// speak the same millimetres.
const fieldLine = 22, fieldPad = 17.6, fieldChars = 40;

const intervals = [];
globalThis.setInterval = (fn) => { intervals.push(fn); return intervals.length; };
globalThis.clearInterval = () => {};

// The server stand-in. What one page left in these maps is what the next
// page reads back: a reload reloads a server, not a fresh invention.
function filler(i) {
  return "entry " + i + " carries a little over an eighth of a page of words to render";
}
const convos = new Map();
convos.set("c1", {
  meta: {title: "warm cedar lamp", last_prompt_tokens: 900},
  entries: Array.from({length: 30}, (_, i) => ({
    role: i % 2 === 0 ? "user" : "assistant",
    content: filler(i),
  })),
});
convos.set("c2", {
  meta: {title: "quiet second chat"},
  entries: Array.from({length: 12}, (_, i) => ({
    role: i % 2 === 0 ? "user" : "assistant",
    content: filler(i),
  })),
});
// A path no browser has ever had a space to break at: exactly 120 characters
// of it, unbroken. The page must carry it whole (no ellipsis in JavaScript —
// the wrapping guarantee is CSS's, pinned by the Go half of this test).
const longPath = "/var/lib/orc.man/data/conversations/" + "a".repeat(84);
convos.get("c2").entries.push({role: "assistant", content: longPath});

function makeStream(conversation) {
  const queue = [];
  const waiters = [];
  let closed = false;
  return {
    pushed: 0,
    conversation: conversation,
    push(text) {
      this.pushed += 1;
      // The server stores what it forwards: a terminal line lands in the
      // conversation, so a later refetch shows the exchange the browser saw.
      try {
        const line = JSON.parse(text.trim());
        if (line.entry) convos.get(this.conversation).entries.push(line.entry);
      } catch (_) { /* partial or delta lines are not entries */ }
      const v = new TextEncoder().encode(text);
      if (waiters.length) waiters.shift()({done: false, value: v});
      else queue.push(v);
    },
    close() {
      closed = true;
      for (const w of waiters.splice(0)) w({done: true});
    },
    getReader() {
      return {
        read: () => {
          if (queue.length) return Promise.resolve({done: false, value: queue.shift()});
          if (closed) return Promise.resolve({done: true});
          return new Promise((res) => waiters.push(res));
        },
      };
    },
  };
}

let lastStream = null;
let fetchLog = [];
// The wire the dropped-stream scenario breaks and mends: conversation reads
// answer 503 while the flag stands, every other request rides on untouched.
let failConversationRead = false;
function fetchStub(path, init) {
  const method = (init && init.method) || "GET";
  fetchLog.push(method + " " + path);
  const resp = (obj) => ({ok: true, status: 200, json: async () => obj});
  const key = method + " " + path;
  if (key === "POST /v1/conversations") {
    const id = "c" + (convos.size + 1);
    convos.set(id, {meta: {title: "fresh new chat"}, entries: []});
    return Promise.resolve(resp({id: id, title: "fresh new chat"}));
  }
  const msg = key.match(/^POST \/v1\/conversations\/([^/]+)\/messages$/);
  if (msg) {
    const cid = decodeURIComponent(msg[1]);
    convos.get(cid).entries.push({role: "user", content: JSON.parse(init.body).prompt});
    lastStream = makeStream(cid);
    return Promise.resolve({ok: true, status: 200, body: lastStream, json: async () => ({})});
  }
  const get = key.match(/^GET \/v1\/conversations\/([^/]+)$/);
  if (get) {
    if (failConversationRead)
      return Promise.resolve({ok: false, status: 503, json: async () => ({error: "the wire is down"})});
    const c = convos.get(decodeURIComponent(get[1]));
    if (!c) return Promise.resolve({ok: false, status: 404, json: async () => ({error: "gone"})});
    return Promise.resolve(resp({meta: c.meta, entries: c.entries}));
  }
  if (key === "GET /v1/conversations") {
    return Promise.resolve(resp(
      Array.from(convos.keys()).map((id) => ({id: id, title: convos.get(id).meta.title})),
    ));
  }
  return Promise.resolve({ok: false, status: 404, json: async () => ({error: "no route " + key})});
}

// The transcript's growth observer is real under the stub, shared between
// boots: a scenario fires it when content is meant to have grown.
const observers = [];
globalThis.ResizeObserver = class ResizeObserver {
  constructor(cb) { this.cb = cb; observers.push(this); }
  observe() {}
  unobserve() {}
  disconnect() {}
};
function fireResizers() {
  for (const o of observers) o.cb([], o);
}

function boot() {
  const byId = new Map();
  function el(tag, id) {
    const e = new El(tag, id);
    if (id) byId.set(id, e);
    return e;
  }

  const mainEl = el("main");
  const mastheadEl = el("header", "masthead");
  const menuBtn = el("button", "menu");
  const chatTitleEl = el("h2", "chat-title");
  const hostNameEl = el("div", "host-name");
  const liveEl = el("span", "live");
  const modelPillEl = el("span", "model-pill");
  const titlebarEl = el("div", "titlebar");
  titlebarEl.append(chatTitleEl, hostNameEl);
  mastheadEl.append(menuBtn, titlebarEl, liveEl, modelPillEl);
  const transcriptEl = el("section", "transcript");
  transcriptEl.clientHeight = 400; // the visible box: what a phone leaves for it
  const announceEl = el("p", "announce");
  const statusEl = el("p", "status");
  const pushBtn = el("button", "push");
  pushBtn.hidden = true;
  const pendingEl = el("section", "pending");
  pendingEl.hidden = true;
  const composerEl = el("form", "composer");
  const newMessagesEl = el("button", "new-messages");
  newMessagesEl.hidden = true;
  const composerFieldEl = el("div"); // .composer-field: the one box the field and the send share
  composerFieldEl.classList.add("composer-field");
  const inputEl = el("textarea", "input");
  const sendBtn = el("button", "send");
  composerFieldEl.append(inputEl, sendBtn);
  const composerHintEl = el("p");
  composerHintEl.classList.add("composer-hint");
  composerEl.append(newMessagesEl, composerFieldEl, composerHintEl);

  // The field's box, modelled the way a browser lays one out: one line box per
  // visual line, the vertical padding INSIDE scrollHeight (a browser takes only
  // the border off it), and the border on top of that in offsetHeight. A stub
  // whose scrollHeight carries no padding cannot test the composer's one-line
  // measure at all — it would hide the exact bug that measure exists to avoid,
  // and the composer would report its wrapped shape from the first keystroke.
  const fieldLines = () => String(inputEl.value || "").split("\n")
    .reduce((n, line) => n + Math.max(1, Math.ceil(line.length / fieldChars)), 0);
  Object.defineProperty(inputEl, "scrollHeight", {get: () => fieldLines() * fieldLine + fieldPad});
  Object.defineProperty(inputEl, "clientHeight", {get: () => fieldLines() * fieldLine});
  // The textarea's own border is zero — the box's edge is .composer-field's,
  // and that is a different node — so offsetHeight is the line boxes and the
  // padding, exactly as app.css declares it (border: 0 on the textarea).
  Object.defineProperty(inputEl, "offsetHeight", {get: () => fieldLines() * fieldLine + fieldPad});
  mainEl.append(mastheadEl, transcriptEl, announceEl, statusEl, pushBtn, pendingEl, composerEl);

  const conversationsEl = el("div", "conversations");
  const drawerEl = el("nav", "drawer");
  const newChatBtn = el("button", "new-chat");
  const drawerCloseBtn = el("button", "drawer-close");
  const themeToggleBtn = el("button", "theme-toggle");
  const themeNameEl = el("span", "theme-name");
  drawerEl.append(newChatBtn, drawerCloseBtn, conversationsEl, themeToggleBtn);
  drawerEl.append(themeNameEl);
  el("div", "backdrop");

  const documentStub = {
    visibilityState: "visible",
    hidden: false,
    body: el("body"),
    documentElement: el("html"),
    getElementById: (id) => byId.get(id) || null,
    querySelector: (sel) => (sel === "main" ? mainEl : null),
    createElement: (tag) => el(tag, ""),
    listeners: {},
    addEventListener(name, fn) { (this.listeners[name] = this.listeners[name] || []).push(fn); },
  };

  const localStorageStub = {
    getItem: (k) => (storeMap.has(k) ? storeMap.get(k) : null),
    setItem: (k, v) => storeMap.set(k, String(v)),
    removeItem: (k) => storeMap.delete(k),
  };

  const visualViewport = {
    height: 640,
    width: 360,
    l: {},
    addEventListener(name, fn) { (this.l[name] = this.l[name] || []).push(fn); },
    fire(name) { for (const fn of this.l[name] || []) fn(); },
  };
  const windowStub = {
    innerHeight: 640,
    location: {search: ""},
    matchMedia: () => ({matches: false, addEventListener() {}}),
    visualViewport,
    // Recorded, not swallowed: the draft scenario fires the page's own
    // pagehide hook the way an unload would.
    listeners: {},
    addEventListener(name, fn) { (this.listeners[name] = this.listeners[name] || []).push(fn); },
    // The composer's one-line box: the field's own line height and the sheet's
    // own padding and border, in the numbers app.css declares for it.
    getComputedStyle: () => ({
      lineHeight: "22px",
      paddingTop: "8.8px",
      paddingBottom: "8.8px",
      borderTopWidth: "0px",
      borderBottomWidth: "0px",
    }),
  };

  globalThis.self = globalThis;
  globalThis.window = windowStub;
  globalThis.document = documentStub;
  globalThis.localStorage = localStorageStub;
  globalThis.fetch = fetchStub;
  try { globalThis.navigator = {}; } catch (_) { /* Node's own navigator stands */ }

  new Function(appSrc)();
  return {
    mainEl, mastheadEl, menuBtn, chatTitleEl, hostNameEl, liveEl, modelPillEl, titlebarEl,
    transcriptEl, announceEl, statusEl, pushBtn, pendingEl, composerEl, newMessagesEl,
    composerFieldEl, inputEl, sendBtn, composerHintEl, conversationsEl, drawerEl, newChatBtn,
    drawerCloseBtn, themeToggleBtn, themeNameEl, backdropEl: byId.get("backdrop"),
    documentStub, windowStub, visualViewport, localStorageStub,
  };
}

// The first boot is the page every scenario drives, and the names below are
// its elements; they stay its elements after the draft scenario boots a
// second page over the same storage.
const env = boot();
const {
  mainEl, mastheadEl, menuBtn, chatTitleEl, hostNameEl, liveEl, modelPillEl, titlebarEl,
  transcriptEl, announceEl, statusEl, pushBtn, pendingEl, composerEl, newMessagesEl,
  composerFieldEl, inputEl, sendBtn, composerHintEl, conversationsEl, drawerEl, newChatBtn,
  drawerCloseBtn, themeToggleBtn, themeNameEl,
  documentStub, windowStub, visualViewport,
} = env;

// An unload, fired by hand: whatever the page hung on window for, it gets.
function fireWindow(name) {
  for (const fn of windowStub.listeners[name] || []) fn({});
}

// ── scenario helpers ──────────────────────────────────────────────────────

const out = {};
function tick() { return new Promise((r) => setTimeout(r, 0)); }
async function settle(n) { for (let i = 0; i < (n || 10); i++) await tick(); }
function maxScroll() {
  return Math.max(0, transcriptEl.scrollHeight - transcriptEl.clientHeight);
}
function atBottom() {
  return transcriptEl.scrollTop === maxScroll();
}
function overlapInView(node) {
  const span = node.spanIn(transcriptEl);
  if (!span) return -1;
  const top = Math.max(span.top, transcriptEl.scrollTop);
  const bottom = Math.min(span.bottom, transcriptEl.scrollTop + transcriptEl.clientHeight);
  return Math.max(0, bottom - top);
}
function growDeepest(node) {
  let cur = node;
  while (cur.children.length) cur = cur.children[cur.children.length - 1];
  cur._text += " g".repeat(400); // an image landing, markdown settling: content, not a render
}

(async () => {
  await settle(); // boot: open c1, render, draw the list, close the drawer

  // 1. Opening a conversation lands at the bottom of a long history.
  out.openAtBottom = atBottom();
  out.openPositions = {
    scrollTop: transcriptEl.scrollTop,
    scrollHeight: transcriptEl.scrollHeight,
    clientHeight: transcriptEl.clientHeight,
  };

  // 2. The first render was short and the content grows a moment later: the
  //    ResizeObserver re-asserts the bottom without a second assignment.
  growDeepest(transcriptEl.children[transcriptEl.children.length - 1]);
  const grewTo = transcriptEl.scrollHeight;
  fireResizers();
  out.growthKeepsBottom = atBottom() && transcriptEl.scrollHeight > grewTo - 1;

  // 2b. The host node folds and unfolds the one branch beneath it, and says
  //     which it is with aria-expanded — the tree shape is what you see.
  const hostBtn = conversationsEl.children[0];
  out.hostIsFirst = Boolean(hostBtn && hostBtn.classList.contains("host"));
  // Each fold redraws the branch, so the live host button is read again
  // before every tap, the way a finger always hits whatever is on screen.
  conversationsEl.children[0].dispatch("click");
  out.hostFolded = conversationsEl.children.length === 1 &&
    conversationsEl.children[0].getAttribute("aria-expanded") === "false";
  conversationsEl.children[0].dispatch("click");
  out.hostExpanded = conversationsEl.children.length > 1 &&
    conversationsEl.children[0].getAttribute("aria-expanded") === "true";

  // 3. A switch resets to the bottom even from a scrolled-up view, and the
  //    scrolled-up view showed the affordance on the way.
  transcriptEl.scrollTop = 0;
  out.pillShowsWhenScrolledUp = newMessagesEl.hidden === false;
  const chip = conversationsEl.children
    .map((cell) => cell.children[0])
    .find((b) => b && b.textContent === "quiet second chat");
  if (!chip) throw new Error("the drawer never listed the second conversation");
  chip.dispatch("click");
  await settle();
  out.switchAtBottom = atBottom();
  out.pillHidesOnArrival = newMessagesEl.hidden === true;
  // The 120-character path arrived whole: every character of it is in the
  // transcript, so whatever clips it can only be a box that failed to wrap.
  out.longPathLen120 = longPath.length === 120;
  out.longPathWhole = transcriptEl.children.some((c) => c.textContent.includes(longPath));

  // 4. The first exchange of a brand-new chat: the send path puts the user's
  //    own line in view before a single byte of the model's answer has moved.
  newChatBtn.dispatch("click");
  await settle();
  out.emptyChatAtBottom = atBottom();
  inputEl.value = "the very first message on this chat, ".repeat(60);
  // Enter alone writes a newline; sending is the button or Cmd/Ctrl+Enter.
  // The scenario proves both halves: a bare Enter posts nothing, and the
  // chord does.
  const posted = () => fetchLog.filter((l) => l.endsWith("/messages")).length;
  const beforeEnter = posted();
  inputEl.dispatch("keydown", {key: "Enter", shiftKey: false, preventDefault() {}});
  await settle();
  out.enterAloneNeverSent = posted() === beforeEnter;
  inputEl.dispatch("keydown", {key: "Enter", metaKey: true, shiftKey: false, preventDefault() {}});
  await settle();
  const pushedSoFar = lastStream ? lastStream.pushed : -1;
  const kids = transcriptEl.children;
  const userEl = kids[0];
  out.userEntryFirst = kids.length === 2 && userEl.classList.contains("user");
  out.chordDidSend = posted() === beforeEnter + 1;
  out.noReplyStartedYet = pushedSoFar === 0;
  out.userVisibleOnSend = overlapInView(userEl) >= 40;
  // The drawer's rows speak this turn: the streaming conversation's row is
  // lifted to the top of the branch and says streaming while the reply is
  // still arriving.
  out.rowStreaming = conversationsEl.children[0].classList.contains("host") &&
    conversationsEl.children[1].textContent.includes("streaming") &&
    conversationsEl.children[1].children.some((c) => c.classList.contains("run"));
  // The branch's own tally says how many of its chats are streaming, and it
  // is the host row that carries it.
  out.hostCountsStreamingChats = conversationsEl.children[0].textContent.includes("1 streaming") &&
    conversationsEl.children[0].children.some((c) =>
      c.classList.contains("node-meta") && c.classList.contains("run"));
  out.sendScrolledToBottom = transcriptEl.scrollTop === maxScroll();
  out.sendPositions = {
    scrollTop: transcriptEl.scrollTop,
    scrollHeight: transcriptEl.scrollHeight,
    clientHeight: transcriptEl.clientHeight,
  };

  // 5. The stream: deltas grow the newest line and the view follows.
  lastStream.push(JSON.stringify({delta: "a stream of words ".repeat(40)}) + "\n");
  await settle();
  out.followsFirstDelta = atBottom();
  lastStream.push(JSON.stringify({delta: ", and then some more of them ".repeat(40)}) + "\n");
  await settle();
  out.followsLaterDelta = atBottom();

  // 6. The reply lands: the stored entry is last and on screen.
  lastStream.push(JSON.stringify({
    entry: {role: "assistant", content: "the settled reply ".repeat(60)},
  }) + "\n");
  lastStream.close();
  await settle(16);
  const replyEl = transcriptEl.children[transcriptEl.children.length - 1];
  out.replyIsLast = replyEl.classList.contains("assistant");
  out.replyAtBottom = atBottom();
  out.replyVisible = overlapInView(replyEl) >= 40;

  // 7. A reader of the history is never pulled down: scroll up mid-stream and
  //    every arriving delta leaves the position exactly where it stands,
  //    through the end of the stream included.
  inputEl.value = "second turn, so there is a stream to ignore".repeat(4);
  composerEl.dispatch("submit", {preventDefault() {}});
  await settle();
  transcriptEl.scrollTop = 0; // the person scrolls up to read what they said
  const parkedAt = transcriptEl.scrollTop;
  lastStream.push(JSON.stringify({delta: "news you will not be dragged through ".repeat(60)}) + "\n");
  await settle();
  out.staysUpDuringStream = transcriptEl.scrollTop === parkedAt;
  out.pillStillShown = newMessagesEl.hidden === false;
  lastStream.push(JSON.stringify({
    entry: {role: "assistant", content: "a reply that will not yank ".repeat(60)},
  }) + "\n");
  lastStream.close();
  await settle(16);
  out.staysUpAtStreamEnd = transcriptEl.scrollTop === parkedAt;

  // 8. The beat's redraw moves nothing while the view is parked.
  if (intervals.length === 0) throw new Error("the beat never registered its interval");
  await intervals[0]();
  await settle(16);
  out.beatLeavesParkedView = transcriptEl.scrollTop === parkedAt;

  // 9. The affordance's tap returns to the latest — and a beat landing on the
  //    followed view afterwards (a compaction handoff, a meta refresh) keeps
  //    it at the bottom, never at the top of a redrawn transcript.
  newMessagesEl.dispatch("click");
  out.tapReturnsToBottom = atBottom();
  await intervals[0]();
  await settle(16);
  out.beatKeepsFollowingAtBottom = atBottom();
  inputEl.value = "third turn, to prove following came back".repeat(4);
  composerEl.dispatch("submit", {preventDefault() {}});
  await settle();
  lastStream.push(JSON.stringify({delta: "followed again ".repeat(80)}) + "\n");
  await settle();
  out.followingResumedAfterTap = atBottom();
  lastStream.push(JSON.stringify({entry: {role: "assistant", content: "done"}}) + "\n");
  lastStream.close();
  await settle(16);
  out.bottomAfterFinalReply = atBottom();

  // 10. The keyboard: honoured meta versus the visualViewport fallback, and
  //     where the composer's bottom edge ends up in each.
  windowStub.innerHeight = 420;
  visualViewport.height = 420;
  visualViewport.fire("resize");
  const keyboardShrankLayout = mainEl.dataset.viewportPinning === "resizes-content" &&
    mainEl.style.height === "";
  out.keyboardResizesContentHonoured = keyboardShrankLayout;
  windowStub.innerHeight = 640;
  visualViewport.height = 280;
  visualViewport.fire("resize");
  out.keyboardFallbackEngaged = mainEl.dataset.viewportPinning === "visual-viewport-fallback" &&
    mainEl.style.height === "280px";
  // The composer is the column's last row: its bottom edge is main's bottom.
  const mainHeightPx = mainEl.style.height === "" ? windowStub.innerHeight :
    parseFloat(mainEl.style.height);
  out.composerBottomAboveKeyboard = mainHeightPx === visualViewport.height;
  windowStub.innerHeight = 640;
  visualViewport.height = 640;
  visualViewport.fire("resize");
  out.pinningReleasedWithKeyboard = mainEl.style.height === "" &&
    mainEl.dataset.viewportPinning === "resizes-content";

  // 11. The textarea growing does not fight the pin: the transcript gives up
  //     exactly the height the composer takes, and the newest message stays
  //     on screen (the column's bottom edge is fixed, so the composer's top
  //     edge — and only that — moves up).
  const beforeBox = transcriptEl.clientHeight;
  transcriptEl.clientHeight = beforeBox - 60; // the textarea's growth, taken off the flex remainder
  fireResizers();
  out.growthShrinksTranscript = transcriptEl.clientHeight === beforeBox - 60;
  const newest = transcriptEl.children[transcriptEl.children.length - 1];
  out.newestStillInViewAfterGrowth = atBottom() && overlapInView(newest) >= 20;

  // 12. The gate's ask arrives on the reply channel itself: the pending_ask
  //     line the server writes the moment it records a new ask puts the
  //     panel and its buttons on screen while the turn is still streaming —
  //     no reload, no tap, no waiting for the reply to finish. Before this
  //     turn the panel is hidden, so a page that never learned of the ask
  //     fails here rather than blinking.
  out.noAskBeforeTheTurn = pendingEl.hidden === true;
  inputEl.value = "draft the ticket, and mind the gate";
  composerEl.dispatch("submit", {preventDefault() {}});
  await settle();
  lastStream.push(JSON.stringify({delta: "one moment — "}) + "\n");
  await settle();
  const ask = {
    id: "aSk01", tool: "task_new", arguments: "{\"project\":\"orc.man\"}",
    ref: "orc.man", conversation: lastStream.conversation,
    created: "2026-01-01T00:00:00Z", expires: "2026-01-02T00:00:00Z", state: "waiting",
  };
  // The ask reaches the page only through the stream line: the meta mirror
  // is deliberately NOT yet in place, so no read of the conversation could
  // satisfy the two assertions below. A page that does not understand the
  // line can only fail them — and if it aborts the stream over the line, the
  // post-turn re-read it then performs finds no ask in meta, so the panel
  // goes back to hidden and the failure still lands here.
  lastStream.push(JSON.stringify({pending_ask: ask}) + "\n");
  await settle();
  out.askShownMidStream = pendingEl.hidden === false &&
    pendingEl.textContent.includes("task_new");
  out.askButtonsMidStream = pendingEl.children.length === 1 &&
    pendingEl.children[0].children.some((b) => b.tagName === "BUTTON" && b.textContent === "Approve") &&
    pendingEl.children[0].children.some((b) => b.tagName === "BUTTON" && b.textContent === "Decline");
  // The reply carries on streaming over the ask, and the ask stays.
  lastStream.push(JSON.stringify({delta: "the call is waiting on you."}) + "\n");
  await settle();
  out.askStillShownDuringTurn = pendingEl.hidden === false;
  // The store has the ask now — the server recorded it before it told
  // anyone — so the turn's closing meta re-read finds it, exactly as the
  // entry mirror above stands for the transcript.
  convos.get(lastStream.conversation).meta.pending_actions = [ask];
  lastStream.push(JSON.stringify({
    entry: {role: "assistant", content: "stopped at the gate; the ask waits for you"},
  }) + "\n");
  lastStream.close();
  await settle(16);
  // The turn's closing meta re-read — the page's standing post-turn state
  // read — keeps the ask the stream announced rather than clearing it.
  out.askSurvivesTheTurnEnd = pendingEl.hidden === false &&
    pendingEl.textContent.includes("task_new");
  // And the row of the conversation the ask holds says waiting on you once
  // the turn itself is over: streaming is what was true while it streamed,
  // waiting is what is true now, and the row keeps up with both.
  out.rowWaitsOnAsk = conversationsEl.children.some(
    (c) => c.textContent.includes("waiting on you"),
  );

  // 12b. What a finished turn leaves on the screen. A tool's outcome reaches
  //      this page the way internal/server stores it — an assistant entry
  //      whose content opens with the command's name, because no stored role
  //      exists for anything else — and the design puts it in the log column.
  //      Prose that merely opens with a word and a colon is prose still: the
  //      tell is a server tool name, lower_case_with_underscores.
  const lastRow = () => transcriptEl.children[transcriptEl.children.length - 1];
  const turnWithStoredEntry = async (content) => {
    inputEl.value = "whatever asks for " + content.slice(0, 8);
    composerEl.dispatch("submit", {preventDefault() {}});
    await settle();
    lastStream.push(JSON.stringify({entry: {role: "assistant", content: content}}) + "\n");
    lastStream.close();
    await settle(16);
    return lastRow();
  };
  const toolRow = await turnWithStoredEntry(
    'task_new: Created ticket 7c4eacc0 "file the weekly report" (goal: prove the drawer)');
  out.toolResultIsALogRow = toolRow.classList.contains("tool");
  out.toolRowNamesTheCall = toolRow.children.some((c) =>
    c.classList.contains("name") && c.textContent === "task_new");
  const proseRow = await turnWithStoredEntry(
    "Both paths: the first one holds, and that is that.");
  out.proseKeepsItsBubble = proseRow.classList.contains("entry") &&
    proseRow.classList.contains("assistant") &&
    proseRow.children.some((c) => c.classList.contains("body") &&
      c.textContent.includes("Both paths"));

  // The turn's own state, said out loud. The transcript is deliberately not a
  // live region — a streamed sentence would interrupt a screen reader every few
  // words — so what the region gets is the state, once per change: the wait on
  // a decision while an ask stands, then the turn arriving.
  out.announcesTheWait = announceEl.textContent.includes("waiting on your decision");
  newChatBtn.dispatch("click");
  await settle();
  inputEl.value = "a fresh chat, where nothing waits";
  composerEl.dispatch("submit", {preventDefault() {}});
  await settle();
  const saidSending = announceEl.textContent;
  out.announcesTheTurn = saidSending === "sending" || saidSending === "answering";
  lastStream.push(JSON.stringify({delta: "the reply is on its way "}) + "\n");
  await settle();
  out.announcesTheAnswer = announceEl.textContent === "answering";
  const saidOnce = announceEl.textContent;
  lastStream.push(JSON.stringify({delta: "and keeps going"}) + "\n");
  await settle();
  out.announcesEachStateOnce = announceEl.textContent === saidOnce;
  lastStream.push(JSON.stringify({
    entry: {role: "assistant", content: "the reply, settled"},
  }) + "\n");
  lastStream.close();
  await settle(16);

  // 13. The composer's two shapes follow the text, not the viewport: empty
  //     dims the button, one line keeps the single shape, and the moment the
  //     text wraps the button drops to a row of its own (the class the sheet
  //     paints, toggled by the field's own arithmetic).
  inputEl.value = "";
  inputEl.dispatch("input", {});
  out.emptyDimsButton = composerEl.classList.contains("empty") &&
    !composerEl.classList.contains("multi");
  inputEl.value = "a single line, nothing more";
  inputEl.dispatch("input", {});
  out.singleLineShape = !composerEl.classList.contains("multi") &&
    !composerEl.classList.contains("empty");
  // The measure has to carry the field's padding: one line of text reports a
  // line box *plus* that padding through scrollHeight, so a threshold of the
  // bare line box calls the very first word wrapped and the single-line shape
  // never appears on a real phone.
  out.oneLineStillReportsItsPadding = inputEl.scrollHeight > 22 &&
    !composerEl.classList.contains("multi");
  inputEl.value = "two\nlines, and the button drops";
  inputEl.dispatch("input", {});
  out.wrappedShape = composerEl.classList.contains("multi") &&
    !composerEl.classList.contains("empty");
  // Wrapped by width alone, with no newline typed at all.
  inputEl.value = "x".repeat(120);
  inputEl.dispatch("input", {});
  out.widthWrapDropsButton = composerEl.classList.contains("multi");
  // And the growth stops at five lines: the field scrolls instead of taking
  // the transcript's world with it.
  inputEl.value = "y".repeat(40 * 12);
  inputEl.dispatch("input", {});
  out.heightCeilsAtFiveLines =
    Math.abs(parseFloat(inputEl.style.height) - (5 * fieldLine + fieldPad)) < 0.01;

  // 14. The dot does not lie, and the page comes back whole. A conversation
  //     read that fails dims the live indicator while the beat keeps trying;
  //     the beat that reaches the server again lights it, and the transcript
  //     resumes from the store — entry for entry what the log holds, with the
  //     line the log wrote while the page was blind and no second copy of
  //     anything it had already shown. The dim is the criterion: a dot that
  //     keeps pulsing through a dead wire is a page lying about itself.
  const current = storeMap.get("orc.man.conversation");
  failConversationRead = true;
  await intervals[0]();
  await settle(16);
  out.liveDimsOnADroppedRead = liveEl.textContent === "paused" &&
    liveEl.classList.contains("off");
  // While the page could not read, the log kept writing: a line lands that
  // this page never streamed, and only a whole re-read of the store can put
  // it on screen.
  convos.get(current).entries.push({role: "assistant", content: "written while the page was blind"});
  failConversationRead = false;
  await intervals[0]();
  await settle(16);
  out.liveReturnsWhenReadsRecover = liveEl.textContent === "live" &&
    !liveEl.classList.contains("off");
  out.transcriptResumesFromTheStore =
    transcriptEl.children.length === convos.get(current).entries.length &&
    transcriptEl.textContent.includes("written while the page was blind");

  // 15. The half-written message outlives the page. Nothing writes the draft
  //     shelf while a person types — switching and sending flush it — so the
  //     unload is the one moment that can still save the sentence typed into
  //     the conversation now open. A page without the pagehide hook loses it,
  //     which is what the shelf assertions are for; the boot after them is
  //     what a reload is: a new page, the same storage, the same conversation
  //     resumed, the words back in the field.
  const draftText = "half a sentence, left mid-thought";
  inputEl.value = draftText;
  inputEl.dispatch("input", {});
  out.draftUnwrittenBeforeUnload = localStorage.getItem("orc.man.draft." + current) === null;
  fireWindow("pagehide");
  out.draftFlushedOnPageHide = localStorage.getItem("orc.man.draft." + current) === draftText;
  const second = boot();
  await settle(16);
  out.draftSurvivesTheReload = second.inputEl.value === draftText;

  // A last word about what is on screen, for the failure report.
  out.transcriptTail = transcriptEl.children.slice(-3).map((c) => c.className + "|" +
    c.textContent.slice(0, 40));
  out.fetchCount = fetchLog.length;
  out.done = true;

  process.stdout.write(JSON.stringify(out, null, 1) + "\n");
})().catch((err) => {
  process.stderr.write("harness: " + (err && err.stack || err) + "\n" +
    JSON.stringify(out, null, 1) + "\n");
  process.exit(1);
});
`

// cssRule returns the declaration block of the top-level selector, so a test
// can ask app.css what it actually declares for one element rather than what
// the nearest comment hoped for it. jsBlock's brace scan reads the block; the
// selector has to open its own rule line, so a mention inside another block
// cannot answer for the rule itself.
func cssRule(t *testing.T, css, selector string) string {
	t.Helper()
	at := strings.Index(css, "\n"+selector+" {")
	if at < 0 {
		t.Fatalf("app.css has no top-level rule for %s", selector)
	}
	block, ok := jsBlock(css, at)
	if !ok {
		t.Fatalf("the rule for %s is not a balanced block", selector)
	}
	return strings.Join(strings.Fields(block), " ")
}

// cssDecl returns the value of one property inside a rule block, or the empty
// string when the rule declares none — the absence is the answer a caller
// branches on, so it comes back rather than failing here.
func cssDecl(rule, property string) string {
	for _, decl := range strings.Split(rule, ";") {
		name, value, found := strings.Cut(decl, ":")
		if found && strings.TrimSpace(name) == property {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// TestTranscriptCarriesTheFlexFloorThatMakesItTheOnlyScrollRegion pins the
// mechanism the composer pin rests on, read from the shipped files: the
// scrollable flex child carries min-height: 0 (without it a flex item's
// automatic minimum is its content height, so the transcript box grows to the
// conversation instead of to the viewport's remainder — the root cause of the
// composer below the fold, the page scrolled to somewhere, and the newest
// message off screen); the composer sits out of the flex give-and-take with
// flex: 0 0 auto and pads its bottom by the safe-area inset; main clips, so
// nothing but the transcript can scroll; the viewport meta carries
// viewport-fit=cover (where the inset is honoured) and
// interactive-widget=resizes-content (the keyboard resizes the layout
// viewport rather than covering it); and the jump-to-latest affordance ships
// hidden inside the composer.
func TestTranscriptCarriesTheFlexFloorThatMakesItTheOnlyScrollRegion(t *testing.T) {
	css := readSiteFile(t, "web/app.css")
	html := readSiteFile(t, "web/index.html")

	transcript := cssRule(t, css, "#transcript")
	wantIn(t, "#transcript", transcript, "flex: 1", "overflow-y: auto")
	if !strings.Contains(transcript, "min-height: 0") {
		t.Error("#transcript carries no min-height: 0: as a flex child its minimum is its content height, so the box grows to the conversation, the composer drops below the fold, and its own scrolling is meaningless")
	}

	composer := cssRule(t, css, "#composer")
	wantIn(t, "#composer", composer, "flex: 0 0 auto", "position: relative")
	pillRule := cssRule(t, css, "#new-messages")
	wantIn(t, "#new-messages", pillRule,
		"position: absolute",           // no row of the composer's own layout
		"bottom: calc(100% + 0.35rem)") // above the composer's top edge, riding it when the textarea grows
	if !strings.Contains(cssDecl(composer, "padding-bottom"), "env(safe-area-inset-bottom)") {
		t.Error(`#composer's padding-bottom does not carry env(safe-area-inset-bottom): on a home-bar device the composer would sit under the inset`)
	}

	main := cssRule(t, css, "main")
	wantIn(t, "main", main, "flex-direction: column", "height: 100dvh", "overflow: hidden")

	metaAt := strings.Index(html, `name="viewport"`)
	if metaAt < 0 {
		t.Fatal(`index.html has no viewport meta`)
	}
	tagEnd := metaAt + strings.Index(html[metaAt:], ">")
	for _, want := range []string{"viewport-fit=cover", "interactive-widget=resizes-content"} {
		if !strings.Contains(html[metaAt:tagEnd], want) {
			t.Errorf("the viewport meta does not carry %s", want)
		}
	}

	pill := strings.Index(html, `id="new-messages"`)
	composerAt := strings.Index(html, `id="composer"`)
	composerEnd := strings.Index(html, `</form>`)
	if pill < 0 || !(composerAt < pill && pill < composerEnd) {
		t.Error(`#new-messages is not inside the composer form: the affordance needs the composer's top edge to float above`)
	}
	if pillTag := html[strings.LastIndex(html[:pill], "<button") : pill+strings.Index(html[pill:], ">")]; !strings.Contains(pillTag, "hidden") {
		t.Error("#new-messages is not hidden in the markup: the view opens at the bottom, where it has nothing to announce")
	}
}

// TestComposerAndTranscriptFitEveryPhoneViewport does the arithmetic the
// declarations commit to: lay the column out the way CSS 2.1 and the flexbox
// spec lay a flex column out — every flex: 0 0 auto row at its content height,
// the flex: 1 child into the remainder, floored by its own min-height — with
// the numbers read out of the shipped sheet, and assert the geometry the
// ticket demands at four phone viewports: the composer's height plus the
// transcript's height plus the masthead's height is at most the viewport, the
// transcript is exactly the space that is left, and the composer's bottom edge
// lands on the viewport's bottom edge.
//
// The check bites the way the bug happened: the transcript's floor is its
// min-height, and a conversation's content height stands in for what a long
// chat would demand of the box. With min-height auto the sum overruns the
// viewport and the composer's bottom edge falls below it — which is exactly
// the removed line's failure mode, so this fails if the declaration ever goes
// missing again, rather than only looking at whether the words are there.
func TestComposerAndTranscriptFitEveryPhoneViewport(t *testing.T) {
	css := readSiteFile(t, "web/app.css")
	html := readSiteFile(t, "web/index.html")

	root := cssRule(t, css, ":root")
	mastheadH := cssPx(t, "--masthead-height", cssDecl(root, "--masthead-height"))
	if d := cssDecl(cssRule(t, css, "#masthead"), "height"); d != "var(--masthead-height)" {
		t.Errorf(`#masthead's height is %q, want the var, so the drawer's stop line and this arithmetic could disagree`, d)
	}

	// The title lives inside the masthead — the design stacks the conversation
	// name over the host name under one fixed 52px bar — so it adds nothing to
	// the fixed rows: the bar's height is the whole of it.
	statusRule := cssRule(t, css, ".status")
	statusH := cssPx(t, ".status font-size", cssDecl(statusRule, "font-size"))
	margin := strings.Fields(cssDecl(statusRule, "margin"))
	if len(margin) < 3 {
		t.Fatalf(`.status's margin is %q, want the bottom offset readable from it`, cssDecl(statusRule, "margin"))
	}
	statusH += cssPx(t, ".status margin-bottom", margin[2])

	composerRule := cssRule(t, css, "#composer")
	padBottom := strings.NewReplacer("calc(", "", "env(safe-area-inset-bottom)", "0", ")", "").Replace(cssDecl(composerRule, "padding-bottom"))
	composerH := 0.0
	for _, part := range strings.Split(padBottom, "+") {
		composerH += cssPx(t, "#composer padding-bottom", strings.TrimSpace(part))
	}
	// The composer's content is the textarea's intrinsic box plus the hint row
	// under it, separated by the form's own gap: rows × the field's own line
	// box (font-size × line-height — the field sets them itself because app.js
	// grows the height by exactly this arithmetic, one line at rest, five at
	// most), plus the field's padding and the one box's edge, never less than
	// its min-height. (The send button and the hidden jump-to-latest pill add
	// no height at one line: the pill is absolute and the button is the field
	// box's own end cap, stretched to its height inside the same edge; only
	// the wrapped state, which no viewport in this arithmetic is shown in,
	// drops it to a row of its own.)
	rowsTag := html[strings.Index(html, `<textarea`):strings.Index(html, `</textarea>`)]
	rows := strings.Fields(strings.TrimSuffix(rowsTag, ">"))
	var rowCount float64
	for _, field := range rows {
		if value, ok := strings.CutPrefix(field, `rows="`); ok {
			parsed, err := strconv.ParseFloat(strings.TrimSuffix(value, `"`), 64)
			if err != nil {
				t.Fatalf(`the textarea's rows are %q: %v`, field, err)
			}
			rowCount = parsed
		}
	}
	if rowCount == 0 {
		t.Fatal(`index.html's textarea carries no rows attribute for the composer's height`)
	}
	textareaRule := cssRule(t, css, "textarea")
	taPad := strings.Fields(cssDecl(textareaRule, "padding"))
	if len(taPad) < 2 {
		t.Fatalf(`textarea padding is %q, want the vertical measure readable from it`, cssDecl(textareaRule, "padding"))
	}
	// The edge belongs to the one box the field and the send share, so it is
	// read from there — and the field itself must declare none, or the design's
	// single control is two boxes with a seam between them.
	fieldRule := cssRule(t, css, ".composer-field")
	fieldBorder := strings.Fields(cssDecl(fieldRule, "border"))
	if len(fieldBorder) == 0 {
		t.Fatalf(`.composer-field's border is %q, want the box's edge readable from it`, cssDecl(fieldRule, "border"))
	}
	borderPx := cssPx(t, ".composer-field border", fieldBorder[0])
	if d := cssDecl(textareaRule, "border"); d != "0" {
		t.Errorf(`textarea's border is %q, want 0: one shape has one edge, and it is .composer-field's`, d)
	}
	taFont := cssPx(t, "textarea font-size", cssDecl(textareaRule, "font-size"))
	taLine, err := strconv.ParseFloat(cssDecl(textareaRule, "line-height"), 64)
	if err != nil {
		t.Fatalf(`textarea line-height is %q, want a plain number the composer's height maths can use`,
			cssDecl(textareaRule, "line-height"))
	}
	contentH := rowCount*taFont*taLine + 2*cssPx(t, "textarea padding", taPad[0]) + 2*borderPx
	if minH := cssDecl(textareaRule, "min-height"); minH != "" {
		if floor := cssPx(t, "textarea min-height", minH); contentH < floor {
			contentH = floor
		}
	}
	gap := cssPx(t, "#composer gap", strings.TrimSuffix(cssDecl(composerRule, "gap"), "))"))
	hintRule := cssRule(t, css, ".composer-hint")
	hintFont := cssPx(t, ".composer-hint font-size", cssDecl(hintRule, "font-size"))
	hintLine, err := strconv.ParseFloat(cssDecl(hintRule, "line-height"), 64)
	if err != nil {
		t.Fatalf(`.composer-hint line-height is %q, want a plain number`, cssDecl(hintRule, "line-height"))
	}
	composerH += gap + contentH + hintFont*hintLine

	// The conversation the geometry is proven against: a hundred entries of
	// ordinary height — everything the box could ever be asked to hold that
	// the remainder cannot absorb.
	const conversationH = 6000.0

	for _, viewportH := range []float64{640, 844, 915, 1024} { // 360, 390, 412, 768 wide
		fixed := mastheadH + statusH + composerH
		transcriptH := viewportH - fixed
		if transcriptH <= 0 {
			t.Errorf("viewport %v: nothing is left for the transcript after the fixed rows (%v), so no layout could pin the composer", viewportH, fixed)
			continue
		}
		floor := 0.0
		if cssDecl(cssRule(t, css, "#transcript"), "min-height") != "0" {
			floor = conversationH // min-height: auto — the box may not come smaller than the conversation
		}
		if transcriptH < floor {
			transcriptH = floor
		}
		if sum := mastheadH + transcriptH + composerH; sum > viewportH {
			t.Errorf("viewport %v: masthead (%v) + transcript (%v) + composer (%v) = %v exceeds it — the composer is below the fold, which is the bug this ticket exists for",
				viewportH, mastheadH, transcriptH, composerH, sum)
		}
		if bottom := fixed + transcriptH; bottom < viewportH-0.001 || bottom > viewportH+0.001 {
			t.Errorf("viewport %v: the composer's bottom edge lands at %v, want it on the viewport's bottom edge %v", viewportH, bottom, viewportH)
		}
	}
}

// TestTheTranscriptHasOneScrollOwner pins the state discipline onto the page
// script: one following flag with exactly one writer, one scrollToLatest, one
// scroll listener that maintains the flag against a few-lines threshold, and
// no other assignment to transcriptEl.scrollTop anywhere in the file — so no
// second code path can yank a reader of the history back down. render scrolls
// only while following, the send path scrolls unconditionally (your own words
// before the model has started), every open re-asserts the bottom, a
// ResizeObserver of the transcript box and its entries re-asserts it when the
// content settles later, and the visualViewport fallback both pins main's
// height to the visible band and records which mechanism the phone used.
func TestTheTranscriptHasOneScrollOwner(t *testing.T) {
	app := readSiteFile(t, "web/app.js")

	if n := strings.Count(app, "transcriptEl.scrollTop ="); n != 1 {
		t.Errorf("app.js assigns transcriptEl.scrollTop %d times, want exactly once, inside scrollToLatest", n)
	}
	if at := strings.Index(app, "transcriptEl.scrollTop ="); at < strings.Index(app, "function scrollToLatest(") {
		t.Error("the one scrollTop assignment sits outside scrollToLatest: then who owns the scroll position")
	}
	// one declaration and one writer of the flag, and of the affordance.
	if n := strings.Count(app, "following ="); n != 2 {
		t.Errorf("app.js writes 'following =' %d times, want twice: the let, and setFollowing's single assignment", n)
	}
	if n := strings.Count(app, "newMessagesEl.hidden ="); n != 1 {
		t.Errorf("app.js writes newMessagesEl.hidden %d times, want once, in setFollowing, so the pill cannot disagree with the view", n)
	}
	if n := strings.Count(app, `transcriptEl.addEventListener("scroll"`); n != 1 {
		t.Errorf("app.js registers %d transcript scroll listeners, want one: that listener owns the following flag", n)
	}
	scrollAt := strings.Index(app, `transcriptEl.addEventListener("scroll"`)
	if scrollAt < 0 {
		t.Fatal("no transcript scroll listener")
	}
	listener, ok := jsBlock(app, scrollAt)
	if !ok {
		t.Fatal("the transcript scroll listener is not a balanced block")
	}
	wantIn(t, "the scroll listener", listener, "followSlackPx", "scrollHeight", "clientHeight")
	wantIn(t, "app.js", app, "const followSlackPx = 4 * 16 * 1.5") // a few lines, not === scrollHeight

	render := jsFunctionBody(t, app, "render")
	if strings.Contains(render, "scrollTop") {
		t.Error("render assigns scrollTop itself: the redraw must go through the flag, or it yanks the parked reader to the bottom")
	}
	wantIn(t, "render", render,
		"if (following) scrollToLatest();",
		"contentWatcher.unobserve(node)", // outgoing children leave the watcher
		"contentWatcher.observe(node)",   // incoming ones join it
	)

	send := jsFunctionBody(t, app, "send")
	pushed, scrolled := strings.Index(send, `state.entries.push({role: "user"`), strings.Index(send, "scrollToLatest();")
	if pushed < 0 || scrolled < 0 || scrolled < pushed {
		t.Error("send does not scroll to the user's own entry after appending it: the first message sent has to be on screen before the model has started")
	}

	for _, name := range []string{"selectConversation", "newConversation"} {
		wantIn(t, name, jsFunctionBody(t, app, name), "scrollToLatest();")
	}
	boot := app[strings.LastIndex(app, "openConversation(directLink)"):]
	if !strings.Contains(boot, "scrollToLatest();") {
		t.Error("the boot render does not re-assert the bottom: opening the page must land on the newest line")
	}

	wantIn(t, "the content watcher", app,
		"new ResizeObserver",
		"contentWatcher.observe(transcriptEl)",
		"if (following) scrollToLatest();", // growth re-asserts the bottom only for a view that follows
	)

	wantIn(t, "the keyboard fallback", app,
		"window.visualViewport",
		`addEventListener("resize", pinComposerToViewport)`,
		`mainEl.style.height = vv.height + "px"`,
		`mainEl.dataset.viewportPinning = "visual-viewport-fallback"`,
		`mainEl.dataset.viewportPinning = "resizes-content"`,
	)
	if !strings.Contains(app, "newMessagesEl.addEventListener(\"click\", () => scrollToLatest())") {
		t.Error("the new-messages affordance is wired to nothing: its tap is supposed to reach the latest")
	}
}

// cssPx reads one <number><unit> measure as pixels: rem at the page's own 16px
// root, px (and a bare 0) as itself. Anything else is the test's error to
// report, not a silent zero.
func cssPx(t *testing.T, what, value string) float64 {
	t.Helper()
	i := 0
	for i < len(value) && (value[i] == '.' || value[i] == '-' || (value[i] >= '0' && value[i] <= '9')) {
		i++
	}
	number, err := strconv.ParseFloat(value[:i], 64)
	if err != nil || i == 0 {
		t.Fatalf("%s = %q is not a number with a unit: %v", what, value, err)
	}
	switch unit := strings.TrimSpace(value[i:]); unit {
	case "", "px":
		return number
	case "rem":
		return number * 16
	}
	t.Fatalf("%s = %q: this test knows rem and px, nothing else", what, value)
	return 0
}

// TestViewportScrollBehaviourUnderNode runs the shipped web/app.js — whole,
// unmodified, from the embed — under a stub DOM with a one-dimensional layout
// model, and holds the result to positions. What the mock supplies is what a
// container cannot carry: elements with heights (a leaf is one 20px line plus
// one per 40 characters it holds, so a streamed delta visibly grows its
// entry), a scroll box that clamps scrollTop to its content and dispatches
// "scroll" on every change like a browser does, a fetch whose reply stream
// delivers exactly the chunks the scenario pushes and no others, and a
// ResizeObserver whose delivery the scenario rings on purpose. What it asserts
// is the ticket's list, every one about where the scroll position is, not
// about whether anything complained:
//
//   - opening a conversation lands at the bottom, and a first render that
//     grows a moment later stays there (the ResizeObserver, not one hopeful
//     assignment);
//   - the send path has the user's own entry in view before a single stream
//     byte has moved, and the reply keeps the bottom when it lands;
//   - deltas are followed while the view is at the bottom;
//   - a view scrolled up is not moved by arriving content, the end of the
//     stream included, nor by the beat's redraw; the affordance shows while
//     away, its tap returns, and following resumes on that gesture;
//   - the keyboard records which mechanism it used — the honoured
//     interactive-widget or the visualViewport fallback — and leaves the
//     composer's bottom edge on the visible band either way, and a growing
//     textarea shrinks the transcript without sliding the newest message off;
//   - an approval ask streamed mid-turn (the gate's pending_ask line) shows
//     the panel and its buttons while the reply is still streaming, with no
//     reload and no tap, and the turn's closing meta re-read keeps it;
//   - a conversation read that fails dims the live dot while the beat keeps
//     trying, the beat that lands lights it again, and the transcript resumes
//     from the store — the lines written while the page was blind included,
//     no line twice;
//   - the half-written message survives the reload: the unload flushes the
//     draft, and a second boot over the same storage — the same server too,
//     since the page's stand-ins are a function now — finds the words back
//     in the field.
//
// Node is a development check and not a dependency, exactly as in
// sw_push_test.go and push_smoke_test.go: without it this skips.
func TestViewportScrollBehaviourUnderNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the scroll scenarios run the shipped page script under Node's DOM stand-in")
	}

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
	if err := os.WriteFile(harnessPath, []byte(scrollHarness), 0o600); err != nil {
		t.Fatalf("stage the harness: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, node, harnessPath, appPath).CombinedOutput()
	if err != nil {
		t.Fatalf("the page script failed under the scroll harness: %v\n%s", err, out)
	}

	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("the harness output is not the JSON it promises: %v\n%s", err, out)
	}
	for _, step := range []string{
		"openAtBottom", "growthKeepsBottom",
		"pillShowsWhenScrolledUp", "hostIsFirst", "hostFolded", "hostExpanded",
		"switchAtBottom", "longPathLen120", "longPathWhole", "pillHidesOnArrival",
		"emptyChatAtBottom", "enterAloneNeverSent", "chordDidSend",
		"userEntryFirst", "noReplyStartedYet",
		"userVisibleOnSend", "rowStreaming", "sendScrolledToBottom",
		"followsFirstDelta", "followsLaterDelta",
		"replyIsLast", "replyAtBottom", "replyVisible",
		"staysUpDuringStream", "pillStillShown", "staysUpAtStreamEnd",
		"beatLeavesParkedView", "tapReturnsToBottom", "beatKeepsFollowingAtBottom",
		"followingResumedAfterTap",
		"bottomAfterFinalReply",
		"keyboardResizesContentHonoured", "keyboardFallbackEngaged",
		"composerBottomAboveKeyboard", "pinningReleasedWithKeyboard",
		"growthShrinksTranscript", "newestStillInViewAfterGrowth",
		"emptyDimsButton", "singleLineShape", "oneLineStillReportsItsPadding",
		"wrappedShape", "widthWrapDropsButton", "heightCeilsAtFiveLines",
		"hostCountsStreamingChats",
		"toolResultIsALogRow", "toolRowNamesTheCall", "proseKeepsItsBubble",
		"announcesTheWait", "announcesTheTurn", "announcesTheAnswer", "announcesEachStateOnce",
		"noAskBeforeTheTurn", "askShownMidStream", "rowWaitsOnAsk", "askButtonsMidStream",
		"askStillShownDuringTurn", "askSurvivesTheTurnEnd",
		"liveDimsOnADroppedRead", "liveReturnsWhenReadsRecover",
		"transcriptResumesFromTheStore",
		"draftUnwrittenBeforeUnload", "draftFlushedOnPageHide", "draftSurvivesTheReload",
		"done",
	} {
		if got[step] != true {
			t.Errorf("the scroll scenario failed at %s\n%s", step, out)
		}
	}
}

// The gate's waiting room in the page. The asks are the conversation's own
// meta — pending_actions and grants — so a client that reconnects and re-reads
// the conversation finds them; each one renders with the two buttons that
// answer it and the third that stands a tool up for the chat; the decision
// rides the person's guarded route with the fetch header api() already sends;
// and a turn that left an ask behind re-reads the panel the moment the reply
// ends, without anybody reloading.
func TestClientShowsAndDecidesPendingAsks(t *testing.T) {
	page, err := fs.ReadFile(webFS, "web/index.html")
	if err != nil {
		t.Fatalf("read the embedded page: %v", err)
	}
	app, err := fs.ReadFile(webFS, "web/app.js")
	if err != nil {
		t.Fatalf("read the embedded script: %v", err)
	}
	if !strings.Contains(string(page), `id="pending"`) {
		t.Error(`index.html has no element id="pending" for the outstanding asks`)
	}
	for _, want := range []string{
		`document.getElementById("pending")`, // the page and the script agree on the name
		`doc.meta.pending_actions`,           // the asks come from the conversation's meta
		`line.pending_ask`,                   // and they arrive mid-turn on the reply stream itself
		`addPendingAsk(line.pending_ask)`,    // merged into the panel the moment the line lands
		`doc.meta.grants`,                    // and so do the standing allows
		`"/decision"`,                        // one route per ask, decided by its id
		`{decision}`,                         // the body says which button
		`"/grants"`,                          // the standing allow, on the person's own surface
		`renderPending()`,                    // drawn on every render
		`refreshPending()`,                   // and re-read after each turn, unasked
		`textContent = "Approve"`,            // the two buttons, in words
		`textContent = "Decline"`,
		`ask.state === "running"`, // and a call already allowed and running says so instead of buttoning
	} {
		if !strings.Contains(string(app), want) {
			t.Errorf("app.js does not contain %q", want)
		}
	}
}

// Two themes, and the claim the sheet makes about them: the theme blocks hold
// colour and nothing else, so switching paints the page and never re-lays it
// out. That claim is worth testing exactly where it can break — a measure that
// wanders into a theme block makes the toggle move things, and a colour the
// second theme never redefines leaves a piece of ember sitting in the middle of
// monokai. The renderer's own code colours are checked by the bridge test,
// which moves Vditor's stylesheet link and reads back where it landed.
func TestTheTwoThemesCarryColourAndNothingElse(t *testing.T) {
	css := readSiteFile(t, "web/app.css")
	base, alt := cssRule(t, css, ":root"), cssRule(t, css, `:root[data-theme="monokai"]`)

	decls := func(block string) map[string]string {
		out := map[string]string{}
		for _, one := range themeDeclaration.FindAllString(block, -1) {
			name, value, _ := strings.Cut(strings.TrimSuffix(one, ";"), ":")
			out[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
		return out
	}
	root, monokai := decls(base), decls(alt)
	if len(monokai) < 12 {
		t.Fatalf("the monokai block redefines %d custom properties; the design's palette is far larger, "+
			"so the block is not the theme it looks like", len(monokai))
	}

	for name, value := range monokai {
		if _, shared := root[name]; !shared {
			t.Errorf("monokai defines %s, which ember never declares: whatever reads it has no value "+
				"until the theme is switched to, and the switch is the only place it would be noticed", name)
		}
		if themeColour.FindString(value) == "" {
			t.Errorf("monokai's %s is %q: a theme block holding a measure, a font or a duration is a "+
				"theme switch that moves things", name, value)
		}
	}

	// The surfaces a person actually looks at. A token both themes share at the
	// same value is not a theme difference — it is ember showing through.
	face := []string{"--bg", "--panel", "--panel-2", "--line", "--text", "--muted", "--accent", "--run", "--off", "--code-bg", "--code-text"}
	for _, name := range face {
		ember, inRoot := root[name]
		monk, inMonokai := monokai[name]
		if !inRoot {
			t.Errorf("%s is declared by no theme at all", name)
			continue
		}
		if !inMonokai {
			t.Errorf("monokai leaves %s alone, so that surface keeps ember's colour", name)
			continue
		}
		if ember == monk {
			t.Errorf("%s is %s under both themes: the switch leaves that surface untouched", name, ember)
		}
	}

	html := readSiteFile(t, "web/index.html")
	if !strings.Contains(html, `<html lang="en" data-theme="ember">`) {
		t.Error(`index.html does not open on the default theme: with no theme set the page has no palette ` +
			`until the script says otherwise`)
	}
	app := readSiteFile(t, "web/app.js")
	switcher := jsFunctionBody(t, app, "applyTheme")
	if !strings.Contains(switcher, `setAttribute("data-theme", theme)`) {
		t.Error("applyTheme does not switch the attribute the sheet reads")
	}
	for _, forbidden := range []string{".style.", "classList"} {
		if strings.Contains(switcher, forbidden) {
			t.Errorf("applyTheme touches %s: a theme switch that restyles nodes by hand is a second, "+
				"unthemeable copy of the sheet", forbidden)
		}
	}
	if !strings.Contains(app, `localStorage.setItem(themeStorageKey, applyTheme(`) ||
		!strings.Contains(app, "applyTheme(localStorage.getItem(themeStorageKey))") {
		t.Error("the theme is not both remembered at the switch and read back at boot: the choice is lost " +
			"on reload, which is the same as the page having one theme")
	}
}

// themeDeclaration matches one custom property inside a rule block; themeColour
// matches the only kind of value a theme block is allowed to hold.
var (
	themeDeclaration = regexp.MustCompile(`--[a-z0-9-]+:[^;]+;`)
	themeColour      = regexp.MustCompile(`^(#[0-9a-fA-F]{3,8}|rgba?\(|hsla?\(|currentcolor|transparent$)`)
)
