// Package store keeps conversations: one append-only JSONL log plus meta.json per
// conversation, behind Create, Append, Read and List — and removes one, for good,
// behind Delete.
//
// Layout is <root>/conversations/<id>/{log.jsonl,meta.json}, with root handed to
// New. The package reads no config, opens no socket and knows nothing about HTTP:
// everything it needs is a path and the values it is given.
//
// Storage never reshapes what it holds. Read returns the entries in the order they
// sit in the log file, exactly as stored, including roles it does not know; the
// projection into model messages is a separate package. For anything Append wrote,
// file order is seq order, because Append writes one line under the conversation's
// lock. Storage does not sort: a log written by hand comes back unsorted, because
// reordering what it holds is not storage's job.
//
// The only things Append does to an entry are stamp the envelope it owns (v, seq,
// ts, id) and refuse a second answer to the same offer.
//
// An error out of any method may name a path under the store's root, because it wraps
// the os error behind it. Such a message is for a log; see the note above ErrNotFound.
package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// conversationsDir is the directory under the store's root holding one
	// subdirectory per conversation.
	conversationsDir = "conversations"
	// logFileName is the append-only JSONL log inside a conversation directory.
	logFileName = "log.jsonl"
	// metaFileName is the conversation's meta, replaced atomically.
	metaFileName = "meta.json"
	// metaTempPattern names the temp file a meta rewrite goes through, in the
	// conversation's own directory so the rename cannot cross a filesystem.
	metaTempPattern = metaFileName + ".tmp-*"
	// createTempPrefix names a conversation directory that is still being created.
	// Create builds it under this name and renames it into place only once its
	// meta.json is written, so List never sees a conversation with no meta and
	// reports the birth of a conversation as damage. List skips the prefix; a
	// crash inside Create leaves one behind until sweepTemp removes it.
	createTempPrefix = ".tmp-"
)

// staleTempAfter is how old an unfinished write's temp file has to be before storage
// removes it as a crash leftover. The age gate keeps a write that is merely slow —
// including one from a second process over the same root — from being pulled out
// from under its writer.
const staleTempAfter = 10 * time.Minute

// createTries is how many ids Create will ask for before giving up. Two generated ids
// colliding is a one-in-2^50 event, so eight collisions in a row means the entropy
// source is broken rather than unlucky, and no amount of trying fixes that.
const createTries = 8

// The errors below are what a caller branches on. Every error this package returns —
// one of these wrapped, a *CorruptError, or a plain failure to read or write — may
// quote an absolute path under the store's root, because it wraps the os error that
// actually failed. A message of storage's own adds no path of its own, so a path
// appears once, in the os error it wraps, and never twice over, and it names the
// conversation by id wherever there is one to name: the failures of Create that happen
// before an id has been generated name none, and say nothing instead of inventing one.
// This is the same contract as Damaged.Reason: these strings are for a log. What a
// person is shown is the caller's own wording plus the conversation id.
var (
	// ErrNotFound is returned for a conversation id this store has never created.
	ErrNotFound = errors.New("conversation not found")
	// ErrAlreadyAnswered is returned by Append when the conversation already holds
	// an answer to the offer the entry answers. The first answer wins.
	ErrAlreadyAnswered = errors.New("offer already answered")
	// ErrInvalidEntry is returned for a value storage cannot hold: an entry Append
	// refused, or a meta Create or UpdateMeta refused. Today that means a missing
	// role, or text that is not valid UTF-8 and so cannot survive JSON.
	ErrInvalidEntry = errors.New("invalid entry")
	// ErrInvalidID is returned for a conversation id that is not a single, plain
	// path element. Ids come from URLs, so they are checked before use.
	ErrInvalidID = errors.New("invalid conversation id")
)

// idPattern is the shape of a conversation id: generated ids are 10 base32
// characters (see NewID); the class is wider so a hand-picked id still works.
var idPattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

// seqField recovers a line's seq when the line is too broken to decode, so a
// corrupt log can name the seq it lost.
var seqField = regexp.MustCompile(`"seq"\s*:\s*(-?[0-9]+)`)

// Store reads and writes a conversation store rooted at a directory.
//
// The zero value is not usable; call New. A Store is safe for concurrent use: one
// mutex per conversation is held across the log write and the meta rewrite, so two
// appends to the same conversation cannot interleave or share a seq, and an answer
// cannot slip in beside another answer to the same offer.
//
// One Store per root per process. The locks live in the Store, so two Stores over one
// directory share no lock, and what storage guarantees about a writer it does not
// share a lock with is about a writer that has already finished: an Append re-reads a
// log whose size moved, so it neither welds onto a line a crash left unterminated nor
// hands out a seq or an answer that log already holds. A new Store over an existing
// root is how a restart is modelled, and that is the case this covers.
//
// A writer running beside this one is not covered. The size check is a stat, not a
// lock, so a second process can land a line between this Append's stat and its own
// write, and the two can end up sharing a seq or answering one offer twice.
// Serialising across processes would take a file lock, which this package does not
// take: one process owns a store directory.
//
// A Store keeps working state for every conversation it touches, for as long as the
// Store lives: the lock, the seq counter, the log tail, and one mark per offer that
// conversation ever answered. Nothing is evicted. That is small — a conversation is a
// directory and a few strings — but a long-lived server touches every conversation on
// every page load, so whoever wires this up should budget for it, or add eviction where
// the state can be re-derived from disk the way logStateFor re-derives the tail.
//
// Delete removes a conversation and this Store's working state for it together: the
// directory, the lock, the seq counter and the answered marks all go, so a conversation
// this Store deleted leaves nothing behind in either place.
//
// A conversation removed from disk some other way — by hand, while this Store lives —
// keeps that state to the end of this value's life. What changes is what the methods
// say about it: Read, Append, GetMeta and UpdateMeta answer ErrNotFound, as they do for
// an id never created, and List stops seeing it. The lock and the counter sit unused;
// no later conversation is handed the deleted one's id, since ids come from NewID.
type Store struct {
	// Warn receives one line per problem that storage works around: the
	// unterminated final line of a log, and a temp file a crashed write left
	// behind. Defaults to log.Printf; set it (tests, or a caller with its own
	// logger) after New and before use.
	//
	// It is usually called while the conversation's lock is held — the log scan and
	// the tail drop run under it — so a Warn that calls back into the same Store can
	// deadlock. (The exception is Create's sweep of a half-created conversation, which
	// runs before it takes any lock at all: safe, because that sweep touches no state
	// the Store shares, and two racing sweeps only remove the same stale path twice.)
	// Keep it to logging.
	Warn func(format string, v ...any)

	root string // <data_dir>/conversations

	mu    sync.Mutex
	convs map[string]*conv
}

// conv is the per-conversation lock plus what storage remembers about one log. Every
// field but mu is read and written under mu.
type conv struct {
	mu sync.Mutex
	// state is the log state recovered from disk: the next seq, the offers already
	// answered, the tail, and the log size it was derived from. logStateFor
	// re-derives it whenever the log's size has moved, so a half-written line or an
	// answer that landed here from outside this Store is seen before the next append
	// rather than trusted past.
	state logState
	// danglingWarned is the byte offset of the unterminated tail already warned
	// about, or -1 for none. It is what makes "one warning" true per dropped line
	// rather than per read of it.
	danglingWarned int64
	// swept marks that this conversation's directory has been cleared of the temp
	// files a crashed meta rewrite left behind.
	swept bool
}

type logState struct {
	loaded   bool
	nextSeq  int64
	answered map[string]bool
	// dangling is the byte offset of an unterminated tail line, or -1. Append
	// truncates it away before writing, so a half-written entry cannot weld itself
	// onto the next one. It stays out of the history either way.
	dangling int64
	// size is the log's byte length as scanned, so Append can tell whether the log
	// moved underneath it and needs re-reading before anything is appended.
	size int64
}

// New returns a store rooted at root, which it creates on demand. Conversation
// directories live under root/conversations.
//
// Root is used exactly as given: New neither expands it nor requires it to be absolute,
// so an empty root means ./conversations relative to whatever the process's working
// directory turns out to be when a write happens. That is a real path, not a mistake,
// but it is not the one an unset data_dir means, so whoever wires a configured value
// has to reject an empty one: storage cannot tell "no setting" from a deliberate
// relative path, and refusing here would make New return an error it could not use.
func New(root string) *Store {
	return &Store{
		root:  filepath.Join(root, conversationsDir),
		convs: make(map[string]*conv),
	}
}

func (s *Store) warnf(format string, v ...any) {
	if s.Warn != nil {
		s.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// lockFor returns the per-conversation lock, or ErrNotFound when there is no such
// conversation. A map entry is created only for an id whose directory exists, so the
// ids a client types into a URL cannot grow this map.
func (s *Store) lockFor(id string) (*conv, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if c, ok := s.convs[id]; ok {
		return c, nil
	}
	fi, err := os.Stat(s.dir(id))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !fi.IsDir()) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("stat conversation %s: %w", id, err)
	}
	return s.registerLocked(id), nil
}

// registerLocked returns the per-conversation lock, creating the map entry for an id
// without checking the disk. The caller holds s.mu: the map is shared by every method
// of a Store, so an unsynchronised write here would be a data race and, worse, could
// give one conversation two different locks.
func (s *Store) registerLocked(id string) *conv {
	c, ok := s.convs[id]
	if !ok {
		// -1, not 0: offset 0 is a real offset, and a log whose only content is a
		// half-written line has to warn about it.
		c = &conv{danglingWarned: -1}
		s.convs[id] = c
	}
	return c
}

// forget drops a conversation's lock from the map, but only if it is still the one
// registered there, so untying a conversation that failed to be created cannot untie
// one a concurrent touch just registered. Callers hold the conversation's own lock and
// take s.mu inside it; nothing in this package takes s.mu and then a conversation
// lock, so that order cannot deadlock.
func (s *Store) forget(id string, c *conv) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if got, ok := s.convs[id]; ok && got == c {
		delete(s.convs, id)
	}
}

func (s *Store) dir(id string) string      { return filepath.Join(s.root, id) }
func (s *Store) logPath(id string) string  { return filepath.Join(s.dir(id), logFileName) }
func (s *Store) metaPath(id string) string { return filepath.Join(s.dir(id), metaFileName) }

func checkID(id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}

// NewConversation describes a conversation at Create. Only Owner is meaningful
// beyond the title; an empty Owner is the person's own conversation.
type NewConversation struct {
	Title         string
	Owner         string
	SourceSession string
	Model         string

	// Continues is the id of the conversation this one is compacted from, recorded on
	// the meta as it is written for the first time. It is here rather than set
	// afterwards because the conversation a cut-over creates must never be seen — by a
	// reader, or by the next cut-over — without its lineage: a child that exists and
	// does not say where it came from is a conversation somebody has to guess about.
	//
	// Storage does not check that the id names anything. It is the cut-over that knows
	// the conversation it read, and storage's rule about ids a caller supplies in a
	// value it also writes (SourceSession, LiveOffer) is to keep the value, not to
	// adjudicate it.
	Continues string

	// Compaction is what the cut-over that creates this conversation recorded about
	// itself: the method that wrote the handoff, what the conversation it continues
	// measured, and what the handoff measured. It lands in the first meta.json for the
	// same reason Continues does — a conversation of this kind that exists without its
	// numbers is one somebody has to reconstruct. An ordinary conversation leaves it
	// nil, and nil means it was never compacted from anything.
	Compaction *Compaction
}

// Create starts a conversation, writes its meta.json and returns it. The id is
// generated; callers get it back here and never construct it. As in Append, a text
// field that is not valid UTF-8 is refused rather than stored as something else. An
// error may name a path inside the store (see the note above ErrNotFound), so a caller
// logs it and answers with its own words.
func (s *Store) Create(nc NewConversation) (*Meta, error) {
	owner := nc.Owner
	if owner == "" {
		owner = AuthorApp
	}

	// Refused before the root is created: a conversation nobody asked for, because its
	// title could not be stored, is worse than a failed Create.
	now := time.Now().UTC()
	m := &Meta{
		Title:         nc.Title,
		Owner:         owner,
		SourceSession: nc.SourceSession,
		Model:         nc.Model,
		Continues:     nc.Continues,
		Compaction:    nc.Compaction,
		Created:       now,
		Updated:       now,
	}
	if nc.Compaction != nil {
		// Copied, so a caller that keeps its record and changes it cannot change what
		// this conversation says about itself.
		rec := *nc.Compaction
		m.Compaction = &rec
	}
	if bad := metaTextProblem(m); bad != "" {
		// No conversation id yet: this is a Create that never started one.
		return nil, badTextError("", bad)
	}

	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, fmt.Errorf("create conversations dir: %w", err)
	}

	// A crash between the mkdir and the rename leaves a directory under the temp
	// name, and nothing else in the package ever sees it: collect those here.
	s.sweepTemp(s.root, createTempPrefix+"*", "half-created conversation")

	// Mkdir is the collision check: it fails on an existing name, so two creators
	// cannot take the same id. The directory is built under the temp name and
	// renamed into place with its meta already inside, so no reader ever sees a
	// conversation that exists but has no meta to list.
	var id, tmpDir string
	for range createTries {
		candidate := NewID()
		target := filepath.Join(s.root, createTempPrefix+candidate)
		err := os.Mkdir(target, 0o700)
		if err == nil {
			id, tmpDir = candidate, target
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("create conversation dir: %w", err)
		}
	}
	if id == "" {
		// No os error sits behind this one, so it deliberately says no path either:
		// the caller knows the root it built this Store from.
		return nil, fmt.Errorf("store: no free conversation id in %d tries", createTries)
	}

	s.mu.Lock()
	c := s.registerLocked(id)
	s.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()

	m.ID = id
	// Nothing but the temp directory was written, so take it back rather than leave a
	// conversation with no meta for List to report as damaged — and take back the lock
	// map entry too, or an id that was never created occupies the map for good.
	if err := s.writeMeta(tmpDir, id, m); err != nil {
		s.discardCreate(id, c, tmpDir)
		return nil, err
	}
	if err := os.Rename(tmpDir, s.dir(id)); err != nil {
		s.discardCreate(id, c, tmpDir)
		return nil, fmt.Errorf("rename conversation dir %s: %w", id, err)
	}
	syncDir(s.root)
	return m, nil
}

// discardCreate undoes a Create that did not get as far as renaming its conversation
// into place: the directory it made under the temp name, and the lock map entry it
// registered. The conversation's own lock is held; it is released by the Create that
// is giving up on it.
func (s *Store) discardCreate(id string, c *conv, tmpDir string) {
	os.RemoveAll(tmpDir)
	s.forget(id, c)
}

// Delete removes a conversation for good: its directory, with its log and its meta
// inside it. There is no trash copy, no tombstone and no undo — the answer to "is it
// still there" after Delete is the answer for an id that was never created.
//
// The whole directory goes in one RemoveAll, taken under the conversation's own lock,
// so a writer holding that lock finishes before the deletion runs and no writer ever
// meets a directory that vanishes mid-entry: from the RemoveAll on, Read, Append,
// GetMeta and UpdateMeta answer ErrNotFound for this id — through this Store, which
// forgets the conversation with the directory, and through any Store over the root,
// because there is nothing left to find. Nothing is half-removed by design: one call
// takes the log and the meta together, so no reader can see a meta without its log or
// the other way round. An error partway is not the same as nothing having happened —
// as everywhere here, RemoveAll removes what it reached before it failed — but the
// conversation is unreadable either way and a repeat Delete finishes the job.
//
// checkID runs before anything touches the filesystem: an id that is not a single,
// plain path element comes back ErrInvalidID, and no id can aim this removal outside
// the store root. A conversation whose meta is damaged is still deletable — removing
// damage does not first require reading it — and an id with no directory at all,
// including one already deleted, is ErrNotFound.
//
// As with every error here other than ErrNotFound and ErrInvalidID, one may quote a
// path inside the store: log it, show the person your own message.
func (s *Store) Delete(id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	c, err := s.lockFor(id)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := os.RemoveAll(s.dir(id)); err != nil {
		return fmt.Errorf("remove conversation %s: %w", id, err)
	}
	// The lock map goes with the directory, from inside the conversation's own lock —
	// the order forget documents. A writer that had already taken this lock waits on
	// it, finds the files gone when it looks, and answers ErrNotFound itself.
	s.forget(id, c)
	return nil
}

// GetMeta returns a conversation's meta. It returns ErrNotFound for an unknown id. As
// with every error here, one may quote a path inside the store: log it, show the
// person your own message.
func (s *Store) GetMeta(id string) (*Meta, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	c, err := s.lockFor(id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return s.readMeta(id)
}

// UpdateMeta rewrites a conversation's meta under its lock: it loads the meta,
// applies fn, and writes the result atomically, bumping Updated. If fn returns an
// error nothing is written, so a handler can validate against the current meta
// without racing another writer. Text that fn turns into something JSON cannot hold —
// bytes that are not valid UTF-8 — is refused the same way, with ErrInvalidEntry and
// the meta left exactly as it was. An error out of UpdateMeta — storage's, or the
// one fn returns — may name a path inside the store, like any error here.
func (s *Store) UpdateMeta(id string, fn func(*Meta) error) error {
	if err := checkID(id); err != nil {
		return err
	}
	if fn == nil {
		return fmt.Errorf("store: UpdateMeta on conversation %s with a nil function", id)
	}
	c, err := s.lockFor(id)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	m, err := s.readMeta(id)
	if err != nil {
		return err
	}
	if err := fn(m); err != nil {
		return err
	}
	m.ID = id
	m.Updated = time.Now().UTC()
	if bad := metaTextProblem(m); bad != "" {
		return badTextError(id, bad)
	}
	return s.writeMeta(s.dir(id), id, m)
}

// Append adds one entry to a conversation's log and returns it with the envelope
// filled in: seq from the conversation's counter, a generated id, ts (now, unless
// the caller brought one) and v (SchemaVersion, unless set). What it returns is the
// entry it stamped, not a re-decode of the line it wrote; the two are the same entry,
// and the value read back later carries no monotonic clock reading in its ts.
//
// Every string in the entry has to be valid UTF-8, because that is what JSON holds.
// An entry carrying other bytes is refused with ErrInvalidEntry rather than stored:
// encoding it would replace each offending byte with U+FFFD, which is storage
// rewriting what it holds and telling the caller otherwise. Whoever receives text from
// outside sanitises it and decides what the person is told.
//
// The seq is the higher of the meta's counter and the log's own tail, so a line lost
// to a crash takes its seq out of circulation without ever being handed out twice.
// A log whose size moved since this Store last read it is re-read first, so a tail a
// crash left behind is cut off and an answer another writer already landed is seen.
// The per-conversation lock is held across the meta read, the log write, the answer
// check and the meta rewrite. An entry whose AnswerTo names an offer already
// answered in this conversation is refused with ErrAlreadyAnswered; the first answer
// wins. A role timer entry is held to its envelope here too: an event outside set,
// rang and cancelled, or no timer id to join on, is refused with ErrInvalidEntry —
// storage will not hold a timer line whose readers would each have to interpret it
// on their own. Nothing is written when the meta cannot be read, so an entry never
// lands in a log whose counter is unreadable.
//
// When the log ends in the half-written line a crash left, the meta counter is moved
// past the seq that line carried before the line is cut away. Cutting first and dying
// before the counter landed would put that seq back into circulation, and a seq is
// never handed out twice.
//
// An error partway is not the same as nothing having happened. The two writes are
// separate: the entry goes into the log and the counter moves in meta.json, so an
// error from the meta rewrite, or from closing the log, can mean the entry is on disk
// with its seq already spent. A caller that needs exactly-once must bring its own ID
// — Append keeps a caller-supplied id rather than generating one — and treat the
// duplicate it recognises on a retry as success, not as a second entry to write.
// Storage does not recognise it for them: it never dedupes on ID, so an ordinary entry
// written twice lands twice, on two seqs, under one id. An answer is the case that
// cannot repeat, and it fails the other way: the retry comes back ErrAlreadyAnswered,
// because the line that landed says the offer is answered.
//
// An error may name a path inside the store, as any error here does: a handler logs it
// and shows the person its own message, with the conversation id if it needs one.
func (s *Store) Append(id string, e Entry) (Entry, error) {
	if err := checkID(id); err != nil {
		return Entry{}, err
	}
	if strings.TrimSpace(e.Role) == "" {
		return Entry{}, fmt.Errorf("%w: conversation %s: role is required", ErrInvalidEntry, id)
	}
	// A timer entry is only a moment in the history if it can be joined and
	// drawn: the event names which one it is and the id is the join, so an
	// entry missing either is refused where it stands — the same ErrInvalidEntry
	// the UTF-8 rule returns, and for the same reason: storage would otherwise
	// accept a line whose readers each invent their own reading of it.
	if e.Role == RoleTimer {
		if !e.TimerEvent.Valid() {
			return Entry{}, fmt.Errorf("%w: conversation %s: a timer entry needs event set, rang or cancelled, not %q",
				ErrInvalidEntry, id, string(e.TimerEvent))
		}
		if strings.TrimSpace(e.TimerID) == "" {
			return Entry{}, fmt.Errorf("%w: conversation %s: a timer entry needs the timer id its halves join on",
				ErrInvalidEntry, id)
		}
	}
	if bad := entryTextProblem(e); bad != "" {
		return Entry{}, badTextError(id, bad)
	}

	c, err := s.lockFor(id)
	if err != nil {
		return Entry{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	// The meta is read before anything is written: it carries the seq counter, and a
	// conversation whose meta will not decode must not gain a line it cannot count.
	meta, err := s.readMeta(id)
	if err != nil {
		return Entry{}, err
	}

	st, err := s.logStateFor(id, c)
	if err != nil {
		return Entry{}, err
	}
	if e.AnswerTo != "" && st.answered[e.AnswerTo] {
		return Entry{}, fmt.Errorf("%w: offer %s in conversation %s", ErrAlreadyAnswered, e.AnswerTo, id)
	}

	// The counter is the higher of the meta's and the log's: either may be ahead
	// after a crash, and a seq is never handed out twice.
	e.Seq = max(st.nextSeq, meta.NextSeq)
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.TS.IsZero() {
		e.TS = time.Now().UTC()
	} else {
		e.TS = e.TS.UTC()
	}
	if e.V == 0 {
		e.V = SchemaVersion
	}

	line, err := json.Marshal(e)
	if err != nil {
		return Entry{}, fmt.Errorf("encode entry for conversation %s: %w", id, err)
	}
	line = append(line, '\n')

	if st.dangling >= 0 {
		// The half-written line goes first, so the new entry starts on its own line
		// instead of welding onto the crash; the drop is made durable here rather than
		// left for readers, because an O_APPEND onto the crash bytes would turn a
		// droppable tail into a permanent mid-log corrupt line, and the next warning
		// for it would name an offset that no longer matches anything.
		//
		// The counter moves before the cut, not with the meta rewrite at the end. That
		// tail line is the only record of the seq it carried, and destroying it first
		// would mean a crash in the few instructions between the truncate and the
		// rewrite put the seq back into circulation. Nothing on disk yet is touched if
		// this write fails, so the seq is never spent on an entry that was not counted.
		if meta.NextSeq < st.nextSeq {
			meta.NextSeq = st.nextSeq
			if err := s.writeMeta(s.dir(id), id, meta); err != nil {
				return Entry{}, fmt.Errorf("record the lost seq before cutting the tail in log %s: %w", id, err)
			}
		}
		if err := os.Truncate(s.logPath(id), st.dangling); err != nil {
			return Entry{}, fmt.Errorf("drop unterminated tail in log %s: %w", id, err)
		}
		st.size = st.dangling
		st.dangling = -1
	}

	// The entry is not synced, where the meta is. fsyncing every append would make a
	// turn wait on the disk twice over, and a line lost to a machine crash is the case
	// Read and the recovery above already handle. So a returned success means the line
	// reached the operating system, not that it outlived a power cut: the trace a crash
	// leaves is a seq gap, the synced meta counter sitting ahead of a log line that
	// never made it, and an answer lost that way can be accepted again after the
	// restart, since which offers are answered is read from the log.
	f, err := os.OpenFile(s.logPath(id), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return Entry{}, fmt.Errorf("open log %s: %w", id, err)
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return Entry{}, fmt.Errorf("append to log %s: %w", id, err)
	}
	if err := f.Close(); err != nil {
		return Entry{}, fmt.Errorf("close log %s: %w", id, err)
	}
	st.size += int64(len(line))

	st.nextSeq = e.Seq + 1
	if e.AnswerTo != "" {
		st.answered[e.AnswerTo] = true
	}

	// The meta rewrite carries the counter forward. If it fails, the entry is on disk
	// with a seq the in-memory state still knows about, so the next append continues
	// from there rather than reusing it.
	//
	// Updated is this Store's clock, not the entry's: a caller may bring an ts from
	// the past (an import, a backfill) and that must not drop the conversation to the
	// bottom of List, which orders on Updated.
	meta.NextSeq = e.Seq + 1
	meta.Updated = time.Now().UTC()
	if err := s.writeMeta(s.dir(id), id, meta); err != nil {
		return Entry{}, err
	}
	return e, nil
}

// Read returns a conversation's entries in the order they sit in the log file, as
// stored: offers, answers, roles this package does not know. Nothing is filtered,
// rewritten, sorted or otherwise reordered. For a log this Store wrote that order is
// seq order; a log written by anything else is returned as it was written, because
// deciding what the history should look like is the projection's job, not storage's.
//
// An unterminated final line, what a crash mid-write leaves, is dropped with one
// warning naming the conversation and the byte offset, and the lines before it
// still read. A malformed line anywhere else is a hard error naming its seq, or -1
// in the CorruptError when the line does not say, because silent loss in the middle
// of a history is worse than a failed read.
//
// Read returns ErrNotFound when there is no conversation directory, including one this
// Store created and which has since been removed: no history yet and no conversation
// are different answers, and a caller has to be able to tell them apart. A conversation
// whose directory is there but whose log is not reads empty, which is what a fresh
// Create leaves, and a conversation whose meta is unusable still reads from its log.
//
// Read never writes log.jsonl or meta.json: dropping the tail is a read-time
// decision, and the log is only cut short when an Append needs a clean end to write
// onto. The one filesystem change Read can make is removing a meta.json temp file a
// crashed meta rewrite left in the conversation directory, once it is old enough that
// no writer can still be holding it. The warning for one dropped line is emitted once
// per Store, however many times it is read.
//
// The error for a log that cannot be read names its seq, or -1, and may name a path
// inside the store: it is a log line, not a message for a browser.
func (s *Store) Read(id string) ([]Entry, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	c, err := s.lockFor(id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	sc, err := s.scanLog(id, c)
	if err != nil {
		return nil, err
	}
	return sc.entries, nil
}

// Damaged is one conversation directory that List could not read a meta for.
type Damaged struct {
	ID string `json:"id"`
	// Reason explains what storage could not read. It quotes os errors, which embed
	// absolute paths under the store's root: fine for a log, not something to echo
	// back to a browser.
	Reason string `json:"reason"`
}

// ListResult is what List returns.
type ListResult struct {
	// Metas are the conversations with a readable meta, newest Updated first.
	Metas []Meta
	// Damaged names the conversations that are present on disk but contributed no
	// meta, so a lost conversation shows up in the result instead of vanishing.
	Damaged []Damaged
}

// List returns every conversation under the root: metas newest-updated first, ties on
// Updated broken by conversation id (see metaOrder), and one Damaged record per
// directory whose meta.json is missing or unreadable. A conversation with a damaged meta
// still yields its siblings' metas; only a failure to read the root itself is an error.
//
// A directory whose name starts with the create temp prefix is a conversation being
// created, and is skipped rather than listed: it has no meta until the instant it is
// renamed into place, and reporting that flash as damage would be noise. A crash
// inside Create leaves such a directory, which Create sweeps once it goes stale.
//
// It takes no conversation locks. readMeta reads one file and no shared state, and
// meta.json is replaced by rename, so a concurrent writer is seen either as the old
// meta or the new one, never half of either. List reads metas and never a log, so the
// most a concurrent Append changes under it is where a conversation sorts.
//
// Both halves of the result carry text for a log rather than a screen: Damaged.Reason
// quotes os errors, and the error List returns for a root it cannot read does too.
func (s *Store) List() (ListResult, error) {
	var res ListResult

	dirs, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return res, nil
		}
		// No directory in the message: the wrapped os error names the one it failed on.
		return res, fmt.Errorf("list conversations: %w", err)
	}

	for _, d := range dirs {
		id := d.Name()
		if strings.HasPrefix(id, createTempPrefix) {
			continue // a create in flight, or the crash leftover of one
		}
		if !d.IsDir() {
			res.Damaged = append(res.Damaged, Damaged{ID: id, Reason: "not a conversation directory"})
			continue
		}
		if err := checkID(id); err != nil {
			res.Damaged = append(res.Damaged, Damaged{ID: id, Reason: err.Error()})
			continue
		}

		// readMeta owns what counts as a usable meta, including naming the right
		// conversation; anything it refuses is damage worth reporting.
		m, err := s.readMeta(id)
		switch {
		case errors.Is(err, ErrNotFound):
			res.Damaged = append(res.Damaged, Damaged{ID: id, Reason: metaFileName + " is missing"})
		case err != nil:
			res.Damaged = append(res.Damaged, Damaged{ID: id, Reason: err.Error()})
		default:
			res.Metas = append(res.Metas, *m)
		}
	}

	slices.SortFunc(res.Metas, metaOrder)
	return res, nil
}

// metaOrder is List's ordering: newest Updated first, and a tie broken on the
// conversation id so the same set of metas always comes back in the same order.
// Nothing else fixes it — ReadDir hands the directory's order, which a write can
// change — and a listing that reshuffles between refreshes is what a person watching a
// UI would call a bug.
func metaOrder(a, b Meta) int {
	if d := b.Updated.Compare(a.Updated); d != 0 {
		return d
	}
	return strings.Compare(a.ID, b.ID)
}

// readMeta loads meta.json. It needs no lock: it reads one file and touches no state
// the Store shares, which is why List can call it while an Append is in flight. The
// callers that rewrite the meta — Append and UpdateMeta — do hold the conversation's
// lock, because loading, changing and storing the counter is one step.
//
// A missing meta is ErrNotFound: an existing directory with no meta is damaged, which
// List reports and every other method treats as no conversation to act on.
//
// A meta that decodes but does not name the directory it sits in is refused rather
// than adopted, and so is one with no id at all — which is what an empty object and
// a bare null decode into. Storage backfills nothing from the directory name: a meta
// this incomplete is damage, and quietly filling it in would hide it.
func (s *Store) readMeta(id string) (*Meta, error) {
	b, err := os.ReadFile(s.metaPath(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, fmt.Errorf("read meta %s: %w", id, err)
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("decode meta %s: %w", id, err)
	}
	if m.ID == "" {
		return nil, fmt.Errorf("%s in conversation %s names no id", metaFileName, id)
	}
	if m.ID != id {
		return nil, fmt.Errorf("%s in conversation %s names id %q", metaFileName, id, m.ID)
	}
	return &m, nil
}

// textProblem is one field of a value about to be stored, named the way JSON names it,
// for errors that say which field storage refused.
type textProblem struct {
	name string
	val  string
}

// entryTextProblem names the first string in an entry that JSON cannot hold — bytes
// that are not valid UTF-8, which encoding would replace with U+FFFD — or "" when the
// entry can be stored as it stands.
func entryTextProblem(e Entry) string {
	fields := []textProblem{
		{"id", e.ID},
		{"role", e.Role},
		{"author", e.Author},
		{"content", e.Content},
		{"answer_to", e.AnswerTo},
		{"option_id", e.OptionID},
		{"offer_id", e.OfferID},
		{"prompt", e.Prompt},
		{"deliver_to", e.DeliverTo},
		{"timer_event", string(e.TimerEvent)},
		{"timer_id", e.TimerID},
		{"timer_kind", e.TimerKind},
		{"timer_label", e.TimerLabel},
		{"timer_deadline", e.TimerDeadline},
		{"timer_zone", e.TimerZone},
		{"timer_zone_source", e.TimerZoneSource},
	}
	for i, o := range e.Options {
		fields = append(fields,
			textProblem{fmt.Sprintf("options[%d].id", i), o.ID},
			textProblem{fmt.Sprintf("options[%d].name", i), o.Name},
			textProblem{fmt.Sprintf("options[%d].detail", i), o.Detail},
		)
	}
	return firstBadText(fields)
}

// metaTextProblem is entryTextProblem for meta.json: the same rule, because the same
// encode sits in front of it. Deliveries and session aliases are each checked in key
// order, so a meta with several unusable strings names the same one every time.
func metaTextProblem(m *Meta) string {
	fields := []textProblem{
		{"id", m.ID},
		{"title", m.Title},
		{"owner", m.Owner},
		{"source_session", m.SourceSession},
		{"model", m.Model},
		{"continues", m.Continues},
		{"continued_by", m.ContinuedBy},
		{"live_offer", m.LiveOffer},
	}
	if m.Compaction != nil {
		fields = append(fields, textProblem{"compaction.method", m.Compaction.Method})
	}
	// Session aliases are two strings each and are checked in key order for the same
	// reason: a re-point is the only writer, and what it copies are keys a source typed,
	// so the store should not be the place that silently replaces half of one.
	aliases := make([]string, 0, len(m.SourceAliases))
	for alias := range m.SourceAliases {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	for _, alias := range aliases {
		fields = append(fields,
			textProblem{"source_aliases key", alias},
			textProblem{fmt.Sprintf("source_aliases[%s]", alias), m.SourceAliases[alias]},
		)
	}

	offers := make([]string, 0, len(m.Deliveries))
	for offer := range m.Deliveries {
		offers = append(offers, offer)
	}
	slices.Sort(offers)
	for _, offer := range offers {
		d := m.Deliveries[offer]
		fields = append(fields,
			textProblem{"deliveries key", offer},
			textProblem{fmt.Sprintf("deliveries[%s].status", offer), d.Status},
			textProblem{fmt.Sprintf("deliveries[%s].last_error", offer), d.LastError},
		)
	}
	return firstBadText(fields)
}

// firstBadText names the first field whose text is not valid UTF-8, or "" when all of
// it is. Fields are checked in the order given, which is what makes the named one
// predictable: the entry's own fields first, then its options in order.
func firstBadText(fields []textProblem) string {
	for _, f := range fields {
		if !utf8.ValidString(f.val) {
			return f.name
		}
	}
	return ""
}

// badTextError refuses a value holding bytes JSON cannot encode. Encoding them would
// turn each one into U+FFFD, so storing such a value means rewriting it and handing the
// caller back a promise that nothing was changed; refusing is the honest half of "storage
// never reshapes what it holds".
//
// id names the conversation the way every other message here does. It is empty for
// Create, which refuses a title before it has generated an id to name — see the note
// above ErrNotFound.
func badTextError(id, field string) error {
	where := field
	if id != "" {
		where = "conversation " + id + ": " + field
	}
	return fmt.Errorf("%w: %s is not valid UTF-8, and storage does not rewrite what it holds",
		ErrInvalidEntry, where)
}

// writeMeta replaces the meta.json inside dir atomically: write a temp file in that
// same directory, fsync it, rename it over meta.json, then fsync the directory, so a
// crash leaves either the old meta or the new one and never half of either. The
// caller holds the conversation's lock.
//
// dir is the conversation's directory except during Create, which builds the
// conversation under its temp name and renames the whole directory into place once
// the meta is in it. id names the conversation in messages.
func (s *Store) writeMeta(dir, id string, m *Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode meta %s: %w", id, err)
	}
	b = append(b, '\n')

	tmp, err := os.CreateTemp(dir, metaTempPattern)
	if err != nil {
		// Named by conversation, not by directory: the os error behind this one quotes
		// the temp file it could not create, path and all, and repeating the directory
		// in front of it reads as two failures rather than one.
		return fmt.Errorf("create meta temp for conversation %s: %w", id, err)
	}
	tmpName := tmp.Name()

	if err := writeAndSync(tmp, b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write meta temp %s: %w", id, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close meta temp %s: %w", id, err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, metaFileName)); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename meta %s: %w", id, err)
	}
	syncDir(dir)
	return nil
}

// sweepTemp removes entries under dir matching pattern that are older than
// staleTempAfter: the temp files a write left behind when it died between creating
// one and renaming it into place. Nothing reads them, and nothing else removes them.
// The age gate keeps a write that is merely slow from being pulled out from under its
// writer. Best effort: a leftover costs disk, never correctness.
func (s *Store) sweepTemp(dir, pattern, what string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		ok, err := filepath.Match(pattern, e.Name())
		if err != nil || !ok {
			continue
		}
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < staleTempAfter {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if err := os.RemoveAll(p); err != nil {
			s.warnf("remove %s %s: %v", what, p, err)
			continue
		}
		s.warnf("removed %s %s left by an unfinished write", what, p)
	}
}

func writeAndSync(w *os.File, b []byte) error {
	if _, err := w.Write(b); err != nil {
		return err
	}
	return w.Sync()
}

// syncDir flushes a directory entry so a rename survives a crash. Best effort:
// not every filesystem lets directories be opened for sync.
func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}

// loadLog returns the cached log state, recovering it from the log on first touch:
// the seq after the last line stored, every offer already answered, and whether the
// log ends in a half-written line. The caller holds the conversation's lock.
func (s *Store) loadLog(id string, c *conv) (*logState, error) {
	if c.state.loaded {
		return &c.state, nil
	}

	sc, err := s.scanLog(id, c)
	if err != nil {
		return nil, err
	}
	c.state.remember(sc)
	return &c.state, nil
}

// remember replaces what the cache says about a log with what a scan of it found.
func (st *logState) remember(sc *logScan) {
	*st = logState{
		loaded:   true,
		nextSeq:  sc.nextSeq,
		answered: sc.answered,
		dangling: sc.dangling,
		size:     sc.size,
	}
}

// logStateFor is loadLog plus the check that makes the cache safe: if the log on disk
// is not the size this Store last left it, something wrote to it without going through
// these locks — a crash mid-write, or another writer that finished over the same root
// — so re-read it. Without this, Append would trust a cached "ends cleanly", weld its
// line onto the crash bytes and turn a droppable tail into a corrupt line no Read can
// get past again, permanently. Re-reading also refreshes the offers already answered,
// which is the other half of the same guarantee.
//
// The check is one stat per append, not a rescan: a log that nobody else touched is
// not read twice. It is a stat and not a lock, so it catches a write that landed
// before this Append and not one racing it; see Store.
func (s *Store) logStateFor(id string, c *conv) (*logState, error) {
	st, err := s.loadLog(id, c)
	if err != nil {
		return nil, err
	}

	size, err := s.logSize(id)
	if err != nil {
		return nil, err
	}
	if size == st.size {
		return st, nil
	}

	sc, err := s.scanLog(id, c)
	if err != nil {
		return nil, err
	}
	c.state.remember(sc)
	return &c.state, nil
}

// logSize reports a log's length, treating a log that does not exist yet as empty
// rather than as an error: a conversation with no entries has no file. It takes the
// conversation, not the path, so its own words name the conversation the way every
// other message here does and the path comes only from the os error behind it.
func (s *Store) logSize(id string) (int64, error) {
	fi, err := os.Stat(s.logPath(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("stat log %s: %w", id, err)
	}
	return fi.Size(), nil
}

// logScan is a decoded log: what Read hands back, plus what Append needs to know
// about the tail.
type logScan struct {
	// entries are the lines that decoded, in file order — seq order for anything
	// Append wrote, and left alone otherwise.
	entries []Entry
	// nextSeq is the seq after the highest one the log carried.
	nextSeq int64
	// answered holds the offer ids this conversation already has an answer to.
	answered map[string]bool
	// dangling is the byte offset of an unterminated tail line, or -1 when the log
	// ends cleanly.
	dangling int64
	// size is the whole length of the log as read, so a caller can tell whether the
	// file moved since this scan.
	size int64
}

// scanLog decodes a conversation's log. The caller holds the conversation's lock, and
// c carries what the scan remembers across scans of the same conversation: which drop
// has been warned about, and whether this directory has been swept.
//
// A log that is not there at all is a conversation with no entries and reads as empty,
// unless its conversation's whole directory is gone as well, which is ErrNotFound.
//
// A final line with no newline is a crash mid-write: it is dropped, with one warning
// naming the conversation and its byte offset, and the lines before it still read.
// That warning is emitted once per dropped line, not once per read of it, because the
// line stays until an Append cuts it away. Its seq still counts, since a seq is never
// handed out twice. Any other undecodable line is a *CorruptError.
func (s *Store) scanLog(id string, c *conv) (*logScan, error) {
	sc := &logScan{answered: make(map[string]bool), dangling: -1}

	// A meta temp file that outlived its writer is garbage: it was on its way to a
	// rename that never happened. Collect those once per conversation per Store.
	if !c.swept {
		c.swept = true
		s.sweepTemp(s.dir(id), metaTempPattern, "half-written "+metaFileName)
	}

	f, err := os.Open(s.logPath(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			c.danglingWarned = -1
			// A log that is not there yet is a conversation with no entries, which reads
			// as empty and is not an error. A conversation whose whole directory is gone
			// is, and this is the place that can notice: lockFor answers a known id from
			// the lock map without re-statting, so once a conversation has been touched its
			// id keeps resolving here no matter how completely it was deleted. Without the
			// stat, a conversation removed out from under this Store would read back as an
			// empty one, with no error, for the life of the process.
			//
			// The check is on the directory, not the meta: a conversation with a log and an
			// unusable meta is damaged rather than absent, and its history still reads.
			if _, derr := os.Stat(s.dir(id)); errors.Is(derr, fs.ErrNotExist) {
				return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
			}
			return sc, nil
		}
		return nil, fmt.Errorf("open log %s: %w", id, err)
	}
	defer f.Close()

	var (
		br      = bufio.NewReader(f)
		offset  int64
		lineNum int
	)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			lineNum++
			body := bytes.TrimRight(line, "\r\n")
			switch {
			case rerr == nil:
				if len(bytes.TrimSpace(body)) == 0 {
					break // a blank line loses no entry
				}
				e, derr := decodeEntry(body)
				if derr != nil {
					return nil, &CorruptError{
						ID:     id,
						Seq:    seqOfLine(body),
						Line:   lineNum,
						Offset: offset,
						Err:    derr,
					}
				}
				if e.Seq >= sc.nextSeq {
					sc.nextSeq = e.Seq + 1
				}
				if e.AnswerTo != "" {
					sc.answered[e.AnswerTo] = true
				}
				sc.entries = append(sc.entries, e)
			case errors.Is(rerr, io.EOF):
				// Unterminated tail: the write never finished, so what it holds is not
				// an entry and does not read as one. Drop it, but keep its seq out of
				// circulation, and tell Append to cut it off before the next line.
				if len(bytes.TrimSpace(body)) > 0 {
					sc.dangling = offset
					if c.danglingWarned != offset {
						c.danglingWarned = offset
						s.warnf("conversation %s: dropping unterminated final line at offset %d (%d bytes)",
							id, offset, len(body))
					}
					if lost := seqOfLine(body); lost >= sc.nextSeq {
						sc.nextSeq = lost + 1
					}
				}
			default:
				return nil, fmt.Errorf("read log %s: %w", id, rerr)
			}
			offset += int64(len(line))
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				sc.size = offset
				if sc.dangling < 0 {
					// A log that ends cleanly forgets the drop it replaced, so a later
					// one at the same offset is warned about in its own right.
					c.danglingWarned = -1
				}
				return sc, nil
			}
			return nil, fmt.Errorf("read log %s: %w", id, rerr)
		}
	}
}

// decodeEntry decodes one log line. A line whose JSON carries no role is not an
// entry, however well-formed the rest of it is.
func decodeEntry(line []byte) (Entry, error) {
	var e Entry
	if err := json.Unmarshal(line, &e); err != nil {
		return Entry{}, err
	}
	if e.Role == "" {
		return Entry{}, errors.New("entry has no role")
	}
	return e, nil
}

// seqOfLine reports the seq a line carried, or -1 when the line is too damaged to
// say. It exists so the error naming a corrupt line can name its seq too.
//
// "Too damaged to say" includes a line that decodes but never carried a seq: null,
// {} and {"seq":null} are all valid JSON that names no seq, and a json.Unmarshal into
// an int64 field leaves that field at its zero value, so a probe of that shape would
// report a confident "seq 0" for a line that says nothing of the kind. The pointer is
// what tells the two apart; the regex is the fallback for a line too truncated to
// decode at all.
func seqOfLine(line []byte) int64 {
	var p struct {
		Seq *int64 `json:"seq"`
	}
	if err := json.Unmarshal(line, &p); err == nil && p.Seq != nil {
		return *p.Seq
	}
	if m := seqField.FindSubmatch(line); m != nil {
		if n, err := strconv.ParseInt(string(m[1]), 10, 64); err == nil {
			return n
		}
	}
	return -1
}

// CorruptError names a log line that could not be decoded anywhere but the tail.
// Read refuses rather than returning a history with a hole in it.
type CorruptError struct {
	ID string
	// Seq is the line's seq, or -1 when the line does not say — too broken to decode,
	// or valid JSON that never carried a seq. Error leaves the seq out of the message
	// rather than naming a line's seq as 0 when it has none.
	Seq    int64
	Line   int   // 1-based line number in the log file
	Offset int64 // byte offset the line starts at
	Err    error
}

func (e *CorruptError) Error() string {
	if e.Seq >= 0 {
		return fmt.Sprintf("conversation %s: %s line %d (seq %d, offset %d): %v",
			e.ID, logFileName, e.Line, e.Seq, e.Offset, e.Err)
	}
	return fmt.Sprintf("conversation %s: %s line %d (offset %d): %v",
		e.ID, logFileName, e.Line, e.Offset, e.Err)
}

func (e *CorruptError) Unwrap() error { return e.Err }
