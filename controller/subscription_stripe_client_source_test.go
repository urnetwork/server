package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The packages of stripe-go a service file may import: the types, the client that
// carries its caller's key (stripeClient), and the webhook signature check. The
// others (customer, invoice, subscription, ...) send stripe.Key, one variable of
// the process that nothing sets.
var stripeSourcePackages = []string{"", "/client", "/webhook"}

// Each use of the process-wide Stripe key in a source file: an import of a
// stripe-go package that sends it, and stripe.Key itself.
func stripeSourceProcessKeyUses(fileSet *token.FileSet, file *ast.File) (uses []string) {
	rootNames := map[string]bool{}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		rest, ok := strings.CutPrefix(path, "github.com/stripe/stripe-go")
		if !ok {
			continue
		}
		if version, subpackage, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/"); strings.HasPrefix(version, "v") {
			rest = ""
			if subpackage != "" {
				rest = "/" + subpackage
			}
		}
		if !slices.Contains(stripeSourcePackages, rest) {
			uses = append(uses, fileSet.Position(spec.Pos()).String()+" imports "+path)
		}
		if rest == "" {
			name := "stripe"
			if spec.Name != nil {
				name = spec.Name.Name
			}
			rootNames[name] = true
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		if selector, ok := node.(*ast.SelectorExpr); ok && selector.Sel.Name == "Key" {
			if name, ok := selector.X.(*ast.Ident); ok && name.Obj == nil && rootNames[name.Name] {
				uses = append(uses, fileSet.Position(selector.Pos()).String()+" uses "+name.Name+".Key")
			}
		}
		return true
	})
	if rootNames["."] {
		uses = append(uses, fileSet.Position(file.Pos()).String()+" imports stripe-go with a dot, which hides its Key")
	}
	return
}

// No service file sends or sets the process-wide Stripe key. Since nothing sets it,
// a call through one of stripe-go's package functions goes out without a key and
// Stripe refuses it. A branch from before the change brings such a call in without
// a merge conflict.
func TestNoServiceFileUsesTheProcessWideStripeKey(t *testing.T) {
	fileSet := token.NewFileSet()
	imports := 0
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "third_party" || name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") && name != ".." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution|parser.ImportsOnly)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
			return strings.Contains(spec.Path.Value, "github.com/stripe/stripe-go")
		}) {
			return nil
		}
		imports += 1
		file, err = parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			return err
		}
		for _, use := range stripeSourceProcessKeyUses(fileSet, file) {
			t.Errorf("%s: call Stripe through stripeClient()", use)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if imports == 0 {
		t.Fatal("no service file imports stripe-go: the test reads the wrong files")
	}
}

func TestStripeSourceProcessKeyUsesAreFound(t *testing.T) {
	for source, want := range map[string]int{
		`import "github.com/stripe/stripe-go/v85"; var _ = stripe.String("")`:                                                  0,
		`import ("github.com/stripe/stripe-go/v85/client"; "github.com/stripe/stripe-go/v85/webhook")`:                         0,
		`import "github.com/stripe/stripe-go/v85/invoice"`:                                                                     1,
		`import "github.com/stripe/stripe-go/v85/checkout/session"`:                                                            1,
		`import "github.com/stripe/stripe-go/v90/invoice"`:                                                                     1,
		`import "github.com/stripe/stripe-go/invoice"`:                                                                         1,
		`import "github.com/stripe/stripe-go/v85"; func set() { stripe.Key = "k" }`:                                            1,
		`import other "github.com/stripe/stripe-go/v85"; func set() { other.Key = "k" }`:                                       1,
		`import . "github.com/stripe/stripe-go/v85"; func set() { Key = "k" }`:                                                 1,
		`import "github.com/stripe/stripe-go/v85"; func read() string { stripe := struct{ Key string }{}; return stripe.Key }`: 0,
		`type pair struct{ Key string }; func read(stripe pair) string { return stripe.Key }`:                                  0,
	} {
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, "source.go", "package source; "+source, 0)
		if err != nil {
			t.Fatal(err)
		}
		if uses := stripeSourceProcessKeyUses(fileSet, file); len(uses) != want {
			t.Errorf("%s: found %q, want %d", source, uses, want)
		}
	}
}
