//go:build !sidecar_e2e

// Reads the suite's own source to hold that every scheduled user test makes the shared close (INTEGRATION.md 10.3), or
// has a reason here not to. It builds without the end-to-end tags, so it runs with the ordinary tests.

package sidecare2e

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Which scheduled user tests make the shared close of INTEGRATION.md 10.3, read from the suite's source as
// scheduled_receipt_test.go reads it.
type closeSourceSettings struct {
	Receipt *receiptSourceSettings
	// The function that makes a case's close, newCaseClose's own too, which fails the case for each check it neither turned
	// on nor left out.
	Makes string
	// What makes the servers and stores a network of a case's stands on, as the suite calls it.
	Networks []string
	// The scheduled user tests that need no close, each with why. Only a test that makes no network may stand here: the
	// close reads a network's servers, stores and ledgers.
	Reasons map[string]string
	// The file of those that still owe one: a name a line, in the schedule's folder.
	Owed string
}

// The scheduled user tests with no network of their own, by what each runs.
var closeReasons = func() map[string]string {
	const (
		texts    = "it reads the words of the release's own files, and runs nothing"
		builder  = "it runs the release's builder of the public list of skills over a stand-in for the Git hosts, and nobody's network takes part"
		site     = "it opens the site's built pages and the release's files, which are public"
		checkout = "it runs the release's own tools over copies of the source"
	)
	return map[string]string{
		"TestE2eUserAttach17":         "a page's verifier and a device's read the same recorded quotes, and no service is asked",
		"TestE2eUserAttach4":          site,
		"TestE2eUserCache2":           checkout,
		"TestE2eUserFl10":             site,
		"TestE2eUserImp15Release":     builder,
		"TestE2eUserImp16Release":     builder,
		"TestE2eUserImp23":            builder,
		"TestE2eUserImp23Signature":   builder,
		"TestE2eUserInst20":           site,
		"TestE2eUserPick2Strings":     texts,
		"TestE2eUserScope13":          checkout,
		"TestE2eUserSite2Download":    "it runs the page's download under Node against a stand-in for the host of its public files",
		"TestE2eUserTee14":            texts,
		"TestE2eUserTeep10AppStrings": texts,
	}
}()

func defaultCloseSourceSettings() *closeSourceSettings {
	return &closeSourceSettings{Receipt: defaultReceiptSourceSettings(), Makes: "newCaseCloseFor", Networks: []string{"NewWorld", "sidecart3.NewNet", "sidecart3.Run"}, Reasons: closeReasons, Owed: "scheduled-close-owed.txt"}
}

// One place where a unit names another, and the conditions of the ifs that place stands in.
type closeUse struct {
	used  types.Object
	conds []ast.Expr
}

// The suite's source with the places where its units name one another.
type closeSource struct {
	*receiptSource
	settings *closeSourceSettings
	uses     map[types.Object][]*closeUse
}

// Reads the suite and every place where one unit names another.
func readCloseSource(t *testing.T, settings *closeSourceSettings) *closeSource {
	t.Helper()
	self := &closeSource{receiptSource: readReceiptSource(t, settings.Receipt), settings: settings, uses: map[types.Object][]*closeUse{}}
	for object, unit := range self.units {
		self.uses[object] = self.usesIn(unit.body)
	}
	return self
}

// Every unit that body names, a method by its name or by an interface's.
func (self *closeSource) usesIn(body ast.Node) []*closeUse {
	uses := []*closeUse{}
	if body == nil {
		return uses
	}
	stack := []ast.Node{}
	add := func(used types.Object) {
		if self.units[used] == nil {
			return
		}
		use := &closeUse{used: used}
		for index, node := range stack {
			if branch, ok := node.(*ast.IfStmt); ok && index+1 < len(stack) && stack[index+1] == branch.Body {
				use.conds = append(use.conds, branch.Cond)
			}
		}
		uses = append(uses, use)
	}
	ast.Inspect(body, func(node ast.Node) bool {
		if node == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, node)
		switch node := node.(type) {
		case *ast.Ident:
			switch object := self.info.Uses[node].(type) {
			case *types.Func:
				add(object.Origin())
			case *types.Var:
				add(object)
			}
		case *ast.CallExpr:
			for _, callee := range self.calleesOf(node) {
				add(callee)
			}
		}
		return true
	})
	return uses
}

// Every unit that may run with test. A helper that makes one only where its settings ask for it, as `if args.Close != nil`
// does, counts for a test whose own units give that field something. Any other condition is taken to hold, so the answer
// errs toward yes.
func (self *closeSource) reach(test types.Object) map[types.Object]bool {
	reached := map[types.Object]bool{test: true}
	for grew := true; grew; {
		grew = false
		for _, unit := range slices.Collect(maps.Keys(reached)) {
			for _, use := range self.uses[unit] {
				if !reached[use.used] && !slices.ContainsFunc(use.conds, func(cond ast.Expr) bool { return !self.mayHold(cond, reached) }) {
					reached[use.used], grew = true, true
				}
			}
		}
	}
	return reached
}

// Whether one of the units reached makes a network's servers.
func (self *closeSource) hasNetwork(reached map[types.Object]bool) bool {
	for _, name := range self.settings.Networks {
		if made := self.pkg.Scope().Lookup(name); made != nil && reached[made] {
			return true
		}
		for unit := range reached {
			if self.units[unit] == nil || self.units[unit].body == nil {
				continue
			}
			found := false
			ast.Inspect(self.units[unit].body, func(node ast.Node) bool {
				if selector, ok := node.(*ast.SelectorExpr); ok && types.ExprString(selector) == name {
					found = true
				}
				return !found
			})
			if found {
				return true
			}
		}
	}
	return false
}

// Whether cond may hold, where only the units reached have run.
func (self *closeSource) mayHold(cond ast.Expr, reached map[types.Object]bool) bool {
	switch cond := ast.Unparen(cond).(type) {
	case *ast.BinaryExpr:
		switch cond.Op {
		case token.LAND:
			return self.mayHold(cond.X, reached) && self.mayHold(cond.Y, reached)
		case token.LOR:
			return self.mayHold(cond.X, reached) || self.mayHold(cond.Y, reached)
		case token.NEQ:
			return !closeZero(cond.Y) || self.mayBeSet(cond.X, reached)
		}
	case *ast.SelectorExpr, *ast.Ident:
		return self.mayBeSet(cond, reached)
	}
	return true
}

// Whether a field or a parameter of the suite's may hold anything but its zero value: a unit reached gives it that.
func (self *closeSource) mayBeSet(value ast.Expr, reached map[types.Object]bool) bool {
	var variable *types.Var
	switch value := ast.Unparen(value).(type) {
	case *ast.SelectorExpr:
		variable = self.fieldOf(value)
	case *ast.Ident:
		variable, _ = self.info.Uses[value].(*types.Var)
		if !slices.ContainsFunc(slices.Collect(maps.Values(self.units)), func(unit *receiptUnit) bool { return slices.Contains(unit.params, variable) }) {
			return true
		}
	}
	if variable == nil || variable.Pkg() != self.pkg {
		return true
	}
	return slices.ContainsFunc(self.given[variable], func(place receiptPlace) bool {
		return reached[place.unit] && (place.value.expr == nil || !closeZero(place.value.expr))
	})
}

// Whether the source writes a zero value.
func closeZero(expr ast.Expr) bool {
	switch types.ExprString(ast.Unparen(expr)) {
	case "nil", "false", "0", `""`:
		return true
	}
	return false
}

// What the schedule's `user` rows say of the close.
type closeJudgement struct {
	// each test that can't make one, has no reason here and isn't known to owe it, by its family; and those that owe it
	familyFaults map[string][]string
	familyOwed   map[string][]string
	// what is no longer so of the reasons, and which tests no longer owe
	stale []string
	paid  []string
	// how many tests make one, and which of the others make no network
	closeCount int
	alone      []string
}

// The names of the file of tests that owe a close.
func readCloseOwed(t *testing.T, settings *closeSourceSettings) map[string]bool {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(settings.Receipt.Folder, settings.Owed))
	if err != nil {
		t.Fatal(err)
	}
	owed := map[string]bool{}
	for line := range strings.Lines(string(text)) {
		if name, _, _ := strings.Cut(line, "#"); strings.TrimSpace(name) != "" {
			owed[strings.TrimSpace(name)] = true
		}
	}
	return owed
}

// Sorts the scheduled tests into those that make the close, those that owe one and those with a reason not to.
func (self *closeSource) judge(rows []*receiptRow, owed map[string]bool) *closeJudgement {
	judgement := &closeJudgement{familyFaults: map[string][]string{}, familyOwed: map[string][]string{}}
	scheduled := map[string]bool{}
	for _, row := range rows {
		scheduled[row.test] = true
		test, reason := self.pkg.Scope().Lookup(row.test), self.settings.Reasons[row.test]
		unit := self.units[test]
		if unit == nil || unit.skips {
			// what is not in the build, TestEveryScheduledUserTestCanReportItsCase names, and one that skips runs nothing
			continue
		}
		family, _, _ := strings.Cut(row.kase, "-")
		reached := self.reach(test)
		closes := reached[self.pkg.Scope().Lookup(self.settings.Makes)]
		if closes {
			judgement.closeCount++
		}
		if !closes && !self.hasNetwork(reached) {
			judgement.alone = append(judgement.alone, row.test)
		}
		switch {
		case !closes && reason != "" && self.hasNetwork(reached):
			judgement.stale = append(judgement.stale, row.test+" makes a network, so it has no reason to make no close")
		case closes && reason != "":
			judgement.stale = append(judgement.stale, row.test+" makes the shared close: take it off the list of those that need none")
		case closes && owed[row.test]:
			judgement.paid = append(judgement.paid, row.test)
		case !closes && reason == "" && owed[row.test]:
			judgement.familyOwed[family] = append(judgement.familyOwed[family], row.test)
		case !closes && reason == "":
			judgement.familyFaults[family] = append(judgement.familyFaults[family], row.test)
		}
	}
	for test := range self.settings.Reasons {
		if !scheduled[test] {
			judgement.stale = append(judgement.stale, test+" has a reason to make no close, and no user row")
		}
	}
	slices.Sort(judgement.stale)
	return judgement
}

// Every `user` row's test makes the shared close, or has a reason here not to. 10.3's checks hold for a case only
// through it: a case without one may leave a process, an alarm or a clear text behind, and still pass. The tests that had
// none when this check came are owed (scheduled-close-owed.txt): they are named in the log until the list is empty, and no
// other may join them.
func TestEveryScheduledUserTestMakesTheSharedClose(t *testing.T) {
	settings := defaultCloseSourceSettings()
	source, rows := readCloseSource(t, settings), readReceiptRows(t, settings.Receipt.Folder)
	if len(rows) == 0 {
		t.Fatal("the schedule has no user row")
	}
	judgement := source.judge(rows, readCloseOwed(t, settings))
	for _, family := range slices.Sorted(maps.Keys(judgement.familyFaults)) {
		t.Errorf("%s: %s can't reach the shared close (newCaseClose, INTEGRATION.md 10.3)", family, strings.Join(judgement.familyFaults[family], " "))
	}
	for _, fault := range judgement.stale {
		t.Error(fault)
	}
	owedCount := 0
	for _, family := range slices.Sorted(maps.Keys(judgement.familyOwed)) {
		owedCount += len(judgement.familyOwed[family])
		t.Logf("%s owes %d: %s", family, len(judgement.familyOwed[family]), strings.Join(judgement.familyOwed[family], " "))
	}
	if 0 < len(judgement.paid) {
		t.Logf("strike from %s, since they make the close now: %s", settings.Owed, strings.Join(judgement.paid, " "))
	}
	t.Logf("no close and no network: %s", strings.Join(judgement.alone, " "))
	t.Logf("%d of %d scheduled user tests make the shared close, %d owe it and %d have a reason not to", judgement.closeCount, len(rows), owedCount, len(settings.Reasons))
}

// The reader finds each test of a small suite that makes no close, however like the others it looks, and takes every way
// in which the suite's own cases come to theirs.
func TestScheduledCloseReaderFindsPlantedFaults(t *testing.T) {
	settings := defaultCloseSourceSettings()
	settings.Receipt.Folder = filepath.Join("testdata", "scheduled_close")
	settings.Reasons = map[string]string{
		"TestE2eUserEnc2Stock":  "a stock binary alone",
		"TestE2eUserEnc2Net":    "it says that it makes no network",
		"TestE2eUserEnc2World":  "nor this one",
		"TestE2eUserEnc2Closes": "it had none once",
		"TestE2eUserEnc2Gone":   "its row is gone",
	}
	judgement := readCloseSource(t, settings).judge(readReceiptRows(t, settings.Receipt.Folder), readCloseOwed(t, settings))
	for what, sets := range map[string][2]map[string][]string{
		"without a close": {judgement.familyFaults, {
			"ENC": {
				"TestE2eUserEnc1Comment", "TestE2eUserEnc1Forgets", "TestE2eUserEnc1Method", "TestE2eUserEnc1Named", "TestE2eUserEnc1NoField",
				"TestE2eUserEnc1Nothing", "TestE2eUserEnc1Off",
			},
			"DUE": {"TestE2eUserDue1"},
		}},
		"owed":           {judgement.familyOwed, {"DUE": {"TestE2eUserDue1Owed"}}},
		"no longer owed": {{"": judgement.paid}, {"": {"TestE2eUserDue1Paid"}}},
		"no longer so of the reasons": {{"": judgement.stale}, {"": {
			"TestE2eUserEnc2Closes makes the shared close: take it off the list of those that need none",
			"TestE2eUserEnc2Gone has a reason to make no close, and no user row",
			"TestE2eUserEnc2Net makes a network, so it has no reason to make no close",
			"TestE2eUserEnc2World makes a network, so it has no reason to make no close",
		}}},
	} {
		if !maps.EqualFunc(sets[0], sets[1], slices.Equal) {
			t.Errorf("%s, the reader names %q, want %q", what, sets[0], sets[1])
		}
	}
	if want := 11; judgement.closeCount != want {
		t.Errorf("the reader counts %d tests that make a close, want %d", judgement.closeCount, want)
	}
}
