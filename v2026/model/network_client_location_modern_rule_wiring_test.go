package model

// Pins, from the source, that every lookup is prepared by the modern rule
// (network_client_location_modern_rule.go): the rule is applied where each
// lookup is made, so a lookup added later without it would answer providers
// that are not modern. Only go/ast and file names are used, so the test runs
// without the test environment, and fails against the source before the rule.

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every production call of FindProviders2, in this package or through the
// model import, takes its request from FindProviders2ForLookup; a file that
// passes FindProviders2 on as a function value (the api's handlers wrap it)
// prepares its requests with FindProviders2ForLookup too; and nothing but the
// rule applies the Quality pool rule alone. The lookups known today are
// among those found, so the walk cannot pass by finding none.
func TestEveryLookupIsPreparedByTheModernRule(t *testing.T) {
	root := ".."
	ruleFile := filepath.Join("model", "network_client_location_modern_rule.go")
	modelImportPath := "github.com/urnetwork/server/v2026/model"
	skipDirs := map[string]bool{".git": true, "third_party": true, "node_modules": true, "testdata": true}

	lookupFiles := map[string]bool{}
	problems := []string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && skipDirs[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(data, []byte("FindProviders2")) {
			return nil
		}
		relativePath, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fileset := token.NewFileSet()
		file, err := parser.ParseFile(fileset, path, data, parser.SkipObjectResolution)
		if err != nil {
			return err
		}

		// how this file names the model package's identifiers: bare inside
		// the package, else through its import name
		inModel := file.Name.Name == "model" && filepath.Dir(relativePath) == "model"
		modelName := ""
		for _, importSpec := range file.Imports {
			importPath, err := strconv.Unquote(importSpec.Path.Value)
			if err != nil || importPath != modelImportPath {
				continue
			}
			modelName = "model"
			if importSpec.Name != nil {
				modelName = importSpec.Name.Name
			}
		}
		names := func(expression ast.Expr, name string) bool {
			switch value := expression.(type) {
			case *ast.Ident:
				return inModel && value.Name == name
			case *ast.SelectorExpr:
				identifier, ok := value.X.(*ast.Ident)
				return ok && modelName != "" && identifier.Name == modelName && value.Sel.Name == name
			}
			return false
		}

		calledFuns := map[ast.Expr]bool{}
		callsForLookup := false
		valueReferences := []token.Pos{}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			calledFuns[call.Fun] = true
			switch {
			case names(call.Fun, "FindProviders2ForLookup"):
				callsForLookup = true
			case names(call.Fun, "FindProviders2WithQualityPool"):
				if relativePath != ruleFile {
					problems = append(problems, fileset.Position(call.Pos()).String()+": applies the Quality pool rule without the modern rule")
				}
			case names(call.Fun, "FindProviders2"):
				lookupFiles[relativePath] = true
				if len(call.Args) == 0 {
					problems = append(problems, fileset.Position(call.Pos()).String()+": calls FindProviders2 without a request")
					break
				}
				prepared, ok := call.Args[0].(*ast.CallExpr)
				if !ok || !names(prepared.Fun, "FindProviders2ForLookup") {
					problems = append(problems, fileset.Position(call.Pos()).String()+": calls FindProviders2 with a request FindProviders2ForLookup did not prepare")
				}
			}
			return true
		})
		ast.Inspect(file, func(node ast.Node) bool {
			if expression, ok := node.(ast.Expr); ok && !calledFuns[expression] && names(expression, "FindProviders2") {
				if _, ok := expression.(*ast.SelectorExpr); ok {
					valueReferences = append(valueReferences, expression.Pos())
				}
			}
			return true
		})
		if 0 < len(valueReferences) {
			lookupFiles[relativePath] = true
			if !callsForLookup {
				problems = append(problems, fileset.Position(valueReferences[0]).String()+": passes FindProviders2 on, and prepares no request with FindProviders2ForLookup")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range problems {
		t.Error(problem)
	}

	for _, path := range []string{
		filepath.Join("api", "handlers", "network_client_location_handlers.go"),
		filepath.Join("localclient", "authority.go"),
		filepath.Join("model", "proxy_unique_exit_model.go"),
		filepath.Join("model", "proxy_exit_class_model.go"),
	} {
		if !lookupFiles[path] {
			found := []string{}
			for lookupFile := range lookupFiles {
				found = append(found, lookupFile)
			}
			slices.Sort(found)
			t.Errorf("the lookups of %s were not found; found %v", path, found)
		}
	}
}
