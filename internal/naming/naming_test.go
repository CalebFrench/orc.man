package naming

import (
	"regexp"
	"strings"
	"testing"
)

// nameShape is the whole of the promise a name makes: three lowercase ASCII
// words, single-space separated — which also rules out a leading or trailing
// space and a double space, since the anchors admit nothing else around the
// words and their two separators.
var nameShape = regexp.MustCompile(`^[a-z]+ [a-z]+ [a-z]+$`)

// TestNameShape draws Name many times and checks only its shape and its
// provenance — never a particular name, which would break the moment the
// lists are edited or the entropy source produces what it always produces:
// something else.
//
// It pins the three counts the file's comment states, so the stated size of
// the space cannot drift from the lists that hold it, and it requires many
// distinct names across the draws: a generator stuck on one name has the
// right shape for its first draw and is exactly the bug this test is here to
// catch. (A stuck generator is a certainty failure over 500 draws of an
// 884,736-name space; the flake risk of the distinctness check is the risk
// that crypto/rand repeats 500 draws identically, which is not a thing.)
func TestNameShape(t *testing.T) {
	if len(creatures) != 96 || len(objects) != 96 || len(places) != 96 {
		t.Fatalf("list sizes = (%d, %d, %d), want (96, 96, 96): update the comment with the edit",
			len(creatures), len(objects), len(places))
	}
	for i, list := range [][]string{creatures, objects, places} {
		for _, w := range list {
			if !regexp.MustCompile(`^[a-z]+$`).MatchString(w) {
				t.Errorf("list %d holds %q, want lowercase ASCII letters only", i, w)
			}
		}
	}

	const draws = 500
	seen := map[string]bool{}
	for range draws {
		name := Name()
		if !nameShape.MatchString(name) {
			t.Fatalf("Name() = %q, want three lowercase words separated by single spaces", name)
		}
		if strings.TrimSpace(name) != name {
			t.Fatalf("Name() = %q, want no leading or trailing space", name)
		}
		words := strings.Split(name, " ")
		if len(words) != 3 {
			t.Fatalf("Name() = %q has %d words, want 3", name, len(words))
		}
		if !contains(creatures, words[0]) || !contains(objects, words[1]) || !contains(places, words[2]) {
			t.Fatalf("Name() = %q, want one word from each list in order", name)
		}
		seen[name] = true
	}
	if len(seen) < 2 {
		t.Errorf("%d draws produced %d distinct name(s); a name that never changes is not a name",
			draws, len(seen))
	}
}

// TestRepeatsAreAcceptedNotSearchedAway pins the one thing a name generator
// must never grow: a loop hunting for an unused name. The lists here hold one
// word each, so two draws cannot help but repeat — and the code's answer had
// better be the repeat itself. The id is the key, the UI opens by id, and the
// name is a label nothing looks up, so two conversations called the same is
// the same harmless fact as two people with the same name.
func TestRepeatsAreAcceptedNotSearchedAway(t *testing.T) {
	tiny := []string{"one-word"}
	first := nameFrom(tiny, tiny, tiny)
	second := nameFrom(tiny, tiny, tiny)
	if first != "one-word one-word one-word" || second != first {
		t.Errorf("draws = (%q, %q), want the same name twice: %q", first, second, "one-word one-word one-word")
	}
}

// TestPicksCoverTheList draws each list many times and requires every entry
// to show up: a pick that can only reach part of a list is a smaller space
// than the comment states, and a rejection bound typed wrong does exactly
// that.
func TestPicksCoverTheList(t *testing.T) {
	for i, list := range [][]string{creatures, objects, places} {
		got := map[string]bool{}
		for range 20000 {
			got[pick(list)] = true
		}
		if len(got) != len(list) {
			t.Errorf("list %d: %d of %d words were drawn in 20000 tries", i, len(got), len(list))
		}
	}
}

func contains(list []string, w string) bool {
	for _, e := range list {
		if e == w {
			return true
		}
	}
	return false
}
