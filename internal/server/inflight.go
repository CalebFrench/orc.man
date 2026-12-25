// The in-flight record behind DELETE /v1/conversations/{id}: which conversations have
// a model turn running, and which one a delete holds.
//
// The message path has always known, in its own frame, that a turn is running — the
// handler sits inside one from the model call to the last append. What it never had
// was a way to say so to anybody else, and a delete handler that cannot ask that
// question can RemoveAll a conversation while its answer is still on the wire. This
// file is the answer: a count per conversation with a turn, and a hold per conversation
// being deleted, checked at both ends — a turn refuses to start on a conversation a
// delete holds, a delete refuses to run on a conversation with a turn.
//
// It is deliberately narrow. It covers model turns, the long window; every store write
// is already atomic against a delete through the store's own per-conversation lock, so
// a short one — an answer, a source event's append — either finished before the
// removal or comes back ErrNotFound after it, and the conversation is whole or gone in
// both cases, never half.

package server

import "sync"

// convHolds is the two marks, guarded by one mutex. Both maps only ever hold ids with
// something in flight: a count reaches zero, a hold is released, and the entry goes
// away with it. Nothing here persists, and nothing here is consulted by any path that
// does not ask about deletion.
type convHolds struct {
	mu     sync.Mutex
	turns  map[string]int
	delete map[string]bool
}

// beginTurn marks one model turn for id as running and reports whether it may run at
// all — false when a delete holds the conversation, in which case the caller must not
// touch it. The caller pairs it with endTurn.
func (h *convHolds) beginTurn(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.delete[id] {
		return false
	}
	if h.turns == nil {
		h.turns = make(map[string]int)
	}
	h.turns[id]++
	return true
}

// endTurn drops one turn's mark. It is only ever called for an id whose beginTurn
// returned true, so a count cannot go below zero; a missing entry means the last turn
// already left, and there is nothing to drop.
func (h *convHolds) endTurn(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := h.turns[id]; n <= 1 {
		delete(h.turns, id)
		return
	}
	h.turns[id]--
}

// claimDelete takes the delete hold on id and reports whether the conversation is
// free to delete. Refused is reason, in words for a person: what holds the
// conversation now, which the 409 says back. A held delete is refused too — two
// DELETEs racing are one deletion and one early answer, not two removals.
func (h *convHolds) claimDelete(id string) (reason string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turns[id] > 0 {
		return "a model turn is still running in it", false
	}
	if h.delete[id] {
		return "a delete of it is already running", false
	}
	if h.delete == nil {
		h.delete = make(map[string]bool)
	}
	h.delete[id] = true
	return "", true
}

// endDelete releases the hold. Pair with claimDelete, on the ok path only.
func (h *convHolds) endDelete(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.delete, id)
}
