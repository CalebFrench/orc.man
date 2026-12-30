// version_test.go is about the stamp, and none of it is provable by compiling.
//
// `-X main.commit=...` into a variable the linker decides nobody reads succeeds. So does
// a typo in the variable's name. The only evidence that a stamp arrived is the running
// file's own answer, so these tests build, run and read: one binary from scripts/build,
// one from a plain `go build` (which must say `dev`, because nothing stamped it), and —
// in dockerfile_test.go — one from the Dockerfile's own link line, given build args.
//
// What they hold:
//
//   - `orc.man version`'s output shape, its `dev` default, and that it opens nothing
//   - the same line in the server's log as it comes up, so `docker logs` answers which
//     build was serving without anyone asking the image what tag it was built under
//   - scripts/build stamping a commit this repository has, and failing to a loud `dev`
//     in a tree with no history rather than a quiet one
//   - scripts/install refusing a binary that cannot say what it is
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"orc.man/internal/config"
)

// conversationsPath is the endpoint a started server is ready when it answers. /health
// would answer sooner — it is what -healthcheck asks, and it needs no session — but it
// answers as soon as the listener exists, and what these tests care about after a restart
// is that the store opened and what is in it. The conversation list is the cheapest call
// that proves both, and it is the call they go on to make.
const conversationsPath = "/v1/conversations"

// versionLineShape is `orc.man version`'s whole answer: the two labels and nothing else,
// one line. It is a shape rather than a value because the values belong to whenever the
// test ran; the shape is what the log line and the scripts' greps are built on.
var versionLineShape = regexp.MustCompile(`^commit=\S+ built=\S+$`)

// setStamps stamps the two link-time variables for the duration of one test, the way the
// linker would, and puts back what it found. Tests in this package never run in
// parallel, so writing them is safe here; nothing else in the program writes them.
func setStamps(t *testing.T, toCommit, toBuildTime string) {
	t.Helper()
	wasCommit, wasBuildTime := commit, buildTime
	t.Cleanup(func() { commit, buildTime = wasCommit, wasBuildTime })
	commit, buildTime = toCommit, toBuildTime
}

// TestVersionDefaultsToDev is the criterion that a plain `go build` and a test binary
// claim nothing: this binary was compiled by `go test`, whose link step stamped neither
// variable, so `dev` is the only answer that is true.
//
// If this ever fails because the values are no longer dev, the failure is that
// `go test` was given `-X` flags — which is the build that must not pretend, and the
// reason the assertion is about the test binary rather than about a built one.
func TestVersionDefaultsToDev(t *testing.T) {
	if commit != devStamp || buildTime != devStamp {
		t.Fatalf("the test binary's stamps are commit=%q built=%q, want %q: a `go test` that "+
			"stamps its own binary makes every test below unable to tell a stamped build from "+
			"an unstamped one", commit, buildTime, devStamp)
	}

	var out strings.Builder
	if err := runWithOutput(&out, []string{"version"}); err != nil {
		t.Fatalf("version: %v", err)
	}
	if got, want := strings.TrimSpace(out.String()), "commit=dev built=dev"; got != want {
		t.Errorf("version printed %q, want %q", got, want)
	}
}

// The shape, with a stamp in it: what `git describe --always --dirty` and `date -u`
// produce has to survive into the line unchanged, because the `-dirty` on a commit is
// the difference between "built from 0d2e1ab" and "built from a tree that differs from
// 0d2e1ab" — and that difference is the report.
func TestVersionLineShape(t *testing.T) {
	tests := []struct {
		name      string
		commit    string
		buildTime string
		want      string
	}{
		{
			name:      "a commit and a build time",
			commit:    "0d2e1ab",
			buildTime: "2026-12-29T04:37:11Z",
			want:      "commit=0d2e1ab built=2026-12-29T04:37:11Z",
		},
		{
			name:      "a dirty tree says so",
			commit:    "v1.4-22-g0d2e1ab-dirty",
			buildTime: "2026-12-29T04:37:11Z",
			want:      "commit=v1.4-22-g0d2e1ab-dirty built=2026-12-29T04:37:11Z",
		},
		{
			name:      "nothing stamped",
			commit:    devStamp,
			buildTime: devStamp,
			want:      "commit=dev built=dev",
		},
		{
			// `-X main.commit=` — a build arg declared and left empty — writes an empty
			// string, and an empty answer to "which commit" looks like a bug in this
			// program rather than the truth about the build.
			name:      "an empty stamp reads as dev",
			commit:    "",
			buildTime: "",
			want:      "commit=dev built=dev",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setStamps(t, tc.commit, tc.buildTime)

			var out strings.Builder
			if err := runWithOutput(&out, []string{"version"}); err != nil {
				t.Fatalf("version: %v", err)
			}
			line := strings.TrimSuffix(out.String(), "\n")
			if line != tc.want {
				t.Errorf("version printed %q, want %q", line, tc.want)
			}
			if !versionLineShape.MatchString(line) {
				t.Errorf("version printed %q, which is not %s", line, versionLineShape)
			}
			if strings.Count(out.String(), "\n") != 1 {
				t.Errorf("version printed %q: want one line ending in one newline", out.String())
			}
		})
	}
}

// The log line and the printed line are the same string, by construction: both come from
// versionLine. A change to one is a change to the log a person greps, so the two are
// pinned to each other here rather than each to its own spelling.
func TestVersionLineIsWhatTheCommandPrints(t *testing.T) {
	setStamps(t, "0d2e1ab-dirty", "2026-12-29T04:37:11Z")

	var out strings.Builder
	if err := runWithOutput(&out, []string{"version"}); err != nil {
		t.Fatalf("version: %v", err)
	}
	if got, want := strings.TrimSpace(out.String()), versionLine(); got != want {
		t.Errorf("version printed %q, want versionLine() = %q", got, want)
	}
}

// `version` is the command you reach for when a deployment is not working, so it must not be the
// kind that needs the data dir free. This is the half of that which is about the data dir: the
// command reads no config beyond the defaults, opens no data dir, takes no lock and binds
// nothing, so it answers beside a running server — which is where `docker exec orc.man /orc.man
// version` reaches it. The config half is the test below. Asking about a container that is not
// running at all is docker's side of the job rather than anything asserted here: `docker exec`
// needs a live container, so an exited one is asked with the entrypoint overridden.
func TestVersionOpensNoDataDirAndNoPort(t *testing.T) {
	clearEnv(t)
	cfg := configWith(t, filepath.Join(t.TempDir(), "data"), "127.0.0.1:1")

	var out strings.Builder
	if err := runWithOutput(&out, append(configArgs(t, cfg), "version")); err != nil {
		t.Fatalf("version with a config: %v", err)
	}
	if !versionLineShape.MatchString(strings.TrimSpace(out.String())) {
		t.Errorf("version printed %q, want the stamp line", out.String())
	}
	if entries, err := os.ReadDir(cfg.Server.DataDir); err == nil {
		t.Errorf("version created the data dir %s: %v", cfg.Server.DataDir, entries)
	}
}

// The config half of "answers about a deployment that is not working": a config that will not
// load is one of the common reasons nothing comes up — the mounted file gains a key this build
// does not recognise, and strict parsing stops the server — and whoever is standing at that
// container still wants to know which build it is. So `version` is answered before the
// configuration is read, and this config, which resolveConfig refuses, cannot stop it. That is
// also what makes it reachable on an exited container, where `docker exec` cannot go: the
// entrypoint override — `docker run --rm --entrypoint /orc.man <image> version` — has nothing
// left in it to fail on.
func TestVersionAnswersWhenTheConfigIsTheBrokenPart(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("server:\n  data_directory: /somewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveConfig(cfg, ""); err == nil {
		t.Fatal("this config was supposed to be the unparseable kind, and resolveConfig took it")
	}

	var out strings.Builder
	if err := runWithOutput(&out, []string{"-config", cfg, "version"}); err != nil {
		t.Fatalf("version refused to answer about a deployment whose config is broken: %v", err)
	}
	if line := strings.TrimSpace(out.String()); !versionLineShape.MatchString(line) {
		t.Errorf("version printed %q, want the stamp line", line)
	}
}

// TestVersionUnknownCommandNamesIt is the refusal's other half: a word that is not a
// subcommand still gets every subcommand quoted back at it, version included.
func TestUnknownCommandNamesVersion(t *testing.T) {
	var out strings.Builder
	err := runWithOutput(&out, []string{"versoin"})
	if err == nil {
		t.Fatal("an unknown command was accepted")
	}
	if !strings.Contains(err.Error(), "orc.man version") {
		t.Errorf("refusal %q does not mention `orc.man version`", err)
	}
}

// The line in the log is the acceptance criterion the box is judged on: `docker logs`
// answers which build was serving at the time something went wrong, and the answer is there
// before the data dir is opened and before the port is bound — so a server that came up only
// to refuse a held lock, a taken port or a reachable address with no password still says what
// it was on the way out. A config that never loaded is the one case the log cannot cover; the
// answer there is `orc.man version` asked of the image with its entrypoint overridden, which the
// two tests above pin down. That is why the line is asserted here on the serve path rather than
// in front of the configuration: in front of it, nothing about the log would be true.
//
// Both halves matter, so both are run: the log of a plain `go build` says `dev`, because
// a build nobody stamped must not claim a release it is not; and the log of a build that
// was stamped says the stamp. The second is the one that proves the log is not a hardcoded
// word, and the first is the one that proves the log is not a hardcoded commit either.
func TestServerLogsItsVersionAsItComesUp(t *testing.T) {
	if testing.Short() {
		t.Skip("building and running two servers, and -short means something fast")
	}

	tests := []struct {
		name   string
		flags  []string
		expect string
	}{
		{
			name:   "a plain go build says dev",
			flags:  nil,
			expect: "orc.man commit=dev built=dev",
		},
		{
			name:   "a stamped build says its stamp",
			flags:  []string{"-ldflags", "-X main.commit=0d2e1ab-dirty -X main.buildTime=2026-12-29T04:37:11Z"},
			expect: "orc.man commit=0d2e1ab-dirty built=2026-12-29T04:37:11Z",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin := buildBinary(t, tc.flags...)
			clearEnv(t)

			dir := t.TempDir()
			cfg := configWith(t, filepath.Join(dir, "data"), freeAddr(t))
			p := startBinary(t, bin, cfg.Server.Listen, configArgs(t, cfg), filepath.Join(dir, "server.log"))

			line := p.awaitLog(t, "orc.man commit=")
			if !strings.Contains(line, tc.expect) {
				t.Errorf("the server logged %q, want it to contain %q", line, tc.expect)
			}

			// The same build's `version` and its start line agree, which is the property a
			// reader of a log is relying on when they write a commit into a report.
			if got := runOrcMan(t, bin, "version"); !strings.Contains(line, got) {
				t.Errorf("the start line is %q, which does not carry what `version` says for the "+
					"same build (%q)", line, got)
			}

			p.stop(t)
		})
	}
}

// TestScriptsBuildStampsACommitThisRepositoryHas is the proof the ticket asks for: build
// with the script, run the binary, and fail if the answer is dev — and then fail if the
// commit it answers with is not one this repository has, which is the difference between
// a stamp and a string.
//
// A tree with no history skips, loudly: there is no commit for it to carry, and scripts
// build says so on its way to stamping dev. Everywhere the gate really runs — the agent
// container, which mounts the checkout and installs git — this runs for real.
func TestScriptsBuildStampsACommitThisRepositoryHas(t *testing.T) {
	if testing.Short() {
		t.Skip("running scripts/build, and -short means something fast")
	}
	head := repositoryHead(t)

	out := filepath.Join(t.TempDir(), "orc.man")
	if msg, err := runIn(t, "sh", "./scripts/build", "-o", out); err != nil {
		t.Fatalf("scripts/build: %v\n%s", err, msg)
	}

	line := runOrcMan(t, out, "version")
	if !versionLineShape.MatchString(line) {
		t.Fatalf("the built binary printed %q, want %s", line, versionLineShape)
	}
	// Read back through the line's own labels — `commit=` and `built=`, the second shorter
	// than the variable behind it — because what is under test is the printed line, and a
	// test should read what a person reading a log reads.
	commit, built := stampField(t, line, "commit"), stampField(t, line, "built")

	// The failure this test exists for: a `-X` that reached nothing.
	if commit == devStamp {
		t.Fatalf("the binary built by scripts/build says %q: the stamp did not arrive, or this "+
			"tree's git gave no commit while `git rev-parse` said it would", line)
	}
	if built == devStamp {
		t.Fatalf("the binary built by scripts/build says %q: the build time was not stamped", line)
	}

	// A commit this repository has. `git describe --always --dirty` can report a tag, an
	// abbreviated hash, or either with -dirty on the end, so the -dirty comes off before
	// the object is asked about and the commit is checked rather than the string.
	fromScript := strings.TrimSuffix(commit, "-dirty")
	if msg, err := runIn(t, "git", "cat-file", "-e", fromScript+"^{commit}"); err != nil {
		t.Errorf("the built binary claims commit %q, which this repository has no such object for: %v\n%s",
			commit, err, msg)
	}
	if !strings.HasPrefix(head, fromScript) && !strings.HasPrefix(fromScript, head) {
		t.Errorf("the built binary claims commit %q but HEAD is %q: describe and rev-parse disagree, "+
			"and a reader cannot tell which one the build was of", commit, head)
	}

	// The build time is a moment, not a word: something a report can quote.
	stamped, err := time.Parse(time.RFC3339, built)
	if err != nil {
		t.Errorf("the built binary's build time %q is not an RFC3339 timestamp: %v", built, err)
	} else if y := stamped.Year(); y < 2020 || y > 2100 {
		t.Errorf("the built binary's build time is %q, which is a timestamp about as well as a number is", built)
	}
}

// scripts/build in a tree with no git still builds, and says the word: dev on stderr and
// in the binary. Silence here is the failure mode — a build that quietly produces an
// untraceable file is what the ticket is about.
func TestScriptsBuildSaysDevWhenNothingNamesIt(t *testing.T) {
	if testing.Short() {
		t.Skip("running scripts/build, and -short means something fast")
	}
	// GIT_DIR pointing at nothing is a tree with no history: git answers "not a git
	// repository" to every question, which is what a tarball export, or an image build
	// context that excludes .git, hands the script. The build still succeeds; the word it
	// stamps is the point, and so is the line saying it.
	out := filepath.Join(t.TempDir(), "orc.man")
	msg, err := runInEnv(t, ".", []string{"GIT_DIR=/nonexistent-repository"}, "sh", "./scripts/build", "-o", out)
	if err != nil {
		t.Fatalf("scripts/build with no history to ask: %v\n%s", err, msg)
	}
	if !strings.Contains(string(msg), "commit=dev") {
		t.Errorf("scripts/build said %q: a build that cannot name its commit has to say so, "+
			"not leave it to be discovered at install time", msg)
	}
	if got := runOrcMan(t, out, "version"); !strings.HasPrefix(got, "commit=dev built=") {
		t.Errorf("the unstamped build says %q, want it to start with commit=dev", got)
	}
}

// TestScriptsInstallRefusesAnUnstampedBinary runs the install script against the two
// binaries a person is most likely to hand it — a plain `go build`, which says dev, and
// something that is not orc.man at all — and holds both refusals to the same bar: the
// script fails, says why, and leaves the destination empty.
func TestScriptsInstallRefusesAnUnstampedBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("building binaries to refuse, and -short means something fast")
	}

	t.Run("the plain go build", func(t *testing.T) {
		bin := buildBinary(t)
		dest := t.TempDir()

		msg, err := runIn(t, "sh", "./scripts/install", "-b", bin, "-d", dest)
		if err == nil {
			t.Fatalf("scripts/install installed an unstamped binary (%s)", bin)
		}
		if !strings.Contains(string(msg), "dev") {
			t.Errorf("the refusal says %q: it has to name what it refused, which is the dev stamp", msg)
		}
		assertNothingInstalled(t, dest)
	})

	t.Run("something that is not orc.man", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "orc.man")
		// Executable, and answers `version` by failing: the shape of "I do not know what
		// I am", which is refused for the same reason dev is.
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
			t.Fatalf("write the stand-in: %v", err)
		}
		dest := t.TempDir()

		msg, err := runIn(t, "sh", "./scripts/install", "-b", bin, "-d", dest)
		if err == nil {
			t.Fatal("scripts/install installed a file that answers no version")
		}
		if !strings.Contains(string(msg), "version") {
			t.Errorf("the refusal says %q: it has to say the version question went unanswered", msg)
		}
		assertNothingInstalled(t, dest)
	})
}

// The other side of the refusal: a stamped binary installs, and what lands in the
// destination is the file that answers with that stamp. The stamp is a fixed string here
// rather than the tree's own commit, because this test is about the install script's two
// answers and not about whether this checkout has history.
func TestScriptsInstallInstallsAStampedBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("building a binary to install, and -short means something fast")
	}
	const (
		stampCommit = "0d2e1ab-dirty"
		stampTime   = "2026-12-29T04:37:11Z"
	)
	bin := buildBinary(t, "-ldflags", "-X main.commit="+stampCommit+" -X main.buildTime="+stampTime)
	dest := t.TempDir()

	if msg, err := runIn(t, "sh", "./scripts/install", "-b", bin, "-d", dest); err != nil {
		t.Fatalf("scripts/install refused a stamped binary: %v\n%s", err, msg)
	}
	installed := filepath.Join(dest, "orc.man")
	if got, want := runOrcMan(t, installed, "version"), "commit="+stampCommit+" built="+stampTime; got != want {
		t.Errorf("what was installed says %q, want %q", got, want)
	}
	info, err := os.Stat(installed)
	if err != nil {
		t.Fatalf("stat what was installed: %v", err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Errorf("what was installed has mode %#o, want it executable", info.Mode().Perm())
	}
}

// The path a person on a box actually types — no -b, so scripts/install builds through
// scripts/build and installs what it built. It is a different path in the shell than the one
// the tests above take: install runs the build as `./scripts/build`, so this is where the
// exec bit on that file is exercised, and where a build script that wrote nowhere, or wrote
// somewhere other than ./bin/orc.man, would be caught.
//
// A tree with no history is the honest skip rather than a faked pass: the build it makes
// says dev, install refuses it, and the assertion left to make is the refusal — which the
// test above already owns. What this one adds is that install did that without leaving a
// dev binary in the destination, and that where there is history, what landed is the binary
// that answers with this tree's commit.
func TestScriptsInstallBuildsAndInstallsWhenHandedNoBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("a full build through two scripts, and -short means something fast")
	}
	requireWritableTree(t)

	built := filepath.Join("bin", "orc.man")
	if _, err := os.Stat(built); err == nil {
		t.Skipf("%s already exists from an earlier build; not installing over what this tree had", built)
	}
	// Leave the tree as found: the directory is gitignored, but an empty `bin/` left behind
	// by a test is still a directory the next `ls` has to explain, so the one this test made
	// is the one it takes away.
	if _, err := os.Stat("bin"); errors.Is(err, fs.ErrNotExist) {
		t.Cleanup(func() { os.RemoveAll("bin") })
	} else {
		t.Cleanup(func() { os.Remove(built) })
	}

	dest := t.TempDir()
	msg, err := runIn(t, "sh", "./scripts/install", "-d", dest)
	if err != nil {
		assertNothingInstalled(t, dest)
		if !strings.Contains(string(msg), "commit=dev") {
			t.Fatalf("scripts/install failed without refusing a dev build: %v\n%s", err, msg)
		}
		t.Skipf("this tree gave scripts/build no commit, so install refused what it built: %s", msg)
	}

	got := runOrcMan(t, filepath.Join(dest, "orc.man"), "version")
	head := strings.TrimSpace(repositoryHead(t))
	if !strings.HasPrefix(head, strings.TrimSuffix(stampField(t, got, "commit"), "-dirty")) {
		t.Errorf("what was installed says %q, want a build of this tree's commit %q", got, head)
	}
}

// requireWritableTree skips when this checkout will not accept a new file. It is a
// precondition of the scripts rather than a convenience: `scripts/build` writes where the
// tree lives (`mkdir -p ./bin`, then the binary), so from a read-only mount the command
// fails on `mkdir: Permission denied` — a complaint about the mount, reported as a failure
// of the build-and-install path. A tree with no history gets the same treatment from
// repositoryHead: the honest skip says what the tree cannot give.
func requireWritableTree(t *testing.T) {
	t.Helper()
	probe, err := os.MkdirTemp(".", "write-probe-")
	if err != nil {
		t.Skipf("this checkout will not hold a new file (%v), so scripts/build has nowhere to write "+
			"./bin/orc.man: the build-and-install path cannot be tested from a read-only tree", err)
	}
	if err := os.RemoveAll(probe); err != nil {
		t.Fatalf("remove the write probe %s: %v", probe, err)
	}
}

// stampField reads one labelled field — `commit` or `built` — out of a version line, and
// fails when the line carries no such label: a line of the right shape that lost a field is
// the failure a reader of a log would notice, and the one a substring check would sail past.
func stampField(t *testing.T, line, name string) string {
	t.Helper()
	for _, field := range strings.Fields(line) {
		if key, value, ok := strings.Cut(field, "="); ok && key == name {
			return value
		}
	}
	t.Fatalf("the version line %q carries no %s= field", line, name)
	return ""
}

// repositoryHead is this tree's commit, or a skip saying why there is none. The skip is
// honest rather than convenient: a tree exported without history has no commit for a
// binary to carry, and a test that passed anyway would be asserting nothing.
func repositoryHead(t *testing.T) string {
	t.Helper()
	msg, err := runIn(t, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Skipf("this tree has no git history to build a stamp from (%v: %s), so no build of it "+
			"could carry a commit this repository has", err, strings.TrimSpace(string(msg)))
	}
	return strings.TrimSpace(string(msg))
}

// assertNothingInstalled is the half of a refusal that makes it a refusal: the destination
// the script was pointed at is still empty.
func assertNothingInstalled(t *testing.T, dest string) {
	t.Helper()
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatalf("read the destination: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("the refusal left %v in %s", entries, dest)
	}
}

// buildBinary links this package into a temp dir and reports the binary's path. The flags
// go on the command line as words, so a caller passes -ldflags and its value as two
// arguments and no shell quoting is involved.
func buildBinary(t *testing.T, flags ...string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "orc.man")
	args := append([]string{"build"}, flags...)
	args = append(args, "-o", out, ".")
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %v: %v\n%s", args, err, msg)
	}
	return out
}

// runOrcMan runs a built binary and reports its trimmed stdout, failing on a non-zero
// exit or on anything on stderr: `version` writes one line to stdout and has no business
// saying more.
func runOrcMan(t *testing.T, bin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), config.EnvConfig+"=", config.EnvListen+"=")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v: %v (stderr %q)", bin, args, err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("%s %v wrote to stderr: %q", bin, args, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// runIn runs a command in the repository — the package directory, which is where
// scripts/build and scripts/install live — and reports its combined output.
func runIn(t *testing.T, name string, args ...string) ([]byte, error) {
	t.Helper()
	return runInDir(t, ".", name, args...)
}

func runInDir(t *testing.T, dir, name string, args ...string) ([]byte, error) {
	t.Helper()
	return runInEnv(t, dir, nil, name, args...)
}

// runInEnv is runIn with extra variables set — set, not appended to a copy of the
// environment twice over, because the point is usually to override one that is already
// there.
func runInEnv(t *testing.T, dir string, env []string, name string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	// The stamping environment is the scripts' to decide: an ORCMAN_VERSION left over in
	// the test environment would be stamped without the script having asked for it, and
	// the test would report a stamp that no build produces.
	cmd.Env = append(os.Environ(), "ORCMAN_VERSION=", "ORCMAN_BUILD_TIME=")
	// Appended last: with a duplicated variable, exec hands the child the later one.
	cmd.Env = append(cmd.Env, env...)
	return cmd.CombinedOutput()
}

// configWith is the defaults with a data dir and a listen address of the test's choosing:
// a process started from it reaches neither the built-in paths nor a developer's own
// config, and writes only where the test can look afterwards.
func configWith(t *testing.T, dataDir, listen string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Server.DataDir = dataDir
	cfg.Server.Listen = listen
	return cfg
}

// serverProcess is a built binary started as a server: the command, and a channel that is
// closed when it is gone with what Wait said next to it. A channel carrying the exit would
// be read exactly once, and a test that asks twice — stops the server, then cleans up —
// would find the second ask unanswered and report a server that outlived its kill.
type serverProcess struct {
	cmd     *exec.Cmd
	addr    string
	logPath string
	done    chan struct{}
	waitErr error
}

// startBinary starts a built binary serving args, sends its log to logPath and waits for
// it to be listening. The log goes to a file rather than a pipe into a buffer the test
// would read while its writer still writes: a failure quotes the file, and the race
// detector sees no shared memory either way.
func startBinary(t *testing.T, bin, addr string, args []string, logPath string) *serverProcess {
	t.Helper()
	lf, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("open the server log: %v", err)
	}
	t.Cleanup(func() {
		if err := lf.Close(); err != nil {
			t.Errorf("close the server log: %v", err)
		}
	})

	cmd := exec.Command(bin, args...)
	cmd.Dir = filepath.Dir(logPath)
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", bin, err)
	}
	p := &serverProcess{cmd: cmd, addr: addr, logPath: logPath, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.waitErr = cmd.Wait()
	}()
	t.Cleanup(func() {
		// A clean exit and a live server are both possible by the way out, and neither is
		// worth an error from a cleanup — unless it is still running after the kill.
		if p.stopped() {
			return
		}
		_ = cmd.Process.Kill()
		select {
		case <-p.done:
		case <-time.After(10 * time.Second):
			t.Error("the server outlived the kill")
		}
	})

	p.awaitReady(t)
	return p
}

// stopped reports whether the process is gone. Reading p.waitErr is only meaningful once
// done is closed, which is what this checks.
func (p *serverProcess) stopped() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// awaitReady waits for the conversation list to answer, which is the endpoint these tests
// go on to use, and fails with the whole log if the process stopped first: the reason it
// never listened is in what it logged.
func (p *serverProcess) awaitReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if p.stopped() {
			t.Fatalf("the process stopped (exit %v) before answering %s\n%s", p.waitErr, conversationsPath, p.log())
		}
		resp, err := (&http.Client{Timeout: time.Second}).Get("http://" + p.addr + conversationsPath)
		if err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s did not answer %s on %s within 15s\n%s", p.cmd.Path, conversationsPath, p.addr, p.log())
}

// stop asks the running server to leave the way docker asks: SIGTERM, then the graceful
// drain it implements.
func (p *serverProcess) stop(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case <-p.done:
		if p.waitErr != nil {
			t.Errorf("the server exited badly after SIGTERM: %v", p.waitErr)
		}
	case <-time.After(20 * time.Second):
		t.Errorf("the server did not stop on SIGTERM\n%s", p.log())
	}
}

// kill stops the process the way the box does when it does not stop on its own: SIGKILL,
// which leaves the lock file naming a pid that is already gone.
func (p *serverProcess) kill(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL: %v", err)
	}
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the server outlived the kill")
	}
}

// awaitLog waits for the first line of the log containing want, and fails with the whole
// log if the process stopped first.
func (p *serverProcess) awaitLog(t *testing.T, want string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		for _, line := range strings.Split(p.log(), "\n") {
			if strings.Contains(line, want) {
				return line
			}
		}
		if p.stopped() {
			t.Fatalf("the process stopped (exit %v) before logging %q\n%s", p.waitErr, want, p.log())
		}
		if time.Now().After(deadline) {
			t.Fatalf("no line containing %q within 15s\n%s", want, p.log())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// log reads what the server has logged so far.
func (p *serverProcess) log() string {
	body, err := os.ReadFile(p.logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		return "reading " + p.logPath + ": " + err.Error()
	}
	return string(body)
}

// create opens a conversation through the running server's own API and reports its id: an
// id the API handed out and the store wrote, which is what the restart test looks for on
// the other side of a kill. The header is the one this API demands of a state-changing
// call; without it the answer is 403 and the test would prove nothing about the store.
func (p *serverProcess) create(t *testing.T, title string) string {
	t.Helper()
	body := strings.NewReader(fmt.Sprintf(`{"title":%q}`, title))
	req, err := http.NewRequest(http.MethodPost, "http://"+p.addr+conversationsPath, body)
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}
	req.Header.Set("X-Requested-With", "fetch")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", conversationsPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		text, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s = %d %s, want 201", conversationsPath, resp.StatusCode, text)
	}
	var got struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode the created conversation: %v", err)
	}
	if got.ID == "" {
		t.Fatal("the created conversation carries no id")
	}
	return got.ID
}

// openConversations is what the running server says is there: the ids of its list rows.
func (p *serverProcess) openConversations(t *testing.T) []string {
	t.Helper()
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + p.addr + conversationsPath)
	if err != nil {
		t.Fatalf("GET %s: %v", conversationsPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s = %d %s, want 200", conversationsPath, resp.StatusCode, text)
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatalf("decode the conversation list: %v", err)
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}
