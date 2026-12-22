package transcript

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"orc.man/internal/store"
)

// TestGoldenEpisode pins the JSON of a whole offer episode — the four messages, in order,
// with the arguments as the model reads them. It is the shape a model call is built out
// of and the shape a pinned conversation's cached prefix is keyed on, so it is pinned as
// bytes rather than as fields: a renamed field, a reordered argument or a `type` that
// stopped being written all change a prompt without changing any Go value a test could
// notice is different.
func TestGoldenEpisode(t *testing.T) {
	got, err := Project([]store.Entry{goldenOffer(), goldenAnswer(), goldenOutcome()})
	if err != nil {
		t.Fatalf("Project: %v", err)
	}

	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(b) != goldenEpisodeJSON {
		t.Errorf("the episode's JSON changed:\ngot:\n%s\nwant:\n%s", b, goldenEpisodeJSON)
	}
}

// goldenEpisodeJSON is TestGoldenEpisode's expectation: ask_user and the pick, then
// carry_out and the source's report.
const goldenEpisodeJSON = `[
  {
    "role": "assistant",
    "tool_calls": [
      {
        "id": "call_vk3f2m7qxt",
        "type": "function",
        "function": {
          "name": "ask_user",
          "arguments": "{\"source\":\"orc.ai\",\"prompt\":\"How should I finish run 7c4eacc0?\",\"options\":[{\"id\":\"merge\",\"name\":\"Merge\"},{\"id\":\"back\",\"name\":\"Send it back\",\"detail\":\"needs the fixture\"}]}"
        }
      }
    ]
  },
  {
    "role": "tool",
    "content": "Send it back",
    "tool_call_id": "call_vk3f2m7qxt",
    "name": "ask_user"
  },
  {
    "role": "assistant",
    "tool_calls": [
      {
        "id": "carry_vk3f2m7qxt",
        "type": "function",
        "function": {
          "name": "carry_out",
          "arguments": "{\"choice\":\"back\"}"
        }
      }
    ]
  },
  {
    "role": "tool",
    "content": "Sent back with the fixture fix; run 7c4eacc0 queued again.",
    "tool_call_id": "carry_vk3f2m7qxt",
    "name": "carry_out"
  }
]`

// TestPlainTurnCarriesOnlyRoleAndContent is the other half of the same pin: an ordinary
// turn marshals to nothing but its role and its text, so a conversation with no offers
// costs exactly what it says and no empty tool_calls or tool_call_id rides along.
func TestPlainTurnCarriesOnlyRoleAndContent(t *testing.T) {
	msgs, err := Project([]store.Entry{turn(0, store.RoleUser, "hi")})
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	b, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := `{"role":"user","content":"hi"}`; string(b) != want {
		t.Errorf("a plain turn marshalled to %s, want %s", b, want)
	}
}

// TestMarshallingIsDeterministic marshals the same projection twice and compares bytes.
// Nothing here reaches a map: field order is struct order and options stay in log order,
// so the same log produces the same prompt every turn — which is the only reason a
// conversation's cached prefix survives from one call to the next. A projection that
// reshuffled anything would rebuild the prompt every turn, and that arrives as unexplained
// slowness rather than as a bug report.
func TestMarshallingIsDeterministic(t *testing.T) {
	entries := []store.Entry{
		turn(0, store.RoleUser, "orc.ai posted a blocked ticket"),
		goldenOffer(),
		goldenAnswer(),
		goldenOutcome(),
		offerEntry(4, "4hd8nr2c1p", "token:orc.ai", "Retry 9be10d2f?",
			store.Option{ID: "retry", Name: "Retry the run"},
			store.Option{ID: "drop", Name: "Drop it", Detail: "same fixture"}),
		answerEntry(5, "4hd8nr2c1p", "drop", "Drop it"),
	}

	first, err := Project(entries)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	firstBytes, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// Projected again from the same entries, and again from a copy of them: what the
	// projection depends on is the entries' values, not their identity.
	again := slices.Clone(entries)
	second, err := Project(again)
	if err != nil {
		t.Fatalf("Project (second): %v", err)
	}
	secondBytes, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal (second): %v", err)
	}

	if string(firstBytes) != string(secondBytes) {
		t.Errorf("the same log projected to different bytes:\n%s\n%s", firstBytes, secondBytes)
	}

	// And a third time from a copy whose options slice is a different slice holding the
	// same options in the same order, so an option list that got rebuilt rather than copied
	// still proves out as the same bytes.
	rebuilt := make([]store.Entry, len(entries))
	copy(rebuilt, entries)
	for i := range rebuilt {
		if len(rebuilt[i].Options) > 0 {
			opts := make([]store.Option, len(rebuilt[i].Options))
			copy(opts, rebuilt[i].Options)
			rebuilt[i].Options = opts
		}
	}
	third, err := Project(rebuilt)
	if err != nil {
		t.Fatalf("Project (third): %v", err)
	}
	thirdBytes, err := json.Marshal(third)
	if err != nil {
		t.Fatalf("marshal (third): %v", err)
	}
	if string(thirdBytes) != string(firstBytes) {
		t.Errorf("a rebuilt log projected to different bytes:\n%s\n%s", thirdBytes, firstBytes)
	}
}

// The purity guards below hold the properties the projection's contract rests on and that
// no test of behaviour can notice going missing: that Project is a function of its entries
// alone. A projection that read a clock, a config file or a package-level variable would
// still answer correctly in a test and would still break a pinned conversation's prefix
// cache in production.

// allowedImports is what the package may reach for: encoding, formatting, strings and the
// entry schema it reads. Not a clock, not a disk, not a socket, not a config.
var allowedImports = []string{
	"encoding/json",
	"fmt",
	"strings",
	"orc.man/internal/store",
}

func TestPackageImportsOnlyWhatAFunctionNeeds(t *testing.T) {
	for _, f := range packageFiles(t) {
		for path, local := range f.imports {
			if slices.Contains(allowedImports, path) {
				continue
			}
			t.Errorf("%s imports %s (as %s): Project does no I/O, reads no clock and no config",
				f.name, path, local)
		}
	}
}

func TestPackageHasNoState(t *testing.T) {
	for _, f := range packageFiles(t) {
		for _, d := range f.decls {
			// Constants are fine and are what the two tool names are; what is not fine is a
			// mutable package variable, which is state a projection could silently depend on.
			if d.Tok != token.VAR {
				continue
			}
			var names []string
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, n := range vs.Names {
					names = append(names, n.Name)
				}
			}
			t.Errorf("%s declares package-level var %s: the projection has no state to depend on",
				f.name, strings.Join(names, ", "))
		}
	}
}

// packageFile is one non-test file of this package: its name and the names it imports
// packages under, plus its top-level declarations.
type packageFile struct {
	name    string
	imports map[string]string
	decls   []*ast.GenDecl
}

func packageFiles(t *testing.T) []packageFile {
	t.Helper()

	names, err := filepath.Glob("*.go")
	if err != nil || len(names) == 0 {
		t.Fatalf("glob package files: %v", err)
	}

	var out []packageFile
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		pf := packageFile{name: name, imports: map[string]string{}}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import in %s: %v", name, err)
			}
			local := path
			if imp.Name != nil {
				local = imp.Name.Name
			}
			pf.imports[path] = local
		}
		for _, d := range f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok {
				pf.decls = append(pf.decls, gd)
			}
		}
		out = append(out, pf)
	}
	return out
}

// TestPackageFilesExist keeps the guards above from passing because there was nothing to
// check: a package renamed out of existence would otherwise look pure and stateless.
func TestPackageFilesExist(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	code := 0
	for _, n := range names {
		if !strings.HasSuffix(n, "_test.go") {
			code++
		}
	}
	if code == 0 {
		t.Fatal("no non-test files to guard")
	}
	if _, err := os.Stat("transcript.go"); err != nil {
		t.Errorf("transcript.go is gone: the guards above would then be checking nothing: %v", err)
	}
}
