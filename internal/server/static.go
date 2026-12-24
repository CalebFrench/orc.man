package server

// This file is the browser half of the server: the chat page, its stylesheet
// and its script, which main.go embeds and hands over in Server.Web. They ride
// the same binary and the same mux as the /v1 API, so there is one thing to
// start and nothing to deploy beside it; every fact on the screen still comes
// from the endpoints this package answers, over the plain /v1 surface the page
// can hold no secret on. That is sound while the default listen address is
// loopback (config-and-data-dir-992652e) and is single-user-login-e5a40d7f's
// to front with an identity when it stops being.
//
// The static handler can serve nothing but the embed. One fs.Sub roots it on
// the site directory, and a filesystem read is already a lookup inside a
// given fs.FS — an io/fs path cannot climb out of one, and io/fs refuses any
// path that tries ("/", empty, "..", anything not clean) before reading it.
// No request path is ever a path onto the machine.

import (
	"io/fs"
	"net/http"
	"strings"
)

// SiteDir is the directory inside Server.Web that holds the site: the
// "web" of main.go's `//go:embed web`, and the prefix a test's MapFS carries
// the same way. The name is what makes Server.Web's contract precise — "the
// filesystem that holds a web directory" — rather than a guess about where
// the page sits in whatever FS arrives.
const SiteDir = "web"

// handleSite is the static route: an http.FileServer over the site directory,
// nothing else. "/" finds index.html the way FileServer serves a directory
// index, and the content type comes from the extension of the embedded name —
// text/html; charset=utf-8 for the page, text/css and text/javascript for its
// two assets — which is an extension of a file the build packed, never of
// anything a request brought.
//
// The one thing FileServer must not be handed is the whole embed rather than
// the site directory inside it: rooted on SiteDir, the longest path it can
// reach is a file the build embedded, and every other request is a miss it
// answers 404.
func (s *Server) handleSite() http.Handler {
	site, err := fs.Sub(s.Web, SiteDir)
	if err != nil {
		// fs.Sub refuses a name io/fs will not accept as a directory, and
		// SiteDir is a constant that is one: reaching this is an edit to this
		// file, not a request, and there is no serving to do without a root.
		panic("server: static site directory " + SiteDir + ": " + err.Error())
	}
	return http.FileServer(http.FS(site))
}

// RejectDotSegments answers 404 to any request whose path carries a "." or
// ".." segment, and belongs outside the mux rather than inside a handler.
//
// ServeMux does not 404 an unclean path: it cleans the path and redirects
// there, so GET /../app.css — one segment from home, for a file the client
// never named — would be walked onto an asset that exists and served, and
// GET /../../etc/passwd would be walked toward whatever "etc/passwd" is by
// then. Cleaning is exactly the step a static handler must not get to take on
// the way to a served file, so the refusal happens before routing rather than
// inside it: no honest client sends dot segments, and nothing this server
// offers is reached through a cleaned path.
//
// The answer is the plain-text 404, not the /v1 JSON shape: the requests this
// stops are not API calls that went wrong, they are paths that do not exist on
// any surface, and a wrong path is a wrong path everywhere.
func RejectDotSegments(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasDotSegment(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hasDotSegment reports whether a path carries "." or ".." as a whole segment.
// URL.Path is the decoded one, so a path that spelled its escape as %2e%2e is
// caught as surely as the plain spelling; a segment merely dotted at the ends
// ("a..b", ".hidden") is not an escape and is left alone.
func hasDotSegment(path string) bool {
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}
