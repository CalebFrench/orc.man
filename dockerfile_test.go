// dockerfile_test.go reads the image recipe the way the other tests read the tree: as a
// promise a later change can break. Docker is not installed in the gate - it runs where the
// tests run, and the merge gate runs in a container rather than two containers deep - so
// these tests do not build the image. They read Dockerfile, deploy/container-config.yaml,
// .dockerignore and README.md and hold them to the same page: the stage that builds is the
// stage with a toolchain, the stage that ships has the binary and nothing else, the user is
// not root, the probe is a GET /health against the address the config names, the entrypoint
// is the process docker signals, and the timestamps are pinned.
//
// The shipped binary is built here, with the Dockerfile's own build line, because its size is
// a documented claim (TestReadMeStatesTheSizeOfWhatTheImageShips) and its reproducibility is
// one too. What only a real daemon can show - the image as a whole, and `docker stop`'s
// promptness - is measured by hand and recorded in README and in the ticket's results.

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"orc.man/internal/config"
)

// instruction is one Dockerfile instruction with its continuation lines joined, so an
// assertion is about the instruction the builder sees rather than about how the file was
// wrapped.
type instruction struct {
	cmd  string // the instruction word, upper case as Docker canonicalises it
	args string // everything after it
	line int    // the line it started on, so a failure quotes a place
}

// fileInstructions reads a file into instructions. Whole-line comments and blank lines are
// not instructions; a backslash at the end of a line continues it.
func fileInstructions(t *testing.T, path string) []instruction {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(string(body), "\n")

	var out []instruction
	for i := 0; i < len(lines); i++ {
		raw := strings.TrimSpace(lines[i])
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		start := i + 1
		for strings.HasSuffix(raw, `\`) {
			raw = strings.TrimSuffix(raw, `\`)
			i++
			if i >= len(lines) {
				t.Fatalf("%s line %d ends with a continuation and nothing follows it", path, start)
			}
			raw += " " + strings.TrimSpace(lines[i])
		}
		fields := strings.Fields(raw)
		out = append(out, instruction{
			cmd:  strings.ToUpper(fields[0]),
			args: strings.TrimSpace(strings.TrimPrefix(raw, fields[0])),
			line: start,
		})
	}
	return out
}

func dockerfile(t *testing.T) []instruction { return fileInstructions(t, "Dockerfile") }

// Every flag the Dockerfile passes is one a real builder accepts.
//
// The parser in this file is ours, and it reads an invented flag without complaint: a COPY
// naming --mode satisfies every assertion here about ownership and mode, and then the first
// host that builds the image gets a parse error instead of an image. Nothing in a tree of
// this shape builds the image on every run - the harness has no daemon - so the flag words
// are what stands between a typo and a deploy that does not happen, and they are checked
// against the set each instruction actually takes rather than against what this file said
// the last time a person read it.
func TestEveryFlagIsOneADaemonAccepts(t *testing.T) {
	accepted := map[string]map[string]bool{
		"FROM":        {"platform": true, "as": true},
		"COPY":        {"from": true, "chown": true, "chmod": true, "link": true, "parents": true, "check": true},
		"ADD":         {"from": true, "chown": true, "chmod": true, "link": true, "checksum": true},
		"RUN":         {"mount": true, "network": true, "security": true, "keepcache": true, "ssh": true},
		"HEALTHCHECK": {"interval": true, "timeout": true, "retries": true, "start-period": true, "start-interval": true},
	}

	for _, in := range dockerfile(t) {
		for _, field := range strings.Fields(in.args) {
			if !strings.HasPrefix(field, "--") {
				break // the flags come first; everything after is the instruction's body
			}
			name, _, _ := strings.Cut(strings.TrimPrefix(field, "--"), "=")
			if !accepted[in.cmd][name] {
				t.Errorf("line %d: %s --%s is no flag any builder takes; the image does not get built, "+
					"and only here would anyone have said so", in.line, in.cmd, name)
			}
		}
	}
}

// finalStage is everything after the last FROM: the stage that ships, as opposed to the
// stages that build.
func finalStage(ins []instruction) []instruction {
	for i := len(ins) - 1; i >= 0; i-- {
		if ins[i].cmd == "FROM" {
			return ins[i+1:]
		}
	}
	return nil
}

// withCmd is the instructions of one kind, in the order they appear.
func withCmd(ins []instruction, cmd string) []instruction {
	var out []instruction
	for _, i := range ins {
		if i.cmd == cmd {
			out = append(out, i)
		}
	}
	return out
}

// copyTo is the COPY instruction of a stage whose destination is dest.
func copyTo(ins []instruction, dest string) (instruction, bool) {
	for _, c := range withCmd(ins, "COPY") {
		fields := strings.Fields(c.args)
		if fields[len(fields)-1] == dest {
			return c, true
		}
	}
	return instruction{}, false
}

// one is the single instruction of this kind that stage has, or a failure naming the count.
func one(t *testing.T, ins []instruction, cmd, where string) instruction {
	t.Helper()
	got := withCmd(ins, cmd)
	if len(got) != 1 {
		t.Fatalf("%s has %d %s instructions, want exactly one: %v", where, len(got), cmd, got)
	}
	return got[0]
}

// execForm parses an instruction's arguments as docker's exec form, and fails when they are
// a string for a shell instead.
func execForm(t *testing.T, i instruction) []string {
	t.Helper()
	var argv []string
	if err := json.Unmarshal([]byte(i.args), &argv); err != nil {
		t.Fatalf("line %d: %s is not exec form JSON (%v), so docker hands it to /bin/sh -c "+
			"and the shell is the process the signal reaches: %s", i.line, i.cmd, err, i.args)
	}
	if len(argv) == 0 {
		t.Fatalf("line %d: %s exec form is empty", i.line, i.cmd)
	}
	return argv
}

// argDefault is the value a Dockerfile ARG defaults to.
func argDefault(t *testing.T, ins []instruction, name string) string {
	t.Helper()
	for _, i := range withCmd(ins, "ARG") {
		if key, value, ok := strings.Cut(i.args, "="); ok && key == name {
			return value
		}
	}
	t.Fatalf("Dockerfile declares no ARG %s=<default>", name)
	return ""
}

// goModVersion is the Go version the module names, which is the version the image is to pin.
func goModVersion(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(body), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "go "); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatal("go.mod names no go version")
	return ""
}

func TestDockerfileBuildsAToolchainStageAndShipsScratch(t *testing.T) {
	ins := dockerfile(t)
	froms := withCmd(ins, "FROM")
	if len(froms) < 2 {
		t.Fatalf("Dockerfile has %d FROM instructions, want a build stage and a final one", len(froms))
	}
	if !strings.HasPrefix(froms[0].args, "golang:${GO_VERSION}") {
		t.Errorf("the first stage is FROM %s: the toolchain stage is to be golang, pinned by ARG",
			froms[0].args)
	}
	want := goModVersion(t)
	if got := argDefault(t, ins, "GO_VERSION"); got != want {
		t.Errorf("ARG GO_VERSION defaults to %s, but go.mod names %s: the image builds with a "+
			"Go this module may not use", got, want)
	}
	if last := froms[len(froms)-1].args; last != "scratch" {
		t.Errorf("the final stage is FROM %s, want scratch: a base image would be packages, "+
			"a package manager and an unpatched surface shipped with every build", last)
	}

	if !slices.ContainsFunc(ins, func(i instruction) bool {
		return i.cmd == "ENV" && strings.Contains(i.args, "CGO_ENABLED=0")
	}) {
		t.Error("nothing sets CGO_ENABLED=0, so the binary is linked against the builder's libc " +
			"and scratch has no libc to run it with")
	}

	builds := withCmd(ins, "RUN")
	var built instruction
	found := false
	for _, r := range builds {
		if strings.Contains(r.args, "go build") && strings.Contains(r.args, "-o /out/orc.man") {
			built, found = r, true
		}
	}
	if !found {
		t.Fatal("no RUN builds /out/orc.man")
	}
	// The words of the line, read the way the shell reads it, because what the line promises
	// is about its words and not about a substring of one: the flags that strip and stamp
	// live together inside the -ldflags argument.
	words := buildFlagsOfTheShippedBinary(t)
	if strings.Contains(built.args, "$ORCMAN") {
		for _, ref := range []string{"$ORCMAN_VERSION", "$ORCMAN_BUILD_TIME"} {
			if !slices.ContainsFunc(words, func(w string) bool { return strings.Contains(w, ref) }) {
				t.Errorf("the build line reads %s nowhere, so the image would ship a binary that "+
					"cannot say which build it is", ref)
			}
		}
	}
	for _, flag := range []string{"-trimpath", "-buildvcs=false"} {
		if !slices.Contains(words, flag) {
			t.Errorf("the build of the shipped binary is missing %s: %s", flag, built.args)
		}
	}
	for _, flag := range []string{"-s", "-w"} {
		if !strings.Contains(ldflagsOfTheShippedBinary(t), flag) {
			t.Errorf("the build of the shipped binary is not told to strip %s, so scratch carries "+
				"a symbol table it will never look at", flag)
		}
	}

	shipped, ok := copyTo(finalStage(ins), "/orc.man")
	if !ok {
		t.Fatal("nothing copies a binary to /orc.man")
	}
	if !strings.Contains(shipped.args, "/out/orc.man /orc.man") {
		t.Errorf("/orc.man does not come from the build: %s", shipped.args)
	}
}

// The build stage runs the repository's own gate, the one file `devenv shell check` runs,
// before it builds anything for the image. An image of a tree that does not pass is not a
// thing this repository wants to have.
func TestDockerfileRunsTheSharedGateBeforeItBuilds(t *testing.T) {
	ins := dockerfile(t)
	var runner instruction
	found := false
	for _, r := range withCmd(ins, "RUN") {
		if strings.Contains(r.args, "scripts/check") {
			runner, found = r, true
		}
	}
	if !found {
		t.Fatal("no RUN step runs the gate, so `docker build` trusts a tree nobody checked")
	}

	for _, r := range withCmd(ins, "RUN") {
		if strings.Contains(r.args, "-o /out/orc.man") && runner.line > r.line {
			t.Errorf("the gate (line %d) runs after the shipped binary is built (line %d): a tree "+
				"that fails the gate would still produce an image of it", runner.line, r.line)
		}
	}

	gate, err := os.ReadFile(filepath.Join("scripts", "check"))
	if err != nil {
		t.Fatalf("read the gate: %v", err)
	}
	text := string(gate)
	// set -eu is what turns a failed step into a failed build; without it the script
	// would run on and exit 0.
	for _, step := range []string{"set -eu", "go build", "go vet", "gofmt -l", "go test"} {
		if !strings.Contains(text, step) {
			t.Errorf("scripts/check does not contain %q, so the image gate is not the devenv gate", step)
		}
	}
	// A plain `gofmt -l .` exits 0 with a list on stdout, so the list has to be tested.
	if !strings.Contains(text, `[ -n "$unformatted" ]`) {
		t.Error("scripts/check does not fail on a non-empty gofmt list")
	}
	// The innerHTML clause is not asserted by its wording here: the wording is what was
	// wrong once, so it is run in a shell instead - see TestInnerHTMLGateFailsTheBuild.

	nix, err := os.ReadFile("devenv.nix")
	if err != nil {
		t.Fatalf("read devenv.nix: %v", err)
	}
	// The devenv script is one line that hands over. Anything else in it is a second copy
	// of the steps, and two copies of a gate are two gates that can disagree.
	script := nixCheckScript(t, string(nix))
	if !strings.Contains(script, "./scripts/check") {
		t.Error("devenv shell check does not run ./scripts/check, so the image gate and the " +
			"local gate are different things")
	}
	for _, step := range []string{"go build", "go vet", "gofmt", "go test"} {
		if strings.Contains(script, step) {
			t.Errorf("devenv.nix carries its own copy of the gate step %q: the script is the one "+
				"definition", step)
		}
	}
}

// The gate's innerHTML clause exists to stop a stored `<img src=x onerror=...>` being
// handed to the DOM as markup, and a clause that only prints the offender is no stop at
// all. The ticket asked for `! grep -rn "innerHTML" web/`, and that line cannot fail a
// build: a command whose return value is inverted with ! is exempt from errexit (POSIX,
// and followed by dash - /bin/sh in the image's build stage - and by BusyBox ash), so a
// poisoned web/ prints its offending line and the gate exits 0. The wording is therefore
// not asserted, it is run: in a directory whose web/ carries a payload, one whose web/ is
// clean, and one with no web/ at all, since a gate that could not look passing is the same
// hole with better manners.
func TestInnerHTMLGateFailsTheBuild(t *testing.T) {
	clause := innerHTMLGateClause(t)

	for _, tc := range []struct {
		name     string
		site     map[string]string // web/'s contents; nil means there is no web/ to read
		wantFail bool
		needle   string // what a refusal has to name
	}{
		{
			name:     "a stored message reaching the DOM as markup",
			site:     map[string]string{"app.js": "body.innerHTML = entry.content\n"},
			wantFail: true,
			needle:   "web/app.js",
		},
		{
			name: "a renderer that only assigns text",
			site: map[string]string{
				"index.html": "<div id=\"transcript\"></div>\n",
				"app.js":     "body.textContent = entry.content\n",
			},
		},
		{
			name:     "no site for the gate to read",
			wantFail: true,
			needle:   "did not run",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.site != nil {
				if err := os.Mkdir(filepath.Join(dir, "web"), 0o755); err != nil {
					t.Fatalf("make web/: %v", err)
				}
				for name, body := range tc.site {
					if err := os.WriteFile(filepath.Join(dir, "web", name), []byte(body), 0o644); err != nil {
						t.Fatalf("write web/%s: %v", name, err)
					}
				}
			}

			// /bin/sh rather than bash: the image's build stage runs the gate under dash and
			// a minimal container under BusyBox ash, and which commands errexit excuses is
			// exactly what is under test. `set -eu` is the line the gate itself starts with,
			// and the echo after the clause stands for the steps that follow it in the real
			// gate - a refusal that runs on to them is not a refusal, and an inverted command
			// exempt from errexit does exactly that, exiting non-zero only because it happened
			// to be the last line of a script.
			cmd := exec.Command("/bin/sh", "-c", "set -eu\n"+clause+"\necho "+continuedMarker)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if err != nil && !errors.As(err, &exit) {
				t.Fatalf("run the gate clause under /bin/sh: %v", err)
			}
			got := strings.TrimSpace(string(out))
			ranOn := strings.Contains(got, continuedMarker)

			switch {
			case tc.wantFail && err == nil:
				t.Errorf("the gate exited 0 on a tree it must refuse; output:\n%s", got)
			case tc.wantFail && ranOn:
				t.Errorf("the gate printed the offender and went on to the next step; output:\n%s", got)
			case tc.wantFail && !strings.Contains(got, "innerHTML"):
				t.Errorf("the gate refused without naming the rule; output:\n%s", got)
			case tc.wantFail && !strings.Contains(got, tc.needle):
				t.Errorf("the gate refused without saying where or why (%q); output:\n%s", tc.needle, got)
			case !tc.wantFail && err != nil:
				t.Errorf("the gate refused a clean tree (%v); output:\n%s", err, got)
			case !tc.wantFail && !ranOn:
				t.Errorf("the gate stopped on a clean tree before the next step; output:\n%s", got)
			}
		})
	}
}

// continuedMarker is what the clause under test prints when it lets the tree through to
// the step after it, so a refusal that stopped is told from one that merely fell through.
const continuedMarker = "GATE-WENT-ON"

// innerHTMLGateClause is the clause of scripts/check that greps web/ for innerHTML, taken
// as the unbroken run of lines around that grep, a blank line being where one step of the
// gate ends and the next begins. The prose comment above it comes along; a shell skips a
// comment, and it is the rule's wording, which this test deliberately does not read.
// Lifting the clause out is what lets it be run at all: the gate as a whole builds and
// tests the tree it sits in.
func innerHTMLGateClause(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("scripts", "check"))
	if err != nil {
		t.Fatalf("read the gate: %v", err)
	}
	lines := strings.Split(string(body), "\n")

	at := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue // the comment above the clause is the rule's prose, not its enforcement
		}
		if strings.Contains(trimmed, "grep") && strings.Contains(trimmed, "innerHTML") {
			at = i
			break
		}
	}
	if at < 0 {
		t.Fatal(`scripts/check has no code line grepping web/ for innerHTML: the renderer rule is remembered again, not enforced`)
	}

	start, end := at, at
	for start > 0 && strings.TrimSpace(lines[start-1]) != "" {
		start--
	}
	for end+1 < len(lines) && strings.TrimSpace(lines[end+1]) != "" {
		end++
	}
	return strings.Join(lines[start:end+1], "\n")
}

// nixCheckScript is the body of devenv.nix's scripts.check.exec, between the ” quotes.
func nixCheckScript(t *testing.T, nix string) string {
	t.Helper()
	_, after, ok := strings.Cut(nix, "scripts.check.exec = ''")
	if !ok {
		t.Fatal("devenv.nix has no scripts.check.exec")
	}
	body, _, ok := strings.Cut(after, "'';")
	if !ok {
		t.Fatal("devenv.nix's scripts.check.exec is not closed")
	}
	return body
}

// Nothing but the binary ships: the criterion is one binary and a data directory, and every
// extra path is one more thing an image update has to be audited for. The CA bundle and the
// zone database zip are the deliberate exceptions: an outbound https call needs a chain the
// image can verify, and a reminder for "09:00 Europe/Berlin" needs a zone database the
// image can resolve — neither is recoverable at run time inside scratch.
func TestFinalStageShipsTheBinaryAndNothingElse(t *testing.T) {
	final := finalStage(dockerfile(t))

	allowed := []string{
		"/etc/ssl/certs/ca-certificates.crt", // outbound https
		"/usr/share/zoneinfo/zoneinfo.zip",   // the zones reminders resolve in
		"/orc.man",                           // the server
		"/data",                              // the empty, owned data dir
		"/etc",                               // the empty directory the default config sits in
		"/etc/orc.man/config.yaml",           // the default config
	}
	// /etc is on that list for one reason, and the reason is checked below rather than
	// trusted: a COPY whose destination is /etc is a copy that could put anything in the
	// most load-bearing directory in the image. It is allowed to be the rootfs directory the
	// build stage makes with install -d, copied at a directory's own mode, because COPY
	// --chmod gives a directory it creates the mode of the file being copied - and a config
	// at 0644 behind a directory at 0644 is an image that cannot read its own default config
	// as the user it runs as. Root never sees that; uid 65532 cannot get past it.
	for _, c := range withCmd(final, "COPY") {
		fields := strings.Fields(c.args)
		if dest := fields[len(fields)-1]; dest == "/etc" {
			source := ""
			for _, f := range fields {
				if !strings.HasPrefix(f, "--") {
					source = f // the flags come first; the first thing after them is what is copied
					break
				}
			}
			if source != "/out/rootfs/etc" {
				t.Errorf("line %d copies %s into /etc: only the empty rootfs directory may be "+
					"shipped there", c.line, source)
			}
			if !strings.Contains(c.args, "--chmod=0755") {
				t.Errorf("line %d: /etc is copied without --chmod=0755, so the directory the config "+
					"sits in takes the config's mode and stops being passable", c.line)
			}
		}
	}
	made := false
	for _, r := range dockerfile(t) {
		if r.cmd == "RUN" && strings.Contains(r.args, "install -d -m 0755 /out/rootfs/etc") {
			made = true
		}
	}
	if !made {
		t.Error("the build stage makes no /out/rootfs/etc at 0755, so the /etc the image ships " +
			"is a directory some COPY invented at some other file's mode")
	}
	for _, c := range withCmd(final, "COPY") {
		fields := strings.Fields(c.args)
		dest := fields[len(fields)-1]
		if !slices.Contains(allowed, dest) {
			t.Errorf("line %d copies to %s, which is not the binary, the CA bundle, the data dir "+
				"or the default config", c.line, dest)
		}
	}
	if len(withCmd(final, "RUN")) != 0 {
		t.Error("the final stage runs a command: scratch has no shell, and a stage that needs one " +
			"is not the stage that ships")
	}

	if _, ok := copyTo(final, "/etc/ssl/certs/ca-certificates.crt"); !ok {
		t.Error("no CA bundle: a deliver_to or a router on https would fail on a certificate the " +
			"image cannot verify")
	}
	if _, ok := copyTo(final, "/usr/share/zoneinfo/zoneinfo.zip"); !ok {
		t.Error("no zone database: LoadLocation(\"Europe/Berlin\") would fail in the container, " +
			"and every reminder would fall back to UTC for everyone, not just for the person " +
			"whose zone was never recorded")
	}
}

// The zone database travels as one zip and one ENV line: the zip the Go
// distribution itself carries — the same the build's own tests resolve
// against — and ZONEINFO pointing the binary at it, because inside scratch
// there is no GOROOT to fall back to and no /usr/share/zoneinfo for
// LoadLocation to walk. A missing line here is not a smaller image; it is a
// server whose reminders all ring in UTC while telling the person they were
// set in Berlin.
func TestImagePointsTheBinaryAtTheZoneDatabase(t *testing.T) {
	final := finalStage(dockerfile(t))

	zoneinfo := ""
	for _, in := range withCmd(final, "ENV") {
		if k, v, ok := strings.Cut(in.args, "="); ok && strings.TrimSpace(k) == "ZONEINFO" {
			zoneinfo = strings.TrimSpace(v)
		}
	}
	if zoneinfo != "/usr/share/zoneinfo/zoneinfo.zip" {
		t.Errorf("ZONEINFO = %q, want the shipped zip: the binary finds the zones through it and nothing else", zoneinfo)
	}
}

func TestImageRunsAsANonRootUser(t *testing.T) {
	u := one(t, finalStage(dockerfile(t)), "USER", "the final stage")
	uid, _, ok := strings.Cut(u.args, ":")
	if !ok {
		t.Fatalf("line %d: USER %s names no gid; scratch has no /etc/passwd to look a name up in",
			u.line, u.args)
	}
	if uid == "0" {
		t.Errorf("USER %s: the container would run as root, and every path in the image would be writable", u.args)
	}
	if strings.ContainsAny(uid, "abcdefghijklmnopqrstuvwxyz") {
		t.Errorf("USER %s: a named user needs an /etc/passwd entry this image does not carry", u.args)
	}
}

// The probe is a GET /health on the configured port, with timings that let a slow first
// start finish, and it is the server's own flag rather than a curl this image does not have.
func TestImageHealthcheckProbesConfiguredHealth(t *testing.T) {
	// The flag has to parse on its own, without a config file the developer's home directory
	// happens to hold or an ORCMAN_LISTEN the shell exported.
	clearEnv(t)
	final := finalStage(dockerfile(t))
	h := one(t, final, "HEALTHCHECK", "the final stage")

	if !strings.Contains(h.args, "/health") && !strings.Contains(h.args, "-healthcheck") {
		t.Errorf("line %d: HEALTHCHECK %s neither names /health nor the flag that asks for it", h.line, h.args)
	}
	// The command is the part after the options.
	_, argvText, found := strings.Cut(h.args, "CMD ")
	if !found {
		t.Fatalf("line %d: HEALTHCHECK has no CMD: %s", h.line, h.args)
	}
	argv := execForm(t, instruction{cmd: "CMD", args: argvText})

	// The flag it passes has to be a flag the binary takes, or every check fails on an
	// unknown flag and no container is ever healthy.
	flags := argv[1:]
	if len(flags) != 1 {
		t.Fatalf("the health check command takes %d arguments %v, want the one -healthcheck flag", len(flags), flags)
	}
	if _, hc, err := configFromFlags(flags); err != nil {
		t.Fatalf("the HEALTHCHECK passes a flag the server does not take: %v", err)
	} else if !hc {
		t.Errorf("the flag %s does not select the health check", flags[0])
	}

	timings := map[string]time.Duration{}
	for _, f := range strings.Fields(h.args) {
		key, value, ok := strings.Cut(f, "=")
		if !strings.HasPrefix(key, "--") || !ok {
			continue
		}
		if key == "--retries" {
			continue
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			t.Fatalf("HEALTHCHECK %s=%s is not a duration", key, value)
		}
		timings[strings.TrimPrefix(key, "--")] = d
	}
	// Flapping is what these two are for: the start period has to cover a first start on
	// a cold box, and the interval has to be long enough that a busy server is not probed
	// into missing its own checks.
	if got := timings["start-period"]; got < 30*time.Second {
		t.Errorf("--start-period = %s, want at least 30s of grace before the first verdict", got)
	}
	if got := timings["interval"]; got < 15*time.Second {
		t.Errorf("--interval = %s, want at least 15s between probes", got)
	}
	if got, want := timings["timeout"], healthCheckTimeout; got <= want {
		t.Errorf("--timeout = %s, want more than the binary's own %s so the reason for a failed "+
			"check is the error and not docker killing the probe", got, want)
	}
	if got := oneRetries(t, h); got < 2 {
		t.Errorf("--retries = %d, want at least 2: one missed probe is a hiccup, not an unhealthy", got)
	}
}

func oneRetries(t *testing.T, h instruction) int {
	t.Helper()
	for _, f := range strings.Fields(h.args) {
		if key, value, ok := strings.Cut(f, "="); ok && key == "--retries" {
			var n int
			if _, err := fmt.Sscanf(value, "%d", &n); err != nil {
				t.Fatalf("--retries=%s is not a number", value)
			}
			return n
		}
	}
	t.Fatal("HEALTHCHECK names no --retries")
	return 0
}

// The entrypoint is the server: exec form, so the process docker signals is the one with the
// graceful shutdown, and no shell in between to eat the SIGTERM.
func TestEntrypointIsTheProcessDockerSignals(t *testing.T) {
	ins := dockerfile(t)
	if len(withCmd(ins, "SHELL")) != 0 {
		t.Error("Dockerfile replaces SHELL: every CMD and HEALTHCHECK would then run under it")
	}
	e := one(t, finalStage(ins), "ENTRYPOINT", "the final stage")
	argv := execForm(t, e)
	if argv[0] != "/orc.man" {
		t.Errorf("ENTRYPOINT runs %s, want the shipped /orc.man itself", argv[0])
	}
	for _, a := range argv {
		if base := filepath.Base(a); base == "sh" || base == "bash" || base == "docker-entrypoint.sh" {
			t.Errorf("ENTRYPOINT %v runs through a shell, which is the process SIGTERM reaches "+
				"first: %s", argv, a)
		}
	}
	if len(withCmd(finalStage(ins), "CMD")) != 0 {
		t.Error("the final stage also sets CMD: a `docker run <image> anything` would replace the " +
			"server's arguments rather than be refused")
	}
}

// The container's defaults: the config path the image documents, the volume it writes, and
// the ownership that makes that the only place it can.
func TestContainerConfigNamesTheVolumeTheImageWrites(t *testing.T) {
	clearEnv(t)
	final := finalStage(dockerfile(t))

	var configPath string
	for _, e := range withCmd(final, "ENV") {
		if key, value, ok := strings.Cut(e.args, "="); ok && key == config.EnvConfig {
			configPath = value
		}
	}
	if configPath == "" {
		t.Fatalf("the image sets no %s, so the default config path inside it is a home directory "+
			"this image has none of", config.EnvConfig)
	}
	if _, ok := copyTo(final, configPath); !ok {
		t.Errorf("%s names %s, which no COPY puts there", config.EnvConfig, configPath)
	}

	cfg, err := config.Load(filepath.Join("deploy", "container-config.yaml"))
	if err != nil {
		t.Fatalf("the image's config does not load: %v", err)
	}
	if cfg.Server.DataDir != "/data" {
		t.Errorf("data_dir = %q, want /data: anywhere else is the image's own filesystem, which "+
			"is not a volume and does not outlive the container", cfg.Server.DataDir)
	}
	if host, _, err := net.SplitHostPort(cfg.Server.Listen); err != nil || host != "0.0.0.0" {
		t.Errorf("listen = %q, want 0.0.0.0:8090: on a container's loopback nothing outside the "+
			"container can reach the server", cfg.Server.Listen)
	}

	// /data, owned by the uid the container runs as, and open to nobody else.
	u := one(t, final, "USER", "the final stage")
	dataCopy, found := copyTo(final, "/data")
	if !found {
		t.Fatal("the final stage creates no /data")
	}
	if !strings.Contains(dataCopy.args, "--chown="+u.args) {
		t.Errorf("line %d: /data is not owned by the USER %s the container runs as, so a volume "+
			"inheriting it would not be writable", dataCopy.line, u.args)
	}
	if !strings.Contains(dataCopy.args, "--chmod=0700") {
		t.Errorf("line %d: /data is not 0700", dataCopy.line)
	}

	volumes := withCmd(final, "VOLUME")
	if len(volumes) != 1 {
		t.Fatalf("the final stage declares %d volumes, want one: without VOLUME an unmounted /data "+
			"is a directory on the container's overlay, writable and lost with the container", len(volumes))
	}
	if !strings.Contains(volumes[0].args, "/data") {
		t.Errorf("VOLUME %s does not name /data", volumes[0].args)
	}
}

// EXPOSE is documentation, and documentation beside a config file is documentation that can be
// wrong: the port it names has to be the port the config the image ships listens on, or
// `docker run -P` publishes something the server is not on.
func TestExposedPortIsThePortTheImageListensOn(t *testing.T) {
	clearEnv(t)
	exposed := withCmd(finalStage(dockerfile(t)), "EXPOSE")
	if len(exposed) == 0 {
		t.Skip("the Dockerfile exposes no port, so there is nothing to disagree with the config")
	}
	cfg, err := config.Load(filepath.Join("deploy", "container-config.yaml"))
	if err != nil {
		t.Fatalf("the image's config does not load: %v", err)
	}
	_, port, err := net.SplitHostPort(cfg.Server.Listen)
	if err != nil {
		t.Fatalf("the image's config listens on %q: %v", cfg.Server.Listen, err)
	}
	for _, e := range exposed {
		if got, _, _ := strings.Cut(e.args, "/"); got != port {
			t.Errorf("line %d exposes %s while deploy/container-config.yaml listens on %s: a `-P` run "+
				"would publish a port nothing answers on", e.line, got, cfg.Server.Listen)
		}
	}
}

// A rebuild of an unchanged tree has to produce the same layers: ARG SOURCE_DATE_EPOCH is
// BuildKit's, and the binary is reproducible on its own once the paths and the VCS stamp are
// out of it.
func TestImageIsReproducible(t *testing.T) {
	ins := dockerfile(t)
	if !slices.ContainsFunc(ins, func(i instruction) bool {
		return i.cmd == "ARG" && strings.HasPrefix(i.args, "SOURCE_DATE_EPOCH=")
	}) {
		t.Error("no ARG SOURCE_DATE_EPOCH, so layers carry the time they were built and a rebuild " +
			"of an unchanged tree is a different image")
	}

	t.Run("the shipped binary is byte-identical across builds", func(t *testing.T) {
		if testing.Short() {
			t.Skip("building the binary twice, and -short means something fast")
		}

		var first string
		for n := 0; n < 2; n++ {
			out, _ := buildShippedBinary(t)
			body, err := os.ReadFile(out)
			if err != nil {
				t.Fatalf("read the build: %v", err)
			}
			sum := fmt.Sprintf("%x", sha256.Sum256(body))
			if first == "" {
				first = sum
				continue
			}
			if sum != first {
				t.Errorf("two builds of an unchanged tree differ: %s then %s", first, sum)
			}
		}
	})
}

// buildShippedBinary runs the Dockerfile's own `go build` line as the stage runs it, with
// the build args left at their declared defaults, and reports the path and the size of the
// binary it produced. This is the file the image ships, byte for byte, so its size and its
// hash are the tree's to promise.
func buildShippedBinary(t *testing.T) (path string, size int64) {
	t.Helper()
	path = runShippedBinaryBuildLine(t, nil)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("the build left no binary: %v", err)
	}
	return path, info.Size()
}

// runShippedBinaryBuildLine runs the Dockerfile's build line the way docker runs a
// shell-form RUN — through /bin/sh, with the build args in the environment the way the
// stage's ARG declarations put them — and reports the binary it left.
//
// The shell matters more than it looks. The line reads `$ORCMAN_VERSION`; run it as an argv
// array and the linker is handed the six characters `$ORCMAN` and stamps a binary with
// those, which a test would then read back as a commit. So the line is run as the shell
// command it is, and the values are environment variables, as they are inside the build.
//
// stamps overrides the ARG defaults; nil means run the line exactly as `docker build` with
// no --build-arg would.
func runShippedBinaryBuildLine(t *testing.T, stamps map[string]string) string {
	t.Helper()
	ins := dockerfile(t)
	out := filepath.Join(t.TempDir(), "orc.man")
	line := strings.ReplaceAll(shippedBinaryBuildLine(t), "/out/orc.man", out)

	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Env = append(os.Environ(),
		// The stage's own ENV lines, so this is the builder's environment and not this
		// test process's: a libc-linked binary is unrunnable in scratch, and a toolchain
		// fetched here is not the one the image pins.
		"CGO_ENABLED=0", "GOTOOLCHAIN=local",
		"ORCMAN_VERSION="+stampOf(stamps, "ORCMAN_VERSION", argDefault(t, ins, "ORCMAN_VERSION")),
		"ORCMAN_BUILD_TIME="+stampOf(stamps, "ORCMAN_BUILD_TIME", argDefault(t, ins, "ORCMAN_BUILD_TIME")))
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -c %s: %v\n%s", line, err, msg)
	}
	return out
}

// stampOf is one build arg: the override a caller passed, or the Dockerfile's own default.
func stampOf(stamps map[string]string, name, def string) string {
	if v, ok := stamps[name]; ok {
		return v
	}
	return def
}

// shippedBinaryBuildLine is the Dockerfile's line that builds the shipped binary, as
// written: the shell command docker hands to /bin/sh -c.
func shippedBinaryBuildLine(t *testing.T) string {
	t.Helper()
	for _, r := range withCmd(dockerfile(t), "RUN") {
		if strings.Contains(r.args, "-o /out/orc.man") {
			return r.args
		}
	}
	t.Fatal("the Dockerfile builds no /out/orc.man")
	return ""
}

// ldflagsOfTheShippedBinary is the -ldflags argument of the build line, which is where the
// stripping and the stamping both live.
func ldflagsOfTheShippedBinary(t *testing.T) string {
	t.Helper()
	words := buildFlagsOfTheShippedBinary(t)
	for i, w := range words {
		if w == "-ldflags" {
			if i+1 >= len(words) {
				t.Fatalf("-ldflags has no argument: %v", words)
			}
			return words[i+1]
		}
	}
	t.Fatal("the build of the shipped binary passes no -ldflags")
	return ""
}

// The two numbers README states about the image's size, as the document writes them.
var (
	readmeBinaryBytes = regexp.MustCompile(`stripped static binary is ([\d,]+) bytes`)
	readmeTotalMiB    = regexp.MustCompile(`final stage is about ([\d.]+) MiB uncompressed`)
)

// A measured size in a document goes stale silently, and the way it goes stale is by measuring
// some other tree: the figure that stood in README was byte-for-byte what the tree before this
// work built, six percent short of what the image ships. So the binary's byte count is checked
// against the build the Dockerfile itself runs, and the MiB total against what that binary plus
// the two small files it ships with have to add up to.
//
// Within a percent rather than to the byte, because a byte-exact promise would make every commit
// to main.go a documentation change; six percent is the mistake, and it is still caught.
//
// A count is only comparable at all for a fixed toolchain and target, and that is what the image
// pins - go.mod's version, carried by both Dockerfiles, and linux/amd64 - so anything else skips
// rather than failing for a reason the document is not.
func TestReadMeStatesTheSizeOfWhatTheImageShips(t *testing.T) {
	if testing.Short() {
		t.Skip("building the shipped binary, and -short means something fast")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skipf("the image is linux/amd64 and this runs on %s/%s: the binary built here is not the "+
			"one shipped", runtime.GOOS, runtime.GOARCH)
	}
	if want := "go" + goModVersion(t); runtime.Version() != want {
		t.Skipf("the image builds with %s, which go.mod and both Dockerfiles pin, and this ran with %s: "+
			"another toolchain links another number of bytes", want, runtime.Version())
	}

	_, size := buildShippedBinary(t)

	body, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	text := string(body)

	claim := readmeBinaryBytes.FindStringSubmatch(text)
	if claim == nil {
		t.Fatal(`README.md states no "stripped static binary is N bytes", so nothing here measures it`)
	}
	stated, err := strconv.ParseInt(strings.ReplaceAll(claim[1], ",", ""), 10, 64)
	if err != nil {
		t.Fatalf("README.md's byte count %q is not a number: %v", claim[1], err)
	}
	delta := size - stated
	if delta < 0 {
		delta = -delta
	}
	if delta > size/100 {
		t.Errorf("README.md says the stripped static binary is %s bytes; the Dockerfile's build line "+
			"produces %s here, %s bytes off. The document measures a tree nobody ships: rebuild it and "+
			"correct the number", bytesWithCommas(stated), bytesWithCommas(size), bytesWithCommas(delta))
	}

	total := readmeTotalMiB.FindStringSubmatch(text)
	if total == nil {
		t.Fatal(`README.md states no "final stage is about N MiB uncompressed"`)
	}
	statedMiB, err := strconv.ParseFloat(total[1], 64)
	if err != nil {
		t.Fatalf("README.md's MiB figure %q is not a number: %v", total[1], err)
	}
	const mib = 1 << 20
	binaryMiB := float64(size) / mib
	// The other paths are a CA bundle, the zoneinfo zip the Go distribution carries (about
	// 0.4 MiB — reminders resolve their named zones through it, see the zone-database test), a
	// config file and an empty directory: well under a megabyte between them. A stated total
	// below the binary alone, or that far above it, is a total about something else.
	if statedMiB < binaryMiB || statedMiB > binaryMiB+0.9 {
		t.Errorf("README.md says the final stage is about %.1f MiB, but the binary alone is %.2f MiB and "+
			"everything else in the image adds less than 0.9: the total belongs in %.2f..%.2f",
			statedMiB, binaryMiB, binaryMiB, binaryMiB+0.9)
	}
}

// bytesWithCommas writes a byte count the way README does, so a failure can quote the number
// the document should have carried rather than one its reader would not recognise.
func bytesWithCommas(n int64) string {
	digits := strconv.FormatInt(n, 10)
	var out []byte
	for i := 0; i < len(digits); i++ {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, digits[i])
	}
	return string(out)
}

// buildFlagsOfTheShippedBinary is the `go build` line of the Dockerfile as the flags it
// hands the toolchain, `go build` itself left off.
func buildFlagsOfTheShippedBinary(t *testing.T) []string {
	t.Helper()
	for _, r := range withCmd(dockerfile(t), "RUN") {
		if !strings.Contains(r.args, "-o /out/orc.man") {
			continue
		}
		argv := shellWords(t, r.args)
		if len(argv) < 2 || argv[0] != "go" || argv[1] != "build" {
			t.Fatalf("line %d is not a plain `go build`: %s", r.line, r.args)
		}
		return argv[2:]
	}
	t.Fatal("the Dockerfile builds no /out/orc.man")
	return nil
}

// shellWords splits a shell command the way a simple one is written: spaces between words,
// double quotes around a word with spaces in it. The Dockerfile's build line is written that
// way, and this is the same reading, not a shell.
func shellWords(t *testing.T, s string) []string {
	t.Helper()
	var words []string
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == ' ' || c == '\t':
			i++
		case c == '"':
			end := strings.IndexByte(s[i+1:], '"')
			if end < 0 {
				t.Fatalf("unbalanced quote in %q", s)
			}
			words = append(words, s[i+1:i+1+end])
			i += end + 2
		default:
			end := strings.IndexAny(s[i:], " \t")
			if end < 0 {
				end = len(s) - i
			}
			words = append(words, s[i:i+end])
			i += end
		}
	}
	return words
}

// The gate inside the build reads the tree the context hands it, so the context has to carry
// the files it reads; and the state of one machine stays out of it.
func TestBuildContextCarriesTheTreeAndNoMachineState(t *testing.T) {
	patterns := dockerignorePatterns(t)

	for _, path := range []string{
		"Dockerfile", ".dockerignore", "README.md", "go.mod", "go.sum",
		"scripts/check", "deploy/container-config.yaml",
		"main.go", "main_test.go", "healthcheck_test.go", "dockerfile_test.go",
		"internal/config/config.go", "internal/server/server.go",
	} {
		if ignored(patterns, path) {
			t.Errorf(".dockerignore excludes %s, which the build or its gate has to read", path)
		}
	}

	for _, path := range []string{
		".git/config", "data/orc.man.lock", "orc-agent/models.json", "config.yaml",
		"logs/run.log", "tickets/active/one.md", "orc.man", ".devenv/up",
	} {
		if !ignored(patterns, path) {
			t.Errorf(".dockerignore lets %s into the build context: machine state, harness state "+
				"or someone's conversations, any of which would be in a layer", path)
		}
	}
}

func dockerignorePatterns(t *testing.T) []string {
	t.Helper()
	body, err := os.ReadFile(".dockerignore")
	if err != nil {
		t.Fatalf("read .dockerignore: %v", err)
	}
	var out []string
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, strings.TrimSuffix(strings.TrimPrefix(line, "/"), "/"))
	}
	return out
}

// ignored is .dockerignore's matching, as far as this repository's patterns go: an exact
// path or a directory prefix for a plain pattern, an extension for a `*.` one.
func ignored(patterns []string, path string) bool {
	for _, p := range patterns {
		if strings.Contains(p, "*") {
			if strings.HasSuffix(path, strings.TrimPrefix(p, "*")) {
				return true
			}
			continue
		}
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// The README is the interface: the commands, the volume, and where the conversations live.
func TestReadMeDocumentsTheImage(t *testing.T) {
	body, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	text := string(body)

	for _, want := range []string{"docker build", "docker run", "/data", "Dockerfile"} {
		if !strings.Contains(text, want) {
			t.Errorf("README.md does not mention %q", want)
		}
	}
	final := finalStage(dockerfile(t))
	for _, e := range withCmd(final, "ENV") {
		if key, value, ok := strings.Cut(e.args, "="); ok && key == config.EnvConfig {
			if !strings.Contains(text, value) {
				t.Errorf("README.md does not name the image's default config path %s (%s)", value, config.EnvConfig)
			}
		}
	}
}

// TestImageBuildLineCarriesTheStamp runs the Dockerfile's own build line twice — once with
// the args a release build passes, once with nothing at all — and reads the answer back out
// of each binary.
//
// This is the one place the image's identity can be checked, because everywhere else it is
// only written down. A -X naming a variable nobody reads links. An ARG the line forgot to
// reference expands to nothing. A ldflags string that lost its quotes splits into arguments
// the go command refuses, or worse, accepts. The linked file is what knows.
//
// Both answers are wanted. With args, the binary says what it was told. With none it says
// dev — which is what `docker build .` in a tree nobody named has to say, and the reason the
// ARG defaults are the dev stamp rather than something that reads better in a log.
func TestImageBuildLineCarriesTheStamp(t *testing.T) {
	if testing.Short() {
		t.Skip("building the shipped binary twice, and -short means something fast")
	}
	ins := dockerfile(t)
	for _, name := range []string{"ORCMAN_VERSION", "ORCMAN_BUILD_TIME"} {
		if got := argDefault(t, ins, name); got != devStamp {
			t.Errorf("ARG %s defaults to %q, want %q: an image built with no --build-arg is a tree "+
				"nobody named and must not read like one somebody did", name, got, devStamp)
		}
	}

	const (
		stamp = "v1.4-22-g0d2e1ab-dirty"
		when  = "2026-12-29T04:37:11Z"
	)

	t.Run("a build told what it is says that", func(t *testing.T) {
		bin := runShippedBinaryBuildLine(t, map[string]string{
			"ORCMAN_VERSION":    stamp,
			"ORCMAN_BUILD_TIME": when,
		})
		if got, want := runOrcMan(t, bin, "version"), "commit="+stamp+" built="+when; got != want {
			t.Errorf("the image's binary says %q, want the stamp it was built with (%q)", got, want)
		}
	})

	t.Run("a build nobody told says dev", func(t *testing.T) {
		bin := runShippedBinaryBuildLine(t, nil)
		if got, want := runOrcMan(t, bin, "version"), "commit="+devStamp+" built="+devStamp; got != want {
			t.Errorf("the image's binary says %q, want %q: the defaults are the honest answer, not "+
				"the flattering one", got, want)
		}
	})
}
