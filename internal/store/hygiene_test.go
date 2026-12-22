package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// packageFile is one non-test file of this package: its name, its source with the
// comments blanked out, its syntax tree, and the names it can write imported packages
// under.
//
// The blanked copy exists because these guards are about code. Matching on raw bytes
// made a doc comment that merely mentions "http" or a mode fail the build, which
// teaches the next agent to write worse comments rather than better code. Offsets and
// line numbers are preserved, so a failure still points at the right place.
type packageFile struct {
	name    string
	code    []byte // src with every comment replaced by spaces
	fset    *token.FileSet
	file    *ast.File
	imports map[string]string // local name -> imported package path
}

// packageFiles parses the package's non-test files: the guards live in the tests and
// are not rules for them.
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
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		af := fset.File(f.Pos())
		code := slices.Clone(src)
		for _, cg := range f.Comments {
			for _, cm := range cg.List {
				for i := af.Offset(cm.Pos()); i < af.Offset(cm.End()); i++ {
					if code[i] != '\n' {
						code[i] = ' '
					}
				}
			}
		}
		out = append(out, packageFile{
			name: name, code: code, fset: fset, file: f, imports: importPaths(f),
		})
	}
	return out
}

// importPaths maps every name a file may write an imported package under to that
// package's path: "os" for a plain import, and the alias for `stdlib "os"`. A guard
// that matched the plain name would miss an aliased import — the alias is one rename
// away from an unchecked socket call or an open file mode — so the guards below resolve
// the name before judging it. Dot-imports have no name to match; they are caught by the
// import-path rule, which is the one thing a dot-import cannot dodge.
func importPaths(f *ast.File) map[string]string {
	paths := map[string]string{}
	for _, imp := range f.Imports {
		pkgPath := strings.Trim(imp.Path.Value, `"`)
		switch {
		case imp.Name != nil && imp.Name.Name == ".":
			continue
		case imp.Name != nil:
			paths[imp.Name.Name] = pkgPath
		default:
			paths[path.Base(pkgPath)] = pkgPath
		}
	}
	return paths
}

// bannedImport explains why a package may not be imported here, or "" for a package
// that may. The http and exec cases look inside the path rather than matching it
// exactly, so a vendored or versioned http package is refused too.
func bannedImport(pkgPath string) string {
	switch {
	case pkgPath == "net" || strings.HasPrefix(pkgPath, "net/"):
		return "storage opens no socket"
	case strings.Contains(pkgPath, "net/http"), strings.Contains(pkgPath, "os/exec"):
		return "storage opens no socket and runs no commands"
	case pkgPath == "flag" || strings.HasPrefix(pkgPath, "database/"):
		return "storage reads no config and holds no database"
	}
	return ""
}

// bannedOsValues are the ambient inputs the os package exposes: storage takes its
// settings from New and its arguments and reads none of them.
var bannedOsValues = map[string]bool{
	"Getenv":    true,
	"LookupEnv": true,
	"Environ":   true,
	"Args":      true,
}

// TestPackageOpensNoSocketAndReadsNoConfig is a cheap guard on the boundary the
// ticket asks for: storage takes its root from New and its data from its arguments,
// so it must not reach for a socket, a config file, the environment or a shell.
func TestPackageOpensNoSocketAndReadsNoConfig(t *testing.T) {
	for _, pf := range packageFiles(t) {
		for _, imp := range pf.file.Imports {
			pkgPath := strings.Trim(imp.Path.Value, `"`)
			if why := bannedImport(pkgPath); why != "" {
				t.Errorf("%s imports %q: %s", pf.name, pkgPath, why)
			}
			// A dot-import drops names straight into this package's scope, where neither
			// the import list nor a selector names the package they came from, so no
			// guard here can resolve one afterwards. None of what storage needs arrives
			// that way, so it is refused outright.
			if imp.Name != nil && imp.Name.Name == "." {
				t.Errorf("%s dot-imports %q: storage's guards match on import paths and on "+
					"qualified calls, and a dot-import hides both", pf.name, pkgPath)
			}
		}

		// The import is the reach; the selector is the use, and resolving its package by
		// name catches it whoever wrote it and under whatever alias.
		ast.Inspect(pf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			pkgPath, imported := pf.imports[pkg.Name]
			if !imported {
				return true
			}
			line := pf.fset.Position(sel.Pos()).Line
			if why := bannedImport(pkgPath); why != "" {
				t.Errorf("%s line %d uses %s.%s from %q: %s",
					pf.name, line, pkg.Name, sel.Sel.Name, pkgPath, why)
			}
			if pkgPath == "os" && bannedOsValues[sel.Sel.Name] {
				t.Errorf("%s line %d reads os.%s: storage takes its settings from New and its arguments",
					pf.name, line, sel.Sel.Name)
			}
			return true
		})
	}
}

const (
	dirMode  = 0o700 // every directory the store creates
	fileMode = 0o600 // every file the store writes
)

// modeByCall is the mode each filesystem call in this package takes: a directory the
// store creates is 0700, a file it writes is 0600, and nothing else. The conversation
// log can hold text nobody else should read, and the mode is the only part of that
// promise the filesystem keeps. TestEveryFileAndDirModes checks the result on disk;
// this one checks that no new call wanders off the two modes, which the on-disk check
// would only catch after it had already written something too open.
//
// The mode is the last argument of each of these calls. os.CreateTemp is not listed
// because it takes no mode and creates at 0600, which is what meta.json becomes.
var modeByCall = map[string]int64{
	"Mkdir":     dirMode,
	"MkdirAll":  dirMode,
	"OpenFile":  fileMode,
	"WriteFile": fileMode,
}

// modeLiteral matches an octal mode written out in source.
var modeLiteral = regexp.MustCompile(`0o[0-7]{3}`)

// allowedModeLiterals are the only two modes any source line may spell.
var allowedModeLiterals = []string{"0o700", "0o600"}

func TestFilesystemModesComeFromTheTwoAllowedValues(t *testing.T) {
	for _, pf := range packageFiles(t) {
		for _, mode := range modeLiteral.FindAllString(string(pf.code), -1) {
			if !slices.Contains(allowedModeLiterals, mode) {
				t.Errorf("%s uses the mode %s: a directory is 0700 and a file is 0600",
					pf.name, mode)
			}
		}

		// The AST, not a line of text: a call wrapped across lines used to be judged by
		// the one line its name appears on, and a mode handed over as a variable is
		// exactly as open as one spelled out.
		ast.Inspect(pf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pf.imports[pkg.Name] != "os" {
				return true
			}
			want, named := modeByCall[sel.Sel.Name]
			if !named {
				return true
			}
			line := pf.fset.Position(call.Pos()).Line
			if len(call.Args) == 0 {
				t.Errorf("%s line %d calls os.%s with no mode at all", pf.name, line, sel.Sel.Name)
				return true
			}
			lit, ok := call.Args[len(call.Args)-1].(*ast.BasicLit)
			if !ok {
				t.Errorf("%s line %d: os.%s must take its mode as a literal %s, not a computed value",
					pf.name, line, sel.Sel.Name, allowedModeLiterals)
				return true
			}
			got, err := strconv.ParseInt(lit.Value, 0, 32)
			if err != nil || got != want {
				t.Errorf("%s line %d calls os.%s with mode %s, want %s",
					pf.name, line, sel.Sel.Name, lit.Value, strconv.FormatInt(want, 8))
			}
			return true
		})
	}
}

// TestEveryFileAndDirModes checks what the source-level guard above cannot: the modes
// the filesystem ended up with. It walks a root storage has written into and requires
// every directory to be 0700 and every file 0600, so a mode that arrives by a route the
// source scan does not look at — os.CreateTemp's default, a file renamed into place
// from a temp of another shape, a mode applied by a helper — still fails a test.
func TestEveryFileAndDirModes(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf

	m := mustCreate(t, st, "modes")
	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "x"})
	mustAppend(t, st, m.ID, Entry{
		Role: RoleChoice, Author: TokenAuthorPrefix + "orc.ai",
		OfferID: "offerA", Prompt: "which?", Reply: true,
		Options: []Option{{ID: "o1", Name: "left"}},
	})
	if err := st.UpdateMeta(m.ID, func(mm *Meta) error { mm.LiveOffer = "offerA"; return nil }); err != nil {
		t.Fatal(err)
	}
	// A second conversation: one lucky directory proves less than two.
	second := mustCreate(t, st, "modes again")
	mustAppend(t, st, second.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "y"})

	if _, err := st.List(); err != nil {
		t.Fatal(err)
	}

	// A umask can only take bits away, so the test asks that group and other hold
	// nothing and the owner still has what storage asked for, rather than naming one
	// exact value and depending on the umask of whoever runs the tests.
	var seen []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil // t.TempDir's own mode is the test harness's choice
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		perm := fi.Mode().Perm()
		want := os.FileMode(fileMode)
		if fi.IsDir() {
			want = os.FileMode(dirMode)
		}
		seen = append(seen, rel)
		if perm&^want != 0 {
			t.Errorf("%s has mode %o, which is more than the %o storage asks for", rel, perm, want)
		}
		if perm&want != want {
			t.Errorf("%s has mode %o, which is less than the %o storage asks for", rel, perm, want)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if len(seen) < 6 {
		t.Fatalf("walk of %s found %d entries, want the conversations directory, two conversation "+
			"directories and their files: %v", root, len(seen), seen)
	}
}

// TestEverythingLandsUnderTheRoot pins the layout: the only paths storage touches
// are the ones under the directory New was given.
func TestEverythingLandsUnderTheRoot(t *testing.T) {
	root := newRoot(t)
	st := New(root)
	st.Warn = (&warnings{}).logf

	m := mustCreate(t, st, "layout")
	mustAppend(t, st, m.ID, Entry{Role: RoleUser, Author: AuthorApp, Content: "x"})
	if err := st.UpdateMeta(m.ID, func(mm *Meta) error { mm.LiveOffer = "offerA"; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.List(); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"conversations",
		filepath.Join("conversations", m.ID),
		filepath.Join("conversations", m.ID, "log.jsonl"),
		filepath.Join("conversations", m.ID, "meta.json"),
	}

	var got []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		got = append(got, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("root holds %v, want exactly %v", got, want)
	}
}

// TestRootThatDoesNotExistYet: New stores the path and creates nothing; a store over
// a root that is not there reads as empty instead of falling back to another path.
func TestRootThatDoesNotExistYet(t *testing.T) {
	root := filepath.Join(newRoot(t), "not-created-yet")
	st := New(root)
	st.Warn = (&warnings{}).logf

	if got, err := st.List(); err != nil || len(got.Metas) != 0 || len(got.Damaged) != 0 {
		t.Fatalf("List over a missing root = %+v, %v; want nothing and no error", got, err)
	}
	if _, err := st.Read("nosuchconv"); err == nil {
		t.Fatal("Read over a missing root reported no error")
	}
	if fi, err := os.Stat(root); err == nil && fi.IsDir() {
		t.Errorf("New created %s before it was asked to write", root)
	}
}

// TestAnEmptyRootIsUsedExactlyAsGiven pins the boundary New documents rather than polices:
// the root is taken verbatim, so an empty one means ./conversations under whatever the
// process's working directory turns out to be at the time of a write. Storage cannot tell an
// unset data_dir from a path someone chose, so refusing is whoever wires the config; what this
// package owes is that an empty root is not silently treated as something else — it really is
// a relative path, and it works.
//
// t.Chdir puts the working directory back when the test ends, and nothing here runs in
// parallel, which is the only reason a test may touch a process-wide value like it.
func TestAnEmptyRootIsUsedExactlyAsGiven(t *testing.T) {
	cwd := newRoot(t)
	t.Chdir(cwd)

	st := New("")
	st.Warn = (&warnings{}).logf
	m := mustCreate(t, st, "relative root")
	if _, err := os.Stat(filepath.Join(cwd, conversationsDir, m.ID, metaFileName)); err != nil {
		t.Errorf("Create over an empty root did not write under the working directory: %v", err)
	}

	got, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Metas) != 1 || got.Metas[0].ID != m.ID || len(got.Damaged) != 0 {
		t.Errorf("List over the relative root = %+v, want the one conversation written there",
			got.Metas)
	}
}
