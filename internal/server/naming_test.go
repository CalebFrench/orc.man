package server

import (
	"net/http"
	"regexp"
	"testing"

	"orc.man/internal/store"
)

// generatedNameShape is the shape a generated name has: three lowercase
// words, single-space separated, no leading or trailing space. The anchors
// leave no room for anything else, so one match covers the whole promise.
// The word content belongs to internal/naming and its lists; these tests
// check what the API does with a name, never which name it drew.
var generatedNameShape = regexp.MustCompile(`^[a-z]+ [a-z]+ [a-z]+$`)

// TestCreateNamesTheUntitledAndKeepsTheNamed is the authority rule in one
// request pair: a create with no title comes back with three generated
// words, and a create that brings its own title — a source, or any caller
// naming its conversation — comes back with exactly that title.
func TestCreateNamesTheUntitledAndKeepsTheNamed(t *testing.T) {
	ts := newTestServer(t)

	unnamed := ts.mustCreate(nil)
	if !generatedNameShape.MatchString(unnamed.Title) {
		t.Errorf("untitled create = %q, want three lowercase words separated by single spaces", unnamed.Title)
	}

	named := ts.mustCreate(map[string]any{"title": "Notes on the boathouse"})
	if named.Title != "Notes on the boathouse" {
		t.Errorf("titled create = %q, want the asked-for title verbatim", named.Title)
	}
}

// TestGeneratedNameIsFixedOnceStored is the name's whole life in one read
// sequence: the create's three words are what the next GET says, what the
// list row says, what a second GET says, and — the restart, a second Store
// over the same directory sharing no lock, no cache and no memory with the
// one that wrote it — what the next process says. The name is chosen once,
// at creation; every later reader repeats it, and two reads of one
// conversation cannot disagree because nothing generates a name on read.
func TestGeneratedNameIsFixedOnceStored(t *testing.T) {
	ts := newTestServer(t)
	conv := ts.mustCreate(nil)
	name := conv.Title
	if !generatedNameShape.MatchString(name) {
		t.Fatalf("create handed back %q, want a generated three-word name to track", name)
	}

	// The create is followed by three reads in this process — GET, the list,
	// and GET again — because "the name never changes" is a promise about
	// consecutive reads, not about any single one.
	first := getMeta(t, ts, conv.ID)
	if first.Title != name {
		t.Errorf("GET reports %q, create reported %q: two reads of one conversation disagree", first.Title, name)
	}

	found := ""
	for _, row := range listRows(t, ts) {
		if row.ID == conv.ID {
			found = row.Title
		}
	}
	if found != name {
		t.Errorf("list row reports %q, want the create's name %q", found, name)
	}

	second := getMeta(t, ts, conv.ID)
	if second.Title != name {
		t.Errorf("second GET reports %q, first reported %q", second.Title, name)
	}

	// The restart: a new Store over the same data, the way a new process
	// finds them, answers with the same three words.
	reopened := store.New(ts.Dir)
	m, err := reopened.GetMeta(conv.ID)
	if err != nil {
		t.Fatalf("GetMeta over the reopened store: %v", err)
	}
	if m.Title != name {
		t.Errorf("after the restart the name is %q, want %q: it is fixed at creation", m.Title, name)
	}
}

// getMeta reads one conversation through the API and returns its meta.
func getMeta(t *testing.T, ts *testServer, id string) store.Meta {
	t.Helper()
	rec := ts.request(http.MethodGet, "/v1/conversations/"+id, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/conversations/%s = %d %s, want 200", id, rec.Code, rec.Body)
	}
	var tr transcriptBody
	mustDecode(t, rec, &tr)
	return *tr.Meta
}
