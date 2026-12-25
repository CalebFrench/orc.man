package server

// The static half of the surface: the embedded page, its assets, its manifest
// and its service worker, and the request paths that must never reach a file.
// The site under test is a MapFS wearing the shape main.go's `//go:embed web`
// produces — the names inside a SiteDir — because what these tests cover is
// the routing and the refusal, and what the real web/ files contain is the
// binary's own test to make true (TestBuiltBinaryServesTheEmbeddedPage and
// web_test.go, in package main).

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"orc.man/internal/store"
)

// testSite is the page, its two assets, its manifest and its service worker,
// rooted the way the embed roots them. The bodies hold one marker string each
// so a test can name exactly the file it expected to be answered with — and,
// for the refusals, exactly the files it must not have been answered with.
func testSite() fstest.MapFS {
	return fstest.MapFS{
		SiteDir + "/index.html": &fstest.MapFile{
			Data: []byte("<!DOCTYPE html>\n<html><body>the test page</body></html>\n"),
		},
		SiteDir + "/app.css": &fstest.MapFile{Data: []byte("/* the test stylesheet */")},
		SiteDir + "/app.js":  &fstest.MapFile{Data: []byte("// the test script")},
		SiteDir + "/" + ManifestName: &fstest.MapFile{
			Data: []byte(`{"name": "the test manifest"}` + "\n"),
		},
		SiteDir + "/sw.js": &fstest.MapFile{Data: []byte("// the test worker")},
	}
}

// The page is the first thing the server answers, and the first thing it can
// answer: it opens before a single conversation exists, and opens against a
// fresh empty store exactly as it opens against a lived-in one.
func TestRootServesThePageAsHTML(t *testing.T) {
	ts := newTestServer(t)

	// Fresh, empty store — the state a first start is in.
	rows := listRows(t, ts)
	if len(rows) != 0 {
		t.Fatalf("the store started with %d conversations, want none", len(rows))
	}

	rec := ts.request(http.MethodGet, "/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d %s, want 200", rec.Code, rec.Body)
	}
	// charset included: the page declares UTF-8 and says nothing the header
	// should contradict, so the two must agree to the byte.
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/html; charset=utf-8", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{"<!DOCTYPE html>", "the test page"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET / body does not contain %q: %.200q", want, body)
		}
	}

	// Serving the page writes nothing and warns about nothing, and the store
	// is still the empty one the request arrived at.
	if _, err := ts.Store.List(); err != nil {
		t.Fatalf("List after GET /: %v", err)
	}
	if rows := listRows(t, ts); len(rows) != 0 {
		t.Errorf("GET / left %d conversations behind, want none", len(rows))
	}
	if w := ts.Warns.all(); len(w) != 0 {
		t.Errorf("the server warned about a page request that worked: %q", w)
	}
}

// The assets the page names in its <link> and <script> are served with the
// types browsers demand from a stylesheet and a script: a text/plain app.css
// is a stylesheet a browser refuses to apply. The manifest rides the same
// rule with the one type the standard library's mime table does not know —
// application/manifest+json, which is why handleSite answers that name by
// hand — and the worker the type of any other script.
//
// The worker's scope needs no assertion because no header carries one: a
// worker script's maximum scope is the directory it was served from, so being
// served at /sw.js is the scope-"/" promise, and what the manifest link and
// the registration in the page's own script ask for is exactly this name —
// pinned by the shipped-embed test in package main.
func TestStaticAssetsCarryTheirContentType(t *testing.T) {
	ts := newTestServer(t)

	tests := map[string]struct {
		wantType string
		wantBody string
	}{
		"/app.css":              {"text/css; charset=utf-8", "the test stylesheet"},
		"/app.js":               {"text/javascript; charset=utf-8", "the test script"},
		"/manifest.webmanifest": {"application/manifest+json", "the test manifest"},
		"/sw.js":                {"text/javascript; charset=utf-8", "the test worker"},
	}
	for path, want := range tests {
		rec := ts.request(http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d %s, want 200", path, rec.Code, rec.Body)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); ct != want.wantType {
			t.Errorf("GET %s Content-Type = %q, want %q", path, ct, want.wantType)
		}
		if !strings.Contains(rec.Body.String(), want.wantBody) {
			t.Errorf("GET %s body = %.200q, want it to contain %q", path, rec.Body, want.wantBody)
		}
	}
}

// What the embed does not hold does not exist: an unknown name, and the
// embed's own layout showing through the site directory, both 404.
func TestUnknownStaticPathIs404(t *testing.T) {
	ts := newTestServer(t)

	for _, path := range []string{
		"/nope",
		"/favicon.ico",
		"/web/app.css", // the name inside the embed, above the site root
		"/app.css.map",
		"/manifest.webmanifest/extra", // the hand-answered name, one segment past itself
	} {
		rec := ts.request(http.MethodGet, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d %s, want 404", path, rec.Code, rec.Body)
		}
	}
}

// The escaping paths, refused outright. Every one of these has a cleaned form
// that ServeMux would happily redirect to — and /../app.css has a cleaned
// form that exists — so the point of each row is that the request ends at a
// 404 naming nothing, not at a walk to whatever the cleaned path happens to
// serve. The /v1 rows belong here too: the refusal is the whole surface's,
// applied before routing.
func TestEscapingPathsAreRefused(t *testing.T) {
	ts := newTestServer(t)

	tests := []struct {
		path string
		// mustNotServe names an asset whose body would prove the path was
		// cleaned into it and served: "/../app.css" cleaned is "/app.css".
		mustNotServe string
	}{
		{"/../../etc/passwd", "the test page"},
		{"/%2e%2e/%2e%2e/etc/passwd", "the test page"},
		{"/../app.css", "the test stylesheet"},
		{"/./../app.css", "the test stylesheet"},
		{"/app.css/../../etc/passwd", "the test stylesheet"},
		{"/..", "the test page"},
		{"/v1/../app.js", "the test script"},
	}
	for _, tt := range tests {
		rec := ts.request(http.MethodGet, tt.path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d (Location %q), want a 404 with no redirect: %s",
				tt.path, rec.Code, rec.Header().Get("Location"), rec.Body)
		}
		if strings.Contains(rec.Body.String(), tt.mustNotServe) {
			t.Errorf("GET %s was served the asset body — the path was cleaned and followed",
				tt.path)
		}
	}
}

// A Server wired with no site serves no page: the API alone. This is the
// shape every other test's wiring would fall back to, and it pins Server.Web's
// contract — the field is the site, not a decoration with a built-in default.
func TestRootWithNoEmbeddedSiteServesNothing(t *testing.T) {
	srv := New(store.New(t.TempDir()), nil)
	mux := http.NewServeMux()
	srv.Register(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET / = %d %s, want 404 from a server built with no site",
			rec.Code, rec.Body)
	}
}
