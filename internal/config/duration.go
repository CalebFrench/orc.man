package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a timeout written the way a person writes one in a config file:
// `"45s"`, `2m30s`, or a bare number of seconds. It is an int64 of
// time.Duration, so Config stays comparable the way mergeFile needs it to be.
//
// A bare number is seconds because `timeout: 90` means ninety seconds to everyone
// who writes it, and `90ns` is a timeout nobody means. A string is Go's duration
// syntax, since that is what the value ends up being.
//
// A zero Duration is an unset one, which is how every other field of this config
// treats zero: the merge leaves it alone and the default stands. Writing `0` for a
// timeout therefore does not buy an unlimited wait — the way to wait longer is to
// write a longer number, and a timeout of zero never reaches a model call.
type Duration time.Duration

// String renders the duration the way Go spells it, which is what a log line or
// a health reply wants.
func (d Duration) String() string { return time.Duration(d).String() }

// Std returns the value as a time.Duration for the net/http side of the wiring.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// UnmarshalYAML reads null (unset, which leaves the default standing), a number
// of seconds, or a Go duration string. Anything else is named: a timeout that
// quietly became zero is a call that never times out, and the person who wrote
// `timeout: 90secs` should hear about it now rather than in a hung request.
//
// The key is spelled out because yaml's own error for a scalar it cannot place is
// "cannot unmarshal !!str `90secs` into config.Duration", which names the type
// and not the setting.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Tag == "!!null" {
		*d = 0
		return nil
	}

	v := strings.TrimSpace(n.Value)
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		*d = Duration(time.Duration(secs * float64(time.Second)))
		return nil
	}
	parsed, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("model.timeout: %q is not a timeout: write a duration like \"45s\" or \"1m30s\", "+
			"or a number of seconds", n.Value)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML writes the duration in Go's syntax, so a config written out by a
// program reads the same as one a person writes.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }
