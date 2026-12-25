package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// warnings collects what storage warns about instead of letting it reach the log.
type warnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warnings) logf(format string, v ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, fmt.Sprintf(format, v...))
}

func (w *warnings) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.msgs)
}

func newRoot(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := newRoot(t)
	st := New(root)
	w := &warnings{}
	st.Warn = w.logf
	return st, root
}

// convPath builds the on-disk paths a conversation is expected to have, so the
// tests name the layout rather than trusting the store to hide it.
func convPath(root, id string) string { return filepath.Join(root, "conversations", id) }

func logPath(root, id string) string { return filepath.Join(convPath(root, id), "log.jsonl") }

func metaPath(root, id string) string { return filepath.Join(convPath(root, id), "meta.json") }

func mustCreate(t *testing.T, st *Store, title string) *Meta {
	t.Helper()
	m, err := st.Create(NewConversation{Title: title, Owner: AuthorApp})
	if err != nil {
		t.Fatalf("Create(%q): %v", title, err)
	}
	return m
}

func mustAppend(t *testing.T, st *Store, id string, e Entry) Entry {
	t.Helper()
	got, err := st.Append(id, e)
	if err != nil {
		t.Fatalf("Append(%s, %s): %v", id, e.Role, err)
	}
	return got
}

func readAll(t *testing.T, st *Store, id string) []Entry {
	t.Helper()
	entries, err := st.Read(id)
	if err != nil {
		t.Fatalf("Read(%s): %v", id, err)
	}
	return entries
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// mustStat is fileBytes' counterpart for identity: two stats of the same path that
// os.SameFile calls one file are one file, whatever its bytes say.
func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi
}

// backdate makes a file look stale, so a test can hand storage the leftovers of a
// write that died instead of the one a writer is still holding.
func backdate(t *testing.T, path string, age time.Duration) {
	t.Helper()
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// listOrder returns the ids List ordered newest-updated first.
func listOrder(t *testing.T, st *Store) []string {
	t.Helper()
	got, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got.Damaged) != 0 {
		t.Fatalf("List reported damage: %+v", got.Damaged)
	}
	order := make([]string, len(got.Metas))
	for i, m := range got.Metas {
		order[i] = m.ID
	}
	return order
}

// logBytes reads a log that may not exist yet: a conversation with no entries has
// no log file, and that is not an error.
func logBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func TestCreateWritesMeta(t *testing.T) {
	st, root := newStore(t)

	m := mustCreate(t, st, "ticket 42")

	if m.ID == "" {
		t.Fatal("Create returned no id")
	}
	if m.Owner != AuthorApp {
		t.Errorf("Owner = %q, want %q", m.Owner, AuthorApp)
	}
	if !m.Created.Equal(m.Updated) {
		t.Errorf("Created %v != Updated %v on a new conversation", m.Created, m.Updated)
	}
	if m.Created.Location() != time.UTC {
		t.Errorf("Created is %v, want UTC", m.Created.Location())
	}

	got, err := st.GetMeta(m.ID)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if got.Title != "ticket 42" || got.NextSeq != 0 {
		t.Errorf("meta = %+v, want title %q and next_seq 0", got, "ticket 42")
	}

	raw := fileBytes(t, metaPath(root, m.ID))
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("meta.json is not valid JSON: %v", err)
	}
	for _, key := range []string{"id", "owner", "created", "updated", "next_seq"} {
		if _, ok := onDisk[key]; !ok {
			t.Errorf("meta.json is missing %q: %s", key, raw)
		}
	}
}

func TestCreateIDsAreUnguessableAndPathSafe(t *testing.T) {
	st, _ := newStore(t)

	seen := make(map[string]bool)
	for range 100 {
		m := mustCreate(t, st, "")
		if seen[m.ID] {
			t.Fatalf("duplicate id %q", m.ID)
		}
		seen[m.ID] = true
		if len(m.ID) != 10 {
			t.Errorf("id %q has %d chars, want 10", m.ID, len(m.ID))
		}
		if strings.ContainsAny(m.ID, "./_") {
			t.Errorf("id %q is not safe to put in a path", m.ID)
		}
	}
}

func TestNewIDShape(t *testing.T) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	seen := make(map[string]bool)
	for range 5000 {
		id := NewID()
		if len(id) != 10 {
			t.Fatalf("NewID() = %q, want 10 chars", id)
		}
		if strings.Trim(id, alphabet) != "" {
			t.Fatalf("NewID() = %q, outside the base32 alphabet", id)
		}
		if seen[id] {
			t.Fatalf("NewID() repeated %q", id)
		}
		seen[id] = true
	}
}

// TestNewIDIsUniform checks the byte-to-character mapping gives every symbol the same
// chance. Taking a modulus of a byte would skew the tail of the alphabet, which reads
// as ids clustering on the first letters.
func TestNewIDIsUniform(t *testing.T) {
	const (
		ids  = 20000
		want = ids * 10 / 32
	)
	counts := make(map[rune]int)
	for range ids {
		for _, r := range NewID() {
			counts[r]++
		}
	}
	if len(counts) != 32 {
		t.Errorf("%d distinct symbols over %d ids, want 32", len(counts), ids)
	}
	for _, r := range "abcdefghijklmnopqrstuvwxyz234567" {
		got := counts[r]
		if got < want*85/100 || got > want*115/100 {
			t.Errorf("symbol %q came up %d times, want about %d", r, got, want)
		}
	}
}

func TestAppendStampsEnvelopeAndWritesOneLine(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "envelope")

	var size int64
	for want := range 3 {
		before := logBytes(t, logPath(root, m.ID))
		if int64(len(before)) != size {
			t.Fatalf("log is %d bytes before append %d, want %d: append rewrote history", len(before), want, size)
		}

		e := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "hello"})

		if e.Seq != int64(want) {
			t.Errorf("append %d: Seq = %d, want %d", want, e.Seq, want)
		}
		if e.V != SchemaVersion {
			t.Errorf("append %d: V = %d, want %d", want, e.V, SchemaVersion)
		}
		if e.ID == "" {
			t.Errorf("append %d: no id assigned", want)
		}
		if e.TS.IsZero() {
			t.Errorf("append %d: no ts assigned", want)
		}
		if e.TS.Location() != time.UTC {
			t.Errorf("append %d: ts is %v, want UTC", want, e.TS.Location())
		}

		after := fileBytes(t, logPath(root, m.ID))
		size = int64(len(after))
		grew := size - int64(len(before))

		lines := strings.Split(strings.TrimRight(string(after), "\n"), "\n")
		if len(lines) != want+1 {
			t.Fatalf("after append %d the log has %d lines, want %d", want, len(lines), want+1)
		}
		if !strings.HasSuffix(string(after), "\n") {
			t.Fatalf("after append %d the log does not end in a newline", want)
		}

		// One line, and exactly one: what grew is the encoded entry plus its newline.
		var decoded Entry
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &decoded); err != nil {
			t.Fatalf("last line is not one entry: %v", err)
		}
		if wantGrowth := int64(len(lines[len(lines)-1])) + 1; grew != wantGrowth {
			t.Errorf("append %d grew the log by %d bytes, want %d", want, grew, wantGrowth)
		}
	}

	meta := fileBytes(t, metaPath(root, m.ID))
	var mm Meta
	if err := json.Unmarshal(meta, &mm); err != nil {
		t.Fatalf("meta.json after appends: %v", err)
	}
	if mm.NextSeq != 3 {
		t.Errorf("next_seq = %d, want 3", mm.NextSeq)
	}
	entries := readAll(t, st, m.ID)
	if len(entries) != 3 || entries[2].Seq != 2 {
		t.Fatalf("Read gave %+v, want 3 entries ending at seq 2", entries)
	}
}

// TestAppendConcurrent is the one that wants -race: 20 goroutines appending to one
// conversation. No seq may be lost, reused or interleaved.
func TestAppendConcurrent(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "concurrent")

	const (
		writers = 20
		each    = 5
	)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seqs []int64
		errs []error
	)
	start := make(chan struct{})

	for w := range writers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for range each {
				e, err := st.Append(m.ID, Entry{
					Role:    RoleAssistant,
					Author:  AuthorApp,
					Content: strings.Repeat(fmt.Sprintf("w%02d-", w), 40),
				})
				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					continue
				}
				mu.Lock()
				seqs = append(seqs, e.Seq)
				mu.Unlock()
			}
		}(w)
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("appends failed: %v", errs)
	}
	if len(seqs) != writers*each {
		t.Fatalf("got %d seqs, want %d", len(seqs), writers*each)
	}

	slices.Sort(seqs)
	for i, s := range seqs {
		if s != int64(i) {
			t.Fatalf("seqs are %v: want 0..%d with no gaps and no reuse", seqs, writers*each-1)
		}
	}

	entries := readAll(t, st, m.ID)
	if len(entries) != writers*each {
		t.Fatalf("Read returned %d entries, want %d", len(entries), writers*each)
	}
	for i, e := range entries {
		if e.Seq != int64(i) {
			t.Fatalf("entry %d has seq %d: lines interleaved", i, e.Seq)
		}
		if !strings.HasPrefix(e.Content, "w") || len(e.Content) != 160 {
			t.Fatalf("entry %d content is %q: a write was interleaved into it", i, truncate(e.Content))
		}
	}

	if got := mustMeta(t, st, m.ID).NextSeq; got != writers*each {
		t.Errorf("next_seq = %d, want %d", got, writers*each)
	}
	if lines := strings.Count(string(fileBytes(t, logPath(root, m.ID))), "\n"); lines != writers*each {
		t.Errorf("log has %d lines, want %d", lines, writers*each)
	}
}

// TestConcurrentAppendAndUpdateMeta holds the same lock from both sides: an offer
// landing while the notifier records a delivery must not tear the meta or the log.
func TestConcurrentAppendAndUpdateMeta(t *testing.T) {
	st, _ := newStore(t)
	m := mustCreate(t, st, "offers and deliveries")

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 4 {
				if _, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: fmt.Sprintf("s%d-%d", i, j)}); err != nil {
					t.Errorf("append: %v", err)
				}
			}
		}(i)
	}
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 8 {
				offer := fmt.Sprintf("offer%d%d", i, j)
				err := st.UpdateMeta(m.ID, func(mm *Meta) error {
					mm.LiveOffer = offer
					if mm.Deliveries == nil {
						mm.Deliveries = map[string]Delivery{}
					}
					mm.Deliveries[offer] = Delivery{Status: "pending", Attempts: j}
					return nil
				})
				if err != nil {
					t.Errorf("update meta: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()

	got := mustMeta(t, st, m.ID)
	if len(got.Deliveries) != 32 {
		t.Errorf("deliveries hold %d offers, want 32", len(got.Deliveries))
	}
	if got.NextSeq != 32 {
		t.Errorf("next_seq = %d, want 32", got.NextSeq)
	}
	if len(readAll(t, st, m.ID)) != 32 {
		t.Errorf("log lost an entry under concurrent meta rewrites")
	}
}

func TestReadReturnsWhatWasStored(t *testing.T) {
	st, _ := newStore(t)
	m := mustCreate(t, st, "round trip")

	offer := mustAppend(t, st, m.ID, Entry{
		Role:    RoleChoice,
		Author:  TokenAuthorPrefix + "orc.ai",
		OfferID: "offerA",
		Prompt:  "Blocked on a decision: which path?",
		Options: []Option{
			{ID: "o1", Name: "ship it", Detail: "merge as is"},
			{ID: "o2", Name: "hold", Detail: "wait for review"},
		},
		Reply:     true,
		DeliverTo: "https://orc.ai/hooks/orc-man/answer",
	})
	answer := mustAppend(t, st, m.ID, Entry{
		Role:     RoleUser,
		Author:   AuthorApp,
		Content:  "ship it",
		AnswerTo: offer.OfferID,
		OptionID: "o1",
	})
	reply := mustAppend(t, st, m.ID, Entry{
		Role:       RoleAssistant,
		Author:     AuthorApp,
		Content:    "Shipping. The log",
		Incomplete: true,
	})
	unknown := mustAppend(t, st, m.ID, Entry{
		Role:    "summary",
		Author:  TokenAuthorPrefix + "orc.ai",
		Content: "a role this package has never heard of",
	})
	empty := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: ""})
	// An author in neither of the two shapes. Storage records it as given; deciding who
	// may write as which author is the auth layer's rule (see Entry.Author).
	oddAuthor := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: "someone-else", Content: "no token prefix"})

	got := readAll(t, st, m.ID)
	want := []Entry{offer, answer, reply, unknown, empty, oddAuthor}
	if len(got) != len(want) {
		t.Fatalf("Read returned %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if !slicesEqualEntry(got[i], want[i]) {
			t.Errorf("entry %d:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
	if got[0].Role != RoleChoice || len(got[0].Options) != 2 || got[0].Options[1].Detail != "wait for review" {
		t.Errorf("offer did not survive the round trip: %+v", got[0])
	}
	if !got[2].Incomplete {
		t.Errorf("incomplete flag lost: %+v", got[2])
	}
	if got[3].Role != "summary" {
		t.Errorf("unknown role became %q", got[3].Role)
	}
	if got[4].Content != "" {
		t.Errorf("empty content became %q", got[4].Content)
	}
	if got[5].Author != "someone-else" {
		t.Errorf("unknown author became %q", got[5].Author)
	}
}

func TestReadUnknownConversationAndBadIDs(t *testing.T) {
	st, _ := newStore(t)

	if _, err := st.Read("nosuchconv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read unknown = %v, want ErrNotFound", err)
	}
	if _, err := st.Append("nosuchconv", Entry{Role: RoleUser}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Append unknown = %v, want ErrNotFound", err)
	}
	if err := st.UpdateMeta("nosuchconv", func(*Meta) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateMeta unknown = %v, want ErrNotFound", err)
	}
	if _, err := st.GetMeta("nosuchconv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetMeta unknown = %v, want ErrNotFound", err)
	}

	for _, bad := range []string{"", "..", "../..", "../../etc", "a/b", "A", "with space", strings.Repeat("a", 65)} {
		if _, err := st.Read(bad); !errors.Is(err, ErrInvalidID) {
			t.Errorf("Read(%q) = %v, want ErrInvalidID", truncate(bad), err)
		}
		if _, err := st.Append(bad, Entry{Role: RoleUser}); !errors.Is(err, ErrInvalidID) {
			t.Errorf("Append(%q) = %v, want ErrInvalidID", truncate(bad), err)
		}
	}
}

// TestAConversationRemovedFromDiskReadsAsNotFound: no history yet and no conversation are
// different answers, and a Store must keep telling them apart after it has met the
// conversation. The lock map is why this needs its own check rather than trusting lockFor:
// lockFor answers a known id from the map and never re-stats the directory, so a conversation
// deleted out from under this Store read back as an empty one, with no error, for the life of
// the process — while List, and every method through a fresh Store, said there was nothing
// there. A handler would show a vanished conversation as an empty one forever.
func TestAConversationRemovedFromDiskReadsAsNotFound(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "removed later")
	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "one"})

	// The other half of the distinction first: a conversation that exists and has no log
	// reads empty, and the directory check must not turn that into ErrNotFound as well.
	empty := mustCreate(t, st, "no entries yet")
	if got, err := st.Read(empty.ID); err != nil || len(got) != 0 {
		t.Fatalf("Read of a conversation with no log = %d entries, %v; want none and no error",
			len(got), err)
	}

	if err := os.RemoveAll(convPath(root, m.ID)); err != nil {
		t.Fatal(err)
	}

	if got, err := st.Read(m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read after the directory was removed = %d entries, %v; want ErrNotFound",
			len(got), err)
	}
	if _, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "two"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Append after the directory was removed = %v, want ErrNotFound", err)
	}
	if _, err := st.GetMeta(m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetMeta after the directory was removed = %v, want ErrNotFound", err)
	}
	if err := st.UpdateMeta(m.ID, func(*Meta) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateMeta after the directory was removed = %v, want ErrNotFound", err)
	}

	// List says nothing at all: the conversation is not listed, and its absence is not
	// damage either. A fresh Store agrees, and the conversation that stayed is unaffected.
	res, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Damaged) != 0 {
		t.Errorf("a directory that is simply gone was reported as damage: %+v", res.Damaged)
	}
	for _, got := range res.Metas {
		if got.ID == m.ID {
			t.Errorf("List still lists %s, whose directory is gone", m.ID)
		}
	}

	restarted := New(root)
	restarted.Warn = (&warnings{}).logf
	if _, err := restarted.Read(m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read in a fresh Store = %v, want ErrNotFound", err)
	}
	if got, err := restarted.Read(empty.ID); err != nil || len(got) != 0 {
		t.Errorf("the conversation still on disk reads as %d entries, %v", len(got), err)
	}
}

func TestAppendRejectsEntryWithoutRole(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "no role")

	_, err := st.Append(m.ID, Entry{Author: AuthorApp, Content: "orphan"})
	if !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("Append without a role = %v, want ErrInvalidEntry", err)
	}
	if !strings.Contains(err.Error(), m.ID) {
		t.Errorf("refusal %q does not name the conversation %s", err, m.ID)
	}
	if _, err := os.Stat(logPath(root, m.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused append still created the log: %v", err)
	}
}

// TestAppendRefusesTextJsonCannotHold: JSON holds text, so bytes that are not valid
// UTF-8 have no faithful encoding — an encode replaces every offending byte with
// U+FFFD. Storing such an entry would mean rewriting it and handing the caller back its
// own bytes as if nothing had changed, which is the one way "Read gives back what Append
// was given" could fail quietly. Append refuses instead, and whoever receives raw bytes
// from outside sanitises them first and decides what the person is told.
func TestAppendRefusesTextJsonCannotHold(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "text")

	// A stray continuation byte, a lone 0xff, and a surrogate half: three ways input
	// that no UTF-8 string can hold arrives from a source.
	const bad = "a\xc3b\xff\xed\xa0\xbcc"

	cases := []struct {
		name string
		in   Entry
		want string // the field the refusal names
	}{
		{"content", Entry{Role: RoleUser, Author: AuthorApp, Content: bad}, "content"},
		{"role", Entry{Role: bad, Author: AuthorApp}, "role"},
		{"author", Entry{Role: RoleUser, Author: bad}, "author"},
		{"id", Entry{Role: RoleUser, Author: AuthorApp, ID: bad}, "id"},
		{"answer_to", Entry{Role: RoleUser, Author: AuthorApp, AnswerTo: bad}, "answer_to"},
		{"option_id", Entry{Role: RoleUser, Author: AuthorApp, OptionID: bad}, "option_id"},
		{"offer_id", Entry{Role: RoleChoice, Author: AuthorApp, OfferID: bad}, "offer_id"},
		{"prompt", Entry{Role: RoleChoice, Author: AuthorApp, Prompt: bad}, "prompt"},
		{"deliver_to", Entry{Role: RoleChoice, Author: AuthorApp, DeliverTo: bad}, "deliver_to"},
		{"option id", Entry{Role: RoleChoice, Options: []Option{{ID: bad, Name: "ok"}}}, "options[0].id"},
		{"option name", Entry{Role: RoleChoice, Options: []Option{{ID: "o1", Name: bad}}}, "options[0].name"},
		{"option detail", Entry{Role: RoleChoice, Options: []Option{{ID: "o1", Name: "ok", Detail: bad}}}, "options[0].detail"},
	}

	before := logBytes(t, logPath(root, m.ID))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := st.Append(m.ID, tc.in)
			if !errors.Is(err, ErrInvalidEntry) {
				t.Fatalf("Append = %v, want ErrInvalidEntry", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refusal %q does not name the field %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), m.ID) {
				t.Errorf("refusal %q does not name the conversation %s", err, m.ID)
			}
			if got.Role != "" || got.Seq != 0 || got.ID != "" || !got.TS.IsZero() {
				t.Errorf("a refused entry came back as %+v, want the zero Entry", got)
			}
			if after := logBytes(t, logPath(root, m.ID)); string(after) != string(before) {
				t.Errorf("a refused entry reached the log:\n%s", after)
			}
		})
	}

	// Nothing was counted either: the first entry storage can hold takes seq 0.
	if e := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "clean"}); e.Seq != 0 {
		t.Errorf("seq = %d after a run of refusals, want 0: a refused entry burned one", e.Seq)
	}

	// Text JSON can hold is stored exactly as it arrived, however odd it is.
	st2, _ := newStore(t)
	m2 := mustCreate(t, st2, "odd but valid")
	want := []string{"emoji \U0001f600", "\u00dcn\u00efc\u00f8d\u00e9", "line\nbreak\ttab",
		`quotes " and \`, "already replaced \ufffd", "", "  spaces  "}
	for _, s := range want {
		mustAppend(t, st2, m2.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: s})
	}
	got := readAll(t, st2, m2.ID)
	if len(got) != len(want) {
		t.Fatalf("Read gave %d entries, want %d", len(got), len(want))
	}
	for i, e := range got {
		if e.Content != want[i] {
			t.Errorf("entry %d content = %q, want %q", i, e.Content, want[i])
		}
	}
}

// TestCreateAndUpdateMetaRefuseTextJsonCannotHold: meta.json sits behind the same
// encode, so its text is held to the same rule as an entry's. A refused Create leaves
// nothing at all behind — not a conversation, not even the conversations directory — and
// a refused UpdateMeta leaves the meta byte for byte as it was.
func TestCreateAndUpdateMetaRefuseTextJsonCannotHold(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf

	const bad = "t\xc3\xffitle"
	for _, tc := range []struct {
		name string
		nc   NewConversation
		want string
	}{
		{"title", NewConversation{Title: bad, Owner: AuthorApp}, "title"},
		{"owner", NewConversation{Title: "ok", Owner: bad}, "owner"},
		{"source_session", NewConversation{Title: "ok", SourceSession: bad}, "source_session"},
		{"model", NewConversation{Title: "ok", Model: bad}, "model"},
		{"continues", NewConversation{Title: "ok", Continues: bad}, "continues"},
		{"compaction.method", NewConversation{Title: "ok", Compaction: &Compaction{Method: bad}}, "compaction.method"},
	} {
		_, err := st.Create(tc.nc)
		if !errors.Is(err, ErrInvalidEntry) {
			t.Fatalf("Create with a bad %s = %v, want ErrInvalidEntry", tc.name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("refusal %q does not name %q", err, tc.want)
		}
		// Create refuses before it has generated an id, so its message names no
		// conversation: the contract (see the note above ErrNotFound) is that it says
		// nothing rather than inventing one. It says no path either — no os error sits
		// behind a refusal, so a path in this message would be storage's own words.
		if strings.Contains(err.Error(), root) {
			t.Errorf("refusal %q quotes the store root, which nothing forced it to", err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "conversations")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused Create wrote into %s before refusing: %v", root, err)
	}

	m := mustCreate(t, st, "meta text")
	before := fileBytes(t, metaPath(root, m.ID))
	for _, tc := range []struct {
		name string
		fn   func(*Meta)
		want string
	}{
		{"title", func(mm *Meta) { mm.Title = bad }, "title"},
		{"owner", func(mm *Meta) { mm.Owner = bad }, "owner"},
		{"source_session", func(mm *Meta) { mm.SourceSession = bad }, "source_session"},
		{"model", func(mm *Meta) { mm.Model = bad }, "model"},
		{"live_offer", func(mm *Meta) { mm.LiveOffer = bad }, "live_offer"},
		{"delivery key", func(mm *Meta) { mm.Deliveries = map[string]Delivery{bad: {Status: "sent"}} }, "deliveries key"},
		{"delivery status", func(mm *Meta) { mm.Deliveries = map[string]Delivery{"offerA": {Status: bad}} }, "deliveries[offerA].status"},
		{"delivery last_error", func(mm *Meta) { mm.Deliveries = map[string]Delivery{"offerA": {LastError: bad}} }, "deliveries[offerA].last_error"},
		{"continues", func(mm *Meta) { mm.Continues = bad }, "continues"},
		{"continued_by", func(mm *Meta) { mm.ContinuedBy = bad }, "continued_by"},
		{"compaction.method", func(mm *Meta) { mm.Compaction = &Compaction{Method: bad} }, "compaction.method"},
		{"source_alias key", func(mm *Meta) { mm.SourceAliases = map[string]string{bad: "run"} }, "source_aliases key"},
		{"source_alias value", func(mm *Meta) { mm.SourceAliases = map[string]string{"run": bad} }, "source_aliases[run]"},
	} {
		err := st.UpdateMeta(m.ID, func(mm *Meta) error { tc.fn(mm); return nil })
		if !errors.Is(err, ErrInvalidEntry) {
			t.Fatalf("UpdateMeta with a bad %s = %v, want ErrInvalidEntry", tc.name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("refusal for a bad %s is %q, want it to name %q", tc.name, err, tc.want)
		}
		if !strings.Contains(err.Error(), m.ID) {
			t.Errorf("refusal %q does not name the conversation %s", err, m.ID)
		}
		if after := fileBytes(t, metaPath(root, m.ID)); string(after) != string(before) {
			t.Fatalf("a refused %s update rewrote meta.json:\n%s", tc.name, after)
		}
	}

	// The conversation is untouched and still healthy by List's lights.
	got, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Metas) != 1 || got.Metas[0].Title != "meta text" || got.Metas[0].Deliveries != nil {
		t.Errorf("List after the refusals = %+v, want the one untouched meta", got.Metas)
	}
	if len(got.Damaged) != 0 {
		t.Errorf("the refused writes damaged the conversation: %+v", got.Damaged)
	}
}

// TestCreateKeepsItsOwnCopyOfTheLineage: a conversation's lineage is a fact about the
// conversation, recorded when it was created. Create copies the compaction record rather
// than keeping the caller's pointer, so what a conversation says about the cut-over that
// made it cannot be edited afterwards by whoever still holds that pointer — and the
// lineage survives every later meta rewrite, because it is in the file like any other
// field. A handoff is written once and never recomputed; the numbers beside it are the
// same kind of thing.
func TestCreateKeepsItsOwnCopyOfTheLineage(t *testing.T) {
	st, _ := newStore(t)
	rec := &Compaction{Method: "tool", FromPromptTokens: 6400, HandoffTokens: 180}
	m, err := st.Create(NewConversation{
		Title:      "carried on",
		Owner:      AuthorApp,
		Continues:  "parentid1",
		Compaction: rec,
	})
	if err != nil {
		t.Fatal(err)
	}

	// The caller rewrites what it handed in; the conversation keeps what it was made with.
	*rec = Compaction{Method: "text", FromPromptTokens: 1, HandoffTokens: 1}

	got, err := st.GetMeta(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Continues != "parentid1" {
		t.Errorf("continues = %q, want parentid1", got.Continues)
	}
	if got.ContinuedBy != "" {
		t.Errorf("continued_by = %q on a conversation just created, want empty", got.ContinuedBy)
	}
	if got.Compaction == nil {
		t.Fatal("the compaction record was not carried into the new conversation's meta")
	}
	if *got.Compaction != (Compaction{Method: "tool", FromPromptTokens: 6400, HandoffTokens: 180}) {
		t.Errorf("compaction = %+v, want the record Create was given", *got.Compaction)
	}

	// An unrelated meta write leaves the lineage in place.
	if err := st.UpdateMeta(m.ID, func(mm *Meta) error { mm.LiveOffer = "offerA"; return nil }); err != nil {
		t.Fatal(err)
	}
	again, err := st.GetMeta(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Continues != "parentid1" || again.Compaction == nil || *again.Compaction != (Compaction{Method: "tool", FromPromptTokens: 6400, HandoffTokens: 180}) {
		t.Errorf("after an unrelated update the lineage is %+v, wants continues=parentid1 and compaction={tool 6400 180}", again)
	}
}

func TestDroppedTailWarnsOnceAndKeepsSeqsMonotonic(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	w := &warnings{}
	st.Warn = w.logf
	m := mustCreate(t, st, "crash mid-write")

	for i := range 2 {
		mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: fmt.Sprintf("line %d", i)})
	}

	// A crash mid-write leaves a line with no newline: half an entry, undecodable
	// on purpose.
	partial := `{"v":1,"seq":2,"ts":"2024-01-01T00:00:00Z","id":"half","role":"user","author":"app","content":"cut off`
	appendRaw(t, logPath(root, m.ID), partial)
	offset := int64(len(fileBytes(t, logPath(root, m.ID))) - len(partial))

	entries := readAll(t, st, m.ID)
	if len(entries) != 2 {
		t.Fatalf("Read returned %d entries, want the 2 whole lines before the drop", len(entries))
	}
	if entries[1].Content != "line 1" {
		t.Errorf("entry before the drop is %q", entries[1].Content)
	}

	msgs := w.all()
	if len(msgs) != 1 {
		t.Fatalf("dropping the tail warned %d times, want exactly 1: %q", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0], m.ID) {
		t.Errorf("warning %q does not name the conversation", msgs[0])
	}
	if !strings.Contains(msgs[0], fmt.Sprintf("offset %d", offset)) {
		t.Errorf("warning %q does not name byte offset %d", msgs[0], offset)
	}

	// A seq is never reused after a dropped tail, not even in a fresh process: the
	// next append continues from the meta's counter, which is past the lost line.
	restarted := New(root)
	restarted.Warn = w.logf
	next := mustAppend(t, restarted, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "after the crash"})
	if next.Seq != 3 {
		t.Errorf("first append after the dropped line has seq %d, want 3", next.Seq)
	}

	entries = readAll(t, restarted, m.ID)
	if len(entries) != 3 || entries[2].Seq != 3 || entries[0].Seq != 0 {
		t.Fatalf("after restart Read gave %s, want seqs 0,1,3", seqList(entries))
	}
}

// TestDroppedTailWarnsOnceAndKeepsSeqsMonotonic covers the other order: there the crash left
// a half-written line whose seq the counter had not counted, and the counter moves past it.
// Here the line reached the log in full and the meta rewrite never happened, so the log is
// ahead of the counter and the counter has to catch up rather than the other way round.
func TestDroppedTailWithCounterBehindTheLog(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	m := mustCreate(t, st, "meta rewrite lost")

	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "kept"})
	appendRaw(t, logPath(root, m.ID), `{"v":1,"seq":1,"ts":"2024-01-01T00:00:00Z","id":"whole","role":"user","author":"app","content":"written but not counted"}`+"\n")

	restarted := New(root)
	restarted.Warn = (&warnings{}).logf
	next := mustAppend(t, restarted, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "next"})
	if next.Seq != 2 {
		t.Errorf("seq = %d, want 2: a counted seq was reused or a whole line was lost", next.Seq)
	}
	entries := readAll(t, restarted, m.ID)
	if len(entries) != 3 {
		t.Fatalf("Read gave %s, want 3 entries", seqList(entries))
	}
}

// TestDroppedTailSeqIsBurnedBeforeTheLineIsCut: the half-written line is the only
// record of the seq it carried, and recovering from the crash destroys it. So the meta
// counter is moved past that seq and synced before the truncate, not with the rewrite
// that follows the new entry: cut first and die in the few instructions before the meta
// lands, and the lost seq is back in circulation with nothing on disk to say it was
// spent. That is what the read-only directory below catches — a recovery that cannot
// record the seq must not clear the evidence of it either.
func TestDroppedTailSeqIsBurnedBeforeTheLineIsCut(t *testing.T) {
	root := newRoot(t)
	w := &warnings{}
	st := New(root)
	st.Warn = w.logf
	m := mustCreate(t, st, "crash inside the recovery")

	for i := range 2 {
		mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: fmt.Sprintf("kept %d", i)})
	}
	tail := `{"v":1,"seq":2,"ts":"2024-01-01T00:00:00Z","id":"half","role":"user","author":"app","content":"cut off`
	appendRaw(t, logPath(root, m.ID), tail)
	if got := readAll(t, st, m.ID); len(got) != 2 {
		t.Fatalf("Read gave %s, want the two whole lines", seqList(got))
	}

	if os.Geteuid() == 0 {
		// Root ignores the directory's permission bits, so this half would assert
		// nothing. The recovery itself is checked below either way.
		t.Log("running as root: a read-only directory would not block the meta rewrite")
	} else {
		logBefore := fileBytes(t, logPath(root, m.ID))
		metaBefore := fileBytes(t, metaPath(root, m.ID))
		dir := convPath(root, m.ID)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		})

		if _, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "must not land"}); err == nil {
			t.Fatal("Append succeeded over a directory that cannot hold a meta rewrite")
		}
		if after := fileBytes(t, logPath(root, m.ID)); string(after) != string(logBefore) {
			t.Errorf("the crash tail was cut before the counter recorded the seq it carried:\n%s", after)
		}
		if after := fileBytes(t, metaPath(root, m.ID)); string(after) != string(metaBefore) {
			t.Errorf("a recovery that recorded nothing still rewrote meta.json:\n%s", after)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// The recovery itself: the tail goes, the entry lands past the lost seq, and the
	// counter ends one further still.
	next := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "after the crash"})
	if next.Seq != 3 {
		t.Errorf("seq = %d, want 3", next.Seq)
	}
	if got := mustMeta(t, st, m.ID).NextSeq; got != 4 {
		t.Errorf("next_seq = %d, want 4", got)
	}
	if msgs := w.all(); len(msgs) != 1 {
		t.Errorf("the dropped tail warned %d times, want 1: %q", len(msgs), msgs)
	}

	// And the state a crash between the cut and the entry write leaves behind: a log
	// that ends cleanly at seq 1, a counter at 3, and no trace of seq 2 anywhere on
	// disk. A restart continues at 3 rather than handing out the seq the dropped line
	// had, because the counter outlived the line it was moved past for.
	const id = "burneddd"
	if err := os.MkdirAll(convPath(root, id), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int64{0, 1} {
		appendRaw(t, logPath(root, id), wholeLogLine(t, seq, fmt.Sprintf("whole %d", seq)))
	}
	when := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	putMeta(t, root, &Meta{ID: id, Owner: AuthorApp, Created: when, Updated: when, NextSeq: 3})

	restarted := New(root)
	restarted.Warn = w.logf
	if got := readAll(t, restarted, id); len(got) != 2 {
		t.Fatalf("Read gave %s, want the two whole lines", seqList(got))
	}
	continues := mustAppend(t, restarted, id, Entry{Role: RoleUser, Author: AuthorApp, Content: "after"})
	if continues.Seq != 3 {
		t.Errorf("seq = %d, want 3: the seq of a line whose cut outlived its counter came back into circulation", continues.Seq)
	}
	if got := readAll(t, restarted, id); len(got) != 3 || got[2].Seq != 3 {
		t.Errorf("Read gave %s, want 0,1,3", seqList(got))
	}
}

func TestMalformedLineInTheMiddleIsAHardError(t *testing.T) {
	cases := []struct {
		name string
		line string
		seq  int64
	}{
		{"wrong type", `{"v":1,"seq":1,"ts":"2024-01-01T00:00:00Z","id":"b","role":42}` + "\n", 1},
		{"truncated json", `{"v":1,"seq":7,"ts":"2024-01-01T00:00:00Z","id":"b","ro` + "\n", 7},
		{"not an object", "nonsense\n", -1},
		{"no role", `{"v":1,"seq":3,"ts":"2024-01-01T00:00:00Z","id":"b"}` + "\n", 3},
		// Lines that decode but never carried a seq. A probe reading seq into an int64
		// would call all three "seq 0", which is the one fact in this error an operator
		// would go looking for in the wrong place.
		{"json null", "null\n", -1},
		{"empty object", "{}\n", -1},
		{"null seq", `{"seq":null}` + "\n", -1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newRoot(t)
			st := New(root)
			st.Warn = (&warnings{}).logf
			m := mustCreate(t, st, "hole in the history")

			appendRaw(t, logPath(root, m.ID),
				`{"v":1,"seq":0,"ts":"2024-01-01T00:00:00Z","id":"a","role":"user","author":"app","content":"first"}`+"\n")
			appendRaw(t, logPath(root, m.ID), tc.line)
			appendRaw(t, logPath(root, m.ID),
				`{"v":1,"seq":9,"ts":"2024-01-01T00:00:00Z","id":"c","role":"user","author":"app","content":"after"}`+"\n")

			entries, err := st.Read(m.ID)
			if err == nil {
				t.Fatalf("Read returned %d entries and no error; a mid-log hole was swallowed", len(entries))
			}
			var ce *CorruptError
			if !errors.As(err, &ce) {
				t.Fatalf("error %v is not a *CorruptError", err)
			}
			if ce.ID != m.ID || ce.Line != 2 {
				t.Errorf("corrupt error names conversation %q line %d, want %q line 2", ce.ID, ce.Line, m.ID)
			}
			if ce.Seq != tc.seq {
				t.Errorf("corrupt error names seq %d, want %d", ce.Seq, tc.seq)
			}
			if tc.seq >= 0 && !strings.Contains(err.Error(), fmt.Sprintf("seq %d", tc.seq)) {
				t.Errorf("error %q does not name seq %d", err, tc.seq)
			}
			if tc.seq < 0 && strings.Contains(err.Error(), "seq ") {
				t.Errorf("error %q names a seq for a line that never carried one", err)
			}
			if !strings.Contains(err.Error(), m.ID) {
				t.Errorf("error %q does not name the conversation", err)
			}

			// A conversation with a hole is not appended to either: it would bury it.
			if _, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp}); err == nil {
				t.Error("Append accepted a log with a corrupt line in it")
			}
		})
	}
}

// TestBlankLinesInTheMiddleOfALogAreSkippedQuietly: a line with nothing in it loses no
// entry, so it is neither a corrupt line nor a dropped one. It gets no warning, spends
// no seq, and does not stop the entry after it from reading — which is also the case
// where a line number and a seq part company, so a reader that trusted the two to agree
// would miscount here.
func TestBlankLinesInTheMiddleOfALogAreSkippedQuietly(t *testing.T) {
	root := newRoot(t)
	w := &warnings{}
	st := New(root)
	st.Warn = w.logf
	m := mustCreate(t, st, "blank lines")
	p := logPath(root, m.ID)

	appendRaw(t, p, wholeLogLine(t, 0, "first"))
	appendRaw(t, p, "\n")
	appendRaw(t, p, "   \n")
	appendRaw(t, p, "\t \r\n")
	appendRaw(t, p, wholeLogLine(t, 1, "second"))

	got := readAll(t, st, m.ID)
	if len(got) != 2 || got[0].Content != "first" || got[1].Content != "second" {
		t.Fatalf("Read gave %s, want first then second", seqList(got))
	}
	if msgs := w.all(); len(msgs) != 0 {
		t.Errorf("blank lines warned about: %q", msgs)
	}

	// Nothing was counted as a drop and nothing took a seq: the next entry is 2, and it
	// starts on a line of its own.
	if e := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "third"}); e.Seq != 2 {
		t.Errorf("seq = %d, want 2: a blank line spent one", e.Seq)
	}
	if msgs := w.all(); len(msgs) != 0 {
		t.Errorf("appending after blank lines warned: %q", msgs)
	}

	// A tail of nothing but whitespace carries no entry either: not dropped, not
	// warned about, and the entry written after it still decodes on the line it joined.
	appendRaw(t, p, "  \t")
	if again := readAll(t, st, m.ID); len(again) != 3 {
		t.Fatalf("Read gave %s, want the three entries so far", seqList(again))
	}
	if msgs := w.all(); len(msgs) != 0 {
		t.Errorf("a whitespace-only tail was reported as a drop: %q", msgs)
	}
	if e := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "fourth"}); e.Seq != 3 {
		t.Errorf("seq = %d, want 3", e.Seq)
	}
	wantContent := []string{"first", "second", "third", "fourth"}
	entries := readAll(t, st, m.ID)
	if len(entries) != len(wantContent) {
		t.Fatalf("Read gave %s, want four entries", seqList(entries))
	}
	for i, e := range entries {
		if e.Content != wantContent[i] {
			t.Errorf("entry %d is %q, want %q", i, e.Content, wantContent[i])
		}
	}
	// And every line of the log on disk still decodes: a blank line never wedged one.
	raw := string(fileBytes(t, p))
	for i, line := range strings.Split(strings.TrimRight(raw, "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var probe Entry
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Errorf("line %d of the log does not decode: %v\n%s", i+1, err, line)
		}
	}
}

func TestFirstAnswerWins(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "one answer per offer")

	offer := mustAppend(t, st, m.ID, Entry{
		Role: RoleChoice, Author: TokenAuthorPrefix + "orc.ai",
		OfferID: "offerA", Prompt: "which?", Reply: true,
		Options: []Option{{ID: "o1", Name: "left"}, {ID: "o2", Name: "right"}},
	})
	mustAppend(t, st, m.ID, Entry{
		Role: RoleUser, Author: AuthorApp, Content: "left", AnswerTo: offer.OfferID, OptionID: "o1",
	})

	_, err := st.Append(m.ID, Entry{
		Role: RoleUser, Author: AuthorApp, Content: "right", AnswerTo: offer.OfferID, OptionID: "o2",
	})
	if !errors.Is(err, ErrAlreadyAnswered) {
		t.Fatalf("second answer = %v, want ErrAlreadyAnswered", err)
	}
	if !strings.Contains(err.Error(), offer.OfferID) {
		t.Errorf("error %q does not name the offer", err)
	}

	// A second offer is a different offer: it stays answerable.
	offer2 := mustAppend(t, st, m.ID, Entry{
		Role: RoleChoice, Author: TokenAuthorPrefix + "orc.ai",
		OfferID: "offerB", Prompt: "which now?", Reply: true,
		Options: []Option{{ID: "o3", Name: "up"}},
	})
	mustAppend(t, st, m.ID, Entry{
		Role: RoleUser, Author: AuthorApp, Content: "up", AnswerTo: offer2.OfferID, OptionID: "o3",
	})

	// The rule is a property of the conversation, not of the process that holds it.
	restarted := New(root)
	restarted.Warn = (&warnings{}).logf
	if _, err := restarted.Append(m.ID, Entry{
		Role: RoleUser, Author: AuthorApp, Content: "left again", AnswerTo: offer.OfferID, OptionID: "o1",
	}); !errors.Is(err, ErrAlreadyAnswered) {
		t.Errorf("after a restart, re-answering = %v, want ErrAlreadyAnswered", err)
	}

	// The refused answer took no seq and wrote no line.
	entries := readAll(t, restarted, m.ID)
	if len(entries) != 4 {
		t.Fatalf("log holds %d entries, want 4: %s", len(entries), seqList(entries))
	}
	for i, e := range entries {
		if e.Seq != int64(i) {
			t.Fatalf("entry %d has seq %d: a refused append burned a seq", i, e.Seq)
		}
	}
}

func TestConcurrentAnswersToOneOffer(t *testing.T) {
	st, _ := newStore(t)
	m := mustCreate(t, st, "two clicks")
	offer := mustAppend(t, st, m.ID, Entry{
		Role: RoleChoice, Author: TokenAuthorPrefix + "orc.ai", OfferID: "offerX", Prompt: "go?",
	})

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int
	)
	start := make(chan struct{})
	for i := range 10 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := st.Append(m.ID, Entry{
				Role: RoleUser, Author: AuthorApp, Content: "go",
				AnswerTo: offer.OfferID, OptionID: fmt.Sprintf("o%d", i),
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				accepted++
			case errors.Is(err, ErrAlreadyAnswered):
			default:
				t.Errorf("answer: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if accepted != 1 {
		t.Errorf("%d answers accepted for one offer, want exactly 1", accepted)
	}
}

// TestAppendRefusesConversationWithUnreadableMeta: the counter lives in meta.json, so
// an entry that could not be counted must not be written first and refused after.
func TestAppendRefusesConversationWithUnreadableMeta(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "meta torn")

	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "before"})
	if err := os.WriteFile(metaPath(root, m.ID), []byte(`{"id": "`), 0o600); err != nil {
		t.Fatal(err)
	}

	before := logBytes(t, logPath(root, m.ID))
	if _, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "after"}); err == nil {
		t.Fatal("Append accepted a conversation whose meta will not decode")
	}
	if after := logBytes(t, logPath(root, m.ID)); string(after) != string(before) {
		t.Errorf("Append wrote a line it could not count:\n%s", after)
	}
}

// TestAppendThatCannotRewriteTheMetaWroteTheEntryAnyway pins the case Append's doc gives
// a paragraph: the entry and the counter are two writes, so a failed meta rewrite is an
// error returned beside an entry that is on disk. A handler that retries on error writes
// the same content twice, which is why exactly-once means bringing your own id and
// treating the duplicate as success. What storage does keep is the seq: the spent one is
// not handed out again, neither here nor after a restart that reads the log's tail
// because the meta never heard about the entry.
func TestAppendThatCannotRewriteTheMetaWroteTheEntryAnyway(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a read-only directory would not block the meta rewrite")
	}
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "the write that landed")
	first := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "first"})

	metaBefore := fileBytes(t, metaPath(root, m.ID))
	dir := convPath(root, m.ID)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	})

	_, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "landed but uncounted"})
	if err == nil {
		t.Fatal("Append reported success over a directory that cannot hold a meta rewrite")
	}
	for _, wrong := range []error{ErrNotFound, ErrInvalidEntry, ErrAlreadyAnswered, ErrInvalidID} {
		if errors.Is(err, wrong) {
			t.Errorf("Append failed for the wrong reason %v: %v", wrong, err)
		}
	}

	raw := string(fileBytes(t, logPath(root, m.ID)))
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("the log holds %d lines, want the entry that landed on the second:\n%s", len(lines), raw)
	}
	var landed Entry
	if err := json.Unmarshal([]byte(lines[1]), &landed); err != nil {
		t.Fatalf("the entry that landed does not decode: %v\n%s", err, lines[1])
	}
	if landed.Content != "landed but uncounted" || landed.Seq != first.Seq+1 {
		t.Errorf("the landed entry is %+v, want seq %d and the content given", landed, first.Seq+1)
	}
	if after := fileBytes(t, metaPath(root, m.ID)); string(after) != string(metaBefore) {
		t.Errorf("the failed rewrite left meta.json changed:\n%s", after)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	next := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "next"})
	if next.Seq != 2 {
		t.Errorf("seq = %d, want 2: the seq of an entry whose meta failed was reused", next.Seq)
	}
	restarted := New(root)
	restarted.Warn = (&warnings{}).logf
	if got := mustAppend(t, restarted, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "after a restart"}); got.Seq != 3 {
		t.Errorf("after a restart seq = %d, want 3: a restart re-read the counter but not the log", got.Seq)
	}
	if got := readAll(t, restarted, m.ID); len(got) != 4 {
		t.Errorf("Read gave %s, want the four entries including the uncounted one", seqList(got))
	}
}

// TestErrorMessageNamesTheConversationAndQuotesAPathOnce pins the shape of a failure a
// caller sees. Every error here wraps an os error, and an os error quotes the absolute
// path it failed on; that is the contract, and the reason these errors are logged rather
// than rendered to a person (see the note above ErrNotFound and Damaged.Reason). What
// storage's own words must not do is quote a path as well: a message that leads with the
// directory and then wraps an os error naming that same directory reads as two failures
// about two different things. So storage's own words add no path, and name the conversation
// by its id wherever there is one to name.
//
// "Once" is a property of the failures constructed here, not of every error in the package:
// each one below fails on an open or a ReadDir, whose *os.PathError names a single path. An
// os.Rename failure wraps a *os.LinkError naming both the temp file and meta.json, so it
// mentions the root twice from the os error alone while storage's own words stay clean. What
// is pinned is that storage adds no mention of its own, not that a message can never name a
// path twice.
func TestErrorMessageNamesTheConversationAndQuotesAPathOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a read-only directory would block nothing")
	}
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "the message that names a path once")
	// One entry first, so the log exists: otherwise Append fails on creating the log,
	// which is a different os error and not the meta rewrite this is about.
	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "before"})

	dir := convPath(root, m.ID)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	})

	// Both meta rewrites go through the same temp file, so Append and UpdateMeta fail
	// the same way, and their messages are built the same way.
	_, appendErr := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "x"})
	updateErr := st.UpdateMeta(m.ID, func(mm *Meta) error { mm.Model = "somewhere"; return nil })
	if appendErr == nil || updateErr == nil {
		t.Fatalf("a blocked meta rewrite gave Append %v and UpdateMeta %v; want both to fail",
			appendErr, updateErr)
	}
	for _, tc := range []struct {
		what string
		err  error
	}{{"Append", appendErr}, {"UpdateMeta", updateErr}} {
		msg := tc.err.Error()
		if !strings.Contains(msg, "meta") {
			t.Errorf("%s failed for some reason other than the blocked meta rewrite: %q", tc.what, msg)
		}
		if !strings.Contains(msg, m.ID) {
			t.Errorf("%s failed with %q, which does not name the conversation", tc.what, msg)
		}
		if n := strings.Count(msg, root); n != 1 {
			t.Errorf("%s's error quotes the store root %d times, want once — in the os error it "+
				"wraps, not in storage's own words: %q", tc.what, n, msg)
		}
	}

	// The conversations directory itself, unreadable: List's own failure, where the
	// wrapped os error is again the one that says which directory.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	convs := filepath.Dir(dir)
	if err := os.Chmod(convs, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(convs, 0o700); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := st.List(); err == nil {
		t.Fatal("List reported no error over a conversations directory it cannot read")
	} else if n := strings.Count(err.Error(), root); n != 1 {
		t.Errorf("List's error quotes the store root %d times, want once — in the os error it "+
			"wraps: %q", n, err)
	}
}

// TestDamagedConversationIsReportedNotAppendedTo: a directory with a log and no meta
// has no counter to hand out a seq from.
func TestDamagedConversationIsReportedNotAppendedTo(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf

	putRawMeta(t, root, "nometaaa", "")
	os.Remove(metaPath(root, "nometaaa"))
	appendRaw(t, logPath(root, "nometaaa"), `{"v":1,"seq":0,"ts":"2024-01-01T00:00:00Z","id":"a","role":"user","author":"app"}`+"\n")

	if _, err := st.Read("nometaaa"); err != nil {
		t.Errorf("Read of a conversation with no meta: %v", err)
	}
	if _, err := st.Append("nometaaa", Entry{Role: RoleUser, Author: AuthorApp}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Append to a conversation with no meta = %v, want ErrNotFound", err)
	}
	got, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Metas) != 0 || len(got.Damaged) != 1 || got.Damaged[0].ID != "nometaaa" {
		t.Errorf("List = %+v, want nometaaa reported as damaged", got)
	}
}

func TestListOrdersByUpdatedAndReportsDamage(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf

	if got, err := st.List(); err != nil || len(got.Metas) != 0 || len(got.Damaged) != 0 {
		t.Fatalf("List over an empty root = %+v, %v; want nothing and no error", got, err)
	}

	old := mustCreate(t, st, "oldest")
	middle := mustCreate(t, st, "middle")
	newest := mustCreate(t, st, "newest")

	setUpdated(t, st, root, old, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	setUpdated(t, st, root, middle, time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC))
	setUpdated(t, st, root, newest, time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC))

	// A conversation directory with no meta at all, and one with a meta that will
	// not decode. Neither may be skipped without a trace.
	os.MkdirAll(convPath(root, "nometaaa"), 0o700)
	os.MkdirAll(convPath(root, "badmetaa"), 0o700)
	if err := os.WriteFile(metaPath(root, "badmetaa"), []byte(`{"id": "badme`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A meta that decodes but names somebody else's conversation.
	putRawMeta(t, root, "wrongid1", `{"id":"otherid1","owner":"app","next_seq":0}`)
	// A stray file where a conversation directory belongs.
	if err := os.WriteFile(filepath.Join(root, "conversations", "stray.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var order []string
	for _, m := range got.Metas {
		order = append(order, m.ID)
	}
	want := []string{newest.ID, middle.ID, old.ID}
	if !slices.Equal(order, want) {
		t.Errorf("metas came back %v, want newest-updated first %v", order, want)
	}

	if len(got.Damaged) != 4 {
		t.Fatalf("damaged = %+v, want 4 records", got.Damaged)
	}
	byID := map[string]string{}
	for _, d := range got.Damaged {
		byID[d.ID] = d.Reason
	}
	for _, id := range []string{"nometaaa", "badmetaa", "wrongid1", "stray.txt"} {
		reason, ok := byID[id]
		if !ok {
			t.Errorf("conversation %s is missing from the damaged list: %+v", id, got.Damaged)
			continue
		}
		if reason == "" {
			t.Errorf("damaged record for %s has no reason", id)
		}
	}
	if !strings.Contains(byID["nometaaa"], "meta.json") {
		t.Errorf("damage reason for a missing meta is %q", byID["nometaaa"])
	}
}

// TestListBreaksTiesOnUpdatedByConversationID: two conversations updated to the same
// instant are ordered by id, so List answers the same way twice. Nothing else makes
// that promise — ReadDir's order is whatever the directory gives back — and a listing
// that reshuffles between refreshes is what a person watching a UI would call a bug.
func TestListBreaksTiesOnUpdatedByConversationID(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf

	older := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	same := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		id      string
		updated time.Time
	}{
		{"zzz1111111", same},
		{"aaa1111111", same},
		{"mmm1111111", older},
	} {
		putMeta(t, root, &Meta{ID: tc.id, Owner: AuthorApp, Created: older, Updated: tc.updated})
	}

	want := []string{"aaa1111111", "zzz1111111", "mmm1111111"}
	for range 3 {
		if got := listOrder(t, st); !slices.Equal(got, want) {
			t.Errorf("List came back %v, want %v", got, want)
		}
	}

	// The ordering on its own, from an input in the other order. ReadDir happens to give
	// names sorted, so the assertion above alone cannot tell a tie-break from luck: this
	// is what makes sure the comparator decides rather than the directory.
	now := time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)
	metas := []Meta{
		{ID: "zzz1111111", Updated: same},
		{ID: "mmm1111111", Updated: older},
		{ID: "aaa1111111", Updated: same},
	}
	slices.SortFunc(metas, metaOrder)
	for i, m := range metas {
		if m.ID != want[i] {
			t.Fatalf("sorted metas are %v, want %v", metas, want)
		}
	}
	// Updated outranks the id: the newest conversation comes first whoever it is.
	if metaOrder(Meta{ID: "zzz1111111", Updated: now}, Meta{ID: "aaa1111111", Updated: same}) >= 0 {
		t.Error("a newer conversation did not sort ahead of an older one with a smaller id")
	}
	if metaOrder(Meta{ID: "aaa1111111", Updated: same}, Meta{ID: "aaa1111111", Updated: same}) != 0 {
		t.Error("one meta does not compare equal to itself")
	}
}

func TestMetaIsReplacedAtomically(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "atomic meta")

	metaBefore := mustStat(t, metaPath(root, m.ID))

	for i := range 5 {
		mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: fmt.Sprint(i)})
	}
	if os.SameFile(metaBefore, mustStat(t, metaPath(root, m.ID))) {
		t.Errorf("meta.json is the same file after Append: it was rewritten in place, not replaced by rename")
	}
	metaBefore = mustStat(t, metaPath(root, m.ID))
	if err := st.UpdateMeta(m.ID, func(mm *Meta) error {
		mm.LiveOffer = "offerA"
		mm.Deliveries = map[string]Delivery{"offerA": {Status: "sent", Attempts: 1}}
		return nil
	}); err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}

	// No temp file survives a meta rewrite, in the conversation directory or the root.
	for _, dir := range []string{convPath(root, m.ID), filepath.Join(root, "conversations")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp") {
				t.Errorf("%s still holds temp file %q", dir, e.Name())
			}
		}
	}

	// meta.json is a different file after a rewrite, not the same file with new
	// bytes in it. This is the criterion itself, and it holds whatever user the tests
	// run as: only a rename swaps the inode, an in-place write keeps it.
	if os.SameFile(metaBefore, mustStat(t, metaPath(root, m.ID))) {
		t.Errorf("meta.json is the same file after UpdateMeta: it was rewritten in place, not replaced by rename")
	}

	// A meta rewrite that cannot start leaves the previous meta as it was: the
	// change is a rename of a finished temp file or nothing at all. This one needs a
	// non-root user, since only then is a read-only directory a wall.
	if os.Geteuid() == 0 {
		t.Log("running as root: a read-only directory would not block the write, skipping")
	} else {
		before := fileBytes(t, metaPath(root, m.ID))
		if err := os.Chmod(convPath(root, m.ID), 0o500); err != nil {
			t.Fatal(err)
		}
		err := st.UpdateMeta(m.ID, func(mm *Meta) error {
			mm.Title = "this write must not land"
			return nil
		})
		if err == nil {
			os.Chmod(convPath(root, m.ID), 0o700)
			t.Fatal("UpdateMeta succeeded over a read-only directory")
		}
		if err := os.Chmod(convPath(root, m.ID), 0o700); err != nil {
			t.Fatal(err)
		}
		if after := fileBytes(t, metaPath(root, m.ID)); string(after) != string(before) {
			t.Errorf("a failed meta rewrite changed meta.json:\n%s\n---\n%s", before, after)
		}
		if got := mustMeta(t, st, m.ID); got.Title != "atomic meta" {
			t.Errorf("title = %q after a failed rewrite", got.Title)
		}
	}

	got := mustMeta(t, st, m.ID)
	if got.LiveOffer != "offerA" || got.Deliveries["offerA"].Status != "sent" {
		t.Errorf("meta did not keep the update: %+v", got)
	}
	if got.NextSeq != 5 {
		t.Errorf("next_seq = %d, want 5", got.NextSeq)
	}
}

func TestUpdateMetaRejectsWithoutWriting(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "guarded update")

	updated := mustMeta(t, st, m.ID).Updated
	want := fileBytes(t, metaPath(root, m.ID))

	err := st.UpdateMeta(m.ID, func(mm *Meta) error {
		mm.LiveOffer = "offerZ"
		return errors.New("offer is already answered")
	})
	if err == nil || err.Error() != "offer is already answered" {
		t.Fatalf("UpdateMeta = %v, want the function's error", err)
	}
	if got := fileBytes(t, metaPath(root, m.ID)); string(got) != string(want) {
		t.Errorf("meta.json was written despite the error:\n%s", got)
	}
	if !mustMeta(t, st, m.ID).Updated.Equal(updated) {
		t.Error("Updated moved although nothing was written")
	}

	// A caller's mistake rather than an os failure, so storage's own words are all the
	// message will ever say: they have to name which conversation was asked for.
	if err := st.UpdateMeta(m.ID, nil); err == nil {
		t.Error("UpdateMeta with a nil function returned no error")
	} else if !strings.Contains(err.Error(), m.ID) {
		t.Errorf("UpdateMeta with a nil function = %q, which does not name the conversation", err)
	}
}

func TestAppendKeepsCallerTimestampAndID(t *testing.T) {
	st, _ := newStore(t)
	m := mustCreate(t, st, "source clock")

	ts := time.Date(2024, 5, 6, 7, 8, 9, 123456700, time.FixedZone("UTC+2", 2*3600))
	e := mustAppend(t, st, m.ID, Entry{
		Role: RoleUser, Author: TokenAuthorPrefix + "orc.ai", Content: "event",
		TS: ts, ID: "mine", V: 1,
	})

	if !e.TS.Equal(ts) {
		t.Errorf("ts = %v, want the caller's %v", e.TS, ts)
	}
	if e.ID != "mine" {
		t.Errorf("id = %q, want the caller's", e.ID)
	}
	got := readAll(t, st, m.ID)[0]
	if !got.TS.Equal(ts) {
		t.Errorf("ts read back as %v, want %v", got.TS, ts)
	}
	if got.V != 1 {
		t.Errorf("v = %d, want 1", got.V)
	}
}

// TestConcurrentCreateAppendReadAndList is the concurrency the seq and answer
// invariants rest on: Create adds an entry to the store's lock map, so it races every
// method that looks one up. Under -race that must be clean — an unsynchronised Go map
// write is a fatal crash, and a lost map entry would give one conversation two
// different locks. Appends, reads and List run against the same store throughout.
func TestConcurrentCreateAppendReadAndList(t *testing.T) {
	st, _ := newStore(t)
	early := mustCreate(t, st, "here before the storm")

	const (
		creators = 8
		each     = 4
	)

	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids = map[string]bool{}
	)
	start := make(chan struct{})

	for w := range creators {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range each {
				m, err := st.Create(NewConversation{Title: fmt.Sprintf("creator %d", w)})
				if err != nil {
					t.Errorf("Create: %v", err)
					continue
				}
				if _, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "first"}); err != nil {
					t.Errorf("Append to the conversation created beside it: %v", err)
				}
				mu.Lock()
				if ids[m.ID] {
					t.Errorf("two conversations took the id %s", m.ID)
				}
				ids[m.ID] = true
				mu.Unlock()
			}
		}()
	}

	// Appends to a conversation that already exists, and reads of it, while the
	// creates are in flight: they all reach for the same map.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := range creators * each {
			if _, err := st.Append(early.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: fmt.Sprint(i)}); err != nil {
				t.Errorf("Append to the existing conversation: %v", err)
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range creators * each {
			if _, err := st.Read(early.ID); err != nil {
				t.Errorf("Read: %v", err)
			}
			if _, err := st.GetMeta(early.ID); err != nil {
				t.Errorf("GetMeta: %v", err)
			}
			if _, err := st.List(); err != nil {
				t.Errorf("List: %v", err)
			}
		}
	}()

	close(start)
	wg.Wait()

	if len(ids) != creators*each {
		t.Fatalf("%d distinct conversations created, want %d", len(ids), creators*each)
	}
	if got := len(readAll(t, st, early.ID)); got != creators*each {
		t.Errorf("the existing conversation holds %d entries, want %d", got, creators*each)
	}

	// Every conversation Create returned is complete and listed, and nothing else is.
	got, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Damaged) != 0 {
		t.Errorf("List reports damage after a clean run: %+v", got.Damaged)
	}
	if len(got.Metas) != len(ids)+1 {
		t.Errorf("List returned %d metas, want %d", len(got.Metas), len(ids)+1)
	}
	for _, m := range got.Metas {
		if m.ID != early.ID && !ids[m.ID] {
			t.Errorf("List returned the conversation %s, which nothing created", m.ID)
		}
	}
}

// TestFailedCreateTakesBackEverythingItDid exercises Create's give-up path directly:
// a conversation that failed to be created leaves neither a temp directory nor a lock
// map entry, and giving up on it must not untie the lock somebody else registered.
func TestFailedCreateTakesBackEverythingItDid(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf

	const id = "aaaa1aaaaa"
	if err := os.MkdirAll(st.root, 0o700); err != nil {
		t.Fatal(err)
	}

	st.mu.Lock()
	abandoned := st.registerLocked(id)
	st.mu.Unlock()

	tmp := filepath.Join(st.root, createTempPrefix+id)
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}

	// A touch of the same id registered a different lock in the meantime: discarding
	// the abandoned conversation must leave that one in place.
	replacement := &conv{danglingWarned: -1}
	st.mu.Lock()
	st.convs[id] = replacement
	st.mu.Unlock()

	st.discardCreate(id, abandoned, tmp)

	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temp directory of a failed create survived: %v", err)
	}
	st.mu.Lock()
	kept := st.convs[id]
	st.mu.Unlock()
	if kept != replacement {
		t.Errorf("discarding a stale lock untied the live one: got %p, want %p", kept, replacement)
	}

	// Giving up on the live lock does remove it.
	st.discardCreate(id, replacement, tmp)
	st.mu.Lock()
	_, stillThere := st.convs[id]
	st.mu.Unlock()
	if stillThere {
		t.Errorf("%s is still in the lock map after its conversation was discarded", id)
	}
}

// TestAppendOfPastDatedEntryDoesNotStaleTheConversation: an entry may carry a ts from
// the past — an import, a source's own clock — but meta.updated is storage's clock.
// Copying the entry's ts into it would drop a live conversation to the bottom of List.
func TestAppendOfPastDatedEntryDoesNotStaleTheConversation(t *testing.T) {
	st, root := newStore(t)
	quiet := mustCreate(t, st, "not appended to")
	imported := mustCreate(t, st, "backfilled")

	same := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	setUpdated(t, st, root, quiet, same)
	setUpdated(t, st, root, imported, same)

	past := time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC)
	e := mustAppend(t, st, imported.ID, Entry{
		Role: RoleUser, Author: TokenAuthorPrefix + "orc.ai", Content: "an old event", TS: past,
	})

	if !e.TS.Equal(past) {
		t.Errorf("the entry's ts became %v, want the caller's %v", e.TS, past)
	}
	got := mustMeta(t, st, imported.ID)
	if got.Updated.Before(mustMeta(t, st, quiet.ID).Updated) {
		t.Errorf("updated = %v after appending a %v entry: the entry's clock must not drive List order",
			got.Updated.UTC(), past)
	}
	if want := []string{imported.ID, quiet.ID}; !slices.Equal(listOrder(t, st), want) {
		t.Errorf("List came back %v, want the conversation that was just appended to first (%v)",
			listOrder(t, st), want)
	}

	// The entry keeps its own clock where it belongs: on the entry.
	if entries := readAll(t, st, imported.ID); !entries[0].TS.Equal(past) {
		t.Errorf("the entry read back with ts %v, want %v", entries[0].TS, past)
	}
}

// TestCrashTailArrivingAfterFirstTouchIsCutOffNotWeldedOn: the guard against welding a
// new line onto a half-written one has to hold for a crash that lands after this Store
// last touched the log, not only for one it recovers at startup. A second process, or
// a second Store over the same root, produces exactly that — and getting it wrong
// wedges the conversation permanently, because the weld is a mid-log corrupt line that
// neither Read nor Append can get past again.
func TestCrashTailArrivingAfterFirstTouchIsCutOffNotWeldedOn(t *testing.T) {
	root := newRoot(t)
	w := &warnings{}
	st := New(root)
	st.Warn = w.logf
	m := mustCreate(t, st, "crash after the first touch")

	first := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "kept"})

	// The log's shape is cached as ending cleanly. Now a write dies halfway through,
	// the way a killed process leaves it.
	appendRaw(t, logPath(root, m.ID),
		`{"v":1,"seq":1,"ts":"2024-01-01T00:00:00Z","id":"half","role":"user","author":"app","content":"cut off`)

	next := mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "after the crash"})

	raw := string(fileBytes(t, logPath(root, m.ID)))
	if got := strings.Count(raw, "\n"); got != 2 {
		t.Errorf("the log holds %d lines, want 2:\n%s", got, raw)
	}
	if strings.Contains(raw, "cut off") {
		t.Errorf("the crash bytes were welded into the log:\n%s", raw)
	}
	for _, line := range strings.Split(strings.TrimRight(raw, "\n"), "\n") {
		var probe Entry
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Errorf("a line of the log does not decode: %v\n%s", err, line)
		}
	}

	if next.Seq != 2 {
		t.Errorf("seq = %d, want 2: the dropped line's seq was reused", next.Seq)
	}
	if got := mustMeta(t, st, m.ID).NextSeq; got != 3 {
		t.Errorf("next_seq = %d, want 3", got)
	}

	// The conversation still reads, here and in a fresh Store: a wedged log fails both
	// with a corrupt-line error.
	entries := readAll(t, st, m.ID)
	if len(entries) != 2 || entries[0].Seq != first.Seq || entries[0].Content != "kept" ||
		entries[1].Seq != 2 || entries[1].Content != "after the crash" {
		t.Fatalf("Read gave %s, want the kept entry then the one after the crash", seqList(entries))
	}
	restarted := New(root)
	restarted.Warn = w.logf
	if again := readAll(t, restarted, m.ID); len(again) != 2 {
		t.Errorf("after a restart Read gave %s, want the same 2 entries", seqList(again))
	}
	if msgs := w.all(); len(msgs) != 1 {
		t.Errorf("the dropped tail warned %d times, want 1: %q", len(msgs), msgs)
	}
}

// TestAnswerWrittenByAnotherWriterIsNotAnsweredTwice: the same first touch that caches
// the tail caches which offers are answered. An answer that arrived from another writer
// must be seen before a second one is accepted, the way the seq counter is re-read: the
// root is handed to a second Store as well, that Store answers the offer, and the first
// one has to notice before answering it too.
//
// It is deliberately sequential — the other writer finishes before this one appends.
// What is guaranteed is that a write that landed before me is seen, not that two
// writers racing are serialised: those share no lock, and Append's size check is a stat
// taken before its own write. See Store for where that line sits.
func TestAnswerWrittenByAnotherWriterIsNotAnsweredTwice(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	other := New(root)
	other.Warn = (&warnings{}).logf

	m := mustCreate(t, st, "two writers")
	mustAppend(t, st, m.ID, Entry{
		Role: RoleChoice, Author: TokenAuthorPrefix + "orc.ai", OfferID: "offerA",
		Prompt: "go?", Reply: true, Options: []Option{{ID: "o1", Name: "yes"}, {ID: "o2", Name: "no"}},
	})

	mustAppend(t, other, m.ID, Entry{
		Role: RoleUser, Author: AuthorApp, Content: "yes", AnswerTo: "offerA", OptionID: "o1",
	})

	_, err := st.Append(m.ID, Entry{
		Role: RoleUser, Author: AuthorApp, Content: "no", AnswerTo: "offerA", OptionID: "o2",
	})
	if !errors.Is(err, ErrAlreadyAnswered) {
		t.Errorf("a second answer to an offer answered beside this Store = %v, want ErrAlreadyAnswered", err)
	}

	entries := readAll(t, st, m.ID)
	if len(entries) != 2 {
		t.Errorf("the log holds %s, want the offer and one answer", seqList(entries))
	}
}

// TestRepeatedReadsOfOneDroppedTailWarnOnce: the criterion says one warning. The drop
// stays on disk until an Append cuts it away, so a process that only reads would
// otherwise repeat the same line on every read of the history.
func TestRepeatedReadsOfOneDroppedTailWarnOnce(t *testing.T) {
	root := newRoot(t)
	w := &warnings{}
	st := New(root)
	st.Warn = w.logf
	m := mustCreate(t, st, "a read-heavy process")

	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "kept"})
	appendRaw(t, logPath(root, m.ID),
		`{"v":1,"seq":1,"ts":"2024-01-01T00:00:00Z","id":"half","role":"user","content":"cut`)

	for range 5 {
		if got := readAll(t, st, m.ID); len(got) != 1 {
			t.Fatalf("Read gave %s, want the one whole line", seqList(got))
		}
	}
	if msgs := w.all(); len(msgs) != 1 {
		t.Fatalf("five reads of one dropped tail warned %d times, want 1: %q", len(msgs), msgs)
	}

	// An append makes the drop durable, and a log that ends cleanly has nothing left to
	// say about it.
	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "after"})
	readAll(t, st, m.ID)
	if msgs := w.all(); len(msgs) != 1 {
		t.Errorf("reading after the tail was cut away warned again: %q", msgs)
	}

	// A second crash drops a second line, at a different offset, and earns its own
	// warning.
	appendRaw(t, logPath(root, m.ID),
		`{"v":1,"seq":3,"ts":"2024-01-01T00:00:00Z","id":"half2","role":"user","content":"cut again`)
	readAll(t, st, m.ID)
	msgs := w.all()
	if len(msgs) != 2 {
		t.Fatalf("a second dropped tail warned %d times in total, want 2: %q", len(msgs), msgs)
	}
	if msgs[1] == msgs[0] {
		t.Errorf("the second drop repeated the first warning verbatim: %q", msgs[1])
	}
}

// TestWarningsReachTheLogWhenNobodyWiresThem: Warn defaults to log.Printf, so a server
// that never sets it still says so about a dropped line instead of losing one quietly.
// Every other test wires Warn up to collect the messages, which is exactly how this
// default could go unnoticed.
//
// It repoints the process-global log, which is safe only while nothing in this package calls
// t.Parallel(): t.Cleanup restores log.Default when the test ends, but a test running in
// parallel across that window would find its own output landing in this capture. If these
// tests are ever parallelised, this one has to stop touching log.Default.
func TestWarningsReachTheLogWhenNobodyWiresThem(t *testing.T) {
	root := newRoot(t)
	capture := &logCapture{}
	prev := log.Writer()
	log.SetOutput(capture)
	t.Cleanup(func() { log.SetOutput(prev) })

	st := New(root) // Warn deliberately left nil
	m := mustCreate(t, st, "nobody wired the logger")
	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "kept"})

	tail := `{"v":1,"seq":1,"ts":"2024-01-01T00:00:00Z","id":"half","role":"user","content":"cut`
	appendRaw(t, logPath(root, m.ID), tail)
	if got := readAll(t, st, m.ID); len(got) != 1 {
		t.Fatalf("Read gave %s, want the one whole line", seqList(got))
	}

	msgs := capture.all()
	if len(msgs) != 1 {
		t.Fatalf("the default Warn wrote %d lines, want exactly 1: %q", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0], m.ID) {
		t.Errorf("the warning %q does not name the conversation", msgs[0])
	}
	offset := int64(len(fileBytes(t, logPath(root, m.ID))) - len(tail))
	if !strings.Contains(msgs[0], fmt.Sprintf("offset %d", offset)) {
		t.Errorf("the warning %q does not name byte offset %d", msgs[0], offset)
	}
}

// logCapture collects what the standard log writes, for the one test that leaves
// Store.Warn nil and checks the fallback. log is process-global state, so it is
// restored with t.Cleanup and the writes are guarded: a warning could land from any
// goroutine.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func (c *logCapture) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.lines)
}

// TestListReportsUnusableMetaAsDamaged: a meta.json that decodes but names no
// conversation is damage, not a meta to work from. Filling the id in from the directory
// name would hide it, and a bare null decodes cleanly into a meta with nothing in it.
func TestListReportsUnusableMetaAsDamaged(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	good := mustCreate(t, st, "readable")

	putRawMeta(t, root, "noidaaa1", `{"owner":"app","title":"who am i","next_seq":0}`)
	putRawMeta(t, root, "nulllmet", "null\n")

	got, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Metas) != 1 || got.Metas[0].ID != good.ID {
		t.Errorf("List metas = %+v, want only %s", got.Metas, good.ID)
	}
	reasons := map[string]string{}
	for _, d := range got.Damaged {
		reasons[d.ID] = d.Reason
	}
	for _, id := range []string{"noidaaa1", "nulllmet"} {
		reason, ok := reasons[id]
		if !ok {
			t.Errorf("%s is missing from the damaged list: %+v", id, got.Damaged)
			continue
		}
		if !strings.Contains(reason, metaFileName) {
			t.Errorf("damage reason for %s is %q, want it to name %s", id, reason, metaFileName)
		}
	}

	// Refusing to adopt it is not a List-only rule: there is no counter to append from
	// and no owner to update.
	if _, err := st.GetMeta("noidaaa1"); err == nil {
		t.Error("GetMeta adopted a meta that names no id")
	}
	if err := st.UpdateMeta("noidaaa1", func(*Meta) error { return nil }); err == nil {
		t.Error("UpdateMeta adopted a meta that names no id")
	}
	if _, err := st.Append("noidaaa1", Entry{Role: RoleUser, Author: AuthorApp}); err == nil {
		t.Error("Append took a seq from a meta that names no id")
	}
	// Read holds no counter, so the entries themselves still come back.
	if entries, err := st.Read("noidaaa1"); err != nil || len(entries) != 0 {
		t.Errorf("Read = %s, %v; want no entries and no error", seqList(entries), err)
	}
}

// TestConcurrentCreateAndListReportNoDamage: a conversation becomes visible with its
// meta already inside it, so a List running while a Create is in flight never sees a
// directory with no meta and reports the birth of a conversation as damage.
func TestConcurrentCreateAndListReportNoDamage(t *testing.T) {
	st, _ := newStore(t)
	mustCreate(t, st, "first")

	const creates = 60
	done := make(chan struct{})
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		seeing []Damaged
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			got, err := st.List()
			if err != nil {
				t.Errorf("List: %v", err)
				return
			}
			if len(got.Damaged) > 0 {
				mu.Lock()
				seeing = append(seeing, got.Damaged...)
				mu.Unlock()
			}
		}
	}()

	for i := range creates {
		if _, err := st.Create(NewConversation{Title: fmt.Sprintf("c%d", i)}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}
	close(done)
	wg.Wait()

	if len(seeing) != 0 {
		// One create in flight can be seen many times, so the list is long: name the
		// ids and the reason, which is what identifies the phantom.
		first := seeing[0]
		t.Errorf("List saw %d damaged conversations while creating, want none; first is %s: %s",
			len(seeing), first.ID, first.Reason)
	}
	if got := listOrder(t, st); len(got) != creates+1 {
		t.Errorf("List returns %d conversations, want %d", len(got), creates+1)
	}
}

// TestStaleTempFilesAreSwept: the temp files a crash left behind are garbage that
// nothing reads and nothing else removes. They are collected once a conversation is
// touched — and one from a write that is merely slow, or from a second writer, is left
// alone.
func TestStaleTempFilesAreSwept(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "leftovers")

	staleMeta := filepath.Join(convPath(root, m.ID), metaFileName+".tmp-stale")
	liveMeta := filepath.Join(convPath(root, m.ID), metaFileName+".tmp-live")
	for _, path := range []string{staleMeta, liveMeta} {
		if err := os.WriteFile(path, []byte("half a meta"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	backdate(t, staleMeta, staleTempAfter+time.Hour)

	if _, err := st.Read(m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleMeta); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stale %s temp file survived a read of its conversation: %v", metaFileName, err)
	}
	if _, err := os.Stat(liveMeta); err != nil {
		t.Errorf("the temp file of a write still in flight was removed: %v", err)
	}
	if err := os.Remove(liveMeta); err != nil {
		t.Fatal(err)
	}

	// A directory left by a crash inside Create goes the same way, and is not reported
	// as damage while it sits there.
	halfStale := filepath.Join(root, "conversations", createTempPrefix+"staleeee")
	halfLive := filepath.Join(root, "conversations", createTempPrefix+"liveeeee")
	for _, path := range []string{halfStale, halfLive} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	backdate(t, halfStale, staleTempAfter+time.Hour)

	if _, err := st.Create(NewConversation{Title: "after the sweep"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(halfStale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stale half-created conversation survived: %v", err)
	}
	if _, err := os.Stat(halfLive); err != nil {
		t.Errorf("a create in flight had its directory removed: %v", err)
	}

	if got := listOrder(t, st); len(got) != 2 {
		t.Errorf("List returned %v, want the two real conversations and no damage", got)
	}
}

// TestMetaIsNeverSeenHalfWritten reads meta.json while another goroutine replaces it
// over and over. Every read is a whole meta, and never bytes of the old one and the
// new one: the change lands as the rename of a finished temp file.
func TestMetaIsNeverSeenHalfWritten(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf
	// The title doubles as the writer's counter, so a reader can tell a whole meta from
	// a mix of two: the conversation starts one pass before the first write.
	m := mustCreate(t, st, "pass -1")

	const passes = 200
	done := make(chan struct{})
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seen = -1
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			b, err := os.ReadFile(metaPath(root, m.ID))
			if err != nil {
				t.Errorf("meta.json could not be read while it was being replaced: %v", err)
				return
			}
			var got Meta
			if err := json.Unmarshal(b, &got); err != nil {
				t.Errorf("meta.json was caught half written: %v\n%s", err, b)
				return
			}
			if got.ID != m.ID {
				t.Errorf("meta.json names %q, want %q:\n%s", got.ID, m.ID, b)
				return
			}
			pass := -1
			if _, err := fmt.Sscanf(got.Title, "pass %d", &pass); err != nil {
				t.Errorf("meta.json holds a title no writer wrote: %q\n%s", got.Title, b)
				return
			}
			mu.Lock()
			if pass < seen {
				mu.Unlock()
				t.Errorf("meta.json went backwards from pass %d to pass %d", seen, pass)
				return
			}
			seen = pass
			mu.Unlock()
		}
	}()

	for i := range passes {
		if err := st.UpdateMeta(m.ID, func(mm *Meta) error {
			mm.Title = fmt.Sprintf("pass %d", i)
			return nil
		}); err != nil {
			t.Fatalf("UpdateMeta pass %d: %v", i, err)
		}
	}
	close(done)
	wg.Wait()

	if got := mustMeta(t, st, m.ID); got.Title != fmt.Sprintf("pass %d", passes-1) {
		t.Errorf("title = %q, want %q", got.Title, fmt.Sprintf("pass %d", passes-1))
	}
}

func mustMeta(t *testing.T, st *Store, id string) *Meta {
	t.Helper()
	m, err := st.GetMeta(id)
	if err != nil {
		t.Fatalf("GetMeta(%s): %v", id, err)
	}
	return m
}

// setUpdated rewrites a meta with the given Updated, so a List test does not depend
// on how fast the machine creates conversations.
func setUpdated(t *testing.T, st *Store, root string, m *Meta, updated time.Time) {
	t.Helper()
	got := mustMeta(t, st, m.ID)
	got.Updated = updated
	putMeta(t, root, got)
}

// putRawMeta writes meta.json bytes into a named conversation directory, so a test
// can set up damage the store would not write itself.
func putRawMeta(t *testing.T, root, id, body string) {
	t.Helper()
	if err := os.MkdirAll(convPath(root, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath(root, id), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// putMeta writes meta.json straight into the layout, bypassing the store, so a
// test can set up timestamps and damage the store cannot produce itself.
func putMeta(t *testing.T, root string, m *Meta) {
	t.Helper()
	if err := os.MkdirAll(convPath(root, m.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath(root, m.ID), append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// wholeLogLine renders one complete log line, so a test can hand storage a log that
// ends cleanly without spelling out JSON by hand.
func wholeLogLine(t *testing.T, seq int64, content string) string {
	t.Helper()
	b, err := json.Marshal(Entry{
		V: SchemaVersion, Seq: seq, TS: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		ID: NewID(), Role: RoleUser, Author: AuthorApp, Content: content,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// appendRaw writes to the log the way a crashing process would: no lock, no
// newline unless the test brings one.
func appendRaw(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func seqList(entries []Entry) string {
	parts := make([]string, len(entries))
	for i, e := range entries {
		parts[i] = fmt.Sprintf("%d:%s", e.Seq, e.Role)
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func truncate(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

func slicesEqualEntry(a, b Entry) bool {
	return a.V == b.V && a.Seq == b.Seq && a.TS.Equal(b.TS) && a.ID == b.ID &&
		a.Role == b.Role && a.Author == b.Author && a.Content == b.Content &&
		a.Incomplete == b.Incomplete && a.AnswerTo == b.AnswerTo && a.OptionID == b.OptionID &&
		a.OfferID == b.OfferID && a.Prompt == b.Prompt && a.Reply == b.Reply &&
		a.DeliverTo == b.DeliverTo && slices.Equal(a.Options, b.Options)
}
