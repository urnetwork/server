package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// promote and check-tables, on copies of the real files and on small fixtures.
// Nothing here edits the checkout: every promotion runs on a copy in the test's
// own directory, and builds read it through an overlay.

// The server checkout this package sits in.
const serverDirectory = "../.."

// The files promote edits.
var promoteFileNames = append(slices.Clone(pendingFileNames), registeredFileName, migrationsFileName)

// Copies them into a new directory.
func copyPromoteFiles(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	for _, name := range promoteFileNames {
		data, err := os.ReadFile(filepath.Join(serverDirectory, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return directory
}

// The top-level function names of a Go file.
func functionNames(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source, err := parseGoSource(path, data)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for name := range source.functions() {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Each function's text with its comment, by name.
func functionTexts(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source, err := parseGoSource(path, data)
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{}
	for name, function := range source.functions() {
		textRange := source.declarationRange(function)
		texts[name] = strings.TrimSpace(string(data[textRange.from:textRange.to]))
	}
	return texts
}

// The groups a checkout holds pending, in order, and what they and their parts
// are in it.
func readPendingGroups(t *testing.T, directory string) []*pendingGroup {
	t.Helper()
	files, err := readServerFiles(directory)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := files.pendingGroups()
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

// Promoting MG0 takes exactly MG0's function out of the pending file and its
// call out of sidecarPendingMigrations, and adds both to the release, the
// function byte for byte, so each entry's identity is the one a database
// recorded while the group was pending.
func TestPromoteMovesOnlyItsOwnGroup(t *testing.T) {
	directory := copyPromoteFiles(t)
	if groups := readPendingGroups(t, directory); len(groups) == 0 || groups[0].name != "MG0" {
		t.Skip("this checkout registered MG0")
	}
	pendingPath := filepath.Join(directory, pendingFileNames[0])
	before := functionNames(t, pendingPath)
	want := functionTexts(t, pendingPath)["sidecarMg0Migrations"]

	results, err := promote(directory, "MG0")
	if err != nil {
		t.Fatal(err)
	}

	after := functionNames(t, pendingPath)
	left := slices.DeleteFunc(slices.Clone(before), func(name string) bool { return name == "sidecarMg0Migrations" })
	if !slices.Equal(after, left) {
		t.Fatalf("the pending file now declares %v, want %v", after, left)
	}
	if got := functionTexts(t, filepath.Join(directory, registeredFileName)); len(got) != 1 || got["sidecarMg0Migrations"] != want {
		t.Fatal("MG0 is not byte for byte what the pending file held")
	}
	if groups := readPendingGroups(t, directory); groups[0].name != "MG1" {
		t.Fatalf("%s is the first group left", groups[0].name)
	}
	// MG0's six entries: the owner table, the two column changes, the index, the
	// competition's permissive step and the marker
	if len(results) != 1 || results[0].lastVersion-results[0].firstVersion != 5 {
		t.Fatalf("MG0 took %+v", results)
	}
	data, err := os.ReadFile(filepath.Join(directory, registeredFileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"const sidecarRegisteredBase = " + strconv.Itoa(results[0].firstVersion-1) + "\n",
		"sidecarMg0MigrationId: " + strconv.Itoa(results[0].lastVersion) + ",\n",
	} {
		if !bytes.Contains(data, []byte(want)) {
			t.Fatalf("the registered file does not say %q", want)
		}
	}
}

// A promote that breaks off while it writes names what it wrote, so that somebody can put it back.
func TestPromoteThatBreaksOffNamesWhatItWrote(t *testing.T) {
	directory := t.TempDir()
	first := &goSource{path: filepath.Join(directory, "first.go"), data: []byte("package first\n")}
	second := &goSource{path: filepath.Join(directory, "gone", "second.go"), data: []byte("package second\n")}
	third := &goSource{path: filepath.Join(directory, "third.go"), data: []byte("package third\n")}
	broken := (*promoteWriteError)(nil)
	if err := writeSources([]*goSource{first, second, third}); !errors.As(err, &broken) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a write into a folder that is gone: %v", err)
	}
	if !slices.Equal(broken.written, []string{first.path}) {
		t.Fatalf("it names %v", broken.written)
	}
	if data, err := os.ReadFile(first.path); err != nil || string(data) != "package first\n" {
		t.Fatalf("the first file holds %q, %v", data, err)
	}
	if _, err := os.Stat(third.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file after the break was written: %v", err)
	}
	if err := writeSources([]*goSource{second, first}); !errors.As(err, &broken) || len(broken.written) != 0 {
		t.Fatalf("a break at the first file: %v, %v", err, broken.written)
	}
}

// The release's groups, every one of them: each is promoted, takes the versions
// that list named, and arrives as it stood.
func TestPromoteAllTakesEveryGroupOfThisCheckout(t *testing.T) {
	directory := copyPromoteFiles(t)
	groups := readPendingGroups(t, directory)
	if len(groups) == 0 {
		t.Skip("this checkout registered every group")
	}
	var listed bytes.Buffer
	if err := list(directory, &listed); err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{}
	for _, name := range append(slices.Clone(pendingFileNames), registeredFileName) {
		for function, text := range functionTexts(t, filepath.Join(directory, name)) {
			texts[function] = text
		}
	}
	delete(texts, pendingFunctionName)

	results, err := promote(directory, "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(groups) {
		t.Fatalf("%d of %d groups were promoted", len(results), len(groups))
	}
	for index, result := range results {
		if result.groupName != groups[index].name || (0 < index && result.firstVersion != results[index-1].lastVersion+1) {
			t.Fatalf("the groups took %+v", results)
		}
		if line := strconv.Itoa(result.firstVersion) + "-" + strconv.Itoa(result.lastVersion) + "\n"; !strings.Contains(listed.String(), line) {
			t.Fatalf("list did not name %s's versions %s", result.groupName, line)
		}
	}
	if left := readPendingGroups(t, directory); 0 < len(left) {
		t.Fatalf("%d groups are left", len(left))
	}
	if got := functionTexts(t, filepath.Join(directory, registeredFileName)); !maps.Equal(got, texts) {
		t.Fatal("the registered functions are not those that were pending")
	}
	if _, err := promote(directory, "all"); err == nil || !strings.Contains(err.Error(), "no group is pending") {
		t.Fatalf("a second promotion: %v", err)
	}
}

// Groups register in order, and a refused promotion writes nothing.
func TestPromoteRefusesOutOfOrder(t *testing.T) {
	directory := copyPromoteFiles(t)
	if groups := readPendingGroups(t, directory); len(groups) < 2 || groups[0].name != "MG0" {
		t.Skip("this checkout registered MG0")
	}
	read := func() [][]byte {
		datas := [][]byte{}
		for _, name := range promoteFileNames {
			data, err := os.ReadFile(filepath.Join(directory, name))
			if err != nil {
				t.Fatal(err)
			}
			datas = append(datas, data)
		}
		return datas
	}
	before := read()
	for _, c := range []struct {
		groupName string
		want      string
	}{
		{groupName: "MG1", want: "MG0 is still pending"},
		{groupName: "MG9", want: "MG0 is still pending"},
		{groupName: "MG-C2", want: "MG0 is still pending"},
		{groupName: "TeamCharges", want: "MG0 is still pending"},
		{groupName: "MG3", want: "creates nothing"},
		{groupName: "MG10", want: "is not pending"},
		{groupName: "mg0", want: "is not pending"},
	} {
		_, err := promote(directory, c.groupName)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("promote %s: %v, want %q", c.groupName, err, c.want)
		}
	}
	if !slices.EqualFunc(read(), before, bytes.Equal) {
		t.Fatal("a refused promotion changed a file")
	}

	if _, err := promote(directory, "MG0"); err != nil {
		t.Fatal(err)
	}
	if _, err := promote(directory, "MG0"); err == nil || !strings.Contains(err.Error(), "is not pending") {
		t.Fatalf("a second promotion of MG0: %v", err)
	}
	if _, err := promote(directory, "MG1"); err != nil {
		t.Fatalf("MG1 after MG0: %v", err)
	}
}

// What promote writes compiles on both legs, tests included: the first group
// moved and every group moved, built from the real package through an overlay of
// the files.
func TestPromoteResultCompilesOnBothLegs(t *testing.T) {
	first := readPendingGroups(t, copyPromoteFiles(t))
	if len(first) == 0 {
		t.Skip("this checkout registered every group")
	}
	for _, groupName := range []string{first[0].name, "all"} {
		directory := copyPromoteFiles(t)
		if _, err := promote(directory, groupName); err != nil {
			t.Fatal(err)
		}
		requirePromotedPackageCompiles(t, directory)
	}
}

func requirePromotedPackageCompiles(t *testing.T, directory string) {
	t.Helper()
	absoluteServer, err := filepath.Abs(serverDirectory)
	if err != nil {
		t.Fatal(err)
	}
	overlay := map[string]map[string]string{"Replace": {}}
	for _, name := range promoteFileNames {
		overlay["Replace"][filepath.Join(absoluteServer, name)] = filepath.Join(directory, name)
	}
	overlayData, err := json.Marshal(overlay)
	if err != nil {
		t.Fatal(err)
	}
	overlayPath := filepath.Join(directory, "overlay.json")
	if err := os.WriteFile(overlayPath, overlayData, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tags := range []string{"", "sidecar_pending"} {
		command := exec.CommandContext(t.Context(), "go", "vet", "-unusedresult", "-tags", tags, "-overlay", overlayPath, ".")
		command.Dir = absoluteServer
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("build with tags %q after promotion: %s\n%s", tags, err, output)
		}
	}
}

// A small server directory for promote: two groups, the second with parts.
const fixtureMigrations = `package server

import (
	"context"
)

var migrations = append([]any{
	newSqlMigration("CREATE TABLE existing (id uuid)"),
}, sidecarPendingMigrations()...)

func newSqlMigration(sql string) any                             { return sql }
func newCodeMigration(id string, f func(context.Context)) any    { return id }
func sidecarPendingMigrations() []any                            { return nil }

const sidecarMg0MigrationId = "sidecar_mg0"
const sidecarMg1MigrationId = "sidecar_mg1"
`

const fixturePending = `//go:build sidecar_pending

package server

import (
	"context"
	"slices"
)

func sidecarPendingMigrations() []any {
	return slices.Concat(
		sidecarMg1Migrations(),
	)
}

// MG1.
func sidecarMg1Migrations() []any {
	return slices.Concat(
		sidecarMg1CoreMigrations(),
		[]any{
			newCodeMigration(sidecarMg1MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG1's core part.
func sidecarMg1CoreMigrations() []any {
	return []any{newSqlMigration(PENDING_SQL)}
}
`

func writePromoteFixture(t *testing.T, pending string) string {
	t.Helper()
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, migrationsFileName), []byte(fixtureMigrations), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, pendingFileNames[0]), []byte(pending), 0o600); err != nil {
		t.Fatal(err)
	}
	return directory
}

// A part may use only what the migrations slice can use too: a helper the
// pending file declares would not compile on a release leg once moved.
func TestPromoteRefusesAHelperOnlyThePendingFileDeclares(t *testing.T) {
	refused := strings.Replace(fixturePending, "PENDING_SQL", "pendingTableSql", 1) + "\nconst pendingTableSql = `CREATE TABLE t (id uuid)`\n"
	directory := writePromoteFixture(t, refused)
	if _, err := promote(directory, "MG1"); err == nil || !strings.Contains(err.Error(), "pendingTableSql") {
		t.Fatalf("a part using a pending-only constant: %v", err)
	}

	twin := strings.Replace(fixturePending, "PENDING_SQL", "`CREATE TABLE t (id uuid)`", 1)
	directory = writePromoteFixture(t, twin)
	if _, err := promote(directory, "MG1"); err != nil {
		t.Fatalf("the same part written inline: %v", err)
	}
}

// The last group's promotion leaves sidecarPendingMigrations returning nil, with
// imports nothing uses dropped, and room after the group for later migrations. A
// group that comes after some of those follows them.
func TestPromoteOfTheLastGroupLeavesNil(t *testing.T) {
	directory := writePromoteFixture(t, strings.Replace(fixturePending, "PENDING_SQL", "`CREATE TABLE t (id uuid)`", 1))
	results, err := promote(directory, "MG1")
	if err != nil {
		t.Fatal(err)
	}
	if results[0].firstVersion != 2 || results[0].lastVersion != 3 {
		t.Fatalf("versions %d-%d, want 2-3", results[0].firstVersion, results[0].lastVersion)
	}
	pendingPath := filepath.Join(directory, pendingFileNames[0])
	pendingData, err := os.ReadFile(pendingPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(pendingData, []byte("return nil")) || bytes.Contains(pendingData, []byte(`"context"`)) || bytes.Contains(pendingData, []byte(`"slices"`)) {
		t.Fatalf("the pending file after the last group:\n%s", pendingData)
	}
	migrationsPath := filepath.Join(directory, migrationsFileName)
	migrationsData, err := os.ReadFile(migrationsPath)
	if err != nil {
		t.Fatal(err)
	}
	want := `var migrations = append(slices.Concat([]any{
	newSqlMigration("CREATE TABLE existing (id uuid)"),
},
	sidecarMg1Migrations(),
	[]any{
		// Add later migrations here. The groups above hold their versions for good.
	},
), sidecarPendingMigrations()...)`
	if !bytes.Contains(migrationsData, []byte(want)) {
		t.Fatalf("the migrations file after the last group:\n%s", migrationsData)
	}

	// a later release adds a migration, and then a group registers behind it
	later := bytes.Replace(migrationsData, []byte("		// Add later"), []byte("		newSqlMigration(\"SELECT 1\"),\n		// Add later"), 1)
	if err := os.WriteFile(migrationsPath, later, 0o600); err != nil {
		t.Fatal(err)
	}
	next := strings.NewReplacer("PENDING_SQL", "`CREATE TABLE u (id uuid)`", "sidecarMg1", "sidecarMg2", "MG1", "MG2").Replace(fixturePending)
	if err := os.WriteFile(pendingPath, []byte(next), 0o600); err != nil {
		t.Fatal(err)
	}
	results, err = promote(directory, "MG2")
	if err != nil {
		t.Fatal(err)
	}
	if results[0].firstVersion != 5 || results[0].lastVersion != 6 {
		t.Fatalf("versions %d-%d, want 5-6", results[0].firstVersion, results[0].lastVersion)
	}
	registered, err := os.ReadFile(filepath.Join(directory, registeredFileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"sidecarRegisteredBase = 1\n", "sidecarMg1MigrationId: 3,\n", "sidecarMg2MigrationId: 6,\n"} {
		if !bytes.Contains(registered, []byte(want)) {
			t.Fatalf("the registered file does not say %q:\n%s", want, registered)
		}
	}
}

// A group is refused when it would leave the code that reads its tables off, or
// when the tool can't tell what it holds.
func TestPromoteRefusesAGroupItCannotRead(t *testing.T) {
	good := strings.Replace(fixturePending, "PENDING_SQL", "`CREATE TABLE t (id uuid)`", 1)
	marker := "newCodeMigration(sidecarMg1MigrationId, func(ctx context.Context) {}),"
	for name, c := range map[string]struct {
		replace []string
		want    string
	}{
		"no marker":            {[]string{marker, ""}, "marker"},
		"another's marker":     {[]string{"newCodeMigration(sidecarMg1MigrationId", "newCodeMigration(sidecarMg2MigrationId"}, "marker"},
		"a follow-up unmarked": {[]string{marker, "", "sidecarMg1", "sidecarSomething"}, "ends with the marker"},
		"another's part":       {[]string{"sidecarMg1CoreMigrations", "sidecarMg2CoreMigrations"}, "not one of its parts"},
		"a helper's list":      {[]string{"[]any{newSqlMigration(`CREATE TABLE t (id uuid)`)}", "helper(1)"}, "other than one of its parts"},
		"an unknown part": {
			[]string{"[]any{newSqlMigration(`CREATE TABLE t (id uuid)`)}", "sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC9, model.ComputeMigrationOwnerBal))"},
			"registers no part",
		},
	} {
		changed := strings.NewReplacer(c.replace...).Replace(good)
		directory := writePromoteFixture(t, changed)
		if _, err := promote(directory, "all"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// A check-tables fixture: a server directory whose pending groups create the
// tables given, a conf and a metadata list.
func writeCheckTablesFixture(t *testing.T, tables map[string][]string, conf string, metadata string) (string, string, string) {
	t.Helper()
	directory := t.TempDir()
	var pending strings.Builder
	pending.WriteString("//go:build sidecar_pending\n\npackage server\n")
	for _, groupNumber := range []string{"0", "1", "2"} {
		pending.WriteString("\nfunc sidecarMg" + groupNumber + "CoreMigrations() []any {\n\treturn []any{\n")
		for _, table := range tables["MG"+groupNumber] {
			pending.WriteString("\t\tnewSqlMigration(`\n\t\t\tCREATE TABLE " + table + " (id uuid NOT NULL)\n\t\t`),\n")
		}
		pending.WriteString("\t}\n}\n")
	}
	if err := os.WriteFile(filepath.Join(directory, pendingFileNames[0]), []byte(pending.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, migrationsFileName), []byte(fixtureMigrations), 0o600); err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(directory, "sidecar-tables.conf")
	if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	metadataPath := filepath.Join(directory, "metadata_list.yml")
	if err := os.WriteFile(metadataPath, []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	return directory, confPath, metadataPath
}

const fixtureMetadata = `api-1:
  service: api
  store: alpha_record, beta_record, later_record, network_dns_*
  ttl: alpha 13 months; beta 7 d
api-2:
  withdrawn: folded into api-1
`

func requireCheckTables(t *testing.T, tables map[string][]string, conf string, want string) {
	t.Helper()
	directory, confPath, metadataPath := writeCheckTablesFixture(t, tables, conf, fixtureMetadata)
	report, err := checkTables(directory, confPath, metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	if want == "" {
		if len(report.findings) != 0 {
			t.Fatalf("findings %q", report.findings)
		}
		return
	}
	if !slices.ContainsFunc(report.findings, func(finding string) bool { return strings.Contains(finding, want) }) {
		t.Fatalf("findings %q lack %q", report.findings, want)
	}
}

// The passing fixture each refusal below breaks one way.
const fixtureConf = `# table dump orphans group row ttl
alpha_record                 dump  drop:network_id   MG1   api-1   13 months
beta_record                  none  -                 MG2   api-1   7 d
network_dns_zone             dump  drop:network_id   MG2   api-1   while published
later_record                 dump  keep              MG6   api-1   13 months
family network_dns_*
`

var fixtureTables = map[string][]string{"MG1": {"alpha_record"}, "MG2": {"beta_record", "network_dns_zone"}}

func TestCheckTablesPassesAConfThatMatches(t *testing.T) {
	requireCheckTables(t, fixtureTables, fixtureConf, "")
}

func TestCheckTablesFailsOnATableWithNoLine(t *testing.T) {
	tables := map[string][]string{"MG1": {"alpha_record", "gamma_record"}, "MG2": {"beta_record", "network_dns_zone"}}
	requireCheckTables(t, tables, fixtureConf, "gamma_record, which MG1 creates, has no line")
	// a family line keeps it out of the main dump, and is no line of its own
	tables = map[string][]string{"MG1": {"alpha_record"}, "MG2": {"beta_record", "network_dns_zone", "network_dns_record"}}
	requireCheckTables(t, tables, fixtureConf, "network_dns_record, which MG2 creates, has no line")
}

func TestCheckTablesFailsOnASevenDayRowMarkedDump(t *testing.T) {
	requireCheckTables(t, fixtureTables,
		strings.Replace(fixtureConf, "beta_record                  none", "beta_record                  dump", 1),
		"beta_record is dumped, and its ttl, \"7 d\", is at most 7 d")
}

func TestCheckTablesFailsOnALongRowMarkedNone(t *testing.T) {
	requireCheckTables(t, fixtureTables,
		strings.Replace(fixtureConf, "alpha_record                 dump", "alpha_record                 none", 1),
		"alpha_record is left out of every dump")
}

// A ttl that counts from an event of its own bounds nothing, so dump stands.
func TestCheckTablesTakesATtlAfterAnEventAsUnbounded(t *testing.T) {
	requireCheckTables(t, fixtureTables,
		strings.Replace(fixtureConf, "MG1   api-1   13 months", "MG1   api-1   1 d after the decision's not_after", 1),
		"")
}

func TestCheckTablesFailsOnAGroupMismatch(t *testing.T) {
	requireCheckTables(t, fixtureTables,
		strings.Replace(fixtureConf, "dump  drop:network_id   MG1", "dump  drop:network_id   MG0", 1),
		"alpha_record is created by MG1 and its line names MG0")
}

func TestCheckTablesFailsOnARowThatDoesNotStoreTheTable(t *testing.T) {
	requireCheckTables(t, map[string][]string{"MG1": {"alpha_record", "delta_record"}, "MG2": {"beta_record", "network_dns_zone"}},
		fixtureConf+"delta_record                 dump  keep              MG1   api-1   13 months\n",
		"delta_record's line names api-1, whose store does not name the table")
	requireCheckTables(t, fixtureTables,
		strings.Replace(fixtureConf, "MG1   api-1", "MG1   api-2", 1),
		"which §2.8's list withdrew")
	requireCheckTables(t, fixtureTables,
		strings.Replace(fixtureConf, "MG1   api-1", "MG1   api-9", 1),
		"names api-9, which §2.8's list does not hold")
}

// The real groups against the real conf and list, where the monoroot holds them.
func TestCheckTablesOnThisCheckout(t *testing.T) {
	confPath := filepath.Join(serverDirectory, defaultTablesConfPath)
	metadataPath := filepath.Join(serverDirectory, defaultMetadataListPath)
	for _, path := range []string{confPath, metadataPath} {
		if _, err := os.Stat(path); err != nil {
			t.Skipf("no sibling checkout holds %s", path)
		}
	}
	report, err := checkTables(serverDirectory, confPath, metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	if report.createdTableCount == 0 {
		t.Fatal("the groups create no table")
	}
	for _, finding := range report.findings {
		t.Error(finding)
	}
}

func TestRunNamesItsUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"unknown"}, &out, &errOut); code != 64 || !strings.Contains(errOut.String(), "usage") {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
}

// Each registered version needs one contract with the monitor, which finds it by the group's marker wherever the group
// stands, so the promotion says for how many it does and asks for none by hand.
func TestPromoteSaysWhereTheMonitorsContractsComeFrom(t *testing.T) {
	directory := writePromoteFixture(t, strings.Replace(fixturePending, "PENDING_SQL", "`CREATE TABLE t (id uuid)`", 1))
	var out, errOut bytes.Buffer
	if code := run([]string{"promote", "-server", directory, "MG1"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "MG1 is registered at versions 2-3\n") ||
		!strings.Contains(out.String(), "artifact contract of each of its 2 versions moves with the group (monitor/migration_group_schema_rows.go), so write none.") ||
		strings.Contains(out.String(), "migration_current_suffix.go") {
		t.Fatalf("the promotion says %q", out.String())
	}
}
