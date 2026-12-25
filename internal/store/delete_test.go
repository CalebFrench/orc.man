// Deleting conversations. Delete removes a conversation for good: its directory,
// with its log and its meta inside it, gone under the conversation's own lock, and
// the Store's map entry with it. These are the promises that fall out of that shape:
// nothing survives the removal (the id reads as one never created), nothing else is
// touched (siblings, and the files beside the conversations directory — the data
// dir's own lock lives there, and Delete has no business reaching that far), a bad id
// is refused before the filesystem is named, and the lock is handed back: a second
// Delete, or a fresh conversation after one death, works as if nothing was used.

package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDeleteRemovesTheWholeConversation(t *testing.T) {
	st, root := newStore(t)
	gone := mustCreate(t, st, "doomed")
	keep := mustCreate(t, st, "survivor")
	mustAppend(t, st, gone.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "say something"})
	mustAppend(t, st, keep.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "and keep it"})

	// The layout the ticket says goes as one: log.jsonl and meta.json inside the
	// conversation's own directory, and the conversation directory with them.
	if _, err := os.Stat(logPath(root, gone.ID)); err != nil {
		t.Fatalf("the log should be there before the delete: %v", err)
	}
	before := listOrder(t, st)
	if len(before) != 2 {
		t.Fatalf("two conversations before the delete, got %v", before)
	}

	if err := st.Delete(gone.ID); err != nil {
		t.Fatalf("Delete(%s): %v", gone.ID, err)
	}

	if _, err := os.Stat(convPath(root, gone.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the conversation directory still exists after Delete: stat = %v", err)
	}
	for _, p := range []string{logPath(root, gone.ID), metaPath(root, gone.ID)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists after Delete: stat = %v", p, err)
		}
	}

	// A second List sees the difference, and the survivor is untouched.
	after := listOrder(t, st)
	if len(after) != 1 || after[0] != keep.ID {
		t.Errorf("List after the delete = %v, want just the survivor %s", after, keep.ID)
	}
	// The reading rule: every method answers the deleted id the way it answers an
	// id never created.
	if _, err := st.GetMeta(gone.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetMeta after Delete = %v, want ErrNotFound", err)
	}
	if _, err := st.Read(gone.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read after Delete = %v, want ErrNotFound", err)
	}
	if _, err := st.Append(gone.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "posthumous"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Append after Delete = %v, want ErrNotFound", err)
	}
	if err := st.UpdateMeta(gone.ID, func(*Meta) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateMeta after Delete = %v, want ErrNotFound", err)
	}
	if err := st.Delete(gone.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second Delete = %v, want ErrNotFound", err)
	}

	// A restart reports what the running store reported: no trace to come back.
	restarted := New(root)
	got, err := restarted.List()
	if err != nil {
		t.Fatalf("List after restart: %v", err)
	}
	if len(got.Metas) != 1 || got.Metas[0].ID != keep.ID || len(got.Damaged) != 0 {
		t.Errorf("List after restart = %+v, want only %s and no damage", got.Metas, keep.ID)
	}
}

// TestDeleteLeavesNoStateBehind is the second half of "for good": the
// Store's own map goes with the directory, so no lock, counter or answered mark for
// a dead id sits in memory for the life of the process, and the working create →
// read → create-again cycle around a deletion just works.
func TestDeleteLeavesNoStateBehind(t *testing.T) {
	st, _ := newStore(t)
	gone := mustCreate(t, st, "doomed")
	mustAppend(t, st, gone.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "one"})

	if err := st.Delete(gone.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	st.mu.Lock()
	_, held := st.convs[gone.ID]
	st.mu.Unlock()
	if held {
		t.Error("the lock map still carries the deleted conversation; Delete is supposed to forget it")
	}

	// And the surface is in no way damaged by what ran through it before: create
	// again, read again, delete again.
	again := mustCreate(t, st, "second birth")
	mustAppend(t, st, again.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "two"})
	if entries := readAll(t, st, again.ID); len(entries) != 1 || entries[0].Seq != 0 {
		t.Errorf("the conversation after the delete does not read as a fresh one: %+v", entries)
	}
	if err := st.Delete(again.ID); err != nil {
		t.Fatalf("Delete of the second conversation: %v", err)
	}
	if order := listOrder(t, st); len(order) != 0 {
		t.Errorf("List after both deletes = %v, want empty", order)
	}
}

// TestDeleteRefusesIDsBeforeTouchingDisk keeps the removal inside the store root:
// the id's shape is checked by the store's own checkID, and a refusal leaves every
// byte where it was.
func TestDeleteRefusesIDsBeforeTouchingDisk(t *testing.T) {
	st, root := newStore(t)
	keep := mustCreate(t, st, "survivor")

	for _, bad := range []string{
		"", "..", ".", "a/b", `a\b`, "../evil", "A", "x y", "x!", strings.Repeat("a", 65),
	} {
		if err := st.Delete(bad); !errors.Is(err, ErrInvalidID) {
			t.Errorf("Delete(%q) = %v, want ErrInvalidID", bad, err)
		}
	}

	// The traversal attempt in particular removed nothing: the store's root and the
	// survivor are exactly where they were.
	if _, err := os.Stat(filepath.Join(root, "conversations")); err != nil {
		t.Errorf("the conversations directory should still exist: %v", err)
	}
	if order := listOrder(t, st); len(order) != 1 || order[0] != keep.ID {
		t.Errorf("the survivor did not survive the refused deletes: %v", order)
	}
}

// TestDeleteTouchesNothingBesideIt is the data dir's own lock file's insurance:
// it sits in the data dir root, a directory above the store's root, and the whole
// removal happens one level below. A sibling conversation's files are asserted
// byte-identical, so a delete that rewrote a neighbour fails here too.
func TestDeleteTouchesNothingBesideIt(t *testing.T) {
	st, root := newStore(t)
	gone := mustCreate(t, st, "doomed")
	keep := mustCreate(t, st, "survivor")
	mustAppend(t, st, keep.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "not me"})

	lockFile := filepath.Join(root, "orc.man.lock")
	if err := os.WriteFile(lockFile, []byte("pid 1\n"), 0o600); err != nil {
		t.Fatalf("write the data dir lock file: %v", err)
	}
	metaBytes := fileBytes(t, metaPath(root, keep.ID))
	logBytesBefore := fileBytes(t, logPath(root, keep.ID))

	if err := st.Delete(gone.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	lockBytes, err := os.ReadFile(lockFile)
	if err != nil {
		t.Fatalf("the data dir lock file did not survive the delete: %v", err)
	}
	if string(lockBytes) != "pid 1\n" {
		t.Errorf("the data dir lock file changed: %q", lockBytes)
	}
	if got := fileBytes(t, metaPath(root, keep.ID)); string(got) != string(metaBytes) {
		t.Error("the survivor's meta.json changed under the delete")
	}
	if got := fileBytes(t, logPath(root, keep.ID)); string(got) != string(logBytesBefore) {
		t.Error("the survivor's log.jsonl changed under the delete")
	}
}

// TestDeleteADamagedConversationStillWorks is the escape hatch: a conversation whose
// meta will not decode is exactly the kind a person wants gone, and removing it does
// not first require reading it.
func TestDeleteADamagedConversationStillWorks(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "broken")
	if err := os.WriteFile(metaPath(root, m.ID), []byte("{ not json"), 0o600); err != nil {
		t.Fatalf("damage the meta: %v", err)
	}

	if err := st.Delete(m.ID); err != nil {
		t.Fatalf("Delete of a damaged conversation: %v", err)
	}
	if _, err := os.Stat(convPath(root, m.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the damaged conversation's directory survived its delete: %v", err)
	}
	if order := listOrder(t, st); len(order) != 0 {
		t.Errorf("List after deleting the damaged conversation = %v, want empty", order)
	}
}

// TestDeleteRacesWritesAndLeavesNoHalfState is the store's share of "a post either
// lands fully before the delete or is refused, never half-written": the removal is
// one RemoveAll under the conversation's own lock, so an append that held the lock
// first finished in full, and one that came after meets no conversation at all.
// Nothing in between is a possible outcome, and nothing panics: the loser reads its
// own failure, not a torn directory.
func TestDeleteRacesWritesAndLeavesNoHalfState(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "raced")

	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.Append(m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "in flight"})
			errs <- err
		}()
	}
	if err := st.Delete(m.ID); err != nil {
		t.Fatalf("Delete during the writes: %v", err)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("a racing Append failed with %v, want success or ErrNotFound", err)
		}
	}
	if _, err := os.Stat(convPath(root, m.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the conversation survived its delete: %v", err)
	}
	// Whatever won before the removal is gone with it: the id reads as never created.
	if _, err := st.Read(m.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read after the delete-and-race = %v, want ErrNotFound", err)
	}
}

// TestDanglingCompactionPointersOutliveTheOtherHalf is the lineage rule: meta keeps
// continues and continued_by as plain strings, and storage never chases them. When
// one end of the pair is deleted, the other stays a conversation like any other —
// listable, readable, deletable — and compaction's own rules about a conversation
// that already has a child still answer about a child nobody can find.
func TestDanglingCompactionPointersOutliveTheOtherHalf(t *testing.T) {
	st, _ := newStore(t)

	parent, err := st.Create(NewConversation{Title: "parent", Owner: AuthorApp})
	if err != nil {
		t.Fatalf("Create parent: %v", err)
	}
	child, err := st.Create(NewConversation{Title: "child", Owner: AuthorApp, Continues: parent.ID})
	if err != nil {
		t.Fatalf("Create child: %v", err)
	}
	if err := st.UpdateMeta(parent.ID, func(m *Meta) error {
		m.ContinuedBy = child.ID
		return nil
	}); err != nil {
		t.Fatalf("record continued_by: %v", err)
	}

	// Delete the child: the parent keeps a continued_by that names nothing, and is
	// still itself.
	if err := st.Delete(child.ID); err != nil {
		t.Fatalf("Delete child: %v", err)
	}
	m, err := st.GetMeta(parent.ID)
	if err != nil {
		t.Fatalf("GetMeta of the parent with a dangling continued_by: %v", err)
	}
	if m.ContinuedBy != child.ID {
		t.Errorf("the parent's continued_by should stand as written, got %q", m.ContinuedBy)
	}
	got, err := st.List()
	if err != nil || len(got.Metas) != 1 || got.Metas[0].ID != parent.ID || len(got.Damaged) != 0 {
		t.Errorf("List with a dangling pointer = %+v (%v), want just the parent, no damage", got.Metas, err)
	}

	// Delete the parent too: the child's continues named it, and the child was
	// deleted with it — and a grandchild may still be opened naming a conversation
	// that no longer exists, which storage neither checks nor can check.
	if err := st.Delete(parent.ID); err != nil {
		t.Fatalf("Delete parent: %v", err)
	}
	orphan, err := st.Create(NewConversation{Title: "orphan", Owner: AuthorApp, Continues: "xxxxxxxxxx"})
	if err != nil {
		t.Fatalf("Create pointing at a deleted conversation: %v", err)
	}
	if om, err := st.GetMeta(orphan.ID); err != nil || om.Continues != "xxxxxxxxxx" {
		t.Errorf("the conversation naming a deleted parent reads %v, %v", om, err)
	}
}
