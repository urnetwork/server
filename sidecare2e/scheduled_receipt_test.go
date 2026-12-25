//go:build !sidecar_e2e

// Reads the suite's own source to hold that every scheduled case prints the qualification line that run.py takes as
// its proof. It builds without the end-to-end tags, so it runs with the ordinary tests.

package sidecare2e

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The line that run.py takes as a scheduled case's proof, in the source of whatever prints it.
const receiptMark = "SIDECAR_E2E_QUALIFICATION"

// What the reading of the suite's source needs to know of it.
type receiptSourceSettings struct {
	Folder string
	// The build that every user phase gets, as run.py's USER_BUILD_TAGS and NATIVE_BUILD_TAG have it.
	Goos   string
	Goarch string
	Tags   []string
	// The suite's function that takes a planned case out of the longer name of a further test.
	CaseOf string
	// Its rule, which is the suite's own.
	CaseName *regexp.Regexp
}

// The suite as the Linux image builds it, with every tag of its user phases.
func defaultReceiptSourceSettings() *receiptSourceSettings {
	return &receiptSourceSettings{
		Folder:   ".",
		Goos:     "linux",
		Goarch:   "arm64",
		Tags:     []string{"sidecar_pending", "sidecar_e2e", "sidecar_localstack", "sidecar_testhooks", "sidecar_native_s5"},
		CaseOf:   "userCaseOf",
		CaseName: regexp.MustCompile(`^[A-Z]+-[0-9]+`),
	}
}

// The strings an expression may stand for. Unknown says that the source alone doesn't tell all of them.
type receiptValue struct {
	texts   []string
	unknown bool
}

var receiptUnknown = receiptValue{unknown: true}

func receiptText(texts ...string) receiptValue {
	return receiptValue{texts: slices.Compact(slices.Sorted(slices.Values(texts)))}
}

// The texts of both.
func (self receiptValue) or(other receiptValue) receiptValue {
	value := receiptText(slices.Concat(self.texts, other.texts)...)
	value.unknown = self.unknown || other.unknown
	return value
}

// The texts after change, as unknown as before.
func (self receiptValue) each(change func(text string) string) receiptValue {
	texts := []string{}
	for _, text := range self.texts {
		texts = append(texts, change(text))
	}
	value := receiptText(texts...)
	value.unknown = self.unknown
	return value
}

// Every text of this one with every text of the other after it.
func (self receiptValue) and(other receiptValue) receiptValue {
	value := receiptValue{unknown: self.unknown || other.unknown}
	for _, text := range self.texts {
		value = value.or(other.each(func(more string) string { return text + more }))
	}
	return value
}

func (self receiptValue) none() bool {
	return len(self.texts) == 0 && !self.unknown
}

// The texts as a failure prints them.
func (self receiptValue) String() string {
	names := []string{}
	for _, text := range self.texts {
		names = append(names, cmp.Or(text, "no name"))
	}
	if self.unknown || self.none() {
		names = append(names, "something the source doesn't tell")
	}
	return strings.Join(names, " or ")
}

// Every element of a list, where the source doesn't say which.
const receiptAnyElement = "*"

// A value as the source writes it: an expression, and which of its results where it is a call with several.
type receiptExpr struct {
	expr   ast.Expr
	result int
	// a field of the struct it holds, by the field's name in JSON
	field string
	// the element of what the expression holds, by its index, or receiptAnyElement as a range takes them
	element string
}

// One place that prints the line: its case and variant are each a text of the format or an argument.
type receiptPrint struct {
	pos     token.Pos
	kase    receiptExpr
	variant receiptExpr
	texts   map[string]string
}

// A value and the unit that writes it down.
type receiptPlace struct {
	unit  types.Object
	value receiptExpr
}

// A function of the suite, or the value of one of its package variables, with what it does that matters here. The
// functions it writes in its body are part of it.
type receiptUnit struct {
	uses   []types.Object
	locals map[*types.Var][]receiptExpr
	prints []*receiptPrint
	// what it answers, for a value that is a call
	returns [][]ast.Expr
	params  []*types.Var
	// whether its first statement skips, as a test's does that says what it is missing
	skips bool
	// what it was read from
	body ast.Node
}

// The suite as one checked package. Its imports aren't read, so what another package answers is unknown.
type receiptSource struct {
	settings *receiptSourceSettings
	files    *token.FileSet
	info     *types.Info
	pkg      *types.Package
	units    map[types.Object]*receiptUnit
	// what the whole suite writes to a field, and what its calls give a parameter
	given map[*types.Var][]receiptPlace
}

type receiptNoImports struct{}

func (receiptNoImports) Import(path string) (*types.Package, error) {
	return nil, errors.New("not read")
}

// Reads the suite's files that the build of a user phase has.
func readReceiptSource(t *testing.T, settings *receiptSourceSettings) *receiptSource {
	t.Helper()
	self := &receiptSource{settings: settings, files: token.NewFileSet(), units: map[types.Object]*receiptUnit{}, given: map[*types.Var][]receiptPlace{}}
	wanted := build.Default
	wanted.GOOS, wanted.GOARCH, wanted.BuildTags = settings.Goos, settings.Goarch, settings.Tags
	paths, err := filepath.Glob(filepath.Join(settings.Folder, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{}
	for _, path := range paths {
		if matches, err := wanted.MatchFile(filepath.Split(path)); err != nil {
			t.Fatal(err)
		} else if !matches {
			continue
		}
		file, err := parser.ParseFile(self.files, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	self.info = &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	// The errors are those of the imports, and what the compiler refuses the build itself reports.
	config := &types.Config{Importer: receiptNoImports{}, Error: func(error) {}, FakeImportC: true}
	self.pkg, _ = config.Check("sidecare2e", self.files, files, self.info)
	bodies := []func(){}
	for _, file := range files {
		for _, decl := range file.Decls {
			bodies = append(bodies, self.addDecl(decl)...)
		}
	}
	for _, read := range bodies {
		read()
	}
	return self
}

// Adds what a declaration declares, and answers what is left to do once every function is known: to read the bodies.
func (self *receiptSource) addDecl(decl ast.Decl) (bodies []func()) {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		function, ok := self.info.Defs[decl.Name].(*types.Func)
		if !ok || decl.Body == nil {
			return nil
		}
		unit := &receiptUnit{}
		for _, field := range decl.Type.Params.List {
			for _, name := range field.Names {
				param, _ := self.info.Defs[name].(*types.Var)
				unit.params = append(unit.params, param)
			}
			if len(field.Names) == 0 {
				unit.params = append(unit.params, nil)
			}
		}
		if 0 < len(decl.Body.List) {
			if first, ok := decl.Body.List[0].(*ast.ExprStmt); ok {
				if call, ok := first.X.(*ast.CallExpr); ok {
					if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
						unit.skips = strings.HasPrefix(selector.Sel.Name, "Skip")
					}
				}
			}
		}
		self.units[function] = unit
		bodies = append(bodies, func() { self.readBody(function, unit, decl.Body) })
	case *ast.GenDecl:
		for _, spec := range decl.Specs {
			values, ok := spec.(*ast.ValueSpec)
			if !ok || decl.Tok != token.VAR {
				continue
			}
			unit := &receiptUnit{}
			for _, name := range values.Names {
				if variable := self.info.Defs[name]; variable != nil {
					self.units[variable] = unit
				}
			}
			if first := self.info.Defs[values.Names[0]]; first != nil {
				bodies = append(bodies, func() { self.readBody(first, unit, values) })
			}
		}
	}
	return bodies
}

// Notes what a body uses, hands on, writes and prints.
func (self *receiptSource) readBody(object types.Object, unit *receiptUnit, body ast.Node) {
	unit.locals, unit.body = map[*types.Var][]receiptExpr{}, body
	give := func(to *types.Var, value receiptExpr) {
		self.given[to] = append(self.given[to], receiptPlace{unit: object, value: value})
	}
	write := func(target ast.Expr, value receiptExpr) {
		switch target := ast.Unparen(target).(type) {
		case *ast.Ident:
			object := cmp.Or(self.info.Defs[target], self.info.Uses[target])
			if variable, ok := object.(*types.Var); ok {
				unit.locals[variable] = append(unit.locals[variable], value)
			}
		case *ast.SelectorExpr:
			if field := self.fieldOf(target); field != nil {
				give(field, value)
			}
		}
	}
	literals := 0
	stack := []ast.Node{}
	ast.Inspect(body, func(node ast.Node) bool {
		if node == nil {
			if _, literal := stack[len(stack)-1].(*ast.FuncLit); literal {
				literals--
			}
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, node)
		switch node := node.(type) {
		case *ast.FuncLit:
			literals++
		case *ast.ReturnStmt:
			if literals == 0 {
				unit.returns = append(unit.returns, node.Results)
			}
		case *ast.Ident:
			switch object := self.info.Uses[node].(type) {
			case *types.Func:
				if object.Pkg() == self.pkg {
					unit.uses = append(unit.uses, object.Origin())
				}
			case *types.Var:
				if object.Pkg() == self.pkg && object.Parent() == self.pkg.Scope() {
					unit.uses = append(unit.uses, object)
				}
			}
		case *ast.CallExpr:
			for _, callee := range self.calleesOf(node) {
				unit.uses = append(unit.uses, callee)
				if called := self.units[callee]; called != nil {
					for index, param := range called.params {
						for _, arg := range receiptArgs(callee, node, index) {
							give(param, receiptExpr{expr: arg})
						}
					}
				}
			}
			if print := self.printOf(node); print != nil {
				unit.prints = append(unit.prints, print)
			}
		case *ast.AssignStmt:
			if len(node.Lhs) == len(node.Rhs) {
				for index, target := range node.Lhs {
					write(target, receiptExpr{expr: node.Rhs[index]})
				}
			} else {
				for index, target := range node.Lhs {
					write(target, receiptExpr{expr: node.Rhs[0], result: index})
				}
			}
		case *ast.ValueSpec:
			for index, name := range node.Names {
				if len(node.Names) == len(node.Values) {
					write(name, receiptExpr{expr: node.Values[index]})
				} else if len(node.Values) == 1 {
					write(name, receiptExpr{expr: node.Values[0], result: index})
				}
			}
		case *ast.RangeStmt:
			if node.Value != nil {
				write(node.Value, receiptExpr{expr: node.X, element: receiptAnyElement})
			}
			if node.Key != nil {
				write(node.Key, receiptExpr{})
			}
		case *ast.CompositeLit:
			shape, ok := types.Unalias(receiptBase(self.info.TypeOf(node))).Underlying().(*types.Struct)
			if !ok {
				break
			}
			for index, element := range node.Elts {
				if pair, ok := element.(*ast.KeyValueExpr); ok {
					if key, ok := pair.Key.(*ast.Ident); ok {
						if field, ok := self.info.Uses[key].(*types.Var); ok {
							give(field.Origin(), receiptExpr{expr: pair.Value})
						}
					}
				} else if index < shape.NumFields() {
					give(shape.Field(index).Origin(), receiptExpr{expr: element})
				}
			}
		}
		return true
	})
}

// The type a pointer points to, or the type itself.
func receiptBase(kind types.Type) types.Type {
	if kind == nil {
		return types.Typ[types.Invalid]
	}
	if pointer, ok := types.Unalias(kind).Underlying().(*types.Pointer); ok {
		return pointer.Elem()
	}
	return kind
}

// The field a selector names, or nil where it names something else.
func (self *receiptSource) fieldOf(selector *ast.SelectorExpr) *types.Var {
	if selection := self.info.Selections[selector]; selection != nil && selection.Kind() == types.FieldVal {
		return selection.Obj().(*types.Var).Origin()
	}
	return nil
}

// The suite's functions a call may run: the one it names, or every type's method where it names an interface's.
func (self *receiptSource) calleesOf(call *ast.CallExpr) []*types.Func {
	target := ast.Unparen(call.Fun)
	switch index := target.(type) {
	case *ast.IndexExpr:
		target = index.X
	case *ast.IndexListExpr:
		target = index.X
	}
	var name *ast.Ident
	switch target := target.(type) {
	case *ast.Ident:
		name = target
	case *ast.SelectorExpr:
		name = target.Sel
		selection := self.info.Selections[target]
		if selection == nil || !types.IsInterface(selection.Recv()) {
			break
		}
		asked, _ := selection.Recv().Underlying().(*types.Interface)
		callees := []*types.Func{}
		for _, name := range self.pkg.Scope().Names() {
			named, ok := self.pkg.Scope().Lookup(name).(*types.TypeName)
			if !ok || types.IsInterface(named.Type()) || asked == nil {
				continue
			}
			pointer := types.NewPointer(named.Type())
			if types.Implements(pointer, asked) {
				if method, _, _ := types.LookupFieldOrMethod(pointer, true, self.pkg, target.Sel.Name); method != nil {
					if method, ok := method.(*types.Func); ok && method.Pkg() == self.pkg {
						callees = append(callees, method.Origin())
					}
				}
			}
		}
		return callees
	}
	if name != nil {
		if function, ok := self.info.Uses[name].(*types.Func); ok && function.Pkg() == self.pkg {
			return []*types.Func{function.Origin()}
		}
	}
	return nil
}

var receiptField = regexp.MustCompile(`"(\w+)":("[^"]*"|%\w|"%\w")`)

// What a call prints of the line, nil where it prints none. A format that takes the whole object as one argument has the
// fields of the struct that json.Marshal was given.
func (self *receiptSource) printOf(call *ast.CallExpr) *receiptPrint {
	for index, arg := range call.Args {
		value := self.info.Types[arg].Value
		if value == nil || value.Kind() != constant.String || !strings.Contains(constant.StringVal(value), receiptMark) {
			continue
		}
		format := constant.StringVal(value)
		print := &receiptPrint{pos: call.Pos(), texts: map[string]string{}}
		_, object, _ := strings.Cut(format, receiptMark)
		if strings.TrimSpace(object) == "%s" && index+1 < len(call.Args) {
			print.kase, print.variant = receiptExpr{expr: call.Args[index+1], field: "case"}, receiptExpr{expr: call.Args[index+1], field: "variant"}
			return print
		}
		for _, match := range receiptField.FindAllStringSubmatchIndex(object, -1) {
			name, text := object[match[2]:match[3]], object[match[4]:match[5]]
			if !strings.Contains(text, "%") {
				print.texts[name] = strings.Trim(text, `"`)
				continue
			}
			argument := index + 1 + strings.Count(object[:match[4]], "%")
			if argument < len(call.Args) {
				switch name {
				case "case":
					print.kase = receiptExpr{expr: call.Args[argument]}
				case "variant":
					print.variant = receiptExpr{expr: call.Args[argument]}
				}
			}
		}
		return print
	}
	return nil
}

// What a call gives a function's parameter, several where that takes any number.
func receiptArgs(callee *types.Func, call *ast.CallExpr, index int) []ast.Expr {
	signature := callee.Type().(*types.Signature)
	if signature.Variadic() && index == signature.Params().Len()-1 {
		if index < len(call.Args) {
			return call.Args[index:]
		}
		return nil
	}
	if index < len(call.Args) {
		return call.Args[index : index+1]
	}
	return nil
}

// The struct's field that a printed object's field of this name in JSON is marshalled from: the object is what the
// unit's call of json.Marshal answered.
func (self *receiptSource) marshalled(unit *receiptUnit, object ast.Expr, name string) *types.Var {
	variable, _ := ast.Unparen(object).(*ast.Ident)
	if variable == nil {
		return nil
	}
	held, _ := self.info.Uses[variable].(*types.Var)
	for _, value := range unit.locals[held] {
		call, ok := value.expr.(*ast.CallExpr)
		if !ok || types.ExprString(call.Fun) != "json.Marshal" || len(call.Args) != 1 {
			continue
		}
		if shape, ok := receiptBase(self.info.TypeOf(call.Args[0])).Underlying().(*types.Struct); ok {
			for index := range shape.NumFields() {
				if tag, _, _ := strings.Cut(reflect.StructTag(shape.Tag(index)).Get("json"), ","); cmp.Or(tag, shape.Field(index).Name()) == name {
					return shape.Field(index).Origin()
				}
			}
		}
	}
	return nil
}

// What one place prints when the test runs.
type receiptFound struct {
	pos     token.Pos
	kase    receiptValue
	variant receiptValue
}

// One test, and every unit of the suite that it may run. It errs toward too much: a function that is named counts as run.
type receiptWalk struct {
	source  *receiptSource
	test    types.Object
	reached map[types.Object]bool
	// what is being read now, so that a value made from itself ends
	reading map[receiptPlace]bool
}

// Every place that a test may print the line from, with the case and the variant that it may name there.
func (self *receiptSource) receiptsOf(test types.Object) []*receiptFound {
	walk := &receiptWalk{source: self, test: test, reached: map[types.Object]bool{test: true}, reading: map[receiptPlace]bool{}}
	units := []types.Object{test}
	for index := 0; index < len(units); index++ {
		if unit := self.units[units[index]]; unit != nil {
			for _, used := range unit.uses {
				if !walk.reached[used] {
					walk.reached[used] = true
					units = append(units, used)
				}
			}
		}
	}
	found := []*receiptFound{}
	for _, object := range units {
		if unit := self.units[object]; unit != nil {
			for _, print := range unit.prints {
				read := func(name string, value receiptExpr) receiptValue {
					if text, written := print.texts[name]; written {
						return receiptText(text)
					}
					return walk.read(receiptPlace{unit: object, value: value})
				}
				found = append(found, &receiptFound{pos: print.pos, kase: read("case", print.kase), variant: read("variant", print.variant)})
			}
		}
	}
	return found
}

// What the units that the test reaches give a field or a parameter.
func (self *receiptWalk) given(to *types.Var, element string) receiptValue {
	value := receiptValue{}
	for _, place := range self.source.given[to] {
		if self.reached[place.unit] {
			place.value.element = cmp.Or(place.value.element, element)
			value = value.or(self.read(place))
		}
	}
	return value
}

// What a field holds: the empty text where nothing that the test reaches sets it.
func (self *receiptWalk) held(field *types.Var, element string) receiptValue {
	if !slices.ContainsFunc(self.source.given[field], func(place receiptPlace) bool { return self.reached[place.unit] }) {
		return receiptText("")
	}
	return self.given(field, element)
}

// The texts a value may stand for, followed through calls, fields and variables. A place that is being read already
// adds nothing.
func (self *receiptWalk) read(place receiptPlace) receiptValue {
	unit, value := self.source.units[place.unit], place.value
	if value.expr == nil || unit == nil {
		return receiptUnknown
	}
	if self.reading[place] {
		return receiptValue{}
	}
	self.reading[place] = true
	defer delete(self.reading, place)
	if value.field != "" {
		if field := self.source.marshalled(unit, value.expr, value.field); field != nil {
			return self.held(field, "")
		}
		return receiptUnknown
	}
	if known := self.source.info.Types[value.expr].Value; known != nil {
		switch known.Kind() {
		case constant.String:
			return receiptText(constant.StringVal(known))
		case constant.Int:
			return receiptText(known.ExactString())
		}
		return receiptUnknown
	}
	read := func(expr ast.Expr, element string) receiptValue {
		return self.read(receiptPlace{unit: place.unit, value: receiptExpr{expr: expr, element: element}})
	}
	switch expr := value.expr.(type) {
	case *ast.ParenExpr:
		return read(expr.X, value.element)
	case *ast.BinaryExpr:
		if expr.Op != token.ADD {
			return receiptUnknown
		}
		return read(expr.X, "").and(read(expr.Y, ""))
	case *ast.Ident:
		variable, ok := self.source.info.Uses[expr].(*types.Var)
		if !ok {
			return receiptUnknown
		}
		sum := self.given(variable, value.element)
		owner := place.unit
		if self.source.units[variable] != nil {
			owner = variable
		}
		for _, local := range self.source.units[owner].locals[variable] {
			local.element = cmp.Or(local.element, value.element)
			sum = sum.or(self.read(receiptPlace{unit: owner, value: local}))
		}
		sum.unknown = sum.unknown || sum.none()
		return sum
	case *ast.SelectorExpr:
		if field := self.source.fieldOf(expr); field != nil {
			return self.held(field, value.element)
		}
	case *ast.IndexExpr:
		if known := self.source.info.Types[expr.Index].Value; known != nil && known.Kind() == constant.Int {
			return read(expr.X, known.ExactString())
		}
		return read(expr.X, receiptAnyElement)
	case *ast.CompositeLit:
		if value.element != "" {
			sum := receiptValue{}
			for _, element := range expr.Elts {
				if pair, ok := element.(*ast.KeyValueExpr); ok {
					element = pair.Value
				}
				sum = sum.or(read(element, ""))
			}
			return sum
		}
	case *ast.CallExpr:
		return self.readCall(expr, value, func(index int) receiptValue { return read(expr.Args[index], "") })
	}
	return receiptUnknown
}

// What a call answers: a conversion, one of the few functions whose rule is known here, or a function of the suite.
func (self *receiptWalk) readCall(call *ast.CallExpr, value receiptExpr, arg func(index int) receiptValue) receiptValue {
	if self.source.info.Types[call.Fun].IsType() && len(call.Args) == 1 {
		return arg(0)
	}
	switch name := types.ExprString(call.Fun); {
	case name == self.source.settings.CaseOf && len(call.Args) == 1:
		return arg(0).each(func(text string) string { return cmp.Or(self.source.settings.CaseName.FindString(text), text) })
	case name == "strings.Cut" && value.result == 0 && len(call.Args) == 2:
		separator := arg(1)
		if separator.unknown || len(separator.texts) != 1 {
			return receiptUnknown
		}
		return arg(0).each(func(text string) string {
			before, _, _ := strings.Cut(text, separator.texts[0])
			return before
		})
	case name == "strings.ToUpper" && len(call.Args) == 1:
		return arg(0).each(strings.ToUpper)
	case name == "t.Name":
		return receiptText(self.test.Name())
	case name == "fmt.Sprintf":
		format := arg(0)
		if format.unknown || len(format.texts) != 1 {
			return receiptUnknown
		}
		sum := receiptText("")
		for index, text := range regexp.MustCompile(`%[sdv]`).Split(format.texts[0], -1) {
			if 0 < index {
				if len(call.Args) <= index {
					return receiptUnknown
				}
				sum = sum.and(arg(index))
			}
			sum = sum.each(func(before string) string { return before + text })
		}
		sum.unknown = sum.unknown || strings.Contains(strings.Join(sum.texts, ""), "%")
		return sum
	case strings.HasSuffix(name, ".FindStringSubmatch") && len(call.Args) == 1:
		pattern := self.pattern(call.Fun.(*ast.SelectorExpr).X)
		index, err := strconv.Atoi(value.element)
		if pattern == nil || err != nil {
			return receiptUnknown
		}
		sum := arg(0)
		texts := []string{}
		for _, text := range sum.texts {
			if match := pattern.FindStringSubmatch(text); index < len(match) {
				texts = append(texts, match[index])
			}
		}
		read := receiptText(texts...)
		read.unknown = sum.unknown
		return read
	case name == "cmp.Or":
		sum := receiptValue{}
		for index := range call.Args {
			sum = sum.or(arg(index))
		}
		sum.texts = slices.DeleteFunc(slices.Clone(sum.texts), func(text string) bool { return text == "" })
		return sum
	}
	callees := self.source.calleesOf(call)
	sum := receiptValue{unknown: len(callees) == 0}
	for _, callee := range callees {
		called := self.source.units[callee]
		if called == nil {
			return receiptUnknown
		}
		for _, results := range called.returns {
			if len(results) <= value.result {
				return receiptUnknown
			}
			sum = sum.or(self.read(receiptPlace{unit: callee, value: receiptExpr{expr: results[value.result], element: value.element}}))
		}
	}
	return sum
}

// The expression that a package variable of the suite compiles, nil where expr is none such.
func (self *receiptWalk) pattern(expr ast.Expr) *regexp.Regexp {
	name, _ := expr.(*ast.Ident)
	if name == nil {
		return nil
	}
	variable, _ := self.source.info.Uses[name].(*types.Var)
	unit := self.source.units[variable]
	if unit == nil || len(unit.locals[variable]) != 1 {
		return nil
	}
	call, ok := unit.locals[variable][0].expr.(*ast.CallExpr)
	if !ok || types.ExprString(call.Fun) != "regexp.MustCompile" || len(call.Args) != 1 {
		return nil
	}
	if text := self.source.info.Types[call.Args[0]].Value; text != nil && text.Kind() == constant.String {
		return regexp.MustCompile(constant.StringVal(text))
	}
	return nil
}

// A `user` row of the schedule: one test, its variants, and the planned case the test belongs to.
type receiptRow struct {
	test     string
	kase     string
	variants []string
}

// The schedule's `user` rows, one for each test. A further test belongs to the case whose test name it extends, as
// run.py's planned_test has it.
func readReceiptRows(t *testing.T, folder string) []*receiptRow {
	t.Helper()
	lines := func(name string) (kept []string) {
		file, err := os.Open(filepath.Join(folder, name))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			if line, _, _ := strings.Cut(scanner.Text(), "#"); strings.TrimSpace(line) != "" {
				kept = append(kept, line)
			}
		}
		if err := scanner.Err(); err != nil {
			t.Fatal(err)
		}
		return kept
	}
	cases := map[string]string{}
	for _, line := range lines("user-tests.tsv") {
		if columns := strings.Split(line, "\t"); 1 < len(columns) {
			cases[columns[1]] = columns[0]
		}
	}
	rows := map[string]*receiptRow{}
	for _, line := range lines("scheduled-tests.txt") {
		words := strings.Fields(line)
		if len(words) < 5 || words[0] != "user" {
			continue
		}
		for _, test := range words[4:] {
			if strings.HasPrefix(test, "tags=") {
				continue
			}
			row := rows[test]
			if row == nil {
				row = &receiptRow{test: test}
				for name := range cases {
					extends := test == name || strings.HasPrefix(test, name) && 'A' <= test[len(name)] && test[len(name)] <= 'Z'
					if extends && len(row.kase) < len(name) {
						row.kase = name
					}
				}
				row.kase = cases[row.kase]
				rows[test] = row
			}
			row.variants = append(row.variants, words[2])
		}
	}
	return slices.SortedFunc(maps.Values(rows), func(a, b *receiptRow) int { return strings.Compare(a.test, b.test) })
}

// What run.py would refuse in every run of the row, read from the source alone: a passing test without exactly one line
// that names the row's case and variant. unjudged says why the source doesn't tell.
func (self *receiptSource) judge(row *receiptRow) (faults []string, unjudged string) {
	test := self.pkg.Scope().Lookup(row.test)
	unit := self.units[test]
	if unit == nil {
		return []string{fmt.Sprintf("%s is not in the build of a user phase", row.test)}, ""
	}
	if unit.skips {
		return nil, ""
	}
	where := func(prints []*receiptFound) string {
		places := []string{}
		for _, print := range prints {
			place := self.files.Position(print.pos)
			places = append(places, fmt.Sprintf("%s:%d as %s on %s", filepath.Base(place.Filename), place.Line, print.kase, print.variant))
		}
		return strings.Join(places, ", ")
	}
	const repair = "report it through reportUserCase or newUserVariantRun (user_receipt_test.go, user_variant_run_test.go)"
	prints := self.receiptsOf(test)
	right := slices.DeleteFunc(slices.Clone(prints), func(print *receiptFound) bool { return !slices.Contains(print.kase.texts, row.kase) })
	if len(right) == 0 {
		if slices.ContainsFunc(prints, func(print *receiptFound) bool { return print.kase.unknown }) {
			return nil, fmt.Sprintf("%s of %s prints its line at %s", row.test, row.kase, where(prints))
		}
		if len(prints) == 0 {
			return []string{fmt.Sprintf("%s reaches nothing that prints a line for %s: %s", row.test, row.kase, repair)}, ""
		}
		return []string{fmt.Sprintf("%s prints its line at %s, and never for %s: %s", row.test, where(prints), row.kase, repair)}, ""
	}
	for _, variant := range row.variants {
		serves := func(print *receiptFound) bool { return slices.Contains(print.variant.texts, variant) }
		certain := slices.DeleteFunc(slices.Clone(right), func(print *receiptFound) bool { return !serves(print) })
		if 1 < len(certain) {
			faults = append(faults, fmt.Sprintf("%s prints more than one line for %s on %s, at %s: keep one", row.test, row.kase, variant, where(certain)))
		}
		if len(certain) == 0 && !slices.ContainsFunc(right, func(print *receiptFound) bool { return print.variant.unknown }) {
			faults = append(faults, fmt.Sprintf("%s has a row on %s, and prints its line at %s", row.test, variant, where(right)))
		}
	}
	return faults, ""
}

// Every `user` row's test can print the one line that run.py asks of it. A test that passes without it, with a line of
// another name or with two fails in every scheduled run, and nothing else says so before that run.
func TestEveryScheduledUserTestCanReportItsCase(t *testing.T) {
	settings := defaultReceiptSourceSettings()
	source, rows := readReceiptSource(t, settings), readReceiptRows(t, settings.Folder)
	if len(rows) == 0 {
		t.Fatal("the schedule has no user row")
	}
	judged := 0
	for _, row := range rows {
		faults, unjudged := source.judge(row)
		for _, fault := range faults {
			t.Error(fault)
		}
		if unjudged != "" {
			t.Logf("not judged, since the source doesn't tell the case: %s", unjudged)
			continue
		}
		judged++
	}
	t.Logf("judged %d of %d scheduled user tests", judged, len(rows))
}

// The reader finds each of the faults that the full pass of 2026-12-24 met, planted in a small suite of the same shape,
// and takes the ways in which the suite's own cases report themselves.
func TestScheduledReceiptReaderFindsPlantedFaults(t *testing.T) {
	plants := []struct {
		test string
		// a part of what the reader says of the row; empty for a row without a fault
		fault    string
		unjudged bool
	}{
		{test: "TestE2eUserEnc1"},
		{test: "TestE2eUserEnc1Shared"},
		{test: "TestE2eUserEnc1Longer"},
		{test: "TestE2eUserEnc1Numbered"},
		{test: "TestE2eUserEnc1Whole"},
		{test: "TestE2eUserEnc1Skips"},
		{test: "TestE2eUserEnc1Table"},
		{test: "TestE2eUserEnc1OwnName"},
		{test: "TestE2eUserEnc1Named", fault: "as TestE2eUserEnc1Named on default or hosted, and never for ENC-1"},
		{test: "TestE2eUserEnc1Neighbour", fault: "as ENC-2 on default, and never for ENC-1"},
		{test: "TestE2eUserEnc1Silent", fault: "reaches nothing that prints a line for ENC-1"},
		{test: "TestE2eUserEnc1Unset", fault: "as no name on default or hosted, and never for ENC-1"},
		{test: "TestE2eUserEnc1Twice", fault: "prints more than one line for ENC-1 on default"},
		{test: "TestE2eUserEnc1Elsewhere", fault: "has a row on default, and prints its line at"},
		{test: "TestE2eUserEnc1Gone", fault: "is not in the build of a user phase"},
		{test: "TestE2eUserEnc1Environment", unjudged: true},
	}
	settings := defaultReceiptSourceSettings()
	settings.Folder = filepath.Join("testdata", "scheduled_receipt")
	source, rows := readReceiptSource(t, settings), map[string]*receiptRow{}
	for _, row := range readReceiptRows(t, settings.Folder) {
		rows[row.test] = row
	}
	if len(rows) != len(plants) {
		t.Errorf("the planted schedule has %d rows, and %d are held here", len(rows), len(plants))
	}
	for _, plant := range plants {
		row := rows[plant.test]
		if row == nil || row.kase != "ENC-1" {
			t.Fatalf("the row of %s reads as %+v", plant.test, row)
		}
		faults, unjudged := source.judge(row)
		said := strings.Join(faults, "; ")
		if (said == "") != (plant.fault == "") || !strings.Contains(said, plant.fault) || (unjudged != "") != plant.unjudged {
			t.Errorf("%s: the reader says %q and leaves open %q, want %q and open %t", plant.test, said, unjudged, plant.fault, plant.unjudged)
		}
	}
}
