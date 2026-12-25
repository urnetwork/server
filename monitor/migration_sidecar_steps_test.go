// The sidecar groups' steps read as contracts: what a statement pins, what it refuses to read, and that no linked step
// is without one.
package monitor

import (
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Every step of a linked group owns a contract that asks the catalogs something, pending or registered. A step that
// fails here has a statement no contract is read from: write one for it (sidecarWrittenMigrationContracts), or teach
// readSidecarStepSchema its clause.
func TestSidecarStepsEachOwnAContract(t *testing.T) {
	contracts := map[int]snMainnetMigrationContract{}
	for _, contract := range migrationCurrentSuffixContracts() {
		contracts[contract.artifact.requiredVersion] = contract
	}
	for _, step := range server.SidecarGroupSteps() {
		contract, ok := contracts[step.Version]
		if !ok {
			_, err := readSidecarStepSchema(step.Statement)
			t.Errorf("version %d of %s has no contract: %v: %.160q", step.Version, step.Group, err, step.Statement)
			continue
		}
		if contract.query == "" || contract.query == "true" || contract.artifact.rowColumn != step.Version-589 {
			t.Errorf("version %d of %s asks nothing: %+v", step.Version, step.Group, contract)
		}
	}
	if head := migrationCatalogAuthorityHead(migrationCurrentSuffixContracts()); head != server.MigrationCount() {
		t.Errorf("the monitor certifies version %d of the linked %d", head, server.MigrationCount())
	}
}

// A statement's contract names each thing the statement does, as the catalogs write it.
func TestSidecarStatementContractPinsWhatItNames(t *testing.T) {
	for _, test := range []struct {
		statement string
		name      string
		relations []string
		pins      []string
		leaves    []string
	}{
		{
			statement: `CREATE TABLE a (b uuid NOT NULL, c varchar(16) NULL, d bool NOT NULL DEFAULT false, e bytea[] NOT NULL DEFAULT '{}', f timestamp, g bigint NOT NULL CHECK (0 <= g AND g < 9), PRIMARY KEY (b, c), UNIQUE (d), FOREIGN KEY (b) REFERENCES h (i) ON DELETE CASCADE, CHECK ((c IS NULL) = (f IS NULL)))`,
			name:      "table a",
			relations: []string{"a"},
			pins: []string{
				"relkind='r' AND relpersistence='p'", "count(*)=6",
				"('b','uuid',true,NULL)", "('c','character varying(16)',true,NULL)", "('d','boolean',true,'false')",
				"('e','bytea[]',true,'''{}''::bytea[]')", "('f','timestamp without time zone',false,NULL)", "('g','bigint',true,NULL)",
				"('PRIMARY KEY (b, c)')", "('UNIQUE (d)')", "('FOREIGN KEY (b) REFERENCES h(i) ON DELETE CASCADE')",
				"count(*)>=2 FROM pg_constraint",
			},
		},
		{
			statement: `CREATE TABLE a (b uuid PRIMARY KEY REFERENCES h(i) ON DELETE CASCADE, c text UNIQUE NOT NULL, d smallint NOT NULL DEFAULT 0, UNIQUE NULLS NOT DISTINCT (c, d)) PARTITION BY RANGE (d)`,
			name:      "table a",
			relations: []string{"a"},
			pins: []string{
				"relkind='p'", "('b','uuid',true,NULL)", "('c','text',true,NULL)", "('d','smallint',true,'0')", "('PRIMARY KEY (b)')",
				"('FOREIGN KEY (b) REFERENCES h(i) ON DELETE CASCADE')", "('UNIQUE (c)')", "('UNIQUE NULLS NOT DISTINCT (c, d)')",
			},
			leaves: []string{"contype='c'"},
		},
		{
			statement: `ALTER TABLE a ADD COLUMN b timestamptz, ADD COLUMN c integer CHECK (c > 0), ADD CHECK ((b IS NULL) = (c IS NULL));`,
			name:      "columns of a from b",
			pins: []string{
				"count(*)=2", "to_regclass('public.a')", "('b','timestamp with time zone',false,NULL)", "('c','integer',false,NULL)",
				"count(*)>=2 FROM pg_constraint", "ARRAY['b','c']::text[]",
			},
			leaves: []string{"relkind"},
		},
		{
			statement: `CREATE UNIQUE INDEX a ON b (c, d DESC, (e % 16)) WHERE c IS NOT NULL AND d IS NULL`,
			name:      "index a",
			relations: []string{"a"},
			pins: []string{
				"i.indexrelid=to_regclass('public.a') AND i.indrelid=to_regclass('public.b')", "i.indisunique=true",
				"pg_get_expr(i.indpred,i.indrelid)='((c IS NOT NULL) AND (d IS NULL))'", "ARRAY['c','d DESC','']::text[]", "i.indisvalid AND i.indisready",
			},
		},
		{
			statement: `CREATE INDEX a ON b (c)`,
			name:      "index a",
			relations: []string{"a"},
			pins:      []string{"i.indisunique=false", "i.indpred IS NULL", "ARRAY['c']::text[]"},
			leaves:    []string{"NULLS NOT DISTINCT"},
		},
		{
			statement: `CREATE UNIQUE INDEX a ON b (c) NULLS NOT DISTINCT WHERE state IN ('x; y', 'z')`,
			name:      "index a",
			relations: []string{"a"},
			pins:      []string{"i.indpred IS NOT NULL", "NULLS NOT DISTINCT"},
			leaves:    []string{"pg_get_expr"},
		},
		{
			statement: `CREATE INDEX a ON b (c) WHERE active`,
			name:      "index a",
			relations: []string{"a"},
			pins:      []string{"pg_get_expr(i.indpred,i.indrelid)='active'"},
		},
	} {
		schema, err := readSidecarStepSchema(test.statement)
		if err != nil {
			t.Errorf("%s: %v", test.statement, err)
			continue
		}
		if schema.name != test.name || !slices.Equal(schema.relations, test.relations) {
			t.Errorf("%s: read as %q with %v", test.statement, schema.name, schema.relations)
		}
		for _, pin := range test.pins {
			if !strings.Contains(schema.predicate, pin) {
				t.Errorf("%s: the contract lacks %s:\n%s", test.statement, pin, schema.predicate)
			}
		}
		for _, leave := range test.leaves {
			if strings.Contains(schema.predicate, leave) {
				t.Errorf("%s: the contract asks for %s:\n%s", test.statement, leave, schema.predicate)
			}
		}
	}
}

// A clause the reader does not know is refused whole. A contract that left it out would certify a schema nobody checked.
func TestSidecarStatementRefusesWhatItDoesNotRead(t *testing.T) {
	for _, statement := range []string{
		"",
		"DROP TABLE a",
		"UPDATE a SET b = 1",
		"CREATE TABLE a (b uuid NOT NULL",
		"CREATE TABLE a (b uuid NOT NULL); INSERT INTO a VALUES (NULL)",
		"CREATE TABLE a (b uuid) WITH (fillfactor=50)",
		"CREATE TABLE a (b point)",
		"CREATE TABLE a (b text COLLATE x)",
		"CREATE TABLE a (b uuid DEFAULT gen_random_uuid())",
		"CREATE TABLE a (b bigint GENERATED ALWAYS AS IDENTITY)",
		"CREATE TABLE a (b text DEFAULT 'x)",
		"CREATE TABLE a (CONSTRAINT c PRIMARY KEY (b))",
		"CREATE TABLE a (b uuid REFERENCES c(d) ON DELETE SET NULL)",
		"CREATE TABLE a (\"B\" uuid)",
		"CREATE INDEX a ON b USING gin (c)",
		"CREATE INDEX a ON b (lower(c))",
		"CREATE INDEX a ON b (c) INCLUDE (d)",
		"CREATE INDEX a ON b (c NULLS FIRST)",
		"ALTER TABLE a DROP COLUMN b",
		"ALTER TABLE a ADD COLUMN b uuid, ALTER COLUMN c SET NOT NULL",
		"ALTER TABLE a ADD CHECK (b > 0)",
	} {
		if schema, err := readSidecarStepSchema(statement); err == nil {
			t.Errorf("%q is read as %q", statement, schema.name)
		}
	}
}

// A step no contract is read from stays without one, and so does a version one is written for. A marker holds its group's
// tables and indexes, or in a group of columns the last of them.
func TestSidecarStepContractsLeaveNoFalseCover(t *testing.T) {
	contracts := sidecarStepMigrationContracts([]server.SidecarGroupStep{
		{Version: 1001, Group: "tables", Statement: "CREATE TABLE a (b uuid)"},
		{Version: 1002, Group: "tables", Statement: "CREATE INDEX a_b ON a (b)"},
		{Version: 1003, Group: "tables", Statement: "DROP TABLE a"},
		{Version: 1004, Group: "tables"},
		{Version: 1005, Group: "columns", Statement: "ALTER TABLE a ADD COLUMN c uuid"},
		{Version: 1006, Group: "columns"},
		{Version: 1007, Group: "unread", Statement: "DROP TABLE a"},
		{Version: 1008, Group: "unread"},
	}, map[int]bool{1002: true})
	versions := []int{}
	byVersion := map[int]snMainnetMigrationContract{}
	for _, contract := range contracts {
		versions = append(versions, contract.artifact.requiredVersion)
		byVersion[contract.artifact.requiredVersion] = contract
	}
	if want := []int{1001, 1004, 1005, 1006}; !slices.Equal(versions, want) {
		t.Fatalf("contracts at %v, want %v", versions, want)
	}
	if query := byVersion[1004].query; !strings.Contains(query, "ARRAY['a','a_b']::text[]") {
		t.Errorf("the marker does not hold its group: %s", query)
	}
	if byVersion[1006].query != byVersion[1005].query {
		t.Errorf("the marker of a group of columns asks %s", byVersion[1006].query)
	}
}
