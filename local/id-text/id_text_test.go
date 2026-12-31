// Package idtext keeps the reading of ids in one place. A 16-byte id comes in as
// 32 hex digits or with dashes at 8-4-4-4-12, in either case, and server.ParseId
// reads both. Code that decodes the digits itself, matches them with a pattern
// or holds a text to its one canonical spelling refuses an id that every other
// place takes, or counts two spellings of one id as two.
//
// TestIdTextIsReadByTheOneParser reads the product's Go files and fails on such a
// place that idTextAllowlist does not name with why, and on an entry that matches
// nothing any more.
package idtext

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The repository, from this package's directory.
const idTextRepoDir = "../.."

// Fewer Go files than this means the scan read the wrong directory.
const idTextMinimumGoFiles = 1000

// Directories the scan never enters, beside every name that starts with a dot.
var idTextSkippedDirs = []string{"third_party", "testdata", "node_modules", "vendor", "bin", "build"}

// A run of exactly 32 hex digits, or a uuid's first group, in a pattern.
var idTextPattern = regexp.MustCompile(`(?i)(\[[^\]]*(0-9|\\d)[^\]]*a-f[^\]]*\]|\[\[:xdigit:\]\])(\{32\}|\{8\}(\(\?:)?-)`)

// One place that reads an id's text by hand: its file and its function or
// variable, then how.
type idTextPlace struct {
	// path:name
	name string
	how  string
}

func TestIdTextIsReadByTheOneParser(t *testing.T) {
	places := map[string]string{}
	fileCount := 0
	err := filepath.WalkDir(idTextRepoDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != idTextRepoDir && (strings.HasPrefix(entry.Name(), ".") || slices.Contains(idTextSkippedDirs, entry.Name())) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fileCount += 1
		relative, err := filepath.Rel(idTextRepoDir, path)
		if err != nil {
			return err
		}
		found, err := idTextPlaces(filepath.ToSlash(relative), path, nil)
		if err != nil {
			return err
		}
		for _, place := range found {
			places[place.name] = place.how
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fileCount < idTextMinimumGoFiles {
		t.Fatalf("the scan read %d Go files", fileCount)
	}
	for _, name := range slices.Sorted(maps.Keys(places)) {
		if idTextAllowlist[name] == "" {
			t.Errorf("%s reads an id's text by hand (%s): use server.ParseId, or name it in idTextAllowlist with why it stays strict", name, places[name])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(idTextAllowlist)) {
		if places[name] == "" {
			t.Errorf("idTextAllowlist names %s, which reads no id's text by hand any more", name)
		}
	}
}

// The scan finds each way an id has been read by hand, and leaves alone what is
// no 16-byte id.
func TestIdTextScanFindsPlantedPlaces(t *testing.T) {
	for _, c := range []struct {
		name  string
		code  string
		found bool
	}{
		{"digits decoded into an id", `func f(text string) (Id, bool) { b, err := hex.DecodeString(text); if err != nil || len(b) != 16 { return Id{}, false }; return Id(b), true }`, true},
		{"digits decoded, their count a constant", `const size = 16
func f(text string) bool { b, err := hex.DecodeString(text); return err == nil && len(b) == size }`, true},
		{"digits decoded, the text's length", `func f(text string) bool { _, err := hex.DecodeString(text); return err == nil && len(text) == 32 }`, true},
		{"digits decoded into an array", `func f(text string) (id [16]byte) { b, _ := hex.DecodeString(text); return [16]byte(b) }`, true},
		{"a pattern of digits", "var p = regexp.MustCompile(`^[0-9a-f]{32}$`)", true},
		{"a pattern with dashes", "var p = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)", true},
		{"digits looked at one by one", `func f(text string) bool { if len(text) != 32 { return false }; for _, c := range text { if c < '0' || 'f' < c { return false } }; return true }`, true},
		{"one spelling required", `func f(text string) bool { id, err := server.ParseId(text); return err == nil && id.String() == text }`, true},
		{"one spelling refused", `func f(text string) bool { id, err := connect.ParseId(text); return err != nil || text != id.String() }`, true},
		{"the one parser", `func f(text string) (Id, bool) { id, err := server.ParseId(text); return id, err == nil && id != (Id{}) }`, false},
		{"a hash", `func f(text string) bool { b, err := hex.DecodeString(text); return err == nil && len(b) == 32 }`, false},
		{"eight digits alone", "var p = regexp.MustCompile(`^[0-9a-f]{8}$`)", false},
		{"a hash's pattern", "var p = regexp.MustCompile(`^[0-9a-f]{64}$`)", false},
		{"an id written", `func f(id Id) string { return hex.EncodeToString(id[:]) }`, false},
		{"another text compared", `func f(text string, other string) bool { id, err := server.ParseId(text); return err == nil && id.String() == other }`, false},
	} {
		places, err := idTextPlaces("planted.go", "planted.go", "package planted\n\n"+c.code+"\n")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if found := 0 < len(places); found != c.found {
			t.Errorf("%s: found %t: %v", c.name, found, places)
		}
	}
}

// The places of one file, path being what they are named by. src is the file's
// text, nil to read filename.
func idTextPlaces(path string, filename string, src any) ([]idTextPlace, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	counts := idTextConstants(file)
	places := []idTextPlace{}
	add := func(name string, node ast.Node) {
		if how := idTextHow(fset, node, counts); how != "" {
			places = append(places, idTextPlace{name: path + ":" + name, how: how})
		}
	}
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			add(decl.Name.Name, decl)
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				if values, ok := spec.(*ast.ValueSpec); ok {
					add(values.Names[0].Name, values)
				}
			}
		}
	}
	return places, nil
}

// The file's integer constants, by name.
func idTextConstants(file *ast.File) map[string]string {
	constants := map[string]string{}
	for _, decl := range file.Decls {
		if decl, ok := decl.(*ast.GenDecl); ok && decl.Tok == token.CONST {
			for _, spec := range decl.Specs {
				values := spec.(*ast.ValueSpec)
				for i, name := range values.Names {
					if i < len(values.Values) {
						if value, ok := values.Values[i].(*ast.BasicLit); ok && value.Kind == token.INT {
							constants[name.Name] = value.Value
						}
					}
				}
			}
		}
	}
	return constants
}

// How node reads an id's text by hand, "" when it does not.
func idTextHow(fset *token.FileSet, node ast.Node, constants map[string]string) string {
	text := func(node ast.Node) string {
		var printed bytes.Buffer
		printer.Fprint(&printed, fset, node)
		return printed.String()
	}
	count := func(node ast.Expr) string {
		value := text(node)
		if constant, ok := constants[value]; ok {
			return constant
		}
		return value
	}
	how := map[string]bool{}
	// what hex decoded, and from which text
	decoded, sources := map[string]bool{}, map[string]bool{}
	// the texts the one parser read
	parsed := map[string]bool{}
	digits, wide := false, false
	ast.Inspect(node, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.AssignStmt:
			if call, ok := node.Rhs[0].(*ast.CallExpr); ok && len(node.Rhs) == 1 && text(call.Fun) == "hex.DecodeString" {
				decoded[text(node.Lhs[0])] = true
				sources[text(call.Args[0])] = true
			}
		case *ast.CallExpr:
			function := text(node.Fun)
			switch {
			case strings.HasSuffix(function, "ParseId") && len(node.Args) == 1:
				parsed[text(node.Args[0])] = true
			case function == "hex.Decode" && len(node.Args) == 2:
				sources[text(node.Args[1])] = true
			}
		case *ast.BasicLit:
			switch node.Kind {
			case token.STRING:
				if value, err := strconv.Unquote(node.Value); err == nil && idTextPattern.MatchString(value) {
					how["a pattern"] = true
				}
			case token.CHAR:
				digits = digits || node.Value == "'f'" || node.Value == "'F'"
			}
		}
		return true
	})
	ast.Inspect(node, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			// a conversion of what was decoded
			function := text(node.Fun)
			if len(node.Args) == 1 && decoded[text(node.Args[0])] &&
				(function == "Id" || strings.HasSuffix(function, ".Id") || strings.HasSuffix(function, "IdFromBytes") || function == "[16]byte") {
				how["decoded"] = true
			}
		case *ast.BinaryExpr:
			if node.Op != token.EQL && node.Op != token.NEQ {
				return true
			}
			for _, sides := range [][2]ast.Expr{{node.X, node.Y}, {node.Y, node.X}} {
				left, right := text(sides[0]), text(sides[1])
				if call, ok := sides[0].(*ast.CallExpr); ok && text(call.Fun) == "len" && len(call.Args) == 1 {
					of, value := text(call.Args[0]), count(sides[1])
					if decoded[of] && value == "16" || sources[of] && (value == "32" || value == "36") {
						how["decoded"] = true
					}
					wide = wide || value == "32" || value == "36"
				}
				if strings.HasSuffix(left, ".String()") && parsed[right] {
					how["one spelling"] = true
				}
			}
		}
		return true
	})
	if wide && digits {
		how["digits"] = true
	}
	return strings.Join(slices.Sorted(maps.Keys(how)), ", ")
}
