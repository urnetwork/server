// The contracts of the sidecar groups' steps (server/db_migrations_sidecar_steps.go). A group's step creates a table, an
// index or columns and nothing else, and never changes once its group is registered, so its contract is read from its own
// statement: a version is certified as soon as the statement that makes it is linked, in a pending build and, moved with
// the group, in a release. A step whose statement says something this file does not read has no contract until one is
// written for it, which leaves its version unknown (TestSidecarStepsEachOwnAContract names it).
//
// A derived contract pins what the statement names: a table's durability, columns, types, nullability, defaults, keys
// and references, and an index's table, keys, order, uniqueness and readiness. PostgreSQL rewrites an expression as it
// stores it, so of a CHECK the contract pins that one stands over the columns, and of an index's predicate or key
// expression, unless it is one of the plain forms below, that there is one.
package monitor

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/urnetwork/server"
)

// Every linked group's contracts: the ones written by hand, then one for each step they leave.
func sidecarGroupMigrationContracts() []snMainnetMigrationContract {
	written := sidecarWrittenMigrationContracts()
	versions := map[int]bool{}
	for _, contract := range written {
		versions[contract.artifact.requiredVersion] = true
	}
	return append(written, sidecarStepMigrationContracts(server.SidecarGroupSteps(), versions)...)
}

// The contracts written by hand, which pin what a statement does not say as PostgreSQL stores it: a CHECK's own text, a
// guard's body, or a whole group at its marker. None of a group this binary does not link.
func sidecarWrittenMigrationContracts() []snMainnetMigrationContract {
	return slices.Concat(
		// MG0's permissive competition step, once this binary links MG0: the
		// widened source guards with the epoch-three source recovery's custody, at
		// the step's position among the pending groups.
		competitionSidecarSourceMigrationContracts(),
		computePaygoMigrationContracts(),
		computeOverrunMigrationContracts(),
		computeEnclaveBalanceMigrationContracts(),
		computePaymentMigrationContracts(),
		mailDnsMigrationContracts(),
		feedbackMigrationContracts(),
		feedbackTriageMigrationContracts(),
		mailPolicyMigrationContracts(),
		mailObservationMigrationContracts(),
	)
}

// The contracts of steps, but for the versions one is written for and the statements this file does not read.
func sidecarStepMigrationContracts(steps []server.SidecarGroupStep, written map[int]bool) []snMainnetMigrationContract {
	contracts := []snMainnetMigrationContract{}
	// what the steps so far of each group create, for its marker
	relations := map[string][]string{}
	last := map[string]string{}
	for _, step := range steps {
		schema := sidecarStepSchema{}
		if step.Statement == "" {
			schema = sidecarMarkerSchema(step.Group, relations[step.Group], last[step.Group])
		} else if special, ok := sidecarSpecialStepSchema(step.Statement); ok {
			schema = special
		} else if read, err := readSidecarStepSchema(step.Statement); err == nil {
			schema = read
		}
		relations[step.Group] = append(relations[step.Group], schema.relations...)
		if schema.predicate == "" {
			continue
		}
		last[step.Group] = schema.predicate
		if !written[step.Version] {
			contracts = append(contracts, migrationCurrentSuffix(step.Version, "sidecar "+schema.name, schema.predicate))
		}
	}
	return contracts
}

// What a step leaves in the catalogs.
type sidecarStepSchema struct {
	name string
	// The tables and indexes it creates.
	relations []string
	predicate string
}

// A marker applies nothing. It says its group is whole, so its contract is that each table and index of the group still
// stands; of a group that only adds columns, that the last of them do.
func sidecarMarkerSchema(group string, relations []string, last string) sidecarStepSchema {
	schema := sidecarStepSchema{name: "group " + group, predicate: last}
	if len(relations) != 0 {
		schema.predicate = fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM unnest(%s) relation(name)
 WHERE to_regclass('public.'||relation.name) IS NULL)`, sidecarTextArray(relations))
	}
	return schema
}

// The steps that are no plain CREATE or ALTER, each known by how it begins.
func sidecarSpecialStepSchema(statement string) (sidecarStepSchema, bool) {
	for _, special := range []struct {
		begins string
		schema func() sidecarStepSchema
	}{
		{begins: "DO $compute_postgres_floor$ ", schema: func() sidecarStepSchema {
			// the step refuses an older database and creates nothing
			return sidecarStepSchema{name: "compute PostgreSQL floor",
				predicate: fmt.Sprintf("(current_setting('server_version_num')::int >= %d)", server.ComputePostgresMinVersionNum())}
		}},
		{begins: "CREATE FUNCTION protect_pending_service_debit() ", schema: func() sidecarStepSchema {
			return sidecarStepSchema{name: "pending service debit guard",
				predicate: financialGuardArtifact("transfer_balance", "transfer_balance_pending_service_debit_guard",
					"protect_pending_service_debit", server.ServiceDebitGuardBodySql(), 11)}
		}},
		{begins: "DO $$ DECLARE today date ", schema: func() sidecarStepSchema {
			// the day it made a partition for is dropped in time, and compute_rollup_day keeps the next ones made
			return sidecarStepSchema{name: "a partition of compute_charge",
				predicate: "EXISTS (SELECT 1 FROM pg_inherits WHERE inhparent=to_regclass('public.compute_charge'))"}
		}},
		{begins: "CREATE SEQUENCE feedback_entry_id_seq ", schema: func() sidecarStepSchema {
			return sidecarStepSchema{name: "sequence feedback_entry_id_seq", relations: []string{"feedback_entry_id_seq"},
				predicate: `EXISTS (SELECT 1 FROM pg_sequence WHERE seqrelid=to_regclass('public.feedback_entry_id_seq')
 AND seqstart=100001 AND seqmin=100001 AND seqincrement=1 AND NOT seqcycle)`}
		}},
	} {
		if strings.HasPrefix(statement, special.begins) {
			return special.schema(), true
		}
	}
	return sidecarStepSchema{}, false
}

// One column a statement names, as the catalogs hold it.
type sidecarStepColumn struct {
	name, kind string
	notNull    bool
	// empty for none
	defaultExpression string
}

// The words of one statement and the place read up to.
type sidecarStatementReader struct {
	words []string
	at    int
	// what the statement has named so far
	columns     []sidecarStepColumn
	constraints []string
	checks      int
}

// The contract of a CREATE TABLE, CREATE INDEX or ALTER TABLE ... ADD COLUMN statement. Any clause it does not know is
// an error, never left out.
func readSidecarStepSchema(statement string) (sidecarStepSchema, error) {
	words, err := sidecarStatementWords(statement)
	if err != nil {
		return sidecarStepSchema{}, err
	}
	reader := &sidecarStatementReader{words: words}
	schema := sidecarStepSchema{}
	switch {
	case reader.accept("CREATE", "TABLE"):
		schema, err = reader.table()
	case reader.accept("CREATE", "UNIQUE", "INDEX"):
		schema, err = reader.index(true)
	case reader.accept("CREATE", "INDEX"):
		schema, err = reader.index(false)
	case reader.accept("ALTER", "TABLE"):
		schema, err = reader.addColumns()
	default:
		err = reader.unread()
	}
	reader.accept(";")
	if err == nil && reader.at < len(reader.words) {
		err = reader.unread()
	}
	if err != nil {
		return sidecarStepSchema{}, err
	}
	return schema, nil
}

// Names and numbers, quoted strings and single characters, in order. An unquoted name is lower case, as PostgreSQL folds
// it.
func sidecarStatementWords(statement string) ([]string, error) {
	words := []string{}
	for offset := 0; offset < len(statement); {
		value := statement[offset]
		if value == ' ' || value == '\t' || value == '\n' || value == '\r' {
			offset += 1
			continue
		}
		end := offset + 1
		switch {
		case value == '\'':
			for {
				next := strings.IndexByte(statement[end:], '\'')
				if next < 0 {
					return nil, fmt.Errorf("a string of the statement does not end")
				}
				end += next + 1
				// a doubled quote is one inside the string
				if len(statement) <= end || statement[end] != '\'' {
					break
				}
				end += 1
			}
			words = append(words, statement[offset:end])
		case value == '"' || value == '$' || strings.HasPrefix(statement[offset:], "--") || strings.HasPrefix(statement[offset:], "/*"):
			return nil, fmt.Errorf("the statement holds %q, which its contract cannot be read past", value)
		case migrationSqlWord(value):
			for end < len(statement) && migrationSqlWord(statement[end]) {
				end += 1
			}
			words = append(words, strings.ToLower(statement[offset:end]))
		default:
			words = append(words, statement[offset:end])
		}
		offset = end
	}
	return words, nil
}

// Reads past words if they come next.
func (self *sidecarStatementReader) accept(words ...string) bool {
	if len(self.words) < self.at+len(words) {
		return false
	}
	for index, word := range words {
		if self.words[self.at+index] != strings.ToLower(word) {
			return false
		}
	}
	self.at += len(words)
	return true
}

// Where the statement stops being one this file reads.
func (self *sidecarStatementReader) unread() error {
	return fmt.Errorf("the statement is not read past word %d: %.80s", self.at, strings.Join(self.words[self.at:], " "))
}

// The name that comes next.
func (self *sidecarStatementReader) name() (string, error) {
	if self.at < len(self.words) {
		if word := self.words[self.at]; word[0] == '_' || 'a' <= word[0] && word[0] <= 'z' {
			self.at += 1
			return word, nil
		}
	}
	return "", self.unread()
}

// A parenthesized list of names.
func (self *sidecarStatementReader) names() ([]string, error) {
	names := []string{}
	if !self.accept("(") {
		return nil, self.unread()
	}
	for {
		name, err := self.name()
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		if self.accept(")") {
			return names, nil
		}
		if !self.accept(",") {
			return nil, self.unread()
		}
	}
}

// Reads past one parenthesized expression.
func (self *sidecarStatementReader) expression() error {
	start := self.at
	depth := 0
	for self.at < len(self.words) {
		switch self.words[self.at] {
		case "(":
			depth += 1
		case ")":
			depth -= 1
		}
		self.at += 1
		if depth == 0 {
			if self.at == start+1 {
				break
			}
			return nil
		}
	}
	self.at = start
	return self.unread()
}

// The type that comes next, as format_type writes it.
func (self *sidecarStatementReader) kind() (string, error) {
	kinds := map[string]string{
		"bigint": "bigint", "bool": "boolean", "boolean": "boolean", "bytea": "bytea", "cidr": "cidr", "date": "date",
		"inet": "inet", "int": "integer", "integer": "integer", "jsonb": "jsonb", "smallint": "smallint", "text": "text",
		"timestamp": "timestamp without time zone", "timestamptz": "timestamp with time zone", "uuid": "uuid",
		"varchar": "character varying",
	}
	word, err := self.name()
	if err != nil {
		return "", err
	}
	kind, ok := kinds[word]
	if !ok {
		self.at -= 1
		return "", self.unread()
	}
	if word == "varchar" && self.accept("(") {
		if len(self.words) <= self.at {
			return "", self.unread()
		}
		length, err := strconv.Atoi(self.words[self.at])
		if err != nil {
			return "", self.unread()
		}
		self.at += 1
		if !self.accept(")") {
			return "", self.unread()
		}
		kind += "(" + strconv.Itoa(length) + ")"
	}
	if self.accept("[", "]") {
		kind += "[]"
	}
	return kind, nil
}

// The default that comes next, as pg_get_expr writes it: a truth value or a whole number as it is, a string with its
// type.
func (self *sidecarStatementReader) defaultExpression(kind string) (string, error) {
	if len(self.words) <= self.at {
		return "", self.unread()
	}
	word := self.words[self.at]
	if word[0] == '\'' {
		self.at += 1
		length := strings.IndexByte(kind, '(')
		if 0 <= length {
			kind = kind[:length]
		}
		return word + "::" + kind, nil
	}
	if _, err := strconv.ParseUint(word, 10, 63); err != nil && word != "true" && word != "false" {
		return "", self.unread()
	}
	self.at += 1
	return word, nil
}

// REFERENCES' table, its columns and what a deletion there does, as pg_get_constraintdef writes them.
func (self *sidecarStatementReader) reference() (string, error) {
	table, err := self.name()
	if err != nil {
		return "", err
	}
	columns, err := self.names()
	if err != nil {
		return "", err
	}
	reference := "REFERENCES " + table + "(" + strings.Join(columns, ", ") + ")"
	if self.accept("ON", "DELETE", "CASCADE") {
		reference += " ON DELETE CASCADE"
	}
	return reference, nil
}

// One column and what its line says of it.
func (self *sidecarStatementReader) column() error {
	name, err := self.name()
	if err != nil {
		return err
	}
	kind, err := self.kind()
	if err != nil {
		return err
	}
	column := sidecarStepColumn{name: name, kind: kind}
	for self.at < len(self.words) && !slices.Contains([]string{",", ")", ";"}, self.words[self.at]) {
		switch {
		case self.accept("NOT", "NULL"):
			column.notNull = true
		case self.accept("NULL"):
		case self.accept("DEFAULT"):
			column.defaultExpression, err = self.defaultExpression(kind)
		case self.accept("PRIMARY", "KEY"):
			column.notNull = true
			self.constraints = append(self.constraints, "PRIMARY KEY ("+name+")")
		case self.accept("UNIQUE"):
			self.constraints = append(self.constraints, "UNIQUE ("+name+")")
		case self.accept("CHECK"):
			self.checks += 1
			err = self.expression()
		case self.accept("REFERENCES"):
			reference := ""
			reference, err = self.reference()
			self.constraints = append(self.constraints, "FOREIGN KEY ("+name+") "+reference)
		default:
			err = self.unread()
		}
		if err != nil {
			return err
		}
	}
	self.columns = append(self.columns, column)
	return nil
}

// CREATE TABLE's name, columns, keys and checks.
func (self *sidecarStatementReader) table() (sidecarStepSchema, error) {
	table, err := self.name()
	if err != nil {
		return sidecarStepSchema{}, err
	}
	if !self.accept("(") {
		return sidecarStepSchema{}, self.unread()
	}
	required := []string{}
	for {
		names := []string{}
		switch {
		case self.accept("PRIMARY", "KEY"):
			names, err = self.names()
			required = append(required, names...)
			self.constraints = append(self.constraints, "PRIMARY KEY ("+strings.Join(names, ", ")+")")
		case self.accept("UNIQUE", "NULLS", "NOT", "DISTINCT"):
			names, err = self.names()
			self.constraints = append(self.constraints, "UNIQUE NULLS NOT DISTINCT ("+strings.Join(names, ", ")+")")
		case self.accept("UNIQUE"):
			names, err = self.names()
			self.constraints = append(self.constraints, "UNIQUE ("+strings.Join(names, ", ")+")")
		case self.accept("FOREIGN", "KEY"):
			names, err = self.names()
			if err == nil && !self.accept("REFERENCES") {
				err = self.unread()
			}
			if err == nil {
				reference := ""
				reference, err = self.reference()
				self.constraints = append(self.constraints, "FOREIGN KEY ("+strings.Join(names, ", ")+") "+reference)
			}
		case self.accept("CHECK"):
			self.checks += 1
			err = self.expression()
		default:
			err = self.column()
		}
		if err != nil {
			return sidecarStepSchema{}, err
		}
		if self.accept(")") {
			break
		}
		if !self.accept(",") {
			return sidecarStepSchema{}, self.unread()
		}
	}
	for index := range self.columns {
		if slices.Contains(required, self.columns[index].name) {
			self.columns[index].notNull = true
		}
	}
	relationKind := "r"
	if self.accept("PARTITION", "BY", "RANGE") {
		relationKind = "p"
		if _, err := self.names(); err != nil {
			return sidecarStepSchema{}, err
		}
	}
	return sidecarStepSchema{
		name:      "table " + table,
		relations: []string{table},
		predicate: "(" + fmt.Sprintf("EXISTS (SELECT 1 FROM pg_class WHERE oid=to_regclass('public.%s') AND relkind='%s' AND relpersistence='p')", table, relationKind) +
			" AND " + self.columnsPredicate(table) + ")",
	}, nil
}

// ALTER TABLE's columns to add, and their checks.
func (self *sidecarStatementReader) addColumns() (sidecarStepSchema, error) {
	table, err := self.name()
	if err != nil {
		return sidecarStepSchema{}, err
	}
	for {
		switch {
		case self.accept("ADD", "COLUMN"):
			err = self.column()
		case self.accept("ADD", "CHECK"):
			self.checks += 1
			err = self.expression()
		default:
			err = self.unread()
		}
		if err != nil {
			return sidecarStepSchema{}, err
		}
		if !self.accept(",") {
			break
		}
	}
	if len(self.columns) == 0 {
		return sidecarStepSchema{}, self.unread()
	}
	return sidecarStepSchema{
		name:      "columns of " + table + " from " + self.columns[0].name,
		predicate: self.columnsPredicate(table),
	}, nil
}

// The columns, keys and checks read so far, on table. A later step may add to the table, never take from it.
func (self *sidecarStatementReader) columnsPredicate(table string) string {
	values := []string{}
	names := []string{}
	for _, column := range self.columns {
		defaultExpression := "NULL"
		if column.defaultExpression != "" {
			defaultExpression = snMainnetMigrationLiteral(column.defaultExpression)
		}
		values = append(values, fmt.Sprintf("(%s,%s,%t,%s)", snMainnetMigrationLiteral(column.name),
			snMainnetMigrationLiteral(column.kind), column.notNull, defaultExpression))
		names = append(names, column.name)
	}
	predicates := []string{fmt.Sprintf(`(SELECT count(*)=%d FROM (VALUES %s) expected(name,kind,required,preset)
 JOIN pg_attribute a ON a.attrelid=to_regclass('public.%s') AND a.attname=expected.name AND a.attnum>0 AND NOT a.attisdropped
 LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
 WHERE format_type(a.atttypid,a.atttypmod)=expected.kind AND a.attnotnull=expected.required
 AND a.attgenerated='' AND a.attidentity=''
 AND pg_get_expr(d.adbin,d.adrelid) IS NOT DISTINCT FROM expected.preset)`,
		len(values), strings.Join(values, ","), table)}
	if len(self.constraints) != 0 {
		predicates = append(predicates, snMainnetMigrationConstraints(table, self.constraints...))
	}
	if self.checks != 0 {
		predicates = append(predicates, fmt.Sprintf(`(SELECT count(*)>=%d FROM pg_constraint c
 WHERE c.conrelid=to_regclass('public.%s') AND c.contype='c' AND c.convalidated
 AND EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid=c.conrelid AND a.attnum=ANY(c.conkey)
 AND a.attname=ANY(%s)))`, self.checks, table, sidecarTextArray(names)))
	}
	return "(" + strings.Join(predicates, " AND ") + ")"
}

// CREATE INDEX's name, table, keys and predicate.
func (self *sidecarStatementReader) index(unique bool) (sidecarStepSchema, error) {
	index, err := self.name()
	if err != nil {
		return sidecarStepSchema{}, err
	}
	if !self.accept("ON") {
		return sidecarStepSchema{}, self.unread()
	}
	table, err := self.name()
	if err != nil {
		return sidecarStepSchema{}, err
	}
	if !self.accept("(") {
		return sidecarStepSchema{}, self.unread()
	}
	// a key that is an expression has no name
	keys := []string{}
	for {
		key := ""
		if self.at < len(self.words) && self.words[self.at] == "(" {
			err = self.expression()
		} else {
			key, err = self.name()
		}
		if err != nil {
			return sidecarStepSchema{}, err
		}
		if self.accept("DESC") {
			key += " DESC"
		}
		keys = append(keys, key)
		if self.accept(")") {
			break
		}
		if !self.accept(",") {
			return sidecarStepSchema{}, self.unread()
		}
	}
	definition := "% USING btree (%"
	if self.accept("NULLS", "NOT", "DISTINCT") {
		definition += ") NULLS NOT DISTINCT%"
	}
	predicate := "i.indpred IS NULL"
	if self.accept("WHERE") {
		predicate = "i.indpred IS NOT NULL"
		if expression, ok := self.indexPredicate(); ok {
			predicate = "pg_get_expr(i.indpred,i.indrelid)=" + snMainnetMigrationLiteral(expression)
		}
	}
	return sidecarStepSchema{
		name:      "index " + index,
		relations: []string{index},
		predicate: fmt.Sprintf(`EXISTS (SELECT 1 FROM pg_index i
 WHERE i.indexrelid=to_regclass('public.%s') AND i.indrelid=to_regclass('public.%s')
 AND i.indisvalid AND i.indisready AND i.indisunique=%t AND %s AND pg_get_indexdef(i.indexrelid) LIKE %s
 AND ARRAY(SELECT coalesce(a.attname::text,'')||CASE WHEN (i.indoption[k.place::int-1]&1)=1 THEN ' DESC' ELSE '' END
 FROM unnest(i.indkey::int2[]) WITH ORDINALITY k(attnum,place)
 LEFT JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=k.attnum AND k.attnum<>0
 ORDER BY k.place)=%s)`, index, table, unique, predicate, snMainnetMigrationLiteral(definition), sidecarTextArray(keys)),
	}, nil
}

// The predicate that ends an index's statement, as pg_get_expr writes it, if it is one column's truth or columns that are
// null or are not, joined by AND. Of any other the reader only moves to its end.
func (self *sidecarStatementReader) indexPredicate() (string, bool) {
	start := self.at
	terms := []string{}
	for {
		name, err := self.name()
		if err != nil {
			break
		}
		term := name
		if self.accept("IS", "NOT", "NULL") {
			term = "(" + name + " IS NOT NULL)"
		} else if self.accept("IS", "NULL") {
			term = "(" + name + " IS NULL)"
		}
		terms = append(terms, term)
		if !self.accept("AND") {
			break
		}
	}
	if start < self.at && (self.at == len(self.words) || self.words[self.at] == ";") {
		if len(terms) == 1 {
			return terms[0], true
		}
		return "(" + strings.Join(terms, " AND ") + ")", true
	}
	for self.at < len(self.words) && self.words[self.at] != ";" {
		self.at += 1
	}
	return "", false
}

// Names as a text array.
func sidecarTextArray(names []string) string {
	values := []string{}
	for _, name := range names {
		values = append(values, snMainnetMigrationLiteral(name))
	}
	return "ARRAY[" + strings.Join(values, ",") + "]::text[]"
}
