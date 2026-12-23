// Package arch checks how the repository is laid out.
package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	root    = "../.."
	testkit = "github.com/legrch/netgex/internal/testkit"
)

var oneWord = regexp.MustCompile(`^[a-z0-9]+(_test|\.pb|\.pb\.gw|_grpc\.pb|\.connect)?\.go$`)

// Every file of code has its test next to it, and every test the file it tests. What
// starts a server or a process, or needs a database, is in tests, by its kind.
func TestLayout(t *testing.T) {
	files := goFiles(t)
	if len(files) == 0 {
		t.Fatal("the walk does not see the repository")
	}
	for _, name := range files {
		if !oneWord.MatchString(path.Base(name)) {
			t.Errorf("%s: a file is named with one lower-case word", name)
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, name), nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if ast.IsGenerated(file) {
			continue
		}
		source, isTest := strings.CutSuffix(name, "_test.go")
		switch {
		case strings.HasPrefix(name, "tests/"):
			if !isTest {
				t.Errorf("%s: tests holds tests only, and what they share is in internal/testkit", name)
			}
		case strings.HasPrefix(name, "internal/testkit/"):
		case isTest:
			// A file with one example and its types is what the documentation shows as a
			// whole program, and it has to be on its own for that
			if path.Base(name) != "example_test.go" && !slices.Contains(files, source+".go") {
				t.Errorf("%s: there is no %s.go: put the tests with the file they test, or in tests", name, path.Base(source))
			}
		default:
			if hasFunctions(file) && !slices.Contains(files, strings.TrimSuffix(name, ".go")+"_test.go") {
				t.Errorf("%s: it has no test next to it", name)
			}
			if importsTestkit(file) {
				t.Errorf("%s: only tests import the test kit", name)
			}
		}
	}
}

// goFiles returns the Go files of the repository but the examples, by their paths from
// its root.
func goFiles(t *testing.T) (files []string) {
	t.Helper()
	err := fs.WalkDir(os.DirFS(root), ".", func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && (name == "examples" || name != "." && strings.HasPrefix(entry.Name(), ".")):
			return fs.SkipDir
		case !entry.IsDir() && path.Ext(name) == ".go":
			files = append(files, name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func importsTestkit(file *ast.File) bool {
	return slices.ContainsFunc(file.Imports, func(imported *ast.ImportSpec) bool {
		return strings.HasPrefix(strings.Trim(imported.Path.Value, `"`), testkit)
	})
}

func hasFunctions(file *ast.File) bool {
	return slices.ContainsFunc(file.Decls, func(declaration ast.Decl) bool {
		_, ok := declaration.(*ast.FuncDecl)
		return ok
	})
}
