package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"orc.man/internal/store"
)

// open is a conversation created through the API, so every id a test uses is
// one the API handed out and the store has on disk.
func open(t *testing.T, ts *testServer) createdConversation {
	t.Helper()
	return ts.mustCreate(nil)
}

func TestCreateConversationDefaults(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.request(http.MethodPost, "/v1/conversations", map[string]any{})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/conversations = %d %s, want 201", rec.Code, rec.Body)
	}

	var got createdConversation
	mustDecode(t, rec, &got)
	if got.ID == "" {
		t.Error("reply carries no id")
	}
	if !generatedNameShape.MatchString(got.Title) {
		t.Errorf("title = %q, want a generated name: three lowercase words, single-space separated", got.Title)
	}
	if got.Model != "" {
		t.Errorf("model = %q, want empty when the request named none", got.Model)
	}
	if got.Created.IsZero() {
		t.Error("reply carries no created timestamp")
	}

	meta, err := ts.Store.GetMeta(got.ID)
	if err != nil {
		t.Fatalf("GetMeta(%s): %v", got.ID, err)
	}
	if meta.Owner != store.AuthorApp {
		t.Errorf("owner = %q, want %q: the conversation belongs to the app, whatever the body said",
			meta.Owner, store.AuthorApp)
	}
	if meta.Created != got.Created {
		t.Errorf("meta.created %v != reply created %v", meta.Created, got.Created)
	}
	if w := ts.Warns.all(); len(w) != 0 {
		t.Errorf("the server warned about a request that worked: %q", w)
	}
}

func TestCreateConversationKeepsTitleAndModel(t *testing.T) {
	ts := newTestServer(t)
	got := ts.mustCreate(map[string]any{"title": "Trips", "model": "SomeModel-9"})

	if got.Title != "Trips" || got.Model != "SomeModel-9" {
		t.Errorf("create = %+v, want title Trips and model SomeModel-9", got)
	}
	// Whitespace-only is no title: the list row would show an empty cell, so
	// the request counts as untitled and gets a generated name.
	blank := ts.mustCreate(map[string]any{"title": "   \t\n "})
	if !generatedNameShape.MatchString(blank.Title) {
		t.Errorf("title %q fell through the default, want a generated three-word name", blank.Title)
	}
}

func TestListRowsAreNewestTouchedFirstAndCarryTheLastText(t *testing.T) {
	ts := newTestServer(t)

	first := ts.mustCreate(map[string]any{"title": "first"})
	second := ts.mustCreate(map[string]any{"title": "second"})

	// Touching the older one moves it to the top: the list is ordered by
	// updated, not by created. What a row shows as last is the newest entry of the
	// log, which after one turn is the assistant's reply and not the message that
	// asked for it.
	ts.Upstream.CannedReply = "still here, said the model"
	ts.mustPost(first.ID, "still here")

	rows := listRows(t, ts)
	if len(rows) != 2 {
		t.Fatalf("list has %d rows, want 2: %v", len(rows), rows)
	}
	if rows[0].ID != first.ID || rows[1].ID != second.ID {
		t.Errorf("order = [%s %s], want [%s %s] — the touched conversation goes first",
			rows[0].ID, rows[1].ID, first.ID, second.ID)
	}
	if rows[0].Last != "still here, said the model" {
		t.Errorf("last = %q, want the newest entry's text, which is the reply", rows[0].Last)
	}
	if rows[1].Last != "" {
		t.Errorf("a conversation with no entries has last %q, want empty", rows[1].Last)
	}
	if rows[0].Title != "first" || rows[0].Updated.IsZero() {
		t.Errorf("row = %+v, want title first and a non-zero updated", rows[0])
	}
}

func TestListOnNoStoreIsAnEmptyArray(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.request(http.MethodGet, "/v1/conversations", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/conversations = %d, want 200", rec.Code)
	}
	// An empty list is [] and not null: the front end iterates what it gets.
	if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
		t.Errorf("empty list body = %s, want []", body)
	}
}

func TestGetConversationReturnsMetaAndEveryEntry(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	want := []string{"one", "two", "three"}
	for i, c := range want {
		// Every turn is the person's entry and the model's, so the log grows by two
		// per post and the odd entries are the replies.
		ts.Upstream.CannedReply = fmt.Sprintf("reply %d", i)
		ts.mustPost(conv.ID, c)
	}

	rec := ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s, want 200", rec.Code, rec.Body)
	}
	var tr transcriptBody
	mustDecode(t, rec, &tr)
	if tr.Meta.ID != conv.ID || tr.Meta.Title != conv.Title {
		t.Errorf("meta = %+v, want the conversation's own", tr.Meta)
	}
	if len(tr.Entries) != 2*len(want) {
		t.Fatalf("entries = %d, want %d: a turn is the message and the reply", len(tr.Entries), 2*len(want))
	}
	for i, e := range tr.Entries {
		if e.Seq != int64(i) {
			t.Errorf("entry %d has seq %d: entries come back in seq order", i, e.Seq)
		}
		if want[i/2] != "" && i%2 == 0 {
			if e.Role != store.RoleUser || e.Content != want[i/2] {
				t.Errorf("entry %d = %s %q, want the user turn %q", i, e.Role, e.Content, want[i/2])
			}
			continue
		}
		if e.Role != store.RoleAssistant || e.Content != fmt.Sprintf("reply %d", i/2) {
			t.Errorf("entry %d = %s %q, want the assistant's reply", i, e.Role, e.Content)
		}
	}

	// The envelope is present in the JSON itself, not just in the decoded
	// struct: the front end reads seq, ts, role and author off each row.
	raw := entryObjects(t, rec.Body.Bytes())
	for i, obj := range raw {
		for _, key := range []string{"seq", "ts", "role", "author"} {
			if _, ok := obj[key]; !ok {
				t.Errorf("entry %d JSON has no %q: %v", i, key, obj)
			}
		}
	}
}

func TestGetFreshConversationHasEmptyEntries(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	rec := ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"entries":[]`) {
		t.Errorf("body %s does not carry an empty entries array", body)
	}
}

// A posted message is a turn: the person's entry and the model's land in the log,
// in that order, and what the endpoint answers with is the entry it added on the
// model's side — with what the call measured beside it. The trimming, the author
// and the envelope belong to the stored message all the same, so they are asserted
// on the log rather than on a response that no longer carries it.
func TestPostMessageStoresBothTurnsAndReturnsTheReply(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.CannedReply = "hello to you"

	out := ts.mustPost(conv.ID, "  hello there \n")
	if out.Entry == nil {
		t.Fatalf("reply %v has no entry", out)
	}
	if out.Offer != nil {
		t.Fatalf("reply %v answers with an offer, want an entry", out)
	}
	e := *out.Entry
	if e.Seq != 1 {
		t.Errorf("the reply has seq %d, want 1: the message it answers went in first", e.Seq)
	}
	if e.Role != store.RoleAssistant {
		t.Errorf("role = %q, want %q", e.Role, store.RoleAssistant)
	}
	if e.Author != store.AuthorApp {
		t.Errorf("author = %q, want %q set by the server", e.Author, store.AuthorApp)
	}
	if e.Content != "hello to you" {
		t.Errorf("content = %q, want what the model said", e.Content)
	}
	if e.ID == "" || e.TS.IsZero() {
		t.Errorf("entry %v has no id or timestamp", e)
	}
	if out.LastPromptTokens != testPromptTokens {
		t.Errorf("last_prompt_tokens = %d, want the %d the router reported", out.LastPromptTokens, testPromptTokens)
	}

	entries := ts.entries(conv.ID)
	if len(entries) != 2 {
		t.Fatalf("the log holds %d entries, want the message and the reply", len(entries))
	}
	// Trimmed of leading and trailing whitespace, nothing else touched.
	if entries[0].Role != store.RoleUser || entries[0].Content != "hello there" {
		t.Errorf("entry 0 = %s %q, want the trimmed message", entries[0].Role, entries[0].Content)
	}
	if entries[0].Author != store.AuthorApp {
		t.Errorf("the message's author = %q, want %q", entries[0].Author, store.AuthorApp)
	}

	again := ts.mustPostEntry(conv.ID, "second")
	if again.Seq != 3 {
		t.Errorf("the second reply has seq %d, want 3", again.Seq)
	}
}

// The body carries content and nothing else: an author, a role or a seq in the
// request is refused, not believed — the server sets all three.
func TestPostMessageRefusesFieldsTheServerOwns(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	for _, body := range []string{
		`{"content":"hi","author":"token:evil"}`,
		`{"content":"hi","role":"assistant"}`,
		`{"content":"hi","seq":99}`,
		`{"content":"hi","extra":true}`,
	} {
		rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", body)
		assertError(t, rec, http.StatusBadRequest, "unknown field")
	}

	entries, err := ts.Store.Read(conv.ID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("refused bodies stored %d entries, want 0", len(entries))
	}
}

func TestContentMustBeNonEmpty(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	for _, body := range []string{
		`{"content":""}`,
		`{"content":"   \n\t "}`,
		`{}`,
	} {
		rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", body)
		assertError(t, rec, http.StatusBadRequest, "content is required")
	}
}

func TestContentSizeLimit(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	// Exactly at the limit is not over it.
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": strings.Repeat("x", maxContentBytes)})
	if rec.Code != http.StatusCreated {
		t.Fatalf("content of exactly %d bytes = %d, want 201", maxContentBytes, rec.Code)
	}

	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": strings.Repeat("x", maxContentBytes+1)})
	assertError(t, rec, http.StatusRequestEntityTooLarge, "32 KiB content limit")

	// The read cap is sized for JSON escaping, not for raw bytes: content of
	// exactly the limit written as \uXXXX escapes is six times the body bytes
	// and still fits, while one character more is the same 413.
	escaped := `{"content":"` + strings.Repeat(`\u003c`, maxContentBytes) + `"}`
	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", escaped)
	if rec.Code != http.StatusCreated {
		t.Fatalf("escaped content of exactly %d bytes = %d %s, want 201",
			maxContentBytes, rec.Code, rec.Body)
	}
	escapedOver := `{"content":"` + strings.Repeat(`\u003c`, maxContentBytes+1) + `"}`
	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", escapedOver)
	assertError(t, rec, http.StatusRequestEntityTooLarge, "32 KiB content limit")

	// A body past even the escape-expanded cap never has to be decoded.
	huge := `{"content":"` + strings.Repeat("y", maxMessageBodyBytes) + `"}`
	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", huge)
	assertError(t, rec, http.StatusRequestEntityTooLarge, "32 KiB content limit")
}

// Content is stored raw and answered raw. The server escapes nothing on the way
// in, and the reply it hands back is the upstream's text carried through the same
// way; the front end escapes at render time. Both halves of the round trip are
// checked byte-identically, in the decoded value and in the response bytes,
// because the encoder is told not to escape HTML and a change to that default
// would otherwise pass every decoded assertion.
func TestHTMLContentRoundTripsByteIdentical(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	dirty := `<img src=x onerror=alert(1)>`
	// The fake answers with the same text, so the reply the endpoint writes is
	// dirty text on its way out as well as the message on its way in.
	ts.Upstream.CannedReply = dirty

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": dirty})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d %s, want 201", rec.Code, rec.Body)
	}
	var out messageReply
	mustDecode(t, rec, &out)
	if out.Entry == nil || out.Entry.Content != dirty {
		t.Errorf("reply = %+v, want the dirty text back byte-identical", out.Entry)
	}
	if body := rec.Body.String(); !strings.Contains(body, dirty) {
		t.Errorf("response %s re-escaped the content instead of carrying it raw", body)
	}

	rec = ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil)
	var tr transcriptBody
	mustDecode(t, rec, &tr)
	if len(tr.Entries) != 2 || tr.Entries[0].Content != dirty || tr.Entries[1].Content != dirty {
		t.Fatalf("transcript = %+v, want both turns holding the raw entry", tr.Entries)
	}
	if body := rec.Body.String(); !strings.Contains(body, dirty) {
		t.Errorf("transcript %s re-escaped the content", body)
	}
}

func TestMalformedBodiesAre400JSON(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	bodies := []string{
		``,                           // no body at all
		`prose`,                      // not JSON
		`{`,                          // truncated
		`123`,                        // a number, not an object
		`["content"]`,                // an array, not an object
		`{"title":"a"}{"title":"b"}`, // two values in one body
	}
	for _, body := range bodies {
		rec := ts.request(http.MethodPost, "/v1/conversations", body)
		assertError(t, rec, http.StatusBadRequest, "")
		rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", body)
		assertError(t, rec, http.StatusBadRequest, "")
	}
}

func TestCreateEnvelopeOverFourKiBis400(t *testing.T) {
	ts := newTestServer(t)
	big := `{"title":"` + strings.Repeat("t", maxEnvelopeBytes) + `"}`
	rec := ts.request(http.MethodPost, "/v1/conversations", big)
	assertError(t, rec, http.StatusBadRequest, "")

	// And it did not smuggle a conversation in on the way to the 400.
	if rows := listRows(t, ts); len(rows) != 0 {
		t.Errorf("a refused create still made %d conversations", len(rows))
	}
}

func TestUnknownFieldsAreRefusedNotIgnored(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.request(http.MethodPost, "/v1/conversations",
		map[string]any{"title": "x", "owner": "token:evil"})
	assertError(t, rec, http.StatusBadRequest, "unknown field")
	if rows := listRows(t, ts); len(rows) != 0 {
		t.Errorf("a create with an unknown field still made %d conversations", len(rows))
	}
}

func TestUnknownConversationIDIs404JSON(t *testing.T) {
	ts := newTestServer(t)

	// A well-shaped id that was never created, and an id that could never be
	// one: the same 404, so the API does not leak which shapes are taken. The
	// path is the escaped form; the message names the id as it decodes.
	for _, tc := range []struct{ path, decoded string }{
		{"zzzzzzzzzz", "zzzzzzzzzz"},
		{"no", "no"},
		{"a%20b", "a b"},
	} {
		rec := ts.request(http.MethodGet, "/v1/conversations/"+tc.path, nil)
		assertError(t, rec, http.StatusNotFound, tc.decoded)
		rec = ts.request(http.MethodPost, "/v1/conversations/"+tc.path+"/messages",
			map[string]string{"content": "hi"})
		assertError(t, rec, http.StatusNotFound, tc.decoded)
	}
}

// Twenty writers on one conversation at once: the store's per-conversation
// lock owes them distinct seqs and a log that holds every one. Run under
// -race (devenv shell check) this also settles whether the API layer itself is
// race-clean.
func TestConcurrentPostsEachGetADistinctSeq(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	const n = 20
	codes := make([]int, n)
	contents := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			contents[i] = fmt.Sprintf("m-%02d", i)
			rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
				map[string]string{"content": fmt.Sprintf("m-%02d", i)})
			codes[i] = rec.Code
			if rec.Code == http.StatusCreated {
				var out messageReply
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					codes[i] = -1 // body was not the reply it promised
					return
				}
				if out.Entry == nil {
					codes[i] = -2 // a turn with no entry in it
				}
			}
		}(i)
	}
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusCreated {
			t.Fatalf("post %d = %d, want 201 for all %d", i, code, n)
		}
	}

	rec := ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil)
	var tr transcriptBody
	mustDecode(t, rec, &tr)
	if len(tr.Entries) != 2*n {
		t.Fatalf("re-read has %d entries, want %d: every post is a message and a reply", len(tr.Entries), 2*n)
	}
	seen := map[int64]bool{}
	texts := map[string]bool{}
	for _, e := range tr.Entries {
		if seen[e.Seq] {
			t.Errorf("seq %d appears twice", e.Seq)
		}
		seen[e.Seq] = true
		if e.Author != store.AuthorApp {
			t.Errorf("entry seq %d author = %q, want app on every concurrent post", e.Seq, e.Author)
		}
		texts[e.Content] = true
	}
	for _, c := range contents {
		if !texts[c] {
			t.Errorf("re-read lost %q", c)
		}
	}
}

func TestEveryV1AnswerSaysJSON(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	cases := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/conversations", nil},
		{http.MethodGet, "/v1/conversations/" + conv.ID, nil},
		{http.MethodGet, "/v1/conversations/never-created", nil},
		{http.MethodPost, "/v1/conversations", "prose"},
		{http.MethodPost, "/v1/conversations/" + conv.ID + "/messages", `{}`},
		{http.MethodGet, "/v1/nope", nil},
		{http.MethodGet, "/v1/conversations/" + conv.ID + "/messages", nil},
	}
	for _, tc := range cases {
		rec := ts.request(tc.method, tc.path, tc.body)
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s %s (%d): Content-Type = %q, want application/json",
				tc.method, tc.path, rec.Code, ct)
		}
	}
}

// The catch-all under /v1 answers in the same shapes the mux would have used —
// 405 with Allow for a real path under the wrong method, 301 for the trailing
// slash of one — but always as JSON.
func TestWrongMethodAndTrailingSlash(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	rec := ts.request(http.MethodGet, "/v1/conversations/"+conv.ID+"/messages", nil)
	assertError(t, rec, http.StatusMethodNotAllowed, "")
	if got := rec.Header().Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow = %q, want POST", got)
	}

	// The conversation pattern answers GET and DELETE (delete-conversations-be2e4b48);
	// a POST there is refused with both named in Allow, in the mux's own sorted form.
	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID, nil)
	assertError(t, rec, http.StatusMethodNotAllowed, "")
	if got := rec.Header().Get("Allow"); got != http.MethodDelete+", "+http.MethodGet {
		t.Errorf("Allow = %q, want %q", got, http.MethodDelete+", "+http.MethodGet)
	}

	rec = ts.request(http.MethodGet, "/v1/conversations/", nil)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /v1/conversations/ = %d %s, want 301", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Location"); got != "/v1/conversations" {
		t.Errorf("Location = %q, want /v1/conversations", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("redirect Content-Type = %q, want application/json", ct)
	}

	// A path no route stands for is 404, not a redirect.
	rec = ts.request(http.MethodGet, "/v1/nowhere", nil)
	assertError(t, rec, http.StatusNotFound, "/v1/nowhere")
}

// listRows reads the list endpoint and decodes it into rows.
func listRows(t *testing.T, ts *testServer) []conversationRow {
	t.Helper()
	rec := ts.request(http.MethodGet, "/v1/conversations", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/conversations = %d %s, want 200", rec.Code, rec.Body)
	}
	var rows []conversationRow
	mustDecode(t, rec, &rows)
	return rows
}

// entryObjects decodes a transcript body far enough to hand back each entry
// as the raw JSON object it was, so a test can see which keys the response
// actually carries rather than which ones the decoder filled in.
func entryObjects(t *testing.T, body []byte) []map[string]json.RawMessage {
	t.Helper()
	var tr struct {
		Entries []map[string]json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return tr.Entries
}
