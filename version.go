package main

import (
	"fmt"
	"io"
)

// devStamp is what an unstamped build says. It is the value of both stamp variables
// below, so a plain `go build ./...`, a `go test` binary and a `go run` all answer
// the same word, and `scripts/install` refuses exactly that word.
//
// The alternative — leaving the zero values empty, or stamping "latest", or letting
// the build script guess from a date — is a binary that claims something it does not
// know. `dev` is the only honest answer for a tree nobody stamped.
const devStamp = "dev"

// commit and buildTime are stamped in at link time, by scripts/build and by the
// image's `go build` line:
//
//	-ldflags "-X main.commit=$(git describe --always --dirty) -X main.buildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
//
// They are read by versionLine, which `orc.man version` prints and the server logs as
// it comes up, and they are written by nothing at run time. The linker drops a
// stamped variable nobody reads and the `-X` then succeeds quietly, so the proof that
// a stamp arrived is never the build's exit status: it is running the binary and
// reading the line back. That is what the tests in version_test.go do — one built by
// scripts/build, one built by the Dockerfile's own line — and it is why both variables
// are read here rather than printed from a copy of the stamp kept somewhere else.
var (
	commit    = devStamp
	buildTime = devStamp
)

// versionUsage is the third thing orc.man does with an argument, quoted into the
// refusal that a fourth one gets.
const versionUsage = "orc.man version (prints the commit and the build time stamped in at link time, " +
	"or dev for both when nothing stamped them)"

// versionLine is the answer to "which build is this" in one line, and the one place
// its shape is written: `orc.man version` prints it, and the server logs it as it
// comes up, so a log and a `version` of the running binary agree by construction.
//
// The two labels are there because the line has to survive being read out of a log
// among other words: `commit=0d2e1ab-dirty built=2026-12-29T04:37:11Z` is greppable
// for either half, and `git describe --always --dirty` puts a `-dirty` on the commit
// so a build of a tree that differed from its commit says so.
func versionLine() string {
	return "commit=" + stamped(commit) + " built=" + stamped(buildTime)
}

// stamped reads an empty stamp as the dev stamp. `-X main.commit=` — a build arg
// declared but left unset — writes an empty string, and an empty answer to "which
// commit" reads like a bug in this program where `dev` reads like the truth about the
// build. Anything else is passed through untouched.
func stamped(value string) string {
	if value == "" {
		return devStamp
	}
	return value
}

// versionCommand is `orc.man version`: the line, once, and nothing else. Nothing about a
// deployment is read to produce it — no config, no data dir, no socket, no lock — so it answers
// beside a running server (`docker exec orc.man /orc.man version`), and it answers about one that
// is not running, which is the case the log line cannot cover: a container mounted with a config
// this build does not recognise dies before it has logged anything, and `docker exec` needs a
// live container to talk to. The way to ask an exited one is to override the entrypoint —
// `docker run --rm --entrypoint /orc.man <image> version` — and what makes that answer is that
// this command reads no config at all, so the mounted file that is the broken part has nothing
// left to refuse on.
//
// It writes to the stdout handed in, the way `token` and `passwd` do: the line is the
// command's whole product, and a test of "exactly one line, shaped like this" has to see
// the printing rather than scrape it off a log.
func versionCommand(out io.Writer) error {
	_, err := fmt.Fprintln(out, versionLine())
	return err
}
