package monitor

import (
	"fmt"
	"testing"
)

// A contract's row column is its version: the suffix emits one expression per
// version in version order, a true placeholder for a version with no
// contract, whatever order the contracts are listed in.
func TestMigrationCurrentSuffixQueriesFollowVersions(t *testing.T) {
	contracts := []snMainnetMigrationContract{
		migrationCurrentSuffix(migrationCurrentSuffixFirstVersion+2, "third", "third_query"),
		migrationCurrentSuffix(migrationCurrentSuffixFirstVersion, "first", "first_query"),
	}
	if got, want := migrationCurrentSuffixVersionQueries(contracts), "first_query,\ntrue,\nthird_query"; got != want {
		t.Fatalf("suffix expressions %q, want %q", got, want)
	}
	for _, contract := range contracts {
		if contract.artifact.rowColumn != contract.artifact.requiredVersion-589 {
			t.Fatalf("v%d reads column %d", contract.artifact.requiredVersion, contract.artifact.rowColumn)
		}
	}
}

// Two contracts of one version would read the same column.
func TestMigrationCurrentSuffixQueriesRefuseDuplicateVersions(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a duplicated suffix version was emitted")
		}
	}()
	migrationCurrentSuffixVersionQueries([]snMainnetMigrationContract{
		migrationCurrentSuffix(migrationCurrentSuffixFirstVersion, "first", "first_query"),
		migrationCurrentSuffix(migrationCurrentSuffixFirstVersion, "again", "again_query"),
	})
}

// The published suffix, contiguous from its first version, emits exactly its
// contracts' expressions in list order, with no placeholder.
func TestMigrationCurrentSuffixQueriesKeepThePublishedSuffix(t *testing.T) {
	published := []snMainnetMigrationContract{}
	for _, contract := range migrationCurrentSuffixContracts() {
		if contract.artifact.requiredVersion <= 857 {
			published = append(published, contract)
		}
	}
	if len(published) != 857-migrationCurrentSuffixFirstVersion+1 {
		t.Fatalf("published suffix has %d contracts", len(published))
	}
	expressions := ""
	for index, contract := range published {
		if index != 0 {
			expressions += ",\n"
		}
		expressions += contract.query
	}
	if migrationCurrentSuffixVersionQueries(published) != expressions {
		t.Fatal("the published suffix changed its emitted expressions")
	}
}

// Every registered version owns a contract. Pending versions can have gaps,
// but their linked owners still have to occupy their exact artifact columns.
func migrationSuffixOrderError(contracts, linked []snMainnetMigrationContract, registered, compiled int) error {
	published := registered - migrationCurrentSuffixFirstVersion + 1
	if published <= 0 || compiled < registered || len(contracts) != published+len(linked) {
		return fmt.Errorf("suffix has %d contracts for %d registered and %d linked through %d", len(contracts), published, len(linked), compiled)
	}
	previous := migrationCurrentSuffixFirstVersion - 1
	for index, contract := range contracts {
		version := contract.artifact.requiredVersion
		if version <= previous || compiled < version || contract.artifact.rowColumn != version-589 || contract.query == "" {
			return fmt.Errorf("invalid suffix position %d at version %d after %d", index, version, previous)
		}
		if index < published {
			if version != previous+1 {
				return fmt.Errorf("registered suffix skipped version %d", previous+1)
			}
		} else if contract != linked[index-published] {
			return fmt.Errorf("linked suffix contract changed at version %d", version)
		}
		previous = version
	}
	return nil
}

// A missing registered expression gets the same SQL placeholder as an
// unmonitored pending step. Neither can grant live-schema authority.
func TestMigrationSuffixRejectsMissingAndMisplacedContracts(t *testing.T) {
	first := migrationCurrentSuffixFirstVersion
	start := migrationCurrentSuffix(first, "first", "a")
	middle := migrationCurrentSuffix(first+1, "middle", "b")
	end := migrationCurrentSuffix(first+2, "last registered", "c")
	step := migrationCurrentSuffix(first+4, "linked", "d")
	next := migrationCurrentSuffix(first+6, "next linked", "e")
	linked := []snMainnetMigrationContract{step, next}
	check := func(contracts ...snMainnetMigrationContract) error {
		return migrationSuffixOrderError(contracts, linked, first+2, first+7)
	}
	if err := check(start, middle, end, step, next); err != nil {
		t.Fatal(err)
	}
	gap := []snMainnetMigrationContract{start, end, step, next}
	if query := migrationCurrentSuffixVersionQueries(gap); query != "a,\ntrue,\nc,\ntrue,\nd,\ntrue,\ne" || migrationCatalogAuthorityHead(gap) != first {
		t.Fatalf("the missing interior contract changed positions or gained authority: %q", query)
	}
	badRow := step
	badRow.artifact.rowColumn++
	badQuery := step
	badQuery.query = "true"
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "interior gap", err: check(gap...)},
		{name: "registered reorder", err: check(start, end, middle, step, next)},
		{name: "missing linked", err: check(start, middle, end, next)},
		{name: "linked reorder", err: check(start, middle, end, next, step)},
		{name: "wrong linked column", err: check(start, middle, end, badRow, next)},
		{name: "wrong linked expression", err: check(start, middle, end, badQuery, next)},
	} {
		if test.err == nil {
			t.Errorf("%s passed", test.name)
		}
	}
}
