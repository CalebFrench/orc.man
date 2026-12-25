package config

import (
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Attempts is delivery.attempts: how many times an answered offer is retried back at
// its source after the immediate first attempt. The file writes a whole number, and
// internal/delivery counts the ladder from it.
//
// It is a small struct rather than an int because of one collision. Every other key of
// this loader treats a written zero as no value at all and leaves the default standing,
// and every other key can afford to: the zero it accepts means nothing, no timeout, no
// working window. Here zero means something. `attempts: 0` is one immediate try and
// then `held` — a deployment saying it would rather look at a failed delivery than have
// the loop chase it — and a key a document never mentioned leaves its struct field at
// zero too, so an int cannot tell the two apart. Keeping the fact that somebody wrote
// the key beside the count does, and it costs no pointer: the pair is comparable, which
// is what mergeFile's `f == Config{}` needs and what the tests' `got != want` needs.
//
// An int would have cost more than the ambiguity. mergeFile refuses a later document
// that sets nothing by comparing it against the zero Config, and a file whose whole
// content was `delivery: {attempts: 0}` — the one file that says something interesting
// about this key — would have compared equal to it and been refused as an empty one.
//
// The bounds are not this type's business either. How long a doubling ladder may run is
// internal/delivery's to know and serve's to refuse at startup, naming the key and the
// value, the way a compaction.method nobody wrote is refused; this package names
// settings and does not decide which of them are legal. The one thing refused here is a
// value that is not a count at all — text, a fraction, a negative — because a negative
// arriving as a number would be a count nobody can act on, and a file that wrote `-1`
// should hear about it rather than have the default stand in place of what it said.
type Attempts struct {
	retries int
	written bool
}

// AttemptsOf is the value for a count spelled the way a person spells it: the retries
// after the immediate first attempt, 0 included. It is what a wiring assembled in code
// uses, so nobody has to remember that the zero of this type means "not written" and
// not "no retries".
func AttemptsOf(retries int) Attempts { return Attempts{retries: retries, written: true} }

// Written reports whether a document — or a wiring — named the count at all.
func (a Attempts) Written() bool { return a.written }

// Retries is the count as written, and the number the ladder runs on. It means
// nothing unless Written says the key was named; RetriesOrDefault is the one to wire.
func (a Attempts) Retries() int { return a.retries }

// RetriesOrDefault is the count a wiring runs with: the one that was named, or
// DefaultDeliveryAttempts when no document named the key. This is what main hands the
// notifier, and it is the only place the default is applied twice — a Config built in
// code that says nothing about deliveries gets the seven-attempt ladder, and one that
// wrote `attempts: 0` gets one attempt.
func (a Attempts) RetriesOrDefault() int {
	if !a.written {
		return DefaultDeliveryAttempts
	}
	return a.retries
}

// String renders the count, or the word for its absence, which is what a log line
// wants: the difference between "unset" and "0" is the difference between six retries
// and none.
func (a Attempts) String() string {
	if !a.written {
		return "unset"
	}
	return strconv.Itoa(a.retries)
}

// UnmarshalYAML reads null (unset, which leaves the default standing) or a whole
// number of retries. Anything else is named, because the difference between "no
// retries" and "the default six" is a delivery someone is going to wait for.
//
// The key is spelled out for the reason duration.go spells its own out: yaml's error
// for a scalar it cannot place names the type and not the setting.
func (a *Attempts) UnmarshalYAML(n *yaml.Node) error {
	if n.Tag == "!!null" {
		*a = Attempts{}
		return nil
	}

	v := strings.TrimSpace(n.Value)
	// 32 bits rather than the platform's: the count is a number of retries and not a
	// quantity to do arithmetic in, and it keeps the range a person can write inside
	// what a message can quote back at them.
	count, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return fmt.Errorf("delivery.attempts: %q is not a count of retries: write a whole number, 0 for one immediate attempt and nothing after it", n.Value)
	}
	if count < 0 {
		return fmt.Errorf("delivery.attempts: %d is not a count of retries: the ladder counts up from 0, which is one immediate attempt and then held", count)
	}
	*a = AttemptsOf(int(count))
	return nil
}

// MarshalYAML writes the count, or nothing at all for one that was never named, so a
// config a program writes out reads the same as one a person writes.
func (a Attempts) MarshalYAML() (any, error) {
	if !a.written {
		return nil, nil
	}
	return a.retries, nil
}
