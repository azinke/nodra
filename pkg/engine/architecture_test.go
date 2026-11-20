package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCoreDoesNotDependOnAdaptersOrGlobalOutput(t *testing.T) {
	for _, dir := range []string{".", "../workflow"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			imports := make(map[string]string)
			for _, spec := range file.Imports {
				name, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					t.Fatal(err)
				}
				for _, forbidden := range []string{
					"github.com/azinke/nodra/internal/",
					"github.com/azinke/nodra/pkg/frontend/",
					"github.com/azinke/nodra/pkg/backend/",
					"github.com/azinke/nodra/pkg/secret/keyring",
					"github.com/azinke/nodra/pkg/secret/env",
					"github.com/spf13/",
					"golang.org/x/term",
					"gopkg.in/yaml",
				} {
					if strings.HasPrefix(name, forbidden) {
						t.Errorf("%s imports adapter/UI dependency %s", path, name)
					}
				}
				// The engine reaches artifacts and caches only through FileStore.
				for _, forbidden := range []string{"storage", "cache", "pathglob", "transfer", "pages"} {
					if dir == "." && strings.HasPrefix(name, "github.com/azinke/nodra/pkg/"+forbidden) {
						t.Errorf("%s imports file transfer adapter %s", path, name)
					}
				}
				alias := filepath.Base(name)
				if spec.Name != nil {
					alias = spec.Name.Name
				}
				imports[alias] = name
			}
			ast.Inspect(file, func(node ast.Node) bool {
				selector, ok := node.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := selector.X.(*ast.Ident)
				if !ok {
					return true
				}
				switch imports[pkg.Name] {
				case "os":
					switch selector.Sel.Name {
					case "Stdout", "Stderr", "Stdin", "Exit", "Getenv", "LookupEnv", "Environ":
						t.Errorf("%s uses process-global os.%s in the core", path, selector.Sel.Name)
					}
				case "fmt":
					switch selector.Sel.Name {
					case "Print", "Printf", "Println":
						t.Errorf("%s prints to process-global output", path)
					}
				}
				return true
			})
		}
	}
}
