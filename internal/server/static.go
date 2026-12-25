package server

// This file is the browser half of the server: the chat page, its stylesheet,
// its script, its manifest and its service worker, which main.go embeds and
// hands over in Server.Web. They ride the same binary and the same mux as the
// /v1 API, so there is one thing to start and nothing to deploy beside it;
// every fact on the screen still comes from the endpoints this package
// answers. The page holds no secret: the person's identity rides the
// orcman_session cookie the login handler sets (see login.go), and a
// state-changing call answers only with the X-Requested-With header app.js
// adds — which is what a page an attacker sits on cannot forge cross-site,
// cookie sent or not. With a login configured the whole site sits behind the
// session check and an unauthenticated visitor is sent to /login, whose form
// is served from this same embed.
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

// ManifestName is the web app manifest's name at the site root, and the name
// under which the page's <link rel="manifest"> asks for it. The manifest and
// the service worker are the two files the installed app asks for by exactly
// this name, which is why the name lives here as a constant beside the
// content type below rather than in a handler's prose.
const ManifestName = "manifest.webmanifest"

// ManifestContentType is application/manifest+json, the type the WHATWG
// manifest spec registers for it — and the reason this file is not a bare
// http.FileServer: Go's mime table does not know the .webmanifest extension,
// so left to FileServer's content sniffing the manifest would be served as
// text/plain and no browser would read it as a manifest. One name, one type,
// written by this handler; every other name keeps FileServer's own answer,
// which is the type of the extension the build packed.
const ManifestContentType = "application/manifest+json"

// ServiceWorkerName and IconName are the other two site files a browser asks for
// on its own initiative rather than because the person navigated to them: the
// registration in app.js names the first, the manifest names the second.
const (
	ServiceWorkerName = "sw.js"
	IconName          = "icon.svg"
)

// PublicShell are the site paths served without a session when a login is
// configured, because the browser asks for them before one exists: the manifest
// loader and the service worker registration run on the unauthenticated
// document, and a 302 to the login form is what Chrome reports back as
// "Manifest: Line: 1, column: 1, Syntax error" - and a worker script that
// redirects is a registration that fails, so nothing installs.
//
// What is here is chosen by who fetches it, not by how innocent it looks: the
// page itself, /, stays behind the session, because that one is a document a
// person reads and nothing loads before the login that needs it. None of these
// three carries a secret - a name, two colours, an icon and static script - and
// every path that reads or writes state is under /v1, gated separately.
var PublicShell = map[string]bool{
	"/" + ManifestName:      true,
	"/" + ServiceWorkerName: true,
	"/" + IconName:          true,
}

// handleSite is the static route: an http.FileServer over the site directory
// with one name answered by hand. "/" finds index.html the way FileServer
// serves a directory index, and the content type comes from the extension of
// the embedded name — text/html; charset=utf-8 for the page, text/css and
// text/javascript for the stylesheet, the script and the service worker, all
// extensions of a file the build packed, never of anything a request brought.
// The one hand-answered name is the manifest, for the content type above.
//
// The service worker needs no special serving at all, only its name: a worker
// script at /sw.js has the default scope "/", which is the whole site, and a
// scope cannot reach above the directory the script was served from — so the
// file's location is the promise, and no header has to exist to make it.
//
// The one thing FileServer must not be handed is the whole embed rather than
// the site directory inside it: rooted on SiteDir, the longest path it can
// reach is a file the build embedded, and every other request is a miss it
// answers 404.
func (s *Server) handleSite() http.Handler {
	site := s.siteFS()
	files := http.FileServer(http.FS(site))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+ManifestName {
			files.ServeHTTP(w, r)
			return
		}
		// Read the manifest through io/fs, so the only file this can name is
		// still a file the build packed. A manifest that is not in the embed
		// is a web/ directory without one: the same 404 as any other name the
		// build left out, not a zero-length one pretending to be valid.
		body, err := fs.ReadFile(site, ManifestName)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ManifestContentType)
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(body); err != nil {
			// The status went out; all that is left is to say the body came
			// out short, the way every other truncated write here is said.
			s.warnf("write the manifest: %v", err)
		}
	})
}

// siteFS roots the embed on SiteDir. One rooting, shared by the file server
// here and by the handlers that answer a name by hand (the manifest above,
// the login form in login.go): the longest path any of them can reach is a
// file the build embedded.
func (s *Server) siteFS() fs.FS {
	site, err := fs.Sub(s.Web, SiteDir)
	if err != nil {
		// fs.Sub refuses a name io/fs will not accept as a directory, and
		// SiteDir is a constant that is one: reaching this is an edit to this
		// file, not a request, and there is no serving to do without a root.
		panic("server: static site directory " + SiteDir + ": " + err.Error())
	}
	return site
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
