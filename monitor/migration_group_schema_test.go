package monitor

// The rows of migration_group_schema_rows.go against the database they describe: that they are what its migrations make,
// version for version, and that each object they name, broken by itself, turns its predicate and its contract.

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"go/format"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// What the test's failure tells to do, and the one command that does it.
const migrationGroupSchemaRowsHint = `make the rows again from the database, then read what changed in them:
	MIGRATION_GROUP_SCHEMA_ROWS=migration_group_schema_rows.go go test -tags sidecar_pending ./monitor -run '^TestMigrationGroupSchemaRowsAreTheDatabases$'`

// The place of a version in the group it belongs to; false for one after every listed group, or none of them linked.
func migrationGroupPlace(version int) (migrationSchemaPlace, bool) {
	for _, group := range migrationSuffixWaitingGroups {
		if marker := server.CodeMigrationVersion(group.markerId); version <= marker {
			return migrationSchemaPlace{markerId: group.markerId, behind: marker - version}, true
		}
	}
	return migrationSchemaPlace{}, false
}

// An object's name in the catalogs.
type migrationSchemaKey struct {
	kind         migrationSchemaItemKind
	object, part string
}

// Its place among the objects of its kind and relation, and its definition.
type migrationSchemaObject struct {
	ordinal    int64
	definition string
}

// Objects no item describes, so that a version that makes one is not taken for one that changes nothing.
const migrationSchemaOther migrationSchemaItemKind = "other"

// Every object of the public schema but the partitions, whose names follow the day, and the indexes that serve a
// constraint, which the constraint's predicate checks. NOT NULL is the column's, so PostgreSQL 18's constraint for it is
// left out.
const migrationSchemaObjectsQuery = `
WITH relation AS (
	SELECT c.* FROM pg_class c WHERE c.relnamespace='public'::regnamespace AND NOT c.relispartition
)
SELECT 'table', c.relname::text, '', 0::bigint,
	concat_ws(' ', c.relkind::text, (SELECT string_agg(option, ' ' ORDER BY option) FROM unnest(c.reloptions) AS option))
FROM relation c WHERE c.relkind IN ('r','p')
UNION ALL
SELECT 'column', c.relname::text, a.attname::text, a.attnum::bigint, ` + migrationSchemaColumnDefinition + `
FROM relation c JOIN pg_attribute a ON a.attrelid=c.oid LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
WHERE c.relkind IN ('r','p') AND a.attnum>0 AND NOT a.attisdropped
UNION ALL
SELECT 'constraint', c.relname::text, k.conname::text, k.oid::bigint, pg_get_constraintdef(k.oid)
FROM relation c JOIN pg_constraint k ON k.conrelid=c.oid WHERE k.contype IN ('p','u','x','f','c')
UNION ALL
SELECT 'index', c.relname::text, x.relname::text, x.oid::bigint, pg_get_indexdef(x.oid)
FROM relation c JOIN pg_index i ON i.indrelid=c.oid JOIN pg_class x ON x.oid=i.indexrelid
WHERE NOT EXISTS(SELECT 1 FROM pg_constraint k WHERE k.conindid=x.oid AND k.conrelid=c.oid)
UNION ALL
SELECT 'sequence', c.relname::text, '', 0::bigint, format_type(s.seqtypid,NULL)
FROM relation c JOIN pg_sequence s ON s.seqrelid=c.oid
UNION ALL
SELECT 'function', p.oid::regprocedure::text, '', 0::bigint, ` + migrationSchemaFunctionDefinition + `
FROM pg_proc p WHERE p.pronamespace='public'::regnamespace
AND NOT EXISTS(SELECT 1 FROM pg_depend e WHERE e.classid='pg_proc'::regclass AND e.objid=p.oid AND e.deptype='e')
UNION ALL
SELECT 'trigger', c.relname::text, t.tgname::text, t.oid::bigint, pg_get_triggerdef(t.oid)
FROM relation c JOIN pg_trigger t ON t.tgrelid=c.oid WHERE NOT t.tgisinternal
UNION ALL
SELECT 'other', c.relname::text, 'relation of kind ' || c.relkind::text, 0::bigint, ''
FROM relation c WHERE c.relkind NOT IN ('r','p','S','i','I','t')
UNION ALL
SELECT 'other', y.typname::text, 'type', 0::bigint, ''
FROM pg_type y WHERE y.typnamespace='public'::regnamespace AND y.typtype IN ('e','d','r')
`

func migrationSchemaObjectsForTest(t testing.TB, ctx context.Context) map[migrationSchemaKey]migrationSchemaObject {
	t.Helper()
	objects := map[migrationSchemaKey]migrationSchemaObject{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, migrationSchemaObjectsQuery)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				var key migrationSchemaKey
				var object migrationSchemaObject
				server.Raise(result.Scan(&kind, &key.object, &key.part, &object.ordinal, &object.definition))
				key.kind = migrationSchemaItemKind(kind)
				objects[key] = object
			}
		})
	})
	return objects
}

// The kinds in the order a row lists them.
var migrationSchemaItemKinds = []migrationSchemaItemKind{
	migrationSchemaSequence, migrationSchemaTable, migrationSchemaColumn, migrationSchemaConstraint, migrationSchemaIndex,
	migrationSchemaFunction, migrationSchemaTrigger, migrationSchemaOther,
}

// What changed from before to after: the objects made or changed, then the ones taken away, but not the parts of a table
// that went with it.
func migrationSchemaChanges(before map[migrationSchemaKey]migrationSchemaObject, after map[migrationSchemaKey]migrationSchemaObject) []migrationSchemaItem {
	type change struct {
		item    migrationSchemaItem
		ordinal int64
	}
	changes := []change{}
	for key, object := range after {
		if previous, ok := before[key]; !ok || previous.definition != object.definition {
			changes = append(changes, change{ordinal: object.ordinal, item: migrationSchemaItem{
				kind: key.kind, object: key.object, part: key.part, definition: object.definition,
			}})
		}
	}
	for key, object := range before {
		if _, ok := after[key]; ok {
			continue
		}
		table := migrationSchemaKey{kind: migrationSchemaTable, object: key.object}
		if _, had := before[table]; had && key != table {
			if _, has := after[table]; !has {
				continue
			}
		}
		changes = append(changes, change{ordinal: object.ordinal, item: migrationSchemaItem{
			kind: key.kind, object: key.object, part: key.part, removed: true,
		}})
	}
	slices.SortFunc(changes, func(a change, b change) int {
		removed := func(item migrationSchemaItem) int {
			if item.removed {
				return 1
			}
			return 0
		}
		return cmp.Or(
			cmp.Compare(removed(a.item), removed(b.item)),
			cmp.Compare(slices.Index(migrationSchemaItemKinds, a.item.kind), slices.Index(migrationSchemaItemKinds, b.item.kind)),
			cmp.Compare(a.item.object, b.item.object),
			cmp.Compare(a.ordinal, b.ordinal),
			cmp.Compare(a.item.part, b.item.part),
		)
	})
	items := make([]migrationSchemaItem, 0, len(changes))
	for _, change := range changes {
		items = append(items, change.item)
	}
	return items
}

// A contract's name for what its version changes, without a comma, which separates the names in an alert: "table a and
// index b of c and 3 columns of d". The parts of a table the version makes go without saying.
func migrationSchemaName(items []migrationSchemaItem) string {
	made, counts := map[string]bool{}, map[migrationSchemaKey]int{}
	for _, item := range items {
		switch {
		case item.removed:
		case item.part == "":
			made[item.object] = true
		default:
			counts[migrationSchemaKey{kind: item.kind, object: item.object}] += 1
		}
	}
	names := []string{}
	for _, item := range items {
		key := migrationSchemaKey{kind: item.kind, object: item.object}
		switch {
		case item.removed && item.part == "":
			names = append(names, fmt.Sprintf("no %s %s", item.kind, item.object))
		case item.removed:
			names = append(names, fmt.Sprintf("no %s %s of %s", item.kind, item.part, item.object))
		case item.part == "":
			names = append(names, fmt.Sprintf("%s %s", item.kind, item.object))
		case made[item.object]:
		case counts[key] == 1:
			names = append(names, fmt.Sprintf("%s %s of %s", item.kind, item.part, item.object))
		case 1 < counts[key]:
			plural := string(item.kind) + "s"
			if item.kind == migrationSchemaIndex {
				plural = "indexes"
			}
			names = append(names, fmt.Sprintf("%d %s of %s", counts[key], plural, item.object))
			counts[key] = 0
		}
	}
	return strings.ReplaceAll(strings.Join(names, " and "), ",", " ")
}

// The versions whose contract is written by hand. The rows in the binary have no say in it: rows made before their group
// grew fall on some of these versions, and new ones made for those would be a second contract of each.
func migrationHandContractVersions() map[int]bool {
	versions := map[int]bool{}
	for _, contract := range migrationCurrentSuffixHandContracts() {
		versions[contract.artifact.requiredVersion] = true
	}
	return versions
}

// The rows of an empty database that takes every version from the first group's on, one at a time.
func migrationGroupSchemaRowsForTest(t testing.TB, ctx context.Context, first int) []migrationSchemaStep {
	t.Helper()
	hand := migrationHandContractVersions()
	server.ApplyDbMigrationsUpTo(ctx, first-1)
	before := migrationSchemaObjectsForTest(t, ctx)
	steps := []*migrationSchemaStep{}
	// the item that holds an object now, as its version left it
	holder := map[migrationSchemaKey]*migrationSchemaItem{}
	var changed *migrationSchemaStep
	for version := first; version <= server.MigrationCount(); version++ {
		server.ApplyDbMigrationsUpTo(ctx, version)
		after := migrationSchemaObjectsForTest(t, ctx)
		place, ok := migrationGroupPlace(version)
		if !ok {
			t.Fatalf("version %d follows every group of migrationSuffixWaitingGroups", version)
		}
		step := &migrationSchemaStep{migrationSchemaPlace: place, items: migrationSchemaChanges(before, after)}
		for index := range step.items {
			item := &step.items[index]
			if item.kind == migrationSchemaOther {
				t.Fatalf("version %d changes %s (%s), which no item describes", version, item.object, item.part)
			}
			key := migrationSchemaKey{kind: item.kind, object: item.object, part: item.part}
			for held, holding := range holder {
				if held == key || item.removed && item.kind == migrationSchemaTable && held.object == key.object {
					holding.until = place
					delete(holder, held)
				}
			}
			holder[key] = item
		}
		step.name = migrationSchemaName(step.items)
		if len(step.items) == 0 {
			if changed == nil {
				t.Fatalf("version %d changes no schema and follows no version that does", version)
			}
			step.name = "no schema change"
			step.unchangedSince = version - changed.version()
		} else {
			changed = step
		}
		steps = append(steps, step)
		before = after
	}
	rows := []migrationSchemaStep{}
	changed = nil
	for _, step := range steps {
		if step.unchangedSince == 0 {
			changed = step
		} else {
			step.items = changed.items
		}
		if !hand[step.version()] {
			rows = append(rows, *step)
		}
	}
	return rows
}

// The rows' file.
func migrationGroupSchemaRowsSource(rows []migrationSchemaStep) ([]byte, error) {
	source := &bytes.Buffer{}
	fmt.Fprint(source, "// Code generated by TestMigrationGroupSchemaRowsAreTheDatabases; DO NOT EDIT.\n\npackage monitor\n\nvar migrationGroupSchemaRows = []migrationSchemaStep{\n")
	literal := func(value string) string {
		if strings.Contains(value, "\n") && strconv.CanBackquote(strings.ReplaceAll(value, "\n", "")) {
			return "`" + value + "`"
		}
		return strconv.Quote(value)
	}
	for _, row := range rows {
		fmt.Fprintf(source, "\t{migrationSchemaPlace: migrationSchemaPlace{%q, %d}, name: %q", row.markerId, row.behind, row.name)
		if row.unchangedSince != 0 {
			fmt.Fprintf(source, ", unchangedSince: %d", row.unchangedSince)
		}
		fmt.Fprint(source, ", items: []migrationSchemaItem{\n")
		for _, item := range row.items {
			kind := string(item.kind)
			fmt.Fprintf(source, "\t\t{kind: migrationSchema%s, object: %q", strings.ToUpper(kind[:1])+kind[1:], item.object)
			if item.part != "" {
				fmt.Fprintf(source, ", part: %q", item.part)
			}
			if item.removed {
				fmt.Fprint(source, ", removed: true")
			} else {
				fmt.Fprintf(source, ", definition: %s", literal(item.definition))
			}
			if item.until != (migrationSchemaPlace{}) {
				fmt.Fprintf(source, ", until: migrationSchemaPlace{%q, %d}", item.until.markerId, item.until.behind)
			}
			fmt.Fprint(source, "},\n")
		}
		fmt.Fprint(source, "\t}},\n")
	}
	fmt.Fprint(source, "}\n")
	return format.Source(source.Bytes())
}

// A row made before its group grew can fall on a version whose contract is written by hand. The version keeps that one
// contract, a row of a version without one still makes it, and a group that the binary does not link has none.
func TestMigrationGroupSchemaRowGivesWayToAHandContract(t *testing.T) {
	const marker = server.ApplicationTransactionTimeoutMigrationId
	last := server.CodeMigrationVersion(marker)
	table := []migrationSchemaItem{{kind: migrationSchemaTable, object: "synthetic", definition: "r"}}
	rows := []migrationSchemaStep{
		{migrationSchemaPlace: migrationSchemaPlace{markerId: marker, behind: 2}, name: "table synthetic", items: table},
		{migrationSchemaPlace: migrationSchemaPlace{markerId: marker, behind: 1}, name: "table synthetic", items: table},
		{migrationSchemaPlace: migrationSchemaPlace{markerId: marker}, name: "no schema change", items: table, unchangedSince: 1},
		{migrationSchemaPlace: migrationSchemaPlace{markerId: "synthetic group of no binary", behind: 1}, name: "table synthetic", items: table},
	}
	hand := []snMainnetMigrationContract{migrationCurrentSuffix(last-1, "written by hand", "hand_query")}
	contracts := slices.Clone(hand)
	for _, step := range migrationGroupSchemaStepsBeside(rows, hand) {
		contracts = append(contracts, step.contract())
	}
	names := []string{}
	for _, contract := range migrationCurrentSuffixContractsInVersionOrder(contracts) {
		names = append(names, fmt.Sprintf("%s@v%d", contract.artifact.name, contract.artifact.requiredVersion-last))
	}
	if want := []string{"table synthetic@v-2", "written by hand@v-1", "no schema change@v0"}; !slices.Equal(names, want) {
		t.Fatalf("the contracts are %q, want %q", names, want)
	}
	// panics on a version with two contracts
	migrationCurrentSuffixVersionQueries(contracts)
}

// Each contract written by hand is its version's only one, and the rows are made for the other versions alone, whatever
// rows the binary has.
func TestMigrationHandContractsKeepTheirVersions(t *testing.T) {
	hand := migrationCurrentSuffixHandContracts()
	versions := migrationHandContractVersions()
	if len(versions) != len(hand) {
		t.Fatalf("%d contracts written by hand hold %d versions", len(hand), len(versions))
	}
	holding := map[int][]snMainnetMigrationContract{}
	for _, contract := range migrationCurrentSuffixContracts() {
		holding[contract.artifact.requiredVersion] = append(holding[contract.artifact.requiredVersion], contract)
	}
	for _, contract := range hand {
		version := contract.artifact.requiredVersion
		if !versions[version] {
			t.Errorf("a row would be made for version %d, which %s holds", version, contract.artifact.name)
		}
		if !slices.Equal(holding[version], []snMainnetMigrationContract{contract}) {
			t.Errorf("version %d has %d contracts, want %s alone", version, len(holding[version]), contract.artifact.name)
		}
	}
}

// The rows are what an empty database shows after each version. With MIGRATION_GROUP_SCHEMA_ROWS set to a file, the test
// writes them there first, and then holds the binary's own to them as always.
func TestMigrationGroupSchemaRowsAreTheDatabases(t *testing.T) {
	path := os.Getenv("MIGRATION_GROUP_SCHEMA_ROWS")
	first := server.RegisteredMigrationCount() + 1
	for index := range migrationGroupSchemaRows {
		// a group's rows stay once it is registered
		if version := migrationGroupSchemaRows[index].version(); version != 0 {
			first = min(first, version)
		}
	}
	if server.MigrationCount() < first {
		if path != "" {
			t.Fatal("the rows are made in a binary that links every group: -tags sidecar_pending")
		}
		return
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		rows := migrationGroupSchemaRowsForTest(t, t.Context(), first)
		if path != "" {
			source, err := migrationGroupSchemaRowsSource(rows)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, source, 0644); err != nil {
				t.Fatal(err)
			}
		}
		linked := []migrationSchemaStep{}
		for _, row := range migrationGroupSchemaRows {
			if row.version() != 0 {
				linked = append(linked, row)
			}
		}
		same := func(a migrationSchemaStep, b migrationSchemaStep) bool {
			return a.migrationSchemaPlace == b.migrationSchemaPlace && a.name == b.name && a.unchangedSince == b.unchangedSince && slices.Equal(a.items, b.items)
		}
		if !slices.EqualFunc(linked, rows, same) {
			index := 0
			for index < min(len(linked), len(rows)) && same(linked[index], rows[index]) {
				index++
			}
			got := "none"
			if index < len(rows) {
				got = fmt.Sprintf("version %d, %s", rows[index].version(), rows[index].name)
			}
			t.Fatalf("%d rows, the database gives %d; the first that differs is number %d: %s\n%s", len(linked), len(rows), index+1, got, migrationGroupSchemaRowsHint)
		}
	})
}

// A statement that breaks an item's object and nothing the item does not name.
func (self *migrationSchemaItem) faultForTest() string {
	table, part := `public."`+self.object+`"`, `"`+self.part+`"`
	switch self.kind {
	case migrationSchemaTable:
		return "ALTER TABLE " + table + " RENAME TO monitor_schema_fault"
	case migrationSchemaColumn:
		if strings.Contains(self.definition, " DEFAULT ") {
			return "ALTER TABLE " + table + " ALTER COLUMN " + part + " DROP DEFAULT"
		}
		kind, _, _ := strings.Cut(strings.Replace(self.definition, " NOT NULL", " NULL", 1), " NULL")
		return "ALTER TABLE " + table + " ALTER COLUMN " + part + " SET DEFAULT CAST(current_setting('monitor.schema_fault', true) AS " + kind + ")"
	case migrationSchemaConstraint:
		return "ALTER TABLE " + table + " DROP CONSTRAINT " + part + " CASCADE"
	case migrationSchemaIndex:
		return `DROP INDEX public.` + part
	case migrationSchemaSequence:
		return "ALTER SEQUENCE " + table + " RENAME TO monitor_schema_fault"
	case migrationSchemaFunction:
		return "ALTER FUNCTION public." + self.object + " RENAME TO monitor_schema_fault"
	case migrationSchemaTrigger:
		return "ALTER TABLE " + table + " DISABLE TRIGGER " + part
	}
	return ""
}

// Every object of every row, broken once by itself in the database of its version: its predicate and its version's whole
// contract hold before and not after. Before its version the contract does not hold either.
func TestMigrationGroupSchemaContractsMissNoBrokenObject(t *testing.T) {
	steps := migrationGroupSchemaSteps()
	if len(steps) == 0 {
		return
	}
	prefix := snMainnetMigrationProbePrefix(t)
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		broken := 0
		for _, step := range steps {
			version := step.version()
			contract := migrationCurrentSuffixTestContract(t, version)
			holds := func(ctx context.Context, tx server.PgTx, query string) bool {
				t.Helper()
				var held bool
				if err := tx.QueryRow(ctx, prefix+"SELECT "+query).Scan(&held); err != nil {
					t.Fatalf("version %d (%s): %v", version, step.name, err)
				}
				return held
			}
			server.ApplyDbMigrationsUpTo(t.Context(), version-1)
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				if holds(ctx, tx, contract.query) != (step.unchangedSince != 0) {
					t.Errorf("version %d (%s): the contract holds %t before its version", version, step.name, step.unchangedSince == 0)
				}
			})
			server.ApplyDbMigrationsUpTo(t.Context(), version)
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				if !holds(ctx, tx, contract.query) {
					t.Errorf("version %d (%s): the contract does not hold at its version", version, step.name)
					return
				}
				for index := range step.items {
					item := &step.items[index]
					if item.removed {
						continue
					}
					if _, err := tx.Exec(ctx, "SAVEPOINT item"); err != nil {
						t.Fatal(err)
					}
					if !holds(ctx, tx, item.predicate()) {
						t.Errorf("version %d: %s %s %s does not hold", version, item.kind, item.object, item.part)
					}
					if _, err := tx.Exec(ctx, item.faultForTest()); err != nil {
						t.Fatalf("version %d: break %s %s %s: %v", version, item.kind, item.object, item.part, err)
					}
					if holds(ctx, tx, item.predicate()) || holds(ctx, tx, contract.query) {
						t.Errorf("version %d: %s %s %s is broken and its contract holds", version, item.kind, item.object, item.part)
					}
					if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT item"); err != nil {
						t.Fatal(err)
					}
					broken += 1
				}
			})
		}
		t.Logf("%d versions, %d objects broken once each", len(steps), broken)
	})
}
