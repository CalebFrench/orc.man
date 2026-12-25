// Reading one client address out of a forwarded header. The throttle keys on
// this, so the shapes matter the way a lock's tumblers do: RFC 7239 spells a
// client `For="[2001:db8:cafe::1]:4711"`, and an address that keeps its
// ephemeral port is a new throttle entry per connection — the limit then
// counts nothing. net.SplitHostPort understands the bracketed form only with
// the brackets on, so the split has to run before the brackets come off.

package server

import "testing"

func TestNormalizeForwardedAddr(t *testing.T) {
	cases := []struct{ in, want string }{
		// RFC 7239's own example, quoted or not.
		{`[2001:db8:cafe::1]:4711`, "2001:db8:cafe::1"},
		{`"[2001:db8:cafe::1]:4711"`, "2001:db8:cafe::1"},
		// Bracketed without a port, bare v6, IPv4 with and without a port.
		{`[::1]`, "::1"},
		{`::1`, "::1"},
		{`203.0.113.9:41234`, "203.0.113.9"},
		{`203.0.113.9`, "203.0.113.9"},
		// Case and whitespace are spelling, not identity.
		{` 2001:DB8::1 `, "2001:db8::1"},
		{` "[Example.COM]:8080"`, "example.com"},
		// RFC 7239's lost address is absent, so the caller falls back to
		// RemoteAddr instead of merging every such client into one entry.
		{`unknown`, ""},
		{`"unknown"`, ""},
		{``, ""},
	}
	for _, c := range cases {
		if got := normalizeForwardedAddr(c.in); got != c.want {
			t.Errorf("normalizeForwardedAddr(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFirstForwardedValueIsTheFirstElement(t *testing.T) {
	cases := []struct{ in, want string }{
		{`203.0.113.9:1, 203.0.113.8`, "203.0.113.9:1"},
		{`"[2001:db8::1]:4711", [::1]`, "[2001:db8::1]:4711"},
		{`HTTPS`, "https"},
		{` for="[2001:db8::1]:4711";proto=https`, `for="[2001:db8::1]:4711";proto=https`},
		{`unknown, 203.0.113.9`, ""},
		{``, ""},
	}
	for _, c := range cases {
		if got := firstForwardedValue(c.in); got != c.want {
			t.Errorf("firstForwardedValue(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
