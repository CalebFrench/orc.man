// The two orc.ai keys as a file meets them: read like any other pair, and
// the one key shape that must never load — a token written into the file
// itself — refused before the rest of the document is decoded, with the
// error pointing at the key that does work.

package config

import (
	"strings"
	"testing"
)

func TestOrcAIKeysArriveFromTheFile(t *testing.T) {
	clearEnv(t)

	path := writeConfig(t, "orcai:\n  base_url: https://orc.ai/mcp\n  token_file: /etc/orc.man/orcai.token\n")
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.OrcAI.BaseURL != "https://orc.ai/mcp" || got.OrcAI.TokenFile != "/etc/orc.man/orcai.token" {
		t.Errorf("OrcAI = %+v, want the file's base_url and token_file", got.OrcAI)
	}
}

func TestOrcAIDefaultsToUnconfigured(t *testing.T) {
	clearEnv(t)

	got, err := Load(writeConfig(t, "server:\n  listen: 127.0.0.1:8090\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.OrcAI.BaseURL != "" || got.OrcAI.TokenFile != "" {
		t.Errorf("OrcAI = %+v without an orcai section; empty means orc.ai not configured "+
			"and must arrive as empty rather than refused", got.OrcAI)
	}
}

// A token in the config file is the mistake this loader refuses by shape, not
// by unknown-key: `orcai.token` is a key whose entire meaning is a secret,
// this repo's config is committed, and a server that would read it is a
// server whose tokens end up in git. The refusal names the offending key and
// points at the one that works — and it holds however the key is written.
func TestOrcAITokenInTheClearIsRefused(t *testing.T) {
	clearEnv(t)

	bodies := map[string]string{
		"plain":                     "orcai:\n  token: hunter2\n",
		"beside the key that works": "orcai:\n  base_url: https://orc.ai/mcp\n  token_file: /etc/orc.man/orcai.token\n  token: hunter2\n",
		"quoted":                    "orcai:\n  \"token\": hunter2\n",
		"empty":                     "orcai:\n  token: \"\"\n",
		"null":                      "orcai:\n  token:\n",
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, body))
			if err == nil {
				t.Fatalf("Load of %q succeeded; want the clear-token refusal", body)
			}
			msg := err.Error()
			for _, want := range []string{"orcai.token", "in the clear", "0600", "orcai.token_file"} {
				if !strings.Contains(msg, want) {
					t.Errorf("refusal %q does not carry %q", msg, want)
				}
			}
		})
	}
}

// An orcai key nobody wrote is refused like a key in any other section —
// including one that differs from the token refusal by a letter: the
// clear-token refusal fires on `token` exactly, and `tokenn` meets the fate
// of every key this loader does not know.
func TestOrcAIUnknownKeyIsNamed(t *testing.T) {
	clearEnv(t)

	for body, key := range map[string]string{
		"orcai:\n  baseurl: https://orc.ai/mcp\n": "baseurl",
		"orcai:\n  tokken_file: /tmp/t\n":         "tokken_file",
	} {
		_, err := Load(writeConfig(t, body))
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("Load of %q = %v, want an error naming %q", body, err, key)
		}
	}
}
