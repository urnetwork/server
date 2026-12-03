// What the legacy export reads before anything else: one SELECT over the
// catalog, its statistics and a few small tables, as one JSON document. No
// legacy leaf is read. A live step reads it on a maintenance session; the plan
// also takes the document from a file, so a dry run needs no more than a read
// only psql on the database (`contract-legacy-export inputs-sql`).
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

type ContractLegacyExportInputs struct {
	Now           string                          `json:"now"`
	ServerVersion string                          `json:"server_version"`
	Settings      map[string]string               `json:"settings"`
	Tables        []ContractLegacyExportTable     `json:"tables"`
	Archive       ContractLegacyExportArchive     `json:"archive"`
	Statistics    ContractLegacyExportStatistics  `json:"statistics"`
	Epochs        []ContractLegacyExportEpoch     `json:"epochs"`
	UnknownEpochs int64                           `json:"unknown_epochs"`
	Activity      ContractLegacyExportActivity    `json:"activity"`
	Run           *ContractLegacyExportRunSummary `json:"run"`
	now           time.Time
	cutover       Id
	cutoverTime   time.Time
}

// One contract table: its parent and its legacy leaf.
type ContractLegacyExportTable struct {
	Table          string                        `json:"table"`
	Relkind        string                        `json:"relkind"`
	Leaf           string                        `json:"leaf"`
	Bound          string                        `json:"bound"`
	HeapBytes      int64                         `json:"heap_bytes"`
	ToastBytes     int64                         `json:"toast_bytes"`
	IndexBytes     int64                         `json:"index_bytes"`
	Reltuples      float64                       `json:"reltuples"`
	LiveRows       int64                         `json:"live_rows"`
	DeadRows       int64                         `json:"dead_rows"`
	XidAge         int64                         `json:"xid_age"`
	MxidAge        int64                         `json:"mxid_age"`
	Persistence    string                        `json:"persistence"`
	Reloptions     []string                      `json:"reloptions"`
	Columns        []ContractLegacyExportColumn  `json:"columns"`
	PrimaryKey     []string                      `json:"primary_key"`
	Indexes        []ContractLegacyExportIndex   `json:"indexes"`
	ParentIndexes  []string                      `json:"parent_indexes"`
	Checks         []ContractLegacyExportCheck   `json:"checks"`
	Triggers       []ContractLegacyExportTrigger `json:"triggers"`
	ParentTriggers []ContractLegacyExportTrigger `json:"parent_triggers"`
	ForeignKeys    int64                         `json:"foreign_keys"`
	Rules          int64                         `json:"rules"`
	Policies       int64                         `json:"policies"`
	Publications   int64                         `json:"publications"`
	DefaultLeaf    bool                          `json:"default_leaf"`
	Statistics     []string                      `json:"statistics_objects"`
	Partitions     int64                         `json:"partitions"`
}

type ContractLegacyExportColumn struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Generated  string `json:"generated"`
	Identity   string `json:"identity"`
	NotNull    bool   `json:"not_null"`
	Statistics int    `json:"statistics"`
}

type ContractLegacyExportIndex struct {
	Name       string  `json:"name"`
	Definition string  `json:"definition"`
	Primary    bool    `json:"primary"`
	Unique     bool    `json:"unique"`
	Valid      bool    `json:"valid"`
	Bytes      int64   `json:"bytes"`
	Tuples     float64 `json:"tuples"`
	Parent     string  `json:"parent"`
}

type ContractLegacyExportCheck struct {
	Name       string `json:"name"`
	Definition string `json:"definition"`
	Valid      bool   `json:"valid"`
}

type ContractLegacyExportTrigger struct {
	Name       string `json:"name"`
	Definition string `json:"definition"`
	Cloned     bool   `json:"cloned"`
	Truncate   bool   `json:"truncate"`
	Row        bool   `json:"row"`
	Enabled    string `json:"enabled"`
	Function   string `json:"function"`
}

type ContractLegacyExportArchive struct {
	Relkind        string                        `json:"relkind"`
	Triggers       []ContractLegacyExportTrigger `json:"triggers"`
	Indexes        []ContractLegacyExportIndex   `json:"indexes"`
	DefaultLeaf    string                        `json:"default_leaf"`
	DefaultRows    int64                         `json:"default_rows"`
	DefaultBytes   int64                         `json:"default_bytes"`
	DefaultChecks  []ContractLegacyExportCheck   `json:"default_checks"`
	Leaves         []ContractLegacyExportLeaf    `json:"leaves"`
	CaptureDefined bool                          `json:"capture_defined"`
}

// One weekly leaf of the archive.
type ContractLegacyExportLeaf struct {
	Leaf       string                        `json:"leaf"`
	Bound      string                        `json:"bound"`
	HeapBytes  int64                         `json:"heap_bytes"`
	IndexBytes int64                         `json:"index_bytes"`
	LiveRows   int64                         `json:"live_rows"`
	XidAge     int64                         `json:"xid_age"`
	Reloptions []string                      `json:"reloptions"`
	Indexes    []ContractLegacyExportIndex   `json:"indexes"`
	Checks     []ContractLegacyExportCheck   `json:"checks"`
	Triggers   []ContractLegacyExportTrigger `json:"triggers"`
	Exports    int64                         `json:"exports"`
	week       time.Time
	lower      Id
	upper      Id
}

type ContractLegacyExportStatistics struct {
	// transfer_contract_legacy's create_time histogram of its last ANALYZE
	CreateTime   []string  `json:"create_time"`
	Outcomes     []string  `json:"outcomes"`
	OutcomeFreqs []float64 `json:"outcome_freqs"`
	// transfer_escrow_sweep_legacy.payment_id
	PaymentNullFraction float64 `json:"payment_null_fraction"`
	PaymentDistinct     float64 `json:"payment_distinct"`
	// transfer_contract_legacy's average row bytes of the archived columns
	ArchivedWidth float64 `json:"archived_width"`
	bounds        []time.Time
}

// One SN epoch of a deployment.
type ContractLegacyExportEpoch struct {
	Deployment  int64  `json:"deployment"`
	Epoch       int64  `json:"epoch"`
	StartBlock  int64  `json:"start_block"`
	WindowStart string `json:"window_start"`
	Recorded    bool   `json:"recorded"`
	Latest      bool   `json:"latest"`
	windowStart time.Time
}

type ContractLegacyExportActivity struct {
	Replicas     int64                        `json:"replicas"`
	BaseBackups  int64                        `json:"base_backups"`
	Prepared     int64                        `json:"prepared"`
	DbXidAge     int64                        `json:"db_xid_age"`
	OldestClient float64                      `json:"oldest_client_s"`
	Vacuums      []ContractLegacyExportVacuum `json:"vacuums"`
	IndexBuilds  []string                     `json:"index_builds"`
}

type ContractLegacyExportVacuum struct {
	Relation   string `json:"relation"`
	Phase      string `json:"phase"`
	Wraparound bool   `json:"wraparound"`
}

type ContractLegacyExportRunSummary struct {
	Step string `json:"step"`
}

func contractLegacyExportTableValuesSql() string {
	values := []string{}
	for i, table := range ContractPartitionTables {
		values = append(values, fmt.Sprintf("('%s', %d)", table, i))
	}
	return strings.Join(values, ", ")
}

// A relation's indexes, checks and triggers, as JSON, of the relation
// expression oid.
func contractLegacyExportIndexesSql(oid string) string {
	return fmt.Sprintf(`(SELECT coalesce(json_agg(json_build_object('name', index_class.relname, 'definition', pg_get_indexdef(index.indexrelid), 'primary', index.indisprimary, 'unique', index.indisunique, 'valid', index.indisvalid AND index.indisready, 'bytes', pg_relation_size(index.indexrelid), 'tuples', index_class.reltuples, 'parent', coalesce((SELECT parent_class.relname FROM pg_inherits JOIN pg_class AS parent_class ON parent_class.oid = pg_inherits.inhparent WHERE pg_inherits.inhrelid = index.indexrelid), '')) ORDER BY index_class.relname), '[]'::json) FROM pg_index AS index JOIN pg_class AS index_class ON index_class.oid = index.indexrelid WHERE index.indrelid = %s)`, oid)
}

func contractLegacyExportChecksSql(oid string) string {
	return fmt.Sprintf(`(SELECT coalesce(json_agg(json_build_object('name', conname, 'definition', pg_get_constraintdef(oid), 'valid', convalidated) ORDER BY conname), '[]'::json) FROM pg_constraint WHERE conrelid = %s AND contype = 'c')`, oid)
}

func contractLegacyExportTriggersSql(oid string) string {
	return fmt.Sprintf(`(SELECT coalesce(json_agg(json_build_object('name', tgname, 'definition', pg_get_triggerdef(oid), 'cloned', tgparentid <> 0, 'truncate', (tgtype & 32) <> 0, 'row', (tgtype & 1) <> 0, 'enabled', tgenabled, 'function', tgfoid::regprocedure::text) ORDER BY tgname), '[]'::json) FROM pg_trigger WHERE tgrelid = %s AND NOT tgisinternal)`, oid)
}

// The SN epochs, as the archive's floor counts them: recorded by the same rule
// (providerUsageArchiveSnFloorSql; TestContractLegacyExportEpochsMatchTheArchiveFloor
// holds the two together), each with its window's placed start. A deployment is
// numbered, not named.
var contractLegacyExportEpochsSql = fmt.Sprintf(`
	SELECT
		dense_rank() OVER (ORDER BY epoch.deployment_key) AS deployment,
		epoch.epoch,
		epoch.start_block,
		CASE
			WHEN anchor.high_water_block IS NULL THEN ''
			ELSE to_char(anchor.update_time - (anchor.high_water_block - epoch.start_block) * interval '%d seconds', 'YYYY-MM-DD"T"HH24:MI:SS.US')
		END AS window_start,
		epoch.epoch = (SELECT max(latest.epoch) FROM st_epoch AS latest WHERE latest.deployment_key = epoch.deployment_key) AS latest,
		CASE
			WHEN activation.first_epoch IS NULL OR epoch.epoch < activation.first_epoch THEN epoch.status = 'finalized'
			ELSE EXISTS (
					SELECT 1 FROM st_ledger_v2_root AS root
					WHERE root.deployment_key = epoch.deployment_key AND root.no_id = activation.no_id AND root.epoch = epoch.epoch
						AND root.status = 'finalized' AND root.recorded_time IS NOT NULL
				)
				AND NOT EXISTS (
					SELECT 1 FROM st_ledger_v2_root AS root
					WHERE root.deployment_key = epoch.deployment_key AND root.no_id = activation.no_id AND root.epoch = epoch.epoch
						AND root.status = 'pending'
				)
				AND NOT EXISTS (
					SELECT 1 FROM st_ledger_v2_epoch_rows AS epoch_rows
					WHERE epoch_rows.deployment_key = epoch.deployment_key AND epoch_rows.no_id = activation.no_id AND epoch_rows.epoch = epoch.epoch
						AND epoch_rows.rebuild_requested_by IS NOT NULL
				)
		END AS recorded
	FROM st_epoch AS epoch
	LEFT JOIN st_chain_sync AS anchor ON anchor.deployment_key = epoch.deployment_key AND anchor.singleton_id = 1
	LEFT JOIN st_ledger_v2_activation AS activation ON activation.deployment_key = epoch.deployment_key
`, providerUsageArchiveSnBlockSeconds)

// Epochs a v2 root or rows name that st_epoch does not hold: their windows
// cannot be placed.
const contractLegacyExportUnknownEpochsSql = `
	SELECT count(*)
	FROM (
		SELECT deployment_key, epoch FROM st_ledger_v2_root
		UNION
		SELECT deployment_key, epoch FROM st_ledger_v2_epoch_rows
	) AS v2
	WHERE NOT EXISTS (SELECT 1 FROM st_epoch AS known WHERE known.deployment_key = v2.deployment_key AND known.epoch = v2.epoch)
`

// The one SELECT. Every value is a literal or a catalog read, so it runs as it
// stands through psql.
func ContractLegacyExportInputsSql() string {
	return strings.Join(strings.Fields(strings.NewReplacer(
		"{tables}", contractLegacyExportTableValuesSql(),
		"{leaf_indexes}", contractLegacyExportIndexesSql("leaf.oid"),
		"{leaf_checks}", contractLegacyExportChecksSql("leaf.oid"),
		"{leaf_triggers}", contractLegacyExportTriggersSql("leaf.oid"),
		"{parent_triggers}", contractLegacyExportTriggersSql("parent.oid"),
		"{archive_triggers}", contractLegacyExportTriggersSql("archive.oid"),
		"{archive_indexes}", contractLegacyExportIndexesSql("archive.oid"),
		"{default_checks}", contractLegacyExportChecksSql("default_leaf.oid"),
		"{week_indexes}", contractLegacyExportIndexesSql("week.oid"),
		"{week_checks}", contractLegacyExportChecksSql("week.oid"),
		"{week_triggers}", contractLegacyExportTriggersSql("week.oid"),
		"{epochs}", contractLegacyExportEpochsSql,
		"{unknown_epochs}", contractLegacyExportUnknownEpochsSql,
	).Replace(`
	SELECT json_build_object(
		'now', to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
		'server_version', current_setting('server_version'),
		'settings', (SELECT json_object_agg(name, setting) FROM pg_settings WHERE name IN ('statement_timeout', 'lock_timeout', 'deadlock_timeout', 'max_locks_per_transaction', 'shared_buffers', 'wal_level', 'archive_mode', 'vacuum_truncate', 'autovacuum_freeze_max_age', 'checkpoint_timeout', 'max_wal_size', 'synchronous_commit', 'wal_compression')),
		'tables', (
			SELECT json_agg(json_build_object(
				'table', contract.name,
				'relkind', coalesce(parent.relkind::text, ''),
				'leaf', coalesce(leaf.relname::text, ''),
				'bound', coalesce(pg_get_expr(leaf.relpartbound, leaf.oid), ''),
				'heap_bytes', coalesce(pg_relation_size(leaf.oid), 0),
				'toast_bytes', coalesce(pg_total_relation_size(nullif(leaf.reltoastrelid, 0)), 0),
				'index_bytes', coalesce(pg_indexes_size(leaf.oid), 0),
				'reltuples', coalesce(leaf.reltuples, -1),
				'live_rows', coalesce(activity.n_live_tup, -1),
				'dead_rows', coalesce(activity.n_dead_tup, -1),
				'xid_age', coalesce(age(leaf.relfrozenxid), 0),
				'mxid_age', coalesce(mxid_age(leaf.relminmxid), 0),
				'persistence', coalesce(leaf.relpersistence::text, ''),
				'reloptions', coalesce(to_json(leaf.reloptions), '[]'::json),
				'columns', (SELECT coalesce(json_agg(json_build_object('name', attname, 'type', format_type(atttypid, atttypmod), 'generated', attgenerated, 'identity', attidentity, 'not_null', attnotnull, 'statistics', coalesce(attstattarget, -1)) ORDER BY attnum), '[]'::json) FROM pg_attribute WHERE attrelid = leaf.oid AND 0 < attnum AND NOT attisdropped),
				'primary_key', (SELECT coalesce(json_agg(attribute.attname ORDER BY key.position), '[]'::json) FROM pg_index AS index CROSS JOIN LATERAL unnest(index.indkey) WITH ORDINALITY AS key (attnum, position) JOIN pg_attribute AS attribute ON attribute.attrelid = index.indrelid AND attribute.attnum = key.attnum WHERE index.indrelid = leaf.oid AND index.indisprimary),
				'indexes', {leaf_indexes},
				'parent_indexes', (SELECT coalesce(json_agg(index_class.relname ORDER BY index_class.relname), '[]'::json) FROM pg_index AS index JOIN pg_class AS index_class ON index_class.oid = index.indexrelid WHERE index.indrelid = parent.oid),
				'checks', {leaf_checks},
				'triggers', {leaf_triggers},
				'parent_triggers', {parent_triggers},
				'foreign_keys', (SELECT count(*) FROM pg_constraint WHERE contype = 'f' AND (conrelid IN (leaf.oid, parent.oid) OR confrelid IN (leaf.oid, parent.oid))),
				'rules', (SELECT count(*) FROM pg_rewrite WHERE ev_class IN (leaf.oid, parent.oid)) + (SELECT count(*) FROM pg_depend JOIN pg_rewrite ON pg_rewrite.oid = pg_depend.objid WHERE pg_depend.classid = 'pg_rewrite'::regclass AND pg_depend.refclassid = 'pg_class'::regclass AND pg_depend.refobjid IN (leaf.oid)),
				'policies', (SELECT count(*) FROM pg_policy WHERE polrelid IN (leaf.oid, parent.oid)),
				'publications', (SELECT count(*) FROM pg_publication_rel WHERE prrelid IN (leaf.oid, parent.oid)) + (SELECT count(*) FROM pg_publication WHERE puballtables),
				'default_leaf', coalesce((SELECT partdefid <> 0 FROM pg_partitioned_table WHERE partrelid = parent.oid), false),
				'statistics_objects', (SELECT coalesce(json_agg(stxname ORDER BY stxname), '[]'::json) FROM pg_statistic_ext WHERE stxrelid = leaf.oid),
				'partitions', (SELECT count(*) FROM pg_inherits WHERE inhparent = parent.oid)
			) ORDER BY contract.position)
			FROM (VALUES {tables}) AS contract (name, position)
			LEFT JOIN pg_class AS parent ON parent.oid = to_regclass('public.' || contract.name)
			LEFT JOIN pg_class AS leaf ON leaf.oid = to_regclass('public.' || contract.name || '_legacy') AND EXISTS (SELECT 1 FROM pg_inherits WHERE inhrelid = leaf.oid AND inhparent = parent.oid)
			LEFT JOIN pg_stat_user_tables AS activity ON activity.relid = leaf.oid
		),
		'archive', (
			SELECT json_build_object(
				'relkind', archive.relkind,
				'triggers', {archive_triggers},
				'indexes', {archive_indexes},
				'capture_defined', to_regprocedure('public.transfer_contract_usage_archive_capture()') IS NOT NULL,
				'default_leaf', coalesce(default_leaf.relname::text, ''),
				'default_rows', coalesce((SELECT n_live_tup FROM pg_stat_user_tables WHERE relid = default_leaf.oid), -1),
				'default_bytes', coalesce(pg_relation_size(default_leaf.oid), 0),
				'default_checks', {default_checks},
				'leaves', (
					SELECT coalesce(json_agg(json_build_object(
						'leaf', week.relname,
						'bound', pg_get_expr(week.relpartbound, week.oid),
						'heap_bytes', pg_relation_size(week.oid),
						'index_bytes', pg_indexes_size(week.oid),
						'live_rows', coalesce((SELECT n_live_tup FROM pg_stat_user_tables WHERE relid = week.oid), -1),
						'xid_age', age(week.relfrozenxid),
						'reloptions', coalesce(to_json(week.reloptions), '[]'::json),
						'indexes', {week_indexes},
						'checks', {week_checks},
						'triggers', {week_triggers},
						'exports', (SELECT count(*) FROM st_provider_usage_archive_export WHERE leaf_name = week.relname)
					) ORDER BY week.relname), '[]'::json)
					FROM pg_inherits AS inheritance
					JOIN pg_class AS week ON week.oid = inheritance.inhrelid
					WHERE inheritance.inhparent = archive.oid AND week.oid IS DISTINCT FROM default_leaf.oid
				)
			)
			FROM pg_class AS archive
			LEFT JOIN pg_partitioned_table AS partitioned ON partitioned.partrelid = archive.oid
			LEFT JOIN pg_class AS default_leaf ON default_leaf.oid = partitioned.partdefid
			WHERE archive.oid = to_regclass('public.st_provider_usage_archive')
		),
		'statistics', json_build_object(
			'create_time', coalesce((SELECT to_json(histogram_bounds::text::timestamp[]) FROM pg_stats WHERE schemaname = 'public' AND tablename = 'transfer_contract_legacy' AND attname = 'create_time' AND NOT inherited), '[]'::json),
			'outcomes', coalesce((SELECT to_json(most_common_vals::text::text[]) FROM pg_stats WHERE schemaname = 'public' AND tablename = 'transfer_contract_legacy' AND attname = 'outcome' AND NOT inherited), '[]'::json),
			'outcome_freqs', coalesce((SELECT to_json(most_common_freqs) FROM pg_stats WHERE schemaname = 'public' AND tablename = 'transfer_contract_legacy' AND attname = 'outcome' AND NOT inherited), '[]'::json),
			'payment_null_fraction', coalesce((SELECT null_frac FROM pg_stats WHERE schemaname = 'public' AND tablename = 'transfer_escrow_sweep_legacy' AND attname = 'payment_id' AND NOT inherited), -1),
			'payment_distinct', coalesce((SELECT n_distinct FROM pg_stats WHERE schemaname = 'public' AND tablename = 'transfer_escrow_sweep_legacy' AND attname = 'payment_id' AND NOT inherited), -1),
			'archived_width', coalesce((SELECT sum(avg_width * (1 - null_frac)) FROM pg_stats WHERE schemaname = 'public' AND tablename = 'transfer_contract_legacy' AND attname IN ('contract_id', 'outcome', 'close_time', 'provider_usage') AND NOT inherited), -1)
		),
		'epochs', (SELECT coalesce(json_agg(json_build_object('deployment', epoch_rows.deployment, 'epoch', epoch_rows.epoch, 'start_block', epoch_rows.start_block, 'window_start', epoch_rows.window_start, 'recorded', epoch_rows.recorded, 'latest', epoch_rows.latest) ORDER BY epoch_rows.deployment, epoch_rows.epoch), '[]'::json) FROM ({epochs}) AS epoch_rows),
		'unknown_epochs', ({unknown_epochs}),
		'activity', json_build_object(
			'replicas', (SELECT count(*) FROM pg_stat_replication),
			'base_backups', (SELECT count(*) FROM pg_stat_progress_basebackup),
			'prepared', (SELECT count(*) FROM pg_prepared_xacts WHERE database = current_database()),
			'db_xid_age', (SELECT max(age(datfrozenxid)) FROM pg_database),
			'oldest_client_s', (SELECT coalesce(round(max(extract(epoch FROM clock_timestamp() - xact_start))), 0) FROM pg_stat_activity WHERE datname = current_database() AND backend_type = 'client backend' AND pid <> pg_backend_pid()),
			'vacuums', (SELECT coalesce(json_agg(json_build_object('relation', vacuum.relid::regclass::text, 'phase', vacuum.phase, 'wraparound', coalesce(vacuum_activity.query LIKE '%(to prevent wraparound)%', false)) ORDER BY vacuum.relid::regclass::text), '[]'::json) FROM pg_stat_progress_vacuum AS vacuum LEFT JOIN pg_stat_activity AS vacuum_activity ON vacuum_activity.pid = vacuum.pid WHERE vacuum.datname = current_database()),
			'index_builds', (SELECT coalesce(json_agg(relid::regclass::text || ': ' || phase), '[]'::json) FROM pg_stat_progress_create_index WHERE datname = current_database())
		)
	)::text
	`)), " ")
}

// The inputs, read on a maintenance session in one read only statement.
func ReadContractLegacyExportInputs(ctx context.Context) (inputs *ContractLegacyExportInputs, err error) {
	var document string
	err = contractLegacyExportRead(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, ContractLegacyExportInputsSql()).Scan(&document))
	})
	if err != nil {
		return nil, err
	}
	return ParseContractLegacyExportInputs([]byte(document))
}

var (
	contractLegacyExportLegacyBoundPattern = regexp.MustCompile(`^FOR VALUES FROM \(MINVALUE\) TO \('([0-9a-f-]{36})'\)$`)
	contractLegacyExportWeekBoundPattern   = regexp.MustCompile(`^FOR VALUES FROM \('([0-9a-f-]{36})'\) TO \('([0-9a-f-]{36})'\)$`)
	contractLegacyExportWeekLeafPattern    = regexp.MustCompile(`^st_provider_usage_archive_w([0-9]{8})$`)
)

// Parses the document ContractLegacyExportInputsSql returns.
func ParseContractLegacyExportInputs(document []byte) (*ContractLegacyExportInputs, error) {
	inputs := &ContractLegacyExportInputs{}
	if err := json.Unmarshal(document, inputs); err != nil {
		return nil, fmt.Errorf("the inputs document: %w", err)
	}
	var err error
	if inputs.now, err = time.Parse(time.RFC3339, inputs.Now); err != nil {
		return nil, fmt.Errorf("the inputs document's clock: %w", err)
	}
	for i := range inputs.Tables {
		table := &inputs.Tables[i]
		groups := contractLegacyExportLegacyBoundPattern.FindStringSubmatch(table.Bound)
		if groups == nil {
			continue
		}
		upper, err := ParseId(groups[1])
		if err != nil {
			return nil, err
		}
		if inputs.cutover == (Id{}) {
			inputs.cutover = upper
			inputs.cutoverTime = ContractIdTime(upper)
		} else if inputs.cutover != upper {
			return nil, fmt.Errorf("%s ends at %s, not %s", table.Leaf, upper, inputs.cutover)
		}
	}
	for i := range inputs.Archive.Leaves {
		leaf := &inputs.Archive.Leaves[i]
		name := contractLegacyExportWeekLeafPattern.FindStringSubmatch(leaf.Leaf)
		bound := contractLegacyExportWeekBoundPattern.FindStringSubmatch(leaf.Bound)
		if name == nil || bound == nil {
			continue
		}
		if leaf.week, err = time.Parse("20060102", name[1]); err != nil {
			return nil, err
		}
		if leaf.lower, err = ParseId(bound[1]); err != nil {
			return nil, err
		}
		if leaf.upper, err = ParseId(bound[2]); err != nil {
			return nil, err
		}
	}
	for _, text := range inputs.Statistics.CreateTime {
		bound, err := time.Parse("2006-01-02T15:04:05.999999", text)
		if err != nil {
			return nil, fmt.Errorf("the histogram: %w", err)
		}
		inputs.Statistics.bounds = append(inputs.Statistics.bounds, bound.UTC())
	}
	for i := range inputs.Epochs {
		epoch := &inputs.Epochs[i]
		if epoch.WindowStart == "" {
			continue
		}
		if epoch.windowStart, err = time.Parse("2006-01-02T15:04:05.999999", epoch.WindowStart); err != nil {
			return nil, fmt.Errorf("an epoch's window: %w", err)
		}
	}
	return inputs, nil
}

func (self *ContractLegacyExportInputs) table(name string) *ContractLegacyExportTable {
	i := slices.IndexFunc(self.Tables, func(table ContractLegacyExportTable) bool {
		return table.Table == name
	})
	if i < 0 {
		return nil
	}
	return &self.Tables[i]
}

// A table's columns an INSERT names: every one but the generated.
func (self *ContractLegacyExportTable) insertColumns() string {
	names := []string{}
	for _, column := range self.Columns {
		if column.Generated == "" {
			names = append(names, quoteIdentifier(column.Name))
		}
	}
	return strings.Join(names, ", ")
}

func (self *ContractLegacyExportTable) totalBytes() int64 {
	return self.HeapBytes + self.ToastBytes + self.IndexBytes
}

// The leaf's TRUNCATE guards: statement triggers no attach clones.
func (self *ContractLegacyExportTable) truncateGuards() (guards []ContractLegacyExportTrigger) {
	for _, trigger := range self.Triggers {
		if trigger.Truncate && !trigger.Cloned {
			guards = append(guards, trigger)
		}
	}
	return
}

// A leaf's trigger as a trigger of the same name on schema's table.
func (self ContractLegacyExportTrigger) onTable(fromTable string, schema string, table string) (string, bool) {
	from := " ON public." + fromTable + " "
	if strings.Count(self.Definition, from) != 1 {
		return "", false
	}
	return strings.Replace(self.Definition, from, " ON "+contractLegacyExportTableName(schema, table)+" ", 1), true
}

// The weeks of the archive the export captures: from fromWeek through the week
// of the last contract below the cutover.
func (self *ContractLegacyExportInputs) weeks(fromWeek time.Time) (leaves []*ContractLegacyExportLeaf, missing []time.Time) {
	if self.cutoverTime.IsZero() {
		return
	}
	for week := fromWeek; week.Before(self.cutoverTime); week = PartitionGranularityWeekly.NextRangeStart(week) {
		i := slices.IndexFunc(self.Archive.Leaves, func(leaf ContractLegacyExportLeaf) bool {
			return leaf.week.Equal(week) && leaf.lower == ContractIdFloor(week) && leaf.upper == ContractIdFloor(PartitionGranularityWeekly.NextRangeStart(week))
		})
		if i < 0 {
			missing = append(missing, week)
			continue
		}
		leaves = append(leaves, &self.Archive.Leaves[i])
	}
	return
}

// The share of the legacy's rows minted in [lower, upper), by the histogram,
// linear within a bucket; -1 without one.
func (self *ContractLegacyExportInputs) mintShare(lower time.Time, upper time.Time) float64 {
	bounds := self.Statistics.bounds
	if len(bounds) < 2 {
		return -1
	}
	below := func(t time.Time) float64 {
		switch {
		case !bounds[0].Before(t):
			return 0
		case !t.Before(bounds[len(bounds)-1]):
			return 1
		}
		for i := 1; i < len(bounds); i += 1 {
			if t.Before(bounds[i]) {
				span := bounds[i].Sub(bounds[i-1]).Seconds()
				part := float64(0)
				if 0 < span {
					part = t.Sub(bounds[i-1]).Seconds() / span
				}
				return (float64(i-1) + part) / float64(len(bounds)-1)
			}
		}
		return 1
	}
	return max(0, below(upper)-below(lower))
}

func (self *ContractLegacyExportInputs) mintRows(lower time.Time, upper time.Time) int64 {
	share := self.mintShare(lower, upper)
	contract := self.table(ContractPartitionTables[0])
	if share < 0 || contract == nil || contract.LiveRows < 0 {
		return -1
	}
	return int64(share * float64(contract.LiveRows))
}

// The close time from which a contract's live row must stay for the SN epochs,
// and why it cannot be placed. Every epoch not recorded counts; from
// amendedFrom on they are amended (0: every one is). An epoch's window opens at
// its placed start; an epoch past the latest the chain sync holds opens whole
// epochs after it. The margin keeps the time before the window.
func (self *ContractLegacyExportInputs) snAmendedFloor(amendedFrom int64, margin time.Duration) (floor time.Time, earliest time.Time, problem string) {
	if len(self.Epochs) == 0 {
		return time.Time{}, time.Time{}, "the database holds no SN epoch: the floor is missing"
	}
	if 0 < self.UnknownEpochs {
		return time.Time{}, time.Time{}, fmt.Sprintf("%d v2 epochs are not in st_epoch, so their windows cannot be placed", self.UnknownEpochs)
	}
	consider := func(t time.Time) {
		if floor.IsZero() || t.Before(floor) {
			floor = t
		}
	}
	deployments := map[int64][]ContractLegacyExportEpoch{}
	for _, epoch := range self.Epochs {
		deployments[epoch.Deployment] = append(deployments[epoch.Deployment], epoch)
	}
	for _, epochs := range deployments {
		slices.SortFunc(epochs, func(a, b ContractLegacyExportEpoch) int {
			return int(a.Epoch - b.Epoch)
		})
		latest := epochs[len(epochs)-1]
		for _, epoch := range epochs {
			if epoch.Recorded && !epoch.Latest {
				continue
			}
			if epoch.windowStart.IsZero() {
				return time.Time{}, time.Time{}, fmt.Sprintf("epoch %d has no placed window: its deployment has no chain sync anchor", epoch.Epoch)
			}
			if earliest.IsZero() || epoch.windowStart.Before(earliest) {
				earliest = epoch.windowStart
			}
			if amendedFrom <= epoch.Epoch {
				consider(epoch.windowStart)
			}
		}
		if amendedFrom <= latest.Epoch {
			// the epochs after the latest open after it
			continue
		}
		if len(epochs) < 2 {
			return time.Time{}, time.Time{}, fmt.Sprintf("epoch %d's window cannot be placed from one epoch", amendedFrom)
		}
		previous := epochs[len(epochs)-2]
		blocks := (latest.StartBlock - previous.StartBlock) / max(1, latest.Epoch-previous.Epoch)
		if blocks <= 0 {
			return time.Time{}, time.Time{}, "the epoch length is not positive"
		}
		consider(latest.windowStart.Add(time.Duration((amendedFrom-latest.Epoch)*blocks*providerUsageArchiveSnBlockSeconds) * time.Second))
	}
	return floor.Add(-margin), earliest, ""
}

// The close time from which a contract stays: the earliest of the least close
// age, the SN floor and, unless the horizon is dropped within, the horizon. The
// id from which a contract stays for its mint time, the zero id for none.
func (self *ContractLegacyExportInputs) keepFloors(settings *ContractLegacyExportSettings) (closeTime time.Time, mintId Id, problem string) {
	closeTime = self.now.Add(-settings.MinCloseAge)
	floor, _, problem := self.snAmendedFloor(settings.SnAmendedFromEpoch, settings.SnMargin)
	if problem != "" {
		return
	}
	if floor.Before(closeTime) {
		closeTime = floor
	}
	if !settings.DropWithinHorizon {
		horizonTime := self.now.Add(-settings.Horizon)
		if horizonTime.Before(closeTime) {
			closeTime = horizonTime
		}
		mintId = ContractIdFloor(horizonTime.Add(-settings.CloseSettleTime))
	}
	return
}

// Whether a name is one the export manages in the public schema: a legacy leaf
// or a captured week's leaf.
func (self *ContractLegacyExportInputs) publicRelations(fromWeek time.Time) (relations []string) {
	for _, table := range self.Tables {
		relations = append(relations, "public."+table.Leaf)
	}
	leaves, _ := self.weeks(fromWeek)
	for _, leaf := range leaves {
		relations = append(relations, "public."+leaf.Leaf)
	}
	return
}

// Why the export cannot run over these tables, whatever the step: the shape it
// depends on.
func (self *ContractLegacyExportInputs) shapeProblems(fromWeek time.Time) (problems []string) {
	if self.cutover == (Id{}) {
		return []string{"the contract tables have no legacy partition"}
	}
	if len(self.Tables) != len(ContractPartitionTables) {
		problems = append(problems, fmt.Sprintf("%d contract tables, not %d", len(self.Tables), len(ContractPartitionTables)))
	}
	for _, table := range self.Tables {
		refuse := func(refused bool, format string, args ...any) {
			if refused {
				problems = append(problems, table.Table+": "+fmt.Sprintf(format, args...))
			}
		}
		refuse(table.Relkind != "p", "not partitioned")
		refuse(table.Leaf == "", "no legacy partition")
		if table.Leaf == "" {
			continue
		}
		refuse(contractLegacyExportLegacyBoundPattern.FindString(table.Bound) == "", "its legacy bound is %q", table.Bound)
		refuse(table.Persistence != "p", "its legacy leaf is not a permanent table")
		refuse(table.DefaultLeaf, "a default partition")
		refuse(0 < table.ForeignKeys, "%d foreign keys", table.ForeignKeys)
		refuse(0 < table.Rules, "%d rules or dependent views", table.Rules)
		refuse(0 < table.Policies, "%d row policies", table.Policies)
		refuse(0 < table.Publications, "%d publications", table.Publications)
		refuse(len(table.PrimaryKey) == 0 || table.PrimaryKey[0] != "contract_id", "its primary key does not lead with contract_id")
		attached := map[string]bool{}
		for _, index := range table.Indexes {
			refuse(!index.Valid, "index %s is invalid", index.Name)
			refuse(index.Parent == "", "index %s is not attached to a parent index", index.Name)
			attached[index.Parent] = true
		}
		for _, parent := range table.ParentIndexes {
			refuse(!attached[parent], "parent index %s has no index on the legacy leaf", parent)
		}
		for _, column := range table.Columns {
			refuse(column.Identity != "", "identity column %s", column.Name)
			refuse(table.Table == "transfer_escrow" && column.Name == "settled" && !column.NotNull, "settled is nullable: the unsettled rule reads only false")
		}
		for _, trigger := range table.Triggers {
			refuse(trigger.Row && !trigger.Cloned && trigger.Name != contractLegacyExportLogTrigger, "row trigger %s on the leaf itself, which no attach carries over", trigger.Name)
			refuse(trigger.Enabled != "O" && trigger.Enabled != "A", "trigger %s is not enabled", trigger.Name)
			if trigger.Truncate && !trigger.Cloned {
				_, ok := trigger.onTable(table.Leaf, contractLegacyExportSchema, table.Leaf)
				refuse(!ok, "trigger %s has an unexpected definition", trigger.Name)
			}
		}
		bound := table.Table + "_legacy_bound"
		refuse(!slices.ContainsFunc(table.Checks, func(check ContractLegacyExportCheck) bool {
			return check.Name == bound && check.Valid && check.Definition == fmt.Sprintf("CHECK ((contract_id < %s))", contractIdLiteral(self.cutover))
		}), "%s is missing, not valid or not at the cutover: an undo's attach would scan the leaf", bound)
	}
	if self.Archive.Relkind != "p" {
		problems = append(problems, "st_provider_usage_archive is not partitioned")
	}
	if !self.Archive.CaptureDefined {
		problems = append(problems, "the archive's capture trigger function is missing")
	}
	leaves, missing := self.weeks(fromWeek)
	for _, week := range missing {
		problems = append(problems, fmt.Sprintf("the archive has no leaf for the week of %s", week.Format(time.DateOnly)))
	}
	if len(leaves) == 0 && len(missing) == 0 {
		problems = append(problems, fmt.Sprintf("no archive week from %s is below the cutover %s", fromWeek.Format(time.DateOnly), self.cutoverTime.Format(time.DateOnly)))
	}
	for _, leaf := range leaves {
		for _, index := range leaf.Indexes {
			if !index.Valid || index.Parent == "" {
				problems = append(problems, fmt.Sprintf("%s: index %s is invalid or not attached", leaf.Leaf, index.Name))
			}
		}
		if 0 < leaf.Exports {
			problems = append(problems, fmt.Sprintf("%s: %d exports of the week are recorded; replacing the leaf would leave them short of its rows", leaf.Leaf, leaf.Exports))
		}
		guards := 0
		for _, trigger := range leaf.Triggers {
			if trigger.Truncate && !trigger.Cloned {
				guards += 1
				if _, ok := trigger.onTable(leaf.Leaf, contractLegacyExportSchema, leaf.Leaf); !ok {
					problems = append(problems, fmt.Sprintf("%s: trigger %s has an unexpected definition", leaf.Leaf, trigger.Name))
				}
			}
		}
		if guards == 0 {
			problems = append(problems, fmt.Sprintf("%s has no TRUNCATE guard to carry over", leaf.Leaf))
		}
	}
	return
}
