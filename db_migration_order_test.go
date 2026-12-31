// The migration list is append-only. A database records how many migrations it
// has applied, so a migration put before one that is already there takes its
// number: the database never applies the new one, and applies the old one
// again.
package server

import "testing"

// The identity of the list's first `count` migrations, taken when each was
// added. A change that adds migrations appends a line with the new count and
// its identity (the failure below prints it); a line that is on main stays as
// it is. Lines of an unmerged branch are taken again when it is joined behind
// another.
var migrationListCheckpoints = []struct {
	count    int
	identity string
}{
	{count: 1094, identity: "8551b3b1fbbfd67c13fe627fc46f47ab3d814e2abac66b62ec8f6bcd11b1ba94"},
	{count: 1095, identity: "439946d9121d9f9c9389d2dde389621ad53760563562cb4ec9c640e7c0736c8c"},
}

// Every recorded prefix of the list is unchanged, and the last one is the
// whole list.
func TestMigrationListOnlyGrowsAtItsEnd(t *testing.T) {
	previousCount := 0
	for _, checkpoint := range migrationListCheckpoints {
		if checkpoint.count <= previousCount {
			t.Fatalf("checkpoint %d does not follow %d", checkpoint.count, previousCount)
		}
		previousCount = checkpoint.count
		identity, err := migrationPrefixIdentity(checkpoint.count)
		if err != nil {
			t.Fatal(err)
		}
		if identity != checkpoint.identity {
			t.Errorf("the first %d migrations are not the ones recorded (identity %s, recorded %s): add migrations only at the end of the list", checkpoint.count, identity, checkpoint.identity)
		}
	}
	if count := MigrationCount(); count != previousCount {
		identity, err := migrationPrefixIdentity(count)
		if err != nil {
			t.Fatal(err)
		}
		t.Errorf("%d migrations, the last checkpoint is of %d: append {count: %d, identity: %q}", count, previousCount, count, identity)
	}
}
