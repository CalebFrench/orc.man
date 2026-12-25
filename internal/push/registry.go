// The subscription store: <data_dir>/push_subscriptions.json, one JSON array
// of {endpoint, keys} entries, deduplicated by endpoint.
//
// The file is the whole of the server's knowledge about who wants
// notifications, so it carries the same bargain as sessions.json and
// tokens.json: 0600, rewritten whole through a temp file and a rename, read
// once and kept in memory behind a mutex. A subscription's endpoint is a
// bearer credential — whoever holds it can notify that browser — so the mode
// is not decoration.
//
// Deduplication is by endpoint rather than by browser fingerprint because
// the endpoint is all a browser is willing to identify itself with. A
// re-subscribe that renews the subscription arrives under a new endpoint and
// leaves the old one behind; the old one 404s on its first push and the
// gone-handling in deliver prunes it. The same endpoint sent twice — a page
// reloaded, the subscription POSTed again — replaces its row in place, keys
// and all, which is the case deduplication exists for: a browser that
// re-registers on every page load must not multiply its notifications.

package push

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
)

const (
	// subsFileName is the subscription file inside data_dir.
	subsFileName = "push_subscriptions.json"

	// subsTempPattern names the rewrite's temp file, in the data dir itself
	// so the rename never crosses a filesystem.
	subsTempPattern = subsFileName + ".tmp-*"
)

// Registry is the subscription set of one data dir, cached in memory.
//
// A Registry is safe for concurrent use: the handlers put and remove, the
// delivery worker lists and prunes, one mutex over all of it. The zero value
// is not usable — call NewRegistry.
type Registry struct {
	// Warn receives one line per storage failure: a file that will not
	// parse, a rewrite that will not land. Defaults to log.Printf.
	Warn func(format string, v ...any)

	path string // <data_dir>/push_subscriptions.json

	mu     sync.Mutex
	subs   []Subscription
	loaded bool // the first touch reads the file; later ones use the cache
}

// NewRegistry returns the subscription store at <dataDir>/push_subscriptions.json.
// The file need not exist: a data dir nobody has subscribed from is one with
// an empty set, not a broken one.
func NewRegistry(dataDir string) *Registry {
	return &Registry{path: filepath.Join(dataDir, subsFileName)}
}

func (r *Registry) warnf(format string, v ...any) {
	if r.Warn != nil {
		r.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// List returns the subscriptions in arrival order. The copy is the caller's:
// handing out the slice itself would let a handler's edit reach the store
// through the cache.
func (r *Registry) List() []Subscription {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	out := make([]Subscription, len(r.subs))
	copy(out, r.subs)
	return out
}

// Count reports how many subscriptions are stored — what a test asks after
// asserting dedup, and what the log line could ask when one wants to watch
// the set grow.
func (r *Registry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	return len(r.subs)
}

// Put stores sub, replacing any row with the same endpoint in place: the set
// stays in arrival order and a re-subscribed endpoint keeps its keys fresh.
// The endpoint arrives validated — the handler's job is the 400s, and this
// store keeps no second opinion, only the order-preserving replace.
func (r *Registry) Put(sub Subscription) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	replaced := false
	for i := range r.subs {
		if r.subs[i].Endpoint == sub.Endpoint {
			r.subs[i] = sub
			replaced = true
			break
		}
	}
	if !replaced {
		r.subs = append(r.subs, sub)
	}
	return r.write()
}

// Remove drops the subscription with this endpoint and reports whether there
// was one. This is what a 404 or 410 from the push service buys: the browser
// behind that endpoint is unreachable or unsubscribed, and keeping the row
// would push offers into the void forever.
func (r *Registry) Remove(endpoint string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	kept := r.subs[:0:0]
	removed := false
	for _, s := range r.subs {
		if s.Endpoint == endpoint {
			removed = true
			continue
		}
		kept = append(kept, s)
	}
	if !removed {
		return false
	}
	r.subs = kept
	if err := r.write(); err != nil {
		// The caller's push failed either way; the row survives until a
		// write works, and the failure is on the record.
		r.warnf("drop push subscription: %v", err)
		return false
	}
	return true
}

// load reads the file into the cache, once. A missing file is the empty set.
// A file that is not what write could have written is damage, not a locked
// door — the empty set with a warning, the same bargain sessions.json
// strikes: the next Put rewrites the whole file anyway, and refusing to
// subscribe anybody until a human edits the file would trade a corrupt cache
// for an outage. The warn names the file, never its contents: the lines in
// it are credentials.
func (r *Registry) load() {
	if r.loaded {
		return
	}
	r.loaded = true
	b, err := os.ReadFile(r.path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.warnf("read push subscriptions: %v", err)
		}
		return
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var subs []Subscription
	if err := dec.Decode(&subs); err != nil {
		r.warnf("start over on %s: %v", r.path, err)
		r.subs = nil
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		r.warnf("start over on %s: holds more than the one JSON array it should", r.path)
		r.subs = nil
		return
	}
	for i, s := range subs {
		if s.Endpoint == "" {
			r.warnf("start over on %s: entry %d has no endpoint", r.path, i)
			r.subs = nil
			return
		}
	}
	r.subs = subs
}

// write replaces the file atomically: temp file in the data dir (0600 from
// os.CreateTemp whatever the umask, carried onto the result by the rename),
// fsync, rename, fsync of the directory — the same four steps as every other
// table this binary keeps.
func (r *Registry) write() error {
	if r.subs == nil {
		r.subs = []Subscription{}
	}
	b, err := json.MarshalIndent(r.subs, "", "  ")
	if err != nil {
		return fmt.Errorf("encode push subscriptions: %w", err)
	}
	b = append(b, '\n')

	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data dir for %s: %w", r.path, err)
	}
	tmp, err := os.CreateTemp(dir, subsTempPattern)
	if err != nil {
		return fmt.Errorf("create push subscriptions temp: %w", err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write push subscriptions temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("sync push subscriptions temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close push subscriptions temp: %w", err)
	}
	if err := os.Rename(tmpName, r.path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename push subscriptions %s: %w", r.path, err)
	}
	syncDir(dir)
	return nil
}

// syncDir flushes a directory entry so a rename survives a crash. Best
// effort, and copied per package on purpose, as in auth and authz.
func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}
