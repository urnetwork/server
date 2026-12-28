// The contracts of the migration groups' versions that no owner wrote one for by hand. Their rows are read from the
// catalogs of a freshly migrated database (migration_group_schema_rows.go), so a contract says what its version really
// made, and every version has one before local/sidecar-migrations promote moves its group into the release list.
//
// A row counts its version back from the code migration that ends its group, so it follows the group wherever a merge
// places it, and a group the binary does not link has no contract. A step added inside a group moves the ones before it:
// TestMigrationGroupSchemaRowsAreTheDatabases then fails until the rows are made again, as it says.
package monitor

import (
	"fmt"
	"strings"

	"github.com/urnetwork/server"
)

// What one item of a row is, which decides the predicate that holds it.
type migrationSchemaItemKind string

const (
	// table: its kind (r, or p for a partitioned one), then the storage options it was given
	migrationSchemaTable migrationSchemaItemKind = "table"
	// table, column: its type, NOT NULL or NULL, then its default
	migrationSchemaColumn migrationSchemaItemKind = "column"
	// table, constraint: its definition
	migrationSchemaConstraint migrationSchemaItemKind = "constraint"
	// table, index: its definition
	migrationSchemaIndex migrationSchemaItemKind = "index"
	// sequence: its type
	migrationSchemaSequence migrationSchemaItemKind = "sequence"
	// signature: its result, language and volatility, then its body
	migrationSchemaFunction migrationSchemaItemKind = "function"
	// table, trigger: its definition
	migrationSchemaTrigger migrationSchemaItemKind = "trigger"
)

// A version by its place in its group.
type migrationSchemaPlace struct {
	// the code migration that ends the group, and how many versions before it this one is
	markerId string
	behind   int
}

// The version at the place, 0 in a binary that does not link the group.
func (self migrationSchemaPlace) version() int {
	marker := server.CodeMigrationVersion(self.markerId)
	if marker == 0 {
		return 0
	}
	return marker - self.behind
}

// One object of the schema as the catalogs show it, or one that a version took away.
type migrationSchemaItem struct {
	kind migrationSchemaItemKind
	// the relation or the function's signature, then the part of the relation, empty for a whole one
	object, part string
	// its definition, as the kind lists it; empty for a removed one
	definition string
	// the version took it away
	removed bool
	// the later version that changes it again, from which that version's own contract holds it; none where it lasts
	until migrationSchemaPlace
}

// One version's row.
type migrationSchemaStep struct {
	migrationSchemaPlace
	name  string
	items []migrationSchemaItem
	// The version changes no schema, as a group's marker does: the items are those of the version it follows by that
	// many, so the contract holds from that one on.
	unchangedSince int
}

// The predicate of an item, over catalogs alone, which reads false while the item's table does not exist.
func (self *migrationSchemaItem) predicate() string {
	object, part, definition := snMainnetMigrationLiteral(self.object), snMainnetMigrationLiteral(self.part), snMainnetMigrationLiteral(self.definition)
	relation := "to_regclass(" + snMainnetMigrationLiteral("public."+self.object) + ")"
	found := ""
	switch self.kind {
	case migrationSchemaTable:
		found = fmt.Sprintf(`SELECT 1 FROM pg_class c WHERE c.oid=%s AND c.relkind IN ('r','p')`, relation)
		if !self.removed {
			// an option that an operator set beside them is no drift
			kind, options, _ := strings.Cut(self.definition, " ")
			found += " AND c.relpersistence='p' AND c.relkind=" + snMainnetMigrationLiteral(kind) +
				" AND coalesce(c.reloptions,ARRAY[]::text[]) @> string_to_array(" + snMainnetMigrationLiteral(options) + ",' ')"
		}
	case migrationSchemaColumn:
		found = fmt.Sprintf(`SELECT 1 FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
 WHERE a.attrelid=%s AND a.attname=%s AND a.attnum>0 AND NOT a.attisdropped`, relation, part)
		if !self.removed {
			found += " AND a.attgenerated='' AND a.attidentity='' AND " + migrationSchemaColumnDefinition + "=" + definition
		}
	case migrationSchemaConstraint:
		found = fmt.Sprintf(`SELECT 1 FROM pg_constraint k WHERE k.conrelid=%s AND k.conname=%s`, relation, part)
		if !self.removed {
			found += " AND pg_get_constraintdef(k.oid)=" + definition + `
 AND (k.contype NOT IN ('p','u','x') OR EXISTS(SELECT 1 FROM pg_index i WHERE i.indexrelid=k.conindid AND i.indisvalid AND i.indisready))`
		}
	case migrationSchemaIndex:
		found = fmt.Sprintf(`SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid WHERE i.indrelid=%s AND c.relname=%s`, relation, part)
		if !self.removed {
			found += " AND i.indisvalid AND i.indisready AND pg_get_indexdef(i.indexrelid)=" + definition
		}
	case migrationSchemaSequence:
		found = fmt.Sprintf(`SELECT 1 FROM pg_sequence s WHERE s.seqrelid=%s`, relation)
		if !self.removed {
			found += " AND format_type(s.seqtypid,NULL)=" + definition
		}
	case migrationSchemaFunction:
		found = fmt.Sprintf(`SELECT 1 FROM pg_proc p WHERE p.oid=to_regprocedure(%s)`, snMainnetMigrationLiteral("public."+self.object))
		if !self.removed {
			found += ` AND NOT p.prosecdef AND p.proconfig IS NULL AND ` + migrationSchemaFunctionDefinition + "=" + definition
		}
	case migrationSchemaTrigger:
		found = fmt.Sprintf(`SELECT 1 FROM pg_trigger t WHERE t.tgrelid=%s AND t.tgname=%s AND NOT t.tgisinternal`, relation, part)
		if !self.removed {
			found += " AND t.tgenabled IN ('O','A') AND pg_get_triggerdef(t.oid)=" + definition
		}
	default:
		panic(fmt.Errorf("a schema item of %s is of no known kind %q", object, self.kind))
	}
	if self.removed {
		return "NOT EXISTS(" + found + ")"
	}
	return "EXISTS(" + found + ")"
}

// The definitions as SQL over pg_class c, pg_attribute a with its pg_attrdef d, and pg_proc p. The rows are read with
// the same expressions that the predicates compare.
const (
	migrationSchemaTableDefinition    = `concat_ws(' ', c.relkind::text, (SELECT string_agg(option, ' ' ORDER BY option) FROM unnest(c.reloptions) AS option))`
	migrationSchemaColumnDefinition   = `concat_ws(' ', format_type(a.atttypid,a.atttypmod), CASE WHEN a.attnotnull THEN 'NOT NULL' ELSE 'NULL' END, 'DEFAULT ' || pg_get_expr(d.adbin,d.adrelid))`
	migrationSchemaFunctionDefinition = `concat_ws(' ', format_type(p.prorettype,NULL), (SELECT lanname FROM pg_language WHERE oid=p.prolang), p.provolatile::text, p.prosrc)`
)

// The contract of a step at its version. An item that a later version changes is asked for only before that version.
func (self *migrationSchemaStep) contract() snMainnetMigrationContract {
	version := self.version()
	predicates := make([]string, 0, len(self.items))
	for index := range self.items {
		predicate := self.items[index].predicate()
		if until := self.items[index].until.version(); until != 0 {
			predicate = migrationCompetitionBefore(until, predicate)
		}
		predicates = append(predicates, predicate)
	}
	return snMainnetMigration(version, self.name, strings.Join(predicates, "\n AND "))
}

// The rows of the linked groups' versions that no contract of hand holds. A row counts its version back from its group's
// end, so one that was made before the group grew can fall on a version whose contract is written by hand. That contract
// holds there, and TestMigrationGroupSchemaRowsAreTheDatabases asks for the rows to be made again.
func migrationGroupSchemaStepsBeside(rows []migrationSchemaStep, hand []snMainnetMigrationContract) []*migrationSchemaStep {
	owned := map[int]bool{}
	for _, contract := range hand {
		owned[contract.artifact.requiredVersion] = true
	}
	steps := make([]*migrationSchemaStep, 0, len(rows))
	for index := range rows {
		if version := rows[index].version(); version != 0 && !owned[version] {
			steps = append(steps, &rows[index])
		}
	}
	return steps
}

// The rows that make a contract in this binary.
var migrationGroupSchemaSteps = migrationCatalogValue(func() []*migrationSchemaStep {
	return migrationGroupSchemaStepsBeside(migrationGroupSchemaRows, migrationCurrentSuffixHandContracts())
})

// The contracts of the linked groups' rows.
func migrationGroupSchemaContracts() []snMainnetMigrationContract {
	steps := migrationGroupSchemaSteps()
	contracts := make([]snMainnetMigrationContract, 0, len(steps))
	for _, step := range steps {
		contracts = append(contracts, step.contract())
	}
	return contracts
}

// By the version of each row's contract, the version from which that contract holds.
var migrationGroupSchemaSinceVersions = migrationCatalogValue(func() map[int]int {
	since := map[int]int{}
	for _, step := range migrationGroupSchemaSteps() {
		since[step.version()] = step.version() - step.unchangedSince
	}
	return since
})

// The version from which the contract of version holds: an earlier one where version changes no schema itself. false for
// a version whose contract is written by hand.
func migrationGroupSchemaSince(version int) (int, bool) {
	since, ok := migrationGroupSchemaSinceVersions()[version]
	return since, ok
}
