// Package delivery posts an answered offer back to the source that asked, to the
// deliver_to URL the offer carried.
//
// It is a notifier, not a caller-in-line: the answer handler only writes a
// `pending` record into meta.deliveries (see enqueue in internal/server), and one
// ticker loop walks the metas for pending records and does the sending. A ticker
// survives a restart by re-reading that state and needs nothing else persisted —
// one goroutine per offer would need a queue nobody could recover from disk — and
// at this size (a source posts an offer when a ticket moves, not per keystroke) a
// walk of local meta files on every tick is cheaper than anything with an index.
//
// # The request
//
// One delivery is `POST <deliver_to>` with `{offer_id, conversation_id, option_id,
// option_name, answered_at}`, the header `Idempotency-Key: <offer_id>`, and a
// 10-second timeout. The offer id is the idempotency key on every attempt,
// including the first: a retry after a response was lost on the way back can reach
// the source a second time, and deduping is the source's job, which the key exists
// to make possible.
//
// # The ladder, and the hold
//
// A non-2xx or a network error retries on a ladder that doubles and never plateaus:
// 15s, 30s, 60s, 120s, 240s, 480s, so the default's seven attempts reach the source
// 0, 15, 45, 105, 225, 465 and 945 seconds after the answer was recorded. The first
// attempt is immediate, because an answer the source is waiting on is the reason the
// package exists.
//
// Nothing truncates the ladder to fit a window. A window is what used to stop it
// doubling — the shape before this one plateaued at 60s and ended on whatever time
// was left, so the later waits were neither spaced nor counted — and what a person
// sets instead is `delivery.attempts`: the retries an answer gets after that first
// try, 6 by default, so 0 is one immediate attempt and `held`. The one bound on the
// schedule is on the spacing rather than the length: no single wait exceeds ten
// minutes, which is a ceiling the default never touches.
//
// Exhaustion is a count and not a clock, so the wall clock never decides how long an
// answer was chased: a process that spent the ladder down resumes at the wait the
// record's own attempt count says is next, which is the restart case the ticker
// design exists for. `Redeliver` forces one further attempt from `held` and reports
// its outcome; a failed forced attempt stays held rather than restarting the ladder,
// because a manual retry is one click asking for one try.
//
// # What is never held
//
// The conversation's lock. Every read and every meta write goes through the store
// as its own call, and the HTTP request happens with no lock held at all, so an
// unreachable source slows this package's own loop and nothing else — Append to
// that conversation, answering the next offer, all run past it. Nothing is written
// into the conversation's log either: a delivery is meta state, and a source that
// will not answer is not a line of the person's history.
package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"orc.man/internal/store"
)

// The three delivery states this package writes into meta.deliveries. The fourth
// value the map can hold is internal/sources' `superseded`, which means nobody
// answered, so there is nothing for this package to send; it is read and never
// written here.
const (
	// StatusPending is an answer recorded and waiting for its next attempt.
	StatusPending = "pending"
	// StatusDelivered is a 2xx from the source. Attempts and UpdatedAt say how
	// many tries it took and when the last one landed.
	StatusDelivered = "delivered"
	// StatusHeld is the ladder run out: the record waits here for a manual
	// retry, and the loop never attempts it on its own.
	StatusHeld = "held"
)

// The bounds of one delivery, and of the ladder. The ladder is the schedule: waits
// that double all the way from FirstWait, bounded on the spacing rather than on the
// elapsed time, and cut off by a retry count. Seven attempts at the default, the last
// of them 945s — 15m45s — after the answer.
const (
	// FirstWait is the wait before the first retry, and the rung every later wait
	// doubles from: 15s, 30s, 60s, 120s, 240s, 480s.
	FirstWait = 15 * time.Second
	// MaxWait caps one wait, because doubling with nothing above it runs away: the
	// wait before the twentieth retry is 15s doubled nineteen times, about ninety-one
	// days, and a schedule whose next rung is a season is not a schedule anyone chose
	// to be in. Capping the spacing rather than the elapsed time is what keeps the
	// doubling exact where it matters — the cap is a ceiling the default ladder never
	// reaches, since its longest wait is 480s, and only becomes visible when the
	// retry count is raised past the seventh attempt.
	MaxWait = 10 * time.Minute
	// DefaultAttempts is the ladder's length when nothing is configured: the retries
	// after the immediate first attempt, so six retries and seven attempts in all.
	// It is what config defaults to, and a test pins the two together.
	DefaultAttempts = 6
	// MaxAttempts is the largest retry count a wiring may ask for, and the reason is
	// that same runaway doubling: a count is dangerous here precisely because the
	// ladder doubles, since the waits it schedules grow with it. From the seventh retry
	// on every wait is at the ten-minute ceiling, so past that point it is the count
	// alone deciding how long an answer that has failed seven times goes on poking an
	// endpoint — twenty retries span about two and a half hours of that — and a person
	// who wants to keep trying has the send-again button for exactly that. A count
	// above it is refused at startup naming the key and the value, never silently
	// shortened.
	MaxAttempts = 20
	// DefaultInterval is how often the loop walks the metas. A tick costs a
	// directory read and nothing else when no delivery is due.
	DefaultInterval = 500 * time.Millisecond
	// RequestTimeout bounds one delivery attempt, dial to last byte. The source
	// is nobody's hot path, so a stalled one is cut off early and retried on the
	// ladder rather than tying up the loop.
	RequestTimeout = 10 * time.Second
	// maxErrBytes caps what of a source's error body is kept in last_error. The
	// body is whatever a broken endpoint chose to answer with; the record needs
	// enough of it to diagnose, not all of it.
	maxErrBytes = 300
)

// delayAfter is the wait before the next attempt, given how many have already
// failed: FirstWait doubled once per failure, every wait capped at MaxWait. Zero
// failures means no wait — the first attempt is due as soon as the record is.
//
// It is a pure function of the count, which is the whole point: the rung a record is
// on travels with the record, so a process that comes back up mid-ladder computes the
// same wait the process that left was sitting in. Doubling is the shape and the cap
// is the only exception to it, and the cap does not fire anywhere in the default
// ladder: 15s, 30s, 60s, 120s, 240s, 480s, and the doubled value that would have
// followed — 960s — is the first one the ceiling replaces.
func delayAfter(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	wait := FirstWait
	for i := 1; i < failures; i++ {
		wait *= 2
		if wait >= MaxWait {
			return MaxWait
		}
	}
	return wait
}

// ranOut reports whether a record carrying `attempts` tries has used up every retry
// the ladder was given. n.Attempts counts the retries after the immediate first
// attempt, so a record with n.Attempts+1 on it has no rung left to be due for and
// rests in held. The comparison is a count and not a clock, which is what lets a
// restart resume the schedule instead of beginning a new one.
func (n *Notifier) ranOut(attempts int) bool { return attempts > n.Attempts }

// CheckAttempts reports whether a retry count is one the ladder will run, and is the
// refusal an application makes at startup of a count that is not: it names the config
// key and the value it was given, the way a compaction.method nobody wrote is refused,
// rather than running a shortened ladder in silence. 0 is a legal count — one immediate
// attempt and then held — so the bottom of the range is negative and not zero.
func CheckAttempts(count int) error {
	switch {
	case count < 0:
		return fmt.Errorf("delivery.attempts %d is not a count of retries: the ladder counts up from 0, which is one immediate attempt and then held", count)
	case count > MaxAttempts:
		return fmt.Errorf("delivery.attempts %d is more retries than the ladder will run: %d is the most, which is already %s of waiting on an endpoint that refused every attempt, and the waits double, so it is the count that decides how long an answer is chased. Lower it, or use the send-again button when another try is wanted",
			count, MaxAttempts, LadderLength(MaxAttempts))
	}
	return nil
}

// LadderLength is how long a ladder of `retries` retries takes to walk: the sum of its
// waits. It is here so that the refusal above quotes the schedule it is refusing rather
// than a number written down next to it.
func LadderLength(retries int) time.Duration {
	var total time.Duration
	for i := 1; i <= retries; i++ {
		total += delayAfter(i)
	}
	return total
}

// ErrAttemptRunning is Redeliver's answer when a forced attempt for that offer is
// already in flight — a double-click, or two windows both pressing send-again. It
// is reported, not swallowed: two attempts at one answer at once would put the
// source in front of two requests whose order it cannot know. The loop cannot
// collide with a forced attempt on its own: the loop attempts only `pending` and
// Redeliver only `held`, and it reports a pending record without claiming it.
var ErrAttemptRunning = errors.New("a delivery attempt for this offer is already running")

// Outcome is what one forced attempt reported: the record as it stands afterwards,
// and whether this call is the one that attempted.
//
// Status is "" when no conversation's deliveries map names the offer at all, which
// is the caller's "there is nothing to redeliver". Attempted means a request went
// out from this call, and it is false in the three cases where none did: the
// record was not a held one to force, the claim was taken by another in-flight
// attempt, or the record could not be attempted at all because what it promises is
// missing (no answer in the log, no deliver_to on the offer) — which rests it in
// held with that reason rather than pretending a send.
type Outcome struct {
	OfferID        string `json:"offer_id"`
	ConversationID string `json:"conversation_id,omitempty"`
	Status         string `json:"status"`
	Attempted      bool   `json:"attempted"`
	Attempts       int    `json:"attempts"`
	LastError      string `json:"last_error,omitempty"`
}

// Notifier is the delivery loop over one store.
//
// The zero value is not usable; call New. A Store is required; everything else is
// a dial set after New and before use, the way Store.Warn and Server.Warn are set.
// Notifier is safe for concurrent use: Run, Tick and Redeliver may overlap, and
// per-offer claims keep one answer from being attempted twice at once.
type Notifier struct {
	// Store holds the metas whose deliveries map this loop reads and writes, and
	// the logs it reads the offer and the answer out of. One Store per root —
	// claims are in-process, like the store's own locks.
	Store *store.Store

	// Now is the clock the ladder is measured against. Injected so a test can walk
	// the whole ladder in nanoseconds; nil is time.Now in UTC.
	Now func() time.Time

	// Client makes the delivery requests. nil is a client bounded by
	// RequestTimeout, which is the 10 seconds the request is specified with.
	Client *http.Client

	// Attempts is the ladder's length: the retries after the immediate first
	// attempt, so the default of 6 is seven attempts in all. New sets it to
	// DefaultAttempts, and unlike the other dials on this struct 0 is not "unset" —
	// it is the instruction "one immediate try, then held", which is how a wiring
	// says it would rather look at a failure than have the loop pursue it. A count
	// outside [0, MaxAttempts] is refused where the application starts (see serve in
	// main.go); the loop itself takes the number it is given.
	Attempts int

	// Interval is how often Run's ticker walks the metas; zero is
	// DefaultInterval.
	Interval time.Duration

	// Warn receives the lines nobody but an operator reads: a failed attempt's
	// reason is the record's, and this is the flip into `held` and the failures
	// that stopped the loop from deciding anything at all. Defaults to log.Printf.
	Warn func(format string, v ...any)

	defaultClient *http.Client

	mu         sync.Mutex
	attempting map[string]struct{}
}

// New returns the loop over st, with the default client already bounded and the
// default ladder length in place.
func New(st *store.Store) *Notifier {
	return &Notifier{
		Store:         st,
		Attempts:      DefaultAttempts,
		defaultClient: &http.Client{Timeout: RequestTimeout},
	}
}

func (n *Notifier) warnf(format string, v ...any) {
	if n.Warn != nil {
		n.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now().UTC()
}

func (n *Notifier) interval() time.Duration {
	if n.Interval > 0 {
		return n.Interval
	}
	return DefaultInterval
}

func (n *Notifier) client() *http.Client {
	if n.Client != nil {
		return n.Client
	}
	return n.defaultClient
}

// claim takes the in-flight mark for one offer's delivery, and reports whether it
// was free. The key is the pair, because an offer id is scoped to one conversation
// and two conversations can hold the same id.
func (n *Notifier) claim(convID, offerID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.attempting == nil {
		n.attempting = make(map[string]struct{})
	}
	k := convID + "/" + offerID
	if _, busy := n.attempting[k]; busy {
		return false
	}
	n.attempting[k] = struct{}{}
	return true
}

func (n *Notifier) release(convID, offerID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.attempting, convID+"/"+offerID)
}

// Run walks the metas on a ticker until ctx is done, starting with one walk
// immediately: an answer left pending while the process was down is due the moment
// this is up, not one interval later. It returns when ctx is done, mid-walk at
// worst, and one walk is bounded by the per-request timeout, so shutdown does not
// wait on an unreachable source for longer than that.
func (n *Notifier) Run(ctx context.Context) {
	n.Tick(ctx)
	ticker := time.NewTicker(n.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.Tick(ctx)
		}
	}
}

// Tick walks every conversation's deliveries once and attempts each pending record
// that is due. It is exported for the tests that drive the ladder step by step;
// Run is what production calls.
func (n *Notifier) Tick(ctx context.Context) {
	res, err := n.Store.List()
	if err != nil {
		n.warnf("delivery: list conversations: %v", err)
		return
	}
	now := n.now()

	for _, m := range res.Metas {
		for offerID, rec := range m.Deliveries {
			if rec.Status != StatusPending {
				continue
			}
			// A record that has already spent the retries it was allowed — a
			// deployment that shortened the ladder, nothing else — does not get
			// another attempt: it held ages ago and only the word was missing.
			if n.ranOut(rec.Attempts) {
				n.retire(m.ID, offerID, rec, now)
				continue
			}
			if !due(rec, now) {
				continue
			}
			if !n.claim(m.ID, offerID) {
				continue // a forced attempt has this one in hand
			}
			n.attempt(ctx, m.ID, offerID)
		}
	}
}

// due reports whether the wait after the record's last attempt has passed. A
// record that has never been attempted is always due — its UpdatedAt is the
// answer's stamp, not a wait to count.
func due(rec store.Delivery, now time.Time) bool {
	if rec.Attempts == 0 || rec.UpdatedAt.IsZero() {
		return true
	}
	return !now.Before(rec.UpdatedAt.Add(delayAfter(rec.Attempts)))
}

// Redeliver forces one attempt at the offer's delivery and reports how it went.
//
// Only a `held` record can be forced: `pending` is still on the ladder,
// `delivered` is finished, `superseded` has nothing to send, and no record at all
// is the caller asking about an offer that was never answered. Forcing does not
// restart the ladder — on failure the record stays held with the new error and one
// more attempt counted — because a manual retry is one click asking for one try.
//
// The offer is found by scanning the metas' deliveries maps, the same scan the
// front end's list already costs: List's order is deterministic, and a held record
// wins over any other record for the id, because held is the state the caller is
// asking about. Two conversations holding the same offer id is the source's choice
// (offer ids are scoped to one conversation); the held one in List's order is the
// one forced.
//
// The only error is ErrAttemptRunning; an offer nothing knows about comes back as
// an Outcome with an empty Status, not as an error.
func (n *Notifier) Redeliver(ctx context.Context, offerID string) (Outcome, error) {
	convID, rec, err := n.locate(offerID)
	if err != nil {
		return Outcome{OfferID: offerID}, err
	}
	if convID == "" {
		return Outcome{OfferID: offerID}, nil
	}
	if rec.Status != StatusHeld {
		return outcomeOf(convID, offerID, rec), nil
	}
	if !n.claim(convID, offerID) {
		return outcomeOf(convID, offerID, rec), ErrAttemptRunning
	}
	return n.attempt(ctx, convID, offerID), nil
}

// locate finds the conversation whose deliveries map holds the offer's record,
// preferring a held one. ("", zero, nil) means no conversation names the offer.
func (n *Notifier) locate(offerID string) (string, store.Delivery, error) {
	res, err := n.Store.List()
	if err != nil {
		return "", store.Delivery{}, err
	}
	var (
		convID string
		rec    store.Delivery
	)
	for _, m := range res.Metas {
		d, ok := m.Deliveries[offerID]
		if !ok {
			continue
		}
		if convID == "" {
			convID, rec = m.ID, d
		}
		if d.Status == StatusHeld {
			return m.ID, d, nil
		}
	}
	return convID, rec, nil
}

// attempt makes one request and writes the record it produced. The caller holds
// the offer's claim; attempt releases it. The record is re-read inside the claim,
// because between the walk that found it due and the claim another attempt can
// have delivered it — and a delivered answer is not sent twice because a tick
// happened to be concurrent.
func (n *Notifier) attempt(ctx context.Context, convID, offerID string) Outcome {
	defer n.release(convID, offerID)

	meta, err := n.Store.GetMeta(convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// The conversation was deleted between the walk that listed it and this
			// attempt. A pending record lives in the conversation's meta, so the record
			// went with the directory: it is dropped, not waiting, and there is no next
			// attempt — the walk finds its records by listing metas, and a deleted
			// conversation is not on that list. One line says what became of it; nothing
			// here recreates a conversation to hold a delivery nobody will read.
			n.warnf("delivery of offer %s dropped: conversation %s no longer exists", offerID, convID)
			return Outcome{OfferID: offerID, ConversationID: convID}
		}
		n.warnf("read conversation %s to deliver offer %s: %v", convID, offerID, err)
		return Outcome{OfferID: offerID, ConversationID: convID}
	}
	rec, ok := meta.Deliveries[offerID]
	if !ok {
		// The record went away under the claim — a supersede cannot remove one
		// that exists, so this is a repair or a redeliver racing nothing.
		return Outcome{OfferID: offerID}
	}
	if rec.Status != StatusPending && rec.Status != StatusHeld {
		return outcomeOf(convID, offerID, rec)
	}

	entries, err := n.Store.Read(convID)
	if err != nil {
		// The record stands as it was; a log that will not read is worth a line
		// per walk, because it stops being true the moment the log does.
		n.warnf("read conversation %s to deliver offer %s: %v", convID, offerID, err)
		return outcomeOf(convID, offerID, rec)
	}
	offer, answer := offerAndAnswer(entries, offerID)

	// A record with nothing to send is damage, not a delivery to retry: held with
	// the reason, so a person sees why and a redeliver cannot spin on it.
	if answer == nil {
		return n.fail(convID, offerID, rec, fmt.Sprintf("the log holds no answer to offer %s", offerID))
	}
	if offer == nil || offer.DeliverTo == "" {
		return n.fail(convID, offerID, rec, fmt.Sprintf("offer %s names no deliver_to", offerID))
	}

	err = n.post(ctx, offer.DeliverTo, convID, offerID, answer)
	now := n.now()

	if err == nil {
		attempts := rec.Attempts + 1
		if werr := n.write(convID, offerID, func(d *store.Delivery) {
			d.Status = StatusDelivered
			d.Attempts = attempts
			d.UpdatedAt = now
			d.LastError = ""
		}); werr != nil {
			// The source has the answer and the record does not say so; the next
			// walk sends it again with the same idempotency key, which is what the
			// key is for.
			n.warnf("record the delivery of offer %s in conversation %s: %v", offerID, convID, werr)
		}
		return Outcome{
			OfferID: offerID, ConversationID: convID,
			Status: StatusDelivered, Attempted: true, Attempts: attempts,
		}
	}

	// A failure on the ladder holds only when the ladder has run its length; a
	// failure of a forced attempt stays held with a fresher error and nothing
	// else. Either way the attempt is counted and its reason is kept.
	status := rec.Status
	exhausted := false
	if rec.Status == StatusPending && n.ranOut(rec.Attempts+1) {
		status, exhausted = StatusHeld, true
	}
	msg := sanitize(err.Error())
	attempts := rec.Attempts + 1
	if werr := n.write(convID, offerID, func(d *store.Delivery) {
		d.Status = status
		d.Attempts = attempts
		d.UpdatedAt = now
		d.LastError = msg
	}); werr != nil {
		n.warnf("record the failed delivery of offer %s in conversation %s: %v", offerID, convID, werr)
	}
	if exhausted {
		n.warnf("delivery of offer %s in conversation %s held after %d attempts: %v",
			offerID, convID, attempts, err)
	}
	return Outcome{
		OfferID: offerID, ConversationID: convID,
		Status: status, Attempted: true, Attempts: attempts, LastError: msg,
	}
}

// fail rests a record in held with a reason of the notifier's own — the shape the
// record needed and the log could not supply. Nothing is counted and the Outcome
// says unattempted: an attempt is a request, and a record with nothing to send
// cannot make one, not even when a person forced it. The reason is the answer that
// click gets, and holding keeps it from being forced again into the same nothing.
func (n *Notifier) fail(convID, offerID string, rec store.Delivery, reason string) Outcome {
	if werr := n.write(convID, offerID, func(d *store.Delivery) {
		d.Status = StatusHeld
		d.UpdatedAt = n.now()
		d.LastError = reason
	}); werr != nil {
		n.warnf("record the delivery of offer %s in conversation %s: %v", offerID, convID, werr)
	}
	n.warnf("delivery of offer %s in conversation %s held: %s", offerID, convID, reason)
	return Outcome{
		OfferID: offerID, ConversationID: convID,
		Status: StatusHeld, Attempts: rec.Attempts, LastError: reason,
	}
}

// retire rests a pending record whose retries have all been spent.
func (n *Notifier) retire(convID, offerID string, rec store.Delivery, now time.Time) {
	reason := fmt.Sprintf("the ladder of %d retries ran out after %d attempts", n.Attempts, rec.Attempts)
	if werr := n.write(convID, offerID, func(d *store.Delivery) {
		d.Status = StatusHeld
		d.UpdatedAt = now
		d.LastError = reason
	}); werr != nil {
		n.warnf("record the delivery of offer %s in conversation %s: %v", offerID, convID, werr)
		return
	}
	n.warnf("delivery of offer %s in conversation %s held: %s", offerID, convID, reason)
}

// write applies one mutation to the offer's delivery record through the store's
// atomic meta write. The record is read inside the update, so a supersede or
// another writer's change is seen rather than overwritten whole.
func (n *Notifier) write(convID, offerID string, fn func(*store.Delivery)) error {
	return n.Store.UpdateMeta(convID, func(m *store.Meta) error {
		if m.Deliveries == nil {
			m.Deliveries = make(map[string]store.Delivery)
		}
		d := m.Deliveries[offerID]
		fn(&d)
		m.Deliveries[offerID] = d
		return nil
	})
}

// answerBody is the delivery request's body: what was offered, which button was
// pressed, its name as the person saw it, and when.
type answerBody struct {
	OfferID        string    `json:"offer_id"`
	ConversationID string    `json:"conversation_id"`
	OptionID       string    `json:"option_id"`
	OptionName     string    `json:"option_name"`
	AnsweredAt     time.Time `json:"answered_at"`
}

// post makes the one request. Every failure — a refused connection, a timeout, a
// 500 with a page behind it — comes back as an error naming the URL and what the
// source answered, and lands in the record's last_error after sanitising.
func (n *Notifier) post(ctx context.Context, deliverTo, convID, offerID string, answer *store.Entry) error {
	body, err := json.Marshal(answerBody{
		OfferID:        offerID,
		ConversationID: convID,
		OptionID:       answer.OptionID,
		OptionName:     answer.Content,
		AnsweredAt:     answer.TS,
	})
	if err != nil {
		return fmt.Errorf("encode the answer to offer %s: %w", offerID, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deliverTo, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("deliver offer %s to %s: %w", offerID, deliverTo, err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Every attempt, the first included, names the offer as the idempotency key:
	// a retry after a response lost on the way back can reach the source twice,
	// and the key is how the source recognises the second visit as the first
	// answer.
	req.Header.Set("Idempotency-Key", offerID)

	resp, err := n.client().Do(req)
	if err != nil {
		return fmt.Errorf("deliver offer %s to %s: %w", offerID, deliverTo, err)
	}
	defer resp.Body.Close()
	preview, _ := io.ReadAll(io.LimitReader(resp.Body, 512))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("deliver offer %s to %s: status %d%s", offerID, deliverTo, resp.StatusCode, tail(preview))
	}
	return nil
}

// tail is a source's answer body for an error line: trimmed, capped, and said
// with a leading space so it can be appended straight onto the status.
func tail(b []byte) string {
	s := strings.TrimSpace(string(b))
	if s == "" {
		return ""
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return ": " + s
}

// offerAndAnswer finds the offer entry and the answer entry for one offer id.
// Either can be nil; the caller says which absence is which.
func offerAndAnswer(entries []store.Entry, offerID string) (offer, answer *store.Entry) {
	for i, e := range entries {
		switch {
		case e.Role == store.RoleChoice && e.OfferID == offerID:
			offer = &entries[i]
		case e.AnswerTo == offerID:
			answer = &entries[i]
		}
	}
	return offer, answer
}

// outcomeOf is the record as it stands, with no attempt made by this call.
func outcomeOf(convID, offerID string, rec store.Delivery) Outcome {
	return Outcome{
		OfferID:        offerID,
		ConversationID: convID,
		Status:         rec.Status,
		Attempts:       rec.Attempts,
		LastError:      rec.LastError,
	}
}

// sanitize keeps last_error something the store will hold: a meta whose text JSON
// cannot encode is refused, and a source's error body is whatever its broken
// endpoint answered with. It is also capped, because a 500 with an HTML page
// behind it is a page nobody reads off a meta file.
func sanitize(s string) string {
	if len(s) > maxErrBytes {
		s = s[:maxErrBytes]
	}
	return strings.ToValidUTF8(s, "")
}
