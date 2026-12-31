// The week proof's command (st_week_proof.go): it parses with the real usage,
// makes the process read only before anything is read, never reads unwatched,
// and keeps its progress for its owner and for one process at a time.
package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/model"
)

func weekProofTestOpts(t *testing.T, args ...string) docopt.Opts {
	t.Helper()
	opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"st", "v2-week-proof"}, args...), "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if selected, _ := opts.Bool("v2-week-proof"); !selected {
		t.Fatalf("%v parsed as %v", args, opts)
	}
	return opts
}

func weekProofTestPanic(run func()) (reason string) {
	defer func() {
		if r := recover(); r != nil {
			reason = fmt.Sprint(r)
		}
	}()
	run()
	return
}

func TestStWeekProofParses(t *testing.T) {
	opts := weekProofTestOpts(t, "--answers=derived", "--progress=/tmp/week", "--brake=off")
	options, settings := stWeekProofOptions(opts), stWeekProofSettings(opts)
	if options.Answers != model.StWeekProofDerivedAnswers || options.Epoch != 0 || !options.From.IsZero() || !options.To.IsZero() || settings.Brake == nil ||
		settings.Span != model.DefaultStWeekProofSettings().Span || settings.ReadShare != model.DefaultStWeekProofSettings().ReadShare || stWeekProofStatementTimeout(opts) != stWeekProofDefaultStatementTimeout {
		t.Fatalf("defaults %+v, %+v", options, settings)
	}
	opts = weekProofTestOpts(t, "--answers=stored", "--progress=/tmp/week", "--epoch=13", "--from=2027-01-03T06:00:00Z", "--to=2027-01-05T06:00:00Z",
		"--metrics=http://metrics.example", "--brake=up == 0", "--span=2m", "--read_share=0.3", "--max_time=4h", "--statement_timeout=30s", "--out=/tmp/week.json")
	options, settings = stWeekProofOptions(opts), stWeekProofSettings(opts)
	if options.Answers != model.StWeekProofStoredAnswers || options.Epoch != 13 || options.From != time.Date(2027, 1, 3, 6, 0, 0, 0, time.UTC) || options.To != time.Date(2027, 1, 5, 6, 0, 0, 0, time.UTC) ||
		settings.Span != 2*time.Minute || settings.ReadShare != 0.3 || settings.Brake == nil || stWeekProofStatementTimeout(opts) != 30*time.Second {
		t.Fatalf("options %+v, %+v", options, settings)
	}
	// plans read no contract, so they need no brake
	if settings := stWeekProofSettings(weekProofTestOpts(t, "--answers=derived", "--progress=/tmp/week", "--plans")); settings.Brake != nil {
		t.Fatal("the plans have a brake")
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--answers=guessed", "--brake=off"}, "bad --answers"},
		{[]string{"--answers=derived"}, "--brake must hold"},
		{[]string{"--answers=derived", "--brake=up == 0"}, "--brake needs --metrics"},
		{[]string{"--answers=derived", "--brake=off", "--read_share=0"}, "bad --read_share"},
		{[]string{"--answers=derived", "--brake=off", "--read_share=NaN"}, "bad --read_share"},
		{[]string{"--answers=derived", "--brake=off", "--from=yesterday"}, "bad --from"},
		{[]string{"--answers=derived", "--brake=off", "--statement_timeout=5m"}, "bad --statement_timeout"},
		{[]string{"--answers=derived", "--brake=off", "--statement_timeout=0"}, "bad --statement_timeout"},
	} {
		opts := weekProofTestOpts(t, append(c.args, "--progress=/tmp/week")...)
		if reason := weekProofTestPanic(func() {
			stWeekProofStatementTimeout(opts)
			stWeekProofOptions(opts)
			stWeekProofSettings(opts)
		}); !strings.HasPrefix(reason, c.want) {
			t.Errorf("%v: %q, want %q", c.args, reason, c.want)
		}
	}
}

// The command makes the process read only, with bounds and without jit, as its
// first statement, and with the ledger object store refusing writes.
func TestStWeekProofIsReadOnlyFirst(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "st_week_proof.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string][]string{}
	for _, decl := range file.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if !ok || (function.Name.Name != "stWeekProof" && function.Name.Name != "stWeekProofReadOnly") {
			continue
		}
		for _, statement := range function.Body.List {
			ast.Inspect(statement, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch called := call.Fun.(type) {
				case *ast.Ident:
					calls[function.Name.Name] = append(calls[function.Name.Name], called.Name)
				case *ast.SelectorExpr:
					if pkg, ok := called.X.(*ast.Ident); ok {
						calls[function.Name.Name] = append(calls[function.Name.Name], pkg.Name+"."+called.Sel.Name)
					}
				}
				return true
			})
		}
	}
	if first := calls["stWeekProof"]; len(first) == 0 || first[0] != "stWeekProofReadOnly" {
		t.Fatalf("the command begins with %v", first)
	}
	if got, want := strings.Join(calls["stWeekProofReadOnly"], ","), "server.RequirePgReadOnly,server.SetPgReadOnlyBounds,server.SetPgDirectApplicationName,controller.UseStLedgerV2ReadOnlyObjectStore"; !strings.HasPrefix(got, want) {
		t.Fatalf("read only by %s, want %s", got, want)
	}
}

// The brake lets a proof read only when its query answers with nothing and the
// database is not saturated. Whatever keeps it from knowing makes it wait: an
// error, another answer, a broken one.
func TestStWeekProofBrake(t *testing.T) {
	status, body, asked := http.StatusOK, "", ""
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path + " " + r.URL.Query().Get("query")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer metrics.Close()
	saturated := ""
	var saturationErr error
	brake := stWeekProofBrake(metrics.Client(), metrics.URL+"/prometheus/", `cpu{host="a"} > 0.8 or waiting > 0`, func(context.Context) (string, error) { return saturated, saturationErr })
	const free = `{"status":"success","data":{"resultType":"vector","result":[]}}`
	for _, c := range []struct {
		name      string
		status    int
		body      string
		saturated string
		err       error
		reason    string
		fails     bool
	}{
		{name: "nothing returned", status: 200, body: free},
		{name: "one over its limit", status: 200, body: `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"0.93"]}]}}`, reason: "returns 0.93"},
		{name: "the database saturated", status: 200, body: free, saturated: "60 backends", reason: "60 backends"},
		{name: "the database silent", status: 200, body: free, err: errors.New("no answer"), fails: true},
		{name: "a refusal", status: 503, body: free, fails: true},
		{name: "a query it does not know", status: 200, body: `{"status":"error","error":"parse"}`, fails: true},
		{name: "no data at all", status: 200, body: `{"status":"success"}`, fails: true},
		{name: "a range", status: 200, body: `{"status":"success","data":{"resultType":"matrix","result":[]}}`, fails: true},
		{name: "no json", status: 200, body: `<html>`, fails: true},
	} {
		status, body, saturated, saturationErr = c.status, c.body, c.saturated, c.err
		reason, err := brake(t.Context())
		if (err != nil) != c.fails || !strings.Contains(reason, c.reason) || (c.reason == "" && reason != "") {
			t.Errorf("%s: %q, %v", c.name, reason, err)
		}
	}
	if asked != `/prometheus/api/v1/query cpu{host="a"} > 0.8 or waiting > 0` {
		t.Fatalf("asked %s", asked)
	}
	metrics.Close()
	if reason, err := brake(t.Context()); err == nil {
		t.Fatalf("metrics that are gone: %q", reason)
	} else if strings.Contains(err.Error(), metrics.URL) {
		t.Fatalf("the error holds the address: %v", err)
	}
}

// The progress file is its owner's alone, replaced whole, and held by one
// process at a time.
func TestStWeekProofProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "week")
	progress, err := openStWeekProofProgress(path)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := progress.Load(); err != nil || state != nil {
		t.Fatalf("a new file holds %q, %v", state, err)
	}
	for _, state := range []string{"the first state", "the next"} {
		if err := progress.Save([]byte(state)); err != nil {
			t.Fatal(err)
		}
		if held, err := progress.Load(); err != nil || string(held) != state {
			t.Fatalf("saved %q, read %q, %v", state, held, err)
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	if _, err := openStWeekProofProgress(path); err == nil {
		t.Fatal("a second proof took the file")
	}
	progress.Close()
	again, err := openStWeekProofProgress(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if held, err := again.Load(); err != nil || string(held) != "the next" {
		t.Fatalf("%q, %v", held, err)
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 2 {
		t.Fatalf("%d files are left, %v", len(entries), err)
	}
	if _, err := openStWeekProofProgress(""); err == nil {
		t.Fatal("a proof without a file was started")
	}
}
