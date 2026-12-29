package server

// The stats push's label rule, checked over every non-test go file of this
// repository with go/parser: no metric has a label of a name the push adds
// itself (StatsPushReservedLabelNames), or it stops the push of every metric of
// its process from its first series on. The rule reads the label names given to
// the prometheus constructors, as a metric may register long after its process
// starts. The commands that push check the metrics of the libraries they link
// too (internal/statspushlabels).
//
// A label name has to be readable where it is given: a string, a constant or a
// list of these in the same package, or the parameter of a function whose calls
// give it so. What the rule can't read it reports.

import (
	"fmt"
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

// The constructors that take label names, by the argument that has them.
var statsPushLabelArgs = map[string]int{
	"NewCounterVec":   1,
	"NewGaugeVec":     1,
	"NewHistogramVec": 1,
	"NewSummaryVec":   1,
	"NewUntypedVec":   1,
	"NewDesc":         2,
}

// Reads the label names of one package's metrics.
type statsPushLabelReader struct {
	fset *token.FileSet
	// what the names of the package stand for
	values map[string][]ast.Expr
	// the names of the function values, and the calls of the package by name
	literalNames map[*ast.FuncLit]string
	calls        map[string][]*ast.CallExpr
	findings     []string
	labelCount   int
}

func newStatsPushLabelReader(fset *token.FileSet, files []*ast.File) *statsPushLabelReader {
	reader := &statsPushLabelReader{
		fset:         fset,
		values:       map[string][]ast.Expr{},
		literalNames: map[*ast.FuncLit]string{},
		calls:        map[string][]*ast.CallExpr{},
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			if general, ok := decl.(*ast.GenDecl); ok {
				statsPushLabelValues(general, reader.values)
			}
		}
		all := map[string][]ast.Expr{}
		statsPushLabelValues(file, all)
		for name, exprs := range all {
			for _, expr := range exprs {
				if literal, ok := expr.(*ast.FuncLit); ok {
					reader.literalNames[literal] = name
				}
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
				switch function := call.Fun.(type) {
				case *ast.Ident:
					reader.calls[function.Name] = append(reader.calls[function.Name], call)
				case *ast.SelectorExpr:
					reader.calls[function.Sel.Name] = append(reader.calls[function.Sel.Name], call)
				}
			}
			return true
		})
	}
	return reader
}

// Adds what the names defined under node stand for: a name that is given more
// than once stands for each, and one that ranges over a list for the list.
func statsPushLabelValues(node ast.Node, values map[string][]ast.Expr) {
	assign := func(name ast.Expr, value ast.Expr) {
		if ident, ok := name.(*ast.Ident); ok {
			values[ident.Name] = append(values[ident.Name], value)
		}
	}
	ast.Inspect(node, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.ValueSpec:
			for i, name := range node.Names {
				if len(node.Names) == len(node.Values) {
					assign(name, node.Values[i])
				}
			}
		case *ast.AssignStmt:
			for i, name := range node.Lhs {
				if len(node.Lhs) == len(node.Rhs) {
					assign(name, node.Rhs[i])
				}
			}
		case *ast.RangeStmt:
			if node.Value != nil {
				assign(node.Value, node.X)
			}
		}
		return true
	})
}

func (self *statsPushLabelReader) report(pos token.Pos, what string) {
	finding := fmt.Sprintf("%s:%d: %s", filepath.ToSlash(self.fset.Position(pos).Filename), self.fset.Position(pos).Line, what)
	if !slices.Contains(self.findings, finding) {
		self.findings = append(self.findings, finding)
	}
}

// Reads one label name, or a list of them, given inside the functions of
// enclosing, the innermost last.
func (self *statsPushLabelReader) read(expr ast.Expr, enclosing []ast.Node, depth int) {
	if depth == 8 {
		self.report(expr.Pos(), "a metric's label names are defined in a circle")
		return
	}
	switch expr := expr.(type) {
	case *ast.BasicLit:
		self.labelCount += 1
		if labelName, _ := strconv.Unquote(expr.Value); slices.Contains(StatsPushReservedLabelNames(), labelName) {
			self.report(expr.Pos(), fmt.Sprintf("the label %s is one the stats push adds itself; name it otherwise, for example upstream_%s", labelName, labelName))
		}
		return
	case *ast.CompositeLit:
		for _, element := range expr.Elts {
			if pair, ok := element.(*ast.KeyValueExpr); ok {
				// constant labels: name to value
				element = pair.Key
			}
			self.read(element, enclosing, depth+1)
		}
		return
	case *ast.Ident:
		if expr.Name == "nil" {
			return
		}
		if args, ok := self.parameterArgs(expr.Name, enclosing); ok {
			for _, arg := range args {
				self.read(arg, nil, depth+1)
			}
			return
		}
		// a name of the function stands before the package's
		values := map[string][]ast.Expr{}
		if 0 < len(enclosing) {
			statsPushLabelValues(enclosing[0], values)
		}
		if len(values[expr.Name]) == 0 {
			values = self.values
		}
		if exprs := values[expr.Name]; 0 < len(exprs) {
			for _, value := range exprs {
				self.read(value, enclosing, depth+1)
			}
			return
		}
	case *ast.CallExpr:
		if name, ok := expr.Fun.(*ast.Ident); ok && name.Name == "append" {
			for _, arg := range expr.Args {
				self.read(arg, enclosing, depth+1)
			}
			return
		}
	}
	self.report(expr.Pos(), "a metric's label names can't be read here; write them as strings or constants of this package")
}

// What the package's calls give for the parameter of an enclosing function;
// not ok when no such parameter has the name, or when no call is found.
func (self *statsPushLabelReader) parameterArgs(name string, enclosing []ast.Node) (args []ast.Expr, ok bool) {
	for _, node := range slices.Backward(enclosing) {
		var functionType *ast.FuncType
		functionName := ""
		switch node := node.(type) {
		case *ast.FuncDecl:
			functionType, functionName = node.Type, node.Name.Name
		case *ast.FuncLit:
			functionType, functionName = node.Type, self.literalNames[node]
		}
		i := 0
		for _, field := range functionType.Params.List {
			for _, parameter := range field.Names {
				if parameter.Name == name {
					_, variadic := field.Type.(*ast.Ellipsis)
					for _, call := range self.calls[functionName] {
						if variadic {
							args = append(args, call.Args[min(i, len(call.Args)):]...)
							ok = true
						} else if i < len(call.Args) {
							args = append(args, call.Args[i])
							ok = true
						}
					}
					return
				}
				i += 1
			}
		}
	}
	return
}

func (self *statsPushLabelReader) readFile(file *ast.File) {
	prometheusName := ""
	for _, spec := range file.Imports {
		if importPath, _ := strconv.Unquote(spec.Path.Value); importPath == "github.com/prometheus/client_golang/prometheus" {
			prometheusName = "prometheus"
			if spec.Name != nil {
				prometheusName = spec.Name.Name
			}
		}
	}
	if prometheusName == "" {
		return
	}
	// the name of a selector of the prometheus package; "" for any other
	ofPrometheus := func(expr ast.Expr) string {
		if selector, ok := expr.(*ast.SelectorExpr); ok {
			if ident, ok := selector.X.(*ast.Ident); ok && ident.Name == prometheusName {
				return selector.Sel.Name
			}
		}
		return ""
	}
	nodes := []ast.Node{}
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			nodes = nodes[:len(nodes)-1]
			return true
		}
		nodes = append(nodes, node)
		enclosing := func() (functions []ast.Node) {
			for _, node := range nodes {
				switch node.(type) {
				case *ast.FuncDecl, *ast.FuncLit:
					functions = append(functions, node)
				}
			}
			return
		}
		switch node := node.(type) {
		case *ast.CallExpr:
			if i, ok := statsPushLabelArgs[ofPrometheus(node.Fun)]; ok && i < len(node.Args) {
				self.read(node.Args[i], enclosing(), 0)
			}
		case *ast.CompositeLit:
			// constant labels, and the ones a series is asked for with
			if ofPrometheus(node.Type) == "Labels" {
				self.read(node, enclosing(), 0)
			}
		}
		return true
	})
}

// Every metric of this repository leaves the push its own label names.
func TestStatsPushLabelRule(t *testing.T) {
	// this package is the repository root
	if _, err := os.Stat("go.mod"); err != nil {
		t.Fatalf("the rule walks from the repository root, but this package has no go.mod: %v", err)
	}
	fset := token.NewFileSet()
	packages := map[string][]*ast.File{}
	err := filepath.WalkDir(".", func(osPath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			// what the go tool leaves out of a module's packages, and the vendored forks
			if osPath != "." && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" || name == "node_modules" || osPath == "third_party") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, osPath, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		packages[filepath.Dir(osPath)] = append(packages[filepath.Dir(osPath)], file)
		return nil
	})
	if err != nil {
		t.Fatalf("walk the repository: %v", err)
	}
	labelCount := 0
	for _, files := range packages {
		reader := newStatsPushLabelReader(fset, files)
		for _, file := range files {
			reader.readFile(file)
		}
		labelCount += reader.labelCount
		for _, finding := range reader.findings {
			t.Error(finding)
		}
	}
	if labelCount < 500 {
		t.Errorf("the walk read %d label names, so it read the wrong tree", labelCount)
	}
}

// The rule finds a reserved name in each place a metric can have it, and says
// so when it can't read one, so a pass over the repository means something.
func TestStatsPushLabelRuleFindsEachViolation(t *testing.T) {
	const vec = `var c = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "a"}, `
	const helper = `func newVec(name string, labels []string) { prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, labels) }; `
	const variadic = `func newVec(name string, labels ...string) { prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name}, labels) }; `
	for _, c := range []struct {
		source      string
		expectCount int
	}{
		{vec + `[]string{"site_host", "outcome"})`, 0},
		{vec + `[]string{"outcome", "host"})`, 1},
		{vec + `[]string{"env",
			"block",
			"instance"})`, 3},
		{vec + `nil)`, 0},
		{`const label = "service"; ` + vec + `[]string{label})`, 1},
		{`var labels = []string{"job"}; ` + vec + `labels)`, 1},
		{`var labels = []string{"outcome"}; ` + vec + `append(labels, "host"))`, 1},
		{`var labels = append(labels, "outcome"); ` + vec + `labels)`, 1},
		{`func f() { labels := []string{"host"}; prometheus.NewGaugeVec(prometheus.GaugeOpts{}, labels) }`, 1},
		{`var labels = []string{"outcome"}; func f(name string) { labels := []string{name}; _ = labels }; ` + vec + `labels)`, 0},
		{`func f() { for _, label := range []string{"outcome", "host"} { prometheus.NewGaugeVec(prometheus.GaugeOpts{}, []string{label}) } }`, 1},
		{`func f() { labels := []string{"kind"}; for _, name := range labels { prometheus.NewDesc(name, "", labels, nil) } }`, 0},
		{helper, 1},
		{helper + `var a, b = newVec("host", []string{"outcome"}), newVec("b", nil)`, 0},
		{helper + `var a, b = newVec("a", []string{"outcome"}), newVec("b", []string{"host"})`, 1},
		{variadic + `var a, b = newVec("host"), newVec("b", "outcome")`, 0},
		{variadic + `var a = newVec("a", "outcome", "host")`, 1},
		{`func f() { desc := func(name string, labels ...string) { prometheus.NewDesc(name, "", labels, nil) }; desc("host", "outcome"); desc("a", "host") }`, 1},
		{`var d = prometheus.NewDesc("host", "host", []string{"kind"}, prometheus.Labels{"outcome": "host"})`, 0},
		{`var d = prometheus.NewDesc("a", "a", []string{"host"}, nil)`, 1},
		{`var d = prometheus.NewDesc("a", "a", nil, prometheus.Labels{"host": "a"})`, 1},
		{`var g = prometheus.NewGauge(prometheus.GaugeOpts{Name: "a", ConstLabels: prometheus.Labels{"instance": "a"}})`, 1},
		{`func f() { other.NewCounterVec(nil, []string{"host"}) }`, 0},
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "a.go", `package a; import "github.com/prometheus/client_golang/prometheus"; `+c.source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		reader := newStatsPushLabelReader(fset, []*ast.File{file})
		reader.readFile(file)
		if len(reader.findings) != c.expectCount {
			t.Errorf("%d findings, want %d: %s\n%s", len(reader.findings), c.expectCount, c.source, strings.Join(reader.findings, "\n"))
		}
	}
}
