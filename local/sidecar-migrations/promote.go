package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/urnetwork/sidecar/model"
)

// The files a promotion edits, in the server directory: groups wait in the
// pending ones, the first of which lists them, and stand in the registered one
// from their Gn-out on.
const (
	migrationsFileName = "db_migrations.go"
	registeredFileName = "db_migrations_sidecar_registered.go"
)

var pendingFileNames = []string{"db_migrations_sidecar_pending.go", "db_migrations_feedback_pending.go", "db_migrations_network_names_pending.go"}

// The function that lists the pending groups in the order they register.
const pendingFunctionName = "sidecarPendingMigrations"

// The registered file before any group stands in it.
const registeredFileStart = `package server

// The sidecar migration groups that a release registered, each in the functions
// it had while it was pending, moved here by local/sidecar-migrations promote.
// Production applied them: no entry changes, and none is added. The migrations
// slice (db_migrations.go) calls them, each at its fixed place.

// The version before the first registered group's, 0 while none is registered.
const sidecarRegisteredBase = 0

// The version each registered group's marker holds, by the marker's id.
var sidecarRegisteredVersions = map[string]int{}
`

// Where a promotion leaves room for the migrations that come after the group.
const laterMigrationsLiteral = `[]any{
		// Add later migrations here. The groups above hold their versions for good.
	}`

var (
	numberGroupPattern = regexp.MustCompile(`^sidecarMg([0-9])Migrations$`)
	letterGroupPattern = regexp.MustCompile(`^sidecarMg([A-Z][0-9])Migrations$`)
)

// The follow-ups that end with no marker: nothing in the code asks whether they
// are linked. Every other group ends with one.
var unmarkedGroupNames = []string{"ComputeProjectionRecovery", "ComputeRollup"}

// A group's name, from its function's: MG0, MG-C1, MG-F1, or the follow-up's own
// words, as TeamCharges.
func groupNameOf(functionName string) string {
	if match := numberGroupPattern.FindStringSubmatch(functionName); match != nil {
		return "MG" + match[1]
	}
	if match := letterGroupPattern.FindStringSubmatch(functionName); match != nil {
		return "MG-" + match[1]
	}
	name := strings.TrimSuffix(strings.TrimPrefix(functionName, "sidecar"), "Migrations")
	return strings.ToUpper(name[:1]) + name[1:]
}

// What a promotion did: the group now holds versions firstVersion to lastVersion,
// which never change again.
type promoteResult struct {
	groupName    string
	firstVersion int
	lastVersion  int
}

// One parsed Go file, with its bytes, so edits are made by offset and keep every
// raw string's bytes, and with them each migration's identity.
type goSource struct {
	path    string
	data    []byte
	fileSet *token.FileSet
	syntax  *ast.File
}

func parseGoSource(path string, data []byte) (*goSource, error) {
	fileSet := token.NewFileSet()
	syntax, err := parser.ParseFile(fileSet, path, data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	return &goSource{path: path, data: data, fileSet: fileSet, syntax: syntax}, nil
}

func (self *goSource) offset(position token.Pos) int {
	return self.fileSet.Position(position).Offset
}

// The text from one position to another.
func (self *goSource) text(from token.Pos, to token.Pos) string {
	return string(self.data[self.offset(from):self.offset(to)])
}

// The top-level functions, by name.
func (self *goSource) functions() map[string]*ast.FuncDecl {
	functions := map[string]*ast.FuncDecl{}
	for _, decl := range self.syntax.Decls {
		if function, ok := decl.(*ast.FuncDecl); ok && function.Recv == nil {
			functions[function.Name.Name] = function
		}
	}
	return functions
}

// The one expression a function returns, when its body is a single return.
func returnedExpression(function *ast.FuncDecl) (ast.Expr, error) {
	if function.Body == nil || len(function.Body.List) != 1 {
		return nil, fmt.Errorf("%s is not a single return statement", function.Name.Name)
	}
	statement, ok := function.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(statement.Results) != 1 {
		return nil, fmt.Errorf("%s is not a single return statement", function.Name.Name)
	}
	return statement.Results[0], nil
}

// Whether expression is a []any composite literal.
func anySliceLiteral(expression ast.Expr) (*ast.CompositeLit, bool) {
	literal, ok := expression.(*ast.CompositeLit)
	if !ok {
		return nil, false
	}
	arrayType, ok := literal.Type.(*ast.ArrayType)
	if !ok || arrayType.Len != nil {
		return nil, false
	}
	elementType, ok := arrayType.Elt.(*ast.Ident)
	if !ok || elementType.Name != "any" {
		return nil, false
	}
	return literal, true
}

// Whether call is slices.Concat(...).
func slicesConcatCall(expression ast.Expr) (*ast.CallExpr, bool) {
	call, ok := expression.(*ast.CallExpr)
	if !ok {
		return nil, false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, false
	}
	packageName, ok := selector.X.(*ast.Ident)
	return call, ok && packageName.Name == "slices" && selector.Sel.Name == "Concat"
}

// What an expression of migrations holds: how many entries, the id its last entry
// marks a group with, and the functions it calls.
type migrationEntries struct {
	count         int
	markerId      string
	partFunctions []*ast.FuncDecl
}

func (self *migrationEntries) add(other *migrationEntries) {
	if other.count == 0 {
		return
	}
	self.count += other.count
	self.markerId = other.markerId
	self.partFunctions = append(self.partFunctions, other.partFunctions...)
}

// Reads the function named name: a single return of a []any literal, of a
// compute part (sidecarComputeMigrationValues), of a call of one of its own
// parts, or of slices.Concat of these. A part of sidecarMg1Migrations is named
// sidecarMg1...Migrations.
func readMigrationsFunction(functions map[string]*ast.FuncDecl, name string) (*migrationEntries, error) {
	function, ok := functions[name]
	if !ok {
		return nil, fmt.Errorf("no file declares %s", name)
	}
	expression, err := returnedExpression(function)
	if err != nil {
		return nil, err
	}
	var read func(expression ast.Expr) (*migrationEntries, error)
	read = func(expression ast.Expr) (*migrationEntries, error) {
		if literal, ok := anySliceLiteral(expression); ok {
			return &migrationEntries{count: len(literal.Elts), markerId: literalMarkerId(literal)}, nil
		}
		call, ok := expression.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf("%s returns something other than a []any literal", name)
		}
		if _, ok := slicesConcatCall(expression); ok {
			entries := &migrationEntries{}
			for _, argument := range call.Args {
				argumentEntries, err := read(argument)
				if err != nil {
					return nil, err
				}
				entries.add(argumentEntries)
			}
			return entries, nil
		}
		if isIdentNamed(call.Fun, "sidecarComputeMigrationValues") {
			count, err := countComputeParts(call)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			return &migrationEntries{count: count}, nil
		}
		partName, ok := call.Fun.(*ast.Ident)
		if !ok || len(call.Args) != 0 {
			return nil, fmt.Errorf("%s calls something other than one of its parts", name)
		}
		prefix := strings.TrimSuffix(name, "Migrations")
		if partName.Name == name || !strings.HasPrefix(partName.Name, prefix) || !strings.HasSuffix(partName.Name, "Migrations") {
			return nil, fmt.Errorf("%s calls %s, which is not one of its parts", name, partName.Name)
		}
		entries, err := readMigrationsFunction(functions, partName.Name)
		if err != nil {
			return nil, err
		}
		entries.partFunctions = append([]*ast.FuncDecl{functions[partName.Name]}, entries.partFunctions...)
		return entries, nil
	}
	return read(expression)
}

// The id in a literal's last entry when that is newCodeMigration(id, ...), the
// shape of a group's marker.
func literalMarkerId(literal *ast.CompositeLit) string {
	if len(literal.Elts) == 0 {
		return ""
	}
	call, ok := literal.Elts[len(literal.Elts)-1].(*ast.CallExpr)
	if !ok || !isIdentNamed(call.Fun, "newCodeMigration") || len(call.Args) == 0 {
		return ""
	}
	id, ok := call.Args[0].(*ast.Ident)
	if !ok {
		return ""
	}
	return id.Name
}

// How many statements the parts of a sidecarComputeMigrationValues call hold.
// sidecar/model registers them, so this counts what this tool's own build links:
// the sidecar checkout beside this one.
func countComputeParts(call *ast.CallExpr) (int, error) {
	count := 0
	for _, argument := range call.Args {
		part, ok := argument.(*ast.CallExpr)
		if !ok || len(part.Args) != 2 || modelName(part.Fun) != "ComputeMigrationPart" {
			return 0, errors.New("a compute part is not model.ComputeMigrationPart(group, owner)")
		}
		group, isGroup := strings.CutPrefix(modelName(part.Args[0]), "ComputeMigrationGroup")
		owner, isOwner := strings.CutPrefix(modelName(part.Args[1]), "ComputeMigrationOwner")
		steps := model.ComputeMigrationPart("MG-"+group, strings.ToUpper(owner))
		if !isGroup || !isOwner || len(steps) == 0 {
			return 0, fmt.Errorf("sidecar/model registers no part %s of %s", owner, group)
		}
		count += len(steps)
	}
	return count, nil
}

// The name in model.<name>, "" for any other expression.
func modelName(expression ast.Expr) string {
	selector, ok := expression.(*ast.SelectorExpr)
	if !ok || !isIdentNamed(selector.X, "model") {
		return ""
	}
	return selector.Sel.Name
}

// A pending group: the file it waits in, its function, and what that holds.
type pendingGroup struct {
	name     string
	source   *goSource
	function *ast.FuncDecl
	entries  *migrationEntries
}

// Every function of the group, its own first.
func (self *pendingGroup) functions() []*ast.FuncDecl {
	return append([]*ast.FuncDecl{self.function}, self.entries.partFunctions...)
}

// The server files of a promotion, parsed. Nothing is written until every group
// asked for has moved.
type serverFiles struct {
	directory  string
	pending    []*goSource
	registered *goSource
	migrations *goSource
}

func readServerFiles(serverDirectory string) (*serverFiles, error) {
	read := func(name string) (*goSource, error) {
		path := filepath.Join(serverDirectory, name)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return parseGoSource(path, data)
	}
	files := &serverFiles{directory: serverDirectory}
	for index, name := range pendingFileNames {
		source, err := read(name)
		if 0 < index && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		files.pending = append(files.pending, source)
	}
	var err error
	files.registered, err = read(registeredFileName)
	if errors.Is(err, os.ErrNotExist) {
		files.registered, err = parseGoSource(filepath.Join(serverDirectory, registeredFileName), []byte(registeredFileStart))
	}
	if err != nil {
		return nil, err
	}
	files.migrations, err = read(migrationsFileName)
	if err != nil {
		return nil, err
	}
	return files, nil
}

// The slices.Concat call of sidecarPendingMigrations, nil once it returns nil.
func (self *serverFiles) pendingList() (*ast.CallExpr, error) {
	function, ok := self.pending[0].functions()[pendingFunctionName]
	if !ok {
		return nil, fmt.Errorf("%s declares no %s", pendingFileNames[0], pendingFunctionName)
	}
	last, ok := function.Body.List[len(function.Body.List)-1].(*ast.ReturnStmt)
	if ok && len(last.Results) == 1 {
		if isIdentNamed(last.Results[0], "nil") {
			return nil, nil
		}
		if call, ok := slicesConcatCall(last.Results[0]); ok {
			return call, nil
		}
	}
	return nil, fmt.Errorf("%s does not return slices.Concat of the groups", pendingFunctionName)
}

// The pending groups in the order they register, each read and checked.
func (self *serverFiles) pendingGroups() ([]*pendingGroup, error) {
	list, err := self.pendingList()
	if err != nil || list == nil {
		return nil, err
	}
	functions := map[string]*ast.FuncDecl{}
	sources := map[string]*goSource{}
	for _, source := range self.pending {
		for name, function := range source.functions() {
			functions[name] = function
			sources[name] = source
		}
	}
	groups := []*pendingGroup{}
	for _, argument := range list.Args {
		call, ok := argument.(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return nil, fmt.Errorf("%s lists something other than a group's call", pendingFunctionName)
		}
		name, ok := call.Fun.(*ast.Ident)
		if !ok {
			return nil, fmt.Errorf("%s lists something other than a group's call", pendingFunctionName)
		}
		entries, err := readMigrationsFunction(functions, name.Name)
		if err != nil {
			return nil, err
		}
		group := &pendingGroup{name: groupNameOf(name.Name), source: sources[name.Name], function: functions[name.Name], entries: entries}
		if err := group.checkMarker(); err != nil {
			return nil, err
		}
		for _, function := range entries.partFunctions {
			if sources[function.Name.Name] != group.source {
				return nil, fmt.Errorf("%s's part %s stands in another file", group.name, function.Name.Name)
			}
		}
		groups = append(groups, group)
	}
	return groups, nil
}

// The code that reads a group's tables asks for its marker, so a group without
// one would leave that code off, with its tables there.
func (self *pendingGroup) checkMarker() error {
	markerId := self.entries.markerId
	if strings.HasPrefix(self.name, "MG") {
		want := strings.TrimSuffix(self.function.Name.Name, "Migrations") + "MigrationId"
		if markerId != want {
			return fmt.Errorf("%s does not end with its marker, newCodeMigration(%s, ...)", self.name, want)
		}
		return nil
	}
	if slices.Contains(unmarkedGroupNames, self.name) != (markerId == "") {
		return fmt.Errorf("%s ends with the marker %q: every group ends with one but %s", self.name, markerId, strings.Join(unmarkedGroupNames, " and "))
	}
	return nil
}

// The names the group's functions use that only the pending files declare. A
// release leg builds without those files, so a group must not use any.
func (self *pendingGroup) pendingOnlyNames(pending []*goSource) []string {
	declared := map[string]bool{}
	for _, source := range pending {
		for _, decl := range source.syntax.Decls {
			switch value := decl.(type) {
			case *ast.FuncDecl:
				if value.Recv == nil && !slices.Contains(self.functions(), value) {
					declared[value.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range value.Specs {
					switch spec := spec.(type) {
					case *ast.ValueSpec:
						for _, name := range spec.Names {
							declared[name.Name] = true
						}
					case *ast.TypeSpec:
						declared[spec.Name.Name] = true
					}
				}
			}
		}
	}
	used := map[string]bool{}
	for _, function := range self.functions() {
		ast.Inspect(function.Body, func(node ast.Node) bool {
			if ident, ok := node.(*ast.Ident); ok && declared[ident.Name] {
				used[ident.Name] = true
			}
			return true
		})
	}
	return slices.Sorted(maps.Keys(used))
}

// The value of `var migrations = append(<release>, sidecarPendingMigrations()...)`
// that the release's own migrations stand in: a []any literal, or slices.Concat
// of such literals and the registered groups' calls.
func releaseMigrations(source *goSource) (ast.Expr, error) {
	for _, decl := range source.syntax.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.VAR {
			continue
		}
		for _, spec := range genDecl.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok || len(valueSpec.Names) != 1 || valueSpec.Names[0].Name != "migrations" || len(valueSpec.Values) != 1 {
				continue
			}
			call, ok := valueSpec.Values[0].(*ast.CallExpr)
			if !ok || len(call.Args) != 2 || !call.Ellipsis.IsValid() || !isIdentNamed(call.Fun, "append") {
				return nil, fmt.Errorf("the migrations slice is not append(..., %s()...)", pendingFunctionName)
			}
			if tail, ok := call.Args[1].(*ast.CallExpr); !ok || !isIdentNamed(tail.Fun, pendingFunctionName) {
				return nil, fmt.Errorf("the migrations slice does not end with %s()...", pendingFunctionName)
			}
			return call.Args[0], nil
		}
	}
	return nil, fmt.Errorf("%s declares no migrations slice", migrationsFileName)
}

// How many migrations the release registers, its registered groups' among them.
func (self *serverFiles) releaseCount() (int, error) {
	value, err := releaseMigrations(self.migrations)
	if err != nil {
		return 0, err
	}
	arguments := []ast.Expr{value}
	if call, ok := slicesConcatCall(value); ok {
		arguments = call.Args
	}
	count := 0
	for _, argument := range arguments {
		if literal, ok := anySliceLiteral(argument); ok {
			count += len(literal.Elts)
			continue
		}
		call, ok := argument.(*ast.CallExpr)
		if !ok {
			return 0, errors.New("the migrations slice holds something other than []any literals and the registered groups")
		}
		name, ok := call.Fun.(*ast.Ident)
		if !ok || len(call.Args) != 0 {
			return 0, errors.New("the migrations slice holds something other than []any literals and the registered groups")
		}
		entries, err := readMigrationsFunction(self.registered.functions(), name.Name)
		if err != nil {
			return 0, err
		}
		count += entries.count
	}
	return count, nil
}

func isIdentNamed(expression ast.Expr, name string) bool {
	ident, ok := expression.(*ast.Ident)
	return ok && ident.Name == name
}

// A byte range to cut from a file, and what takes its place.
type cutRange struct {
	from        int
	to          int
	replacement string
}

// Applies cuts from the end, so each range's offsets hold as earlier ones apply.
func applyCuts(data []byte, cuts []cutRange) []byte {
	cuts = slices.Clone(cuts)
	slices.SortStableFunc(cuts, func(a cutRange, b cutRange) int { return b.from - a.from })
	out := slices.Clone(data)
	for _, cut := range cuts {
		out = slices.Concat(out[:cut.from], []byte(cut.replacement), out[cut.to:])
	}
	return out
}

// A declaration's range with its doc comment and the line it ends.
func (self *goSource) declarationRange(function *ast.FuncDecl) cutRange {
	from := self.offset(function.Pos())
	if function.Doc != nil {
		from = self.offset(function.Doc.Pos())
	}
	to := self.offset(function.End())
	for to < len(self.data) && self.data[to] == '\n' {
		to += 1
	}
	return cutRange{from: from, to: to}
}

// Drops imports nothing in the file uses any more, as the last group's
// promotion leaves context unused.
func dropUnusedImports(path string, data []byte) ([]byte, error) {
	source, err := parseGoSource(path, data)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	ast.Inspect(source.syntax, func(node ast.Node) bool {
		if selector, ok := node.(*ast.SelectorExpr); ok {
			if ident, ok := selector.X.(*ast.Ident); ok {
				used[ident.Name] = true
			}
		}
		return true
	})
	cuts := []cutRange{}
	for _, spec := range source.syntax.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, err
		}
		name := filepath.Base(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "_" || used[name] {
			continue
		}
		from := source.offset(spec.Pos())
		to := source.offset(spec.End())
		// the whole line, its indent included
		for 0 < from && (data[from-1] == '\t' || data[from-1] == ' ') {
			from -= 1
		}
		if to < len(data) && data[to] == '\n' {
			to += 1
		}
		cuts = append(cuts, cutRange{from: from, to: to})
	}
	if len(cuts) == len(source.syntax.Imports) {
		// none is left: the declarations go as a whole
		cuts = cuts[:0]
		for _, decl := range source.syntax.Decls {
			if genDecl, ok := decl.(*ast.GenDecl); ok && genDecl.Tok == token.IMPORT {
				cuts = append(cuts, cutRange{from: source.offset(genDecl.Pos()), to: source.offset(genDecl.End())})
			}
		}
	}
	return format.Source(applyCuts(data, cuts))
}

// The import lines a file declares, as written.
func (self *goSource) importLines() []string {
	lines := []string{}
	for _, spec := range self.syntax.Imports {
		lines = append(lines, self.text(spec.Pos(), spec.End()))
	}
	return lines
}

// data with lines as its imports, the standard library's first, less those that
// nothing in it uses.
func withImports(path string, data []byte, lines []string) ([]byte, error) {
	source, err := parseGoSource(path, data)
	if err != nil {
		return nil, err
	}
	cuts := []cutRange{}
	for _, decl := range source.syntax.Decls {
		if genDecl, ok := decl.(*ast.GenDecl); ok && genDecl.Tok == token.IMPORT {
			cuts = append(cuts, cutRange{from: source.offset(genDecl.Pos()), to: source.offset(genDecl.End())})
		}
	}
	lines = slices.Clone(lines)
	slices.Sort(lines)
	standard, others := []string{}, []string{}
	for _, line := range slices.Compact(lines) {
		if strings.Contains(line, ".") {
			others = append(others, line)
		} else {
			standard = append(standard, line)
		}
	}
	block := "\n\nimport (\n" + strings.Join(standard, "\n") + "\n\n" + strings.Join(others, "\n") + "\n)\n"
	nameEnd := source.offset(source.syntax.Name.End())
	cuts = append(cuts, cutRange{from: nameEnd, to: nameEnd, replacement: block})
	return dropUnusedImports(path, applyCuts(data, cuts))
}

// Moves groups from the pending files into the registered one, in the order
// given, and their calls from sidecarPendingMigrations into the migrations
// slice. "all" is every pending group. Nothing is written unless every check of
// every group passes and all results parse.
func promote(serverDirectory string, groupNames ...string) ([]*promoteResult, error) {
	files, err := readServerFiles(serverDirectory)
	if err != nil {
		return nil, err
	}
	if slices.Equal(groupNames, []string{"all"}) {
		groups, err := files.pendingGroups()
		if err != nil {
			return nil, err
		}
		groupNames = nil
		for _, group := range groups {
			groupNames = append(groupNames, group.name)
		}
	}
	if len(groupNames) == 0 {
		return nil, errors.New("no group is pending")
	}
	results := []*promoteResult{}
	for _, groupName := range groupNames {
		result, err := files.promote(groupName)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	// pending first: a crash between the writes leaves a group in no file, which
	// does not build, rather than in two
	if err := writeSources(append(slices.Clone(files.pending), files.registered, files.migrations)); err != nil {
		return nil, err
	}
	return results, nil
}

// Writes the sources in their order, up to the first that fails.
func writeSources(sources []*goSource) error {
	written := []string{}
	for _, source := range sources {
		if err := writeFileAtomically(source.path, source.data); err != nil {
			return &promoteWriteError{written: written, err: err}
		}
		written = append(written, source.path)
	}
	return nil
}

// A write failed: the files in written hold the new text already, the others the old one.
type promoteWriteError struct {
	written []string
	err     error
}

func (self *promoteWriteError) Error() string {
	return self.err.Error()
}

func (self *promoteWriteError) Unwrap() error {
	return self.err
}

// Moves one group in memory.
func (self *serverFiles) promote(groupName string) (*promoteResult, error) {
	if groupName == "MG3" || groupName == "MG4" {
		return nil, fmt.Errorf("%s creates nothing (§19.7), so there is nothing to promote", groupName)
	}
	groups, err := self.pendingGroups()
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(groups, func(group *pendingGroup) bool { return group.name == groupName })
	if index < 0 {
		return nil, fmt.Errorf("%s is not pending: `sidecar-migrations list` prints the groups that are", groupName)
	}
	// groups register in order, so an earlier group still pending stops this one
	if 0 < index {
		return nil, fmt.Errorf("%s is still pending: promote it first, at its own Gn-out", groups[0].name)
	}
	group := groups[0]
	if names := group.pendingOnlyNames(self.pending); 0 < len(names) {
		return nil, fmt.Errorf("%s uses %s, which only the pending files declare", group.name, strings.Join(names, ", "))
	}
	before, err := self.releaseCount()
	if err != nil {
		return nil, err
	}

	moved, err := self.moveToRegistered(group, before)
	if err != nil {
		return nil, err
	}
	pending, err := self.withoutPending(group)
	if err != nil {
		return nil, err
	}
	migrations, err := self.withRegisteredCall(group)
	if err != nil {
		return nil, err
	}
	self.registered, self.pending, self.migrations = moved, pending, migrations

	after, err := self.releaseCount()
	if err != nil {
		return nil, err
	}
	if after != before+group.entries.count || after == before {
		return nil, fmt.Errorf("%s holds %d entries, and the slice went from %d to %d", group.name, group.entries.count, before, after)
	}
	return &promoteResult{groupName: group.name, firstVersion: before + 1, lastVersion: after}, nil
}

// The registered file with the group's functions at its end, text and comments
// byte for byte, and its marker's version among the fixed ones.
func (self *serverFiles) moveToRegistered(group *pendingGroup, before int) (*goSource, error) {
	source := self.registered
	cuts := []cutRange{}
	for _, decl := range source.syntax.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range genDecl.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok || len(valueSpec.Values) != 1 {
				continue
			}
			value := valueSpec.Values[0]
			switch valueSpec.Names[0].Name {
			case "sidecarRegisteredBase":
				if source.text(value.Pos(), value.End()) == "0" {
					cuts = append(cuts, cutRange{from: source.offset(value.Pos()), to: source.offset(value.End()), replacement: strconv.Itoa(before)})
				}
			case "sidecarRegisteredVersions":
				if group.entries.markerId == "" {
					continue
				}
				literal, ok := value.(*ast.CompositeLit)
				if !ok {
					return nil, fmt.Errorf("%s's sidecarRegisteredVersions is no literal", registeredFileName)
				}
				line := fmt.Sprintf("%s: %d,\n", group.entries.markerId, before+group.entries.count)
				if len(literal.Elts) == 0 {
					line = "\n" + line
				}
				at := source.offset(literal.Rbrace)
				cuts = append(cuts, cutRange{from: at, to: at, replacement: line})
			}
		}
	}
	data := applyCuts(source.data, cuts)
	for _, function := range group.functions() {
		textRange := group.source.declarationRange(function)
		data = append(data, "\n"+strings.TrimRight(string(group.source.data[textRange.from:textRange.to]), "\n")+"\n"...)
	}
	data, err := withImports(source.path, data, append(source.importLines(), group.source.importLines()...))
	if err != nil {
		return nil, fmt.Errorf("%s would not parse: %w", registeredFileName, err)
	}
	return parseGoSource(source.path, data)
}

// The pending files without the group's functions and its call.
func (self *serverFiles) withoutPending(group *pendingGroup) ([]*goSource, error) {
	list, err := self.pendingList()
	if err != nil {
		return nil, err
	}
	pending := []*goSource{}
	for index, source := range self.pending {
		cuts := []cutRange{}
		if source == group.source {
			for _, function := range group.functions() {
				cuts = append(cuts, source.declarationRange(function))
			}
		}
		if index == 0 {
			// the last group: slices.Concat cannot infer a type from no argument
			cut := cutRange{from: source.offset(list.Pos()), to: source.offset(list.End()), replacement: "nil"}
			if 1 < len(list.Args) {
				cut = cutRange{from: source.offset(list.Args[0].Pos()), to: source.offset(list.Args[1].Pos())}
			}
			cuts = append(cuts, cut)
		}
		data, err := dropUnusedImports(source.path, applyCuts(source.data, cuts))
		if err != nil {
			return nil, fmt.Errorf("%s would not parse: %w", filepath.Base(source.path), err)
		}
		next, err := parseGoSource(source.path, data)
		if err != nil {
			return nil, err
		}
		pending = append(pending, next)
	}
	return pending, nil
}

// db_migrations.go with the group's call at the end of the release's migrations,
// before the pending tail, and room after it for later ones.
func (self *serverFiles) withRegisteredCall(group *pendingGroup) (*goSource, error) {
	source := self.migrations
	value, err := releaseMigrations(source)
	if err != nil {
		return nil, err
	}
	call := group.function.Name.Name + "()"
	insert := func(at token.Pos, text string) cutRange {
		return cutRange{from: source.offset(at), to: source.offset(at), replacement: text}
	}
	cuts := []cutRange{}
	if concat, ok := slicesConcatCall(value); ok {
		last := concat.Args[len(concat.Args)-1]
		if literal, ok := anySliceLiteral(last); ok && len(literal.Elts) == 0 {
			cuts = append(cuts, insert(last.Pos(), call+",\n\t"))
		} else {
			cuts = append(cuts, insert(last.End(), ",\n\t"+call+",\n\t"+laterMigrationsLiteral))
		}
	} else {
		cuts = append(cuts, insert(value.Pos(), "slices.Concat("), insert(value.End(), ",\n\t"+call+",\n\t"+laterMigrationsLiteral+",\n)"))
	}
	data, err := withImports(source.path, applyCuts(source.data, cuts), append(source.importLines(), strconv.Quote("slices")))
	if err != nil {
		return nil, fmt.Errorf("%s would not parse: %w", migrationsFileName, err)
	}
	return parseGoSource(source.path, data)
}

// Writes beside the file and renames over it, keeping its mode; a new file is 0644.
func writeFileAtomically(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".promote-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}
