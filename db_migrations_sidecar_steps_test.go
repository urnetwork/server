package server

import "testing"

// The groups' steps are the whole tail a pending build links, each version once and in order, each group's marker last
// and the only step with no statement. A release that links no group has none.
func TestSidecarGroupStepsAreTheWholeTail(t *testing.T) {
	steps := SidecarGroupSteps()
	byVersion := map[int]SidecarGroupStep{}
	previous := 0
	for _, step := range steps {
		if step.Version <= previous {
			t.Fatalf("step %d follows step %d", step.Version, previous)
		}
		previous = step.Version
		byVersion[step.Version] = step
		if marker := step.Version == CodeMigrationVersion(step.Group); marker != (step.Statement == "") {
			t.Errorf("version %d of %s: marker %t, statement %q", step.Version, step.Group, marker, step.Statement)
		}
	}
	for version := RegisteredMigrationCount() + 1; version <= MigrationCount(); version += 1 {
		if _, ok := byVersion[version]; !ok {
			t.Errorf("version %d is in no group: %.120q", version, sidecarStepStatement(migrations[version-1]))
		}
	}
	for _, group := range sidecarGroupFirstSteps {
		if version := CodeMigrationVersion(group.markerId); 0 < version {
			if _, ok := byVersion[version]; !ok {
				t.Errorf("no step of %s begins %q", group.markerId, group.first)
			}
		}
	}
	if MigrationCount() < previous {
		t.Fatalf("a step at version %d of %d", previous, MigrationCount())
	}
}

// A statement is compared and read on one line, without the timeout its lock waits by.
func TestSidecarStepStatement(t *testing.T) {
	for _, test := range []struct {
		migration any
		want      string
	}{
		{migration: newSqlMigration("\n\t\tCREATE TABLE a (\n\t\t\tb uuid\n\t\t)\n\t"), want: "CREATE TABLE a ( b uuid )"},
		{migration: newSqlMigration("\n\tSET LOCAL lock_timeout = '2s';\n\tALTER TABLE a ADD COLUMN c uuid NULL\n"), want: "ALTER TABLE a ADD COLUMN c uuid NULL"},
		{migration: newRestartableOnlineSqlMigration("DROP INDEX CONCURRENTLY IF EXISTS d", "CREATE INDEX CONCURRENTLY d ON a (b)", "CREATE INDEX d ON a (b)"), want: "CREATE INDEX d ON a (b)"},
		{migration: newCodeMigration("synthetic_marker", nil), want: ""},
	} {
		if statement := sidecarStepStatement(test.migration); statement != test.want {
			t.Errorf("read %q, want %q", statement, test.want)
		}
	}
}
