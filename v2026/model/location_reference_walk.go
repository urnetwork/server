package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The de-duplication's repoints and reference counts read each referencing
// table by its primary key, a bounded range of rows per statement, rather than
// in one statement over the whole table. The location columns of the history
// tables have no index (network_client_location_reliability holds about 170M
// rows in 96 GiB), so a single `UPDATE ... FROM unnest(members)` read the whole
// table in one statement: on 2026-12-09 one region merge held a snapshot for
// 747 s during a rollout. No index is added for the merge.
//
// A walk takes the rows after its cursor in key order, WalkBatchSize at a
// time, and in one short transaction rewrites, or counts, those of the range
// that name a merged row. Each statement runs under WalkStatementTimeout with
// sequential scans off, so it can only read its range through the primary
// key; a batch that times out or waits out the lock bound is retried smaller,
// and the walk rests between batches at least as long as the batch took.
// Rows written behind the cursor while it walks are the second pass's
// (applyLocationMerges sweeps after the merged rows are deleted). The end
// state is the single statement's: every row that named a merged row names its
// kept row.
//
// The walk's progress -- the inventory column it is in, and the last key done
// there -- is kept in Redis under locationDeduplicationWalkKey after every
// batch, so a run the taskworker stops resumes where it left off: the repoint
// pass when the same merges are planned again, and the sweep, whose merged
// rows no longer exist to be planned, from the mapping kept with it. Without
// Redis a walk still completes; only resumption is lost.

// The Redis key of the walk's progress. One de-duplication runs at a time
// (the task is RunOnce), so there is one walk to keep.
const locationDeduplicationWalkKey = "{location_deduplication}walk"

// The two passes of a merge.
const (
	// before the merged rows are deleted
	locationWalkPassRepoint = "repoint"
	// after they are deleted, for references written in between
	locationWalkPassSweep = "sweep"
)

// A walk's progress, as kept in Redis.
type locationWalkProgress struct {
	// identifies the mapping (locationMergeMappingDigest); a progress of
	// another mapping is not resumed
	Digest       string       `json:"digest"`
	LocationType LocationType `json:"location_type"`
	Pass         string       `json:"pass"`
	// the mapping itself, for a sweep: its merged rows are gone and cannot
	// be planned again
	MemberIds    []server.Id `json:"member_ids,omitempty"`
	CanonicalIds []server.Id `json:"canonical_ids,omitempty"`
	// the inventory column ("table.column") the walk is in, and the text of
	// the last primary key done there; an empty cursor starts the column
	Reference string   `json:"reference,omitempty"`
	Cursor    []string `json:"cursor,omitempty"`
}

// Identifies a merge mapping: its location type and its pairs, in any order.
// A run that resumes plans the same pairs, but once their kept rows carry the
// place's id their members may come in another order.
func locationMergeMappingDigest(locationType LocationType, memberIds []server.Id, canonicalIds []server.Id) string {
	pairIndexes := make([]int, len(memberIds))
	for i := range pairIndexes {
		pairIndexes[i] = i
	}
	slices.SortFunc(pairIndexes, func(a int, b int) int {
		return memberIds[a].Cmp(memberIds[b])
	})
	hash := sha256.New()
	hash.Write([]byte(locationType))
	for _, i := range pairIndexes {
		hash.Write(memberIds[i].Bytes())
		hash.Write(canonicalIds[i].Bytes())
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

// The progress kept in Redis, or nil when there is none or it cannot be read.
func loadLocationWalkProgress(ctx context.Context, settings *LocationDeduplicationSettings) *locationWalkProgress {
	readCtx, cancel := context.WithTimeout(ctx, settings.WalkProgressTimeout)
	defer cancel()
	var value string
	err := server.RedisWithDeadline(readCtx, func(r server.RedisClient) error {
		var err error
		value, err = r.Get(readCtx, locationDeduplicationWalkKey).Result()
		return err
	}, server.OptRedisNoPreflight())
	if err != nil {
		if !errors.Is(err, server.RedisNil) {
			glog.Infof("[loc]could not read the merge walk's progress: %s\n", err)
		}
		return nil
	}
	progress := &locationWalkProgress{}
	if err := json.Unmarshal([]byte(value), progress); err != nil {
		glog.Infof("[loc]ignoring an unreadable merge walk progress: %s\n", err)
		return nil
	}
	return progress
}

// Keeps the progress in Redis; a failure is logged, and the walk goes on.
func saveLocationWalkProgress(ctx context.Context, progress *locationWalkProgress, settings *LocationDeduplicationSettings) {
	value, err := json.Marshal(progress)
	if err != nil {
		glog.Infof("[loc]could not encode the merge walk's progress: %s\n", err)
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, settings.WalkProgressTimeout)
	defer cancel()
	err = server.RedisWithDeadline(writeCtx, func(r server.RedisClient) error {
		return r.Set(writeCtx, locationDeduplicationWalkKey, value, settings.WalkProgressTtl).Err()
	}, server.OptRedisNoPreflight())
	if err != nil {
		glog.Infof("[loc]could not keep the merge walk's progress: %s\n", err)
	}
}

// Drops the progress once its walk is done.
func clearLocationWalkProgress(ctx context.Context, settings *LocationDeduplicationSettings) {
	writeCtx, cancel := context.WithTimeout(ctx, settings.WalkProgressTimeout)
	defer cancel()
	err := server.RedisWithDeadline(writeCtx, func(r server.RedisClient) error {
		return r.Del(writeCtx, locationDeduplicationWalkKey).Err()
	}, server.OptRedisNoPreflight())
	if err != nil {
		glog.Infof("[loc]could not clear the merge walk's progress: %s\n", err)
	}
}

// A table's primary key: its columns in key order, and their SQL types.
type locationWalkKey struct {
	columns []string
	types   []string
}

// Reads a table's primary key from the catalog; nil when it has none.
func loadLocationWalkKey(ctx context.Context, table string) *locationWalkKey {
	var key *locationWalkKey
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					attribute.attname,
					format_type(attribute.atttypid, attribute.atttypmod)
				FROM pg_index AS index
				CROSS JOIN LATERAL unnest(index.indkey) WITH ORDINALITY AS key(attnum, position)
				INNER JOIN pg_attribute AS attribute ON
					attribute.attrelid = index.indrelid AND
					attribute.attnum = key.attnum
				WHERE
					index.indrelid = to_regclass($1) AND
					index.indisprimary
				ORDER BY key.position
			`,
			table,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var column string
				var columnType string
				server.Raise(result.Scan(&column, &columnType))
				if key == nil {
					key = &locationWalkKey{}
				}
				key.columns = append(key.columns, column)
				key.types = append(key.types, columnType)
			}
		})
	})
	return key
}

// The key's columns of the table alias, as a row: `(alias."a", alias."b")`.
func (self *locationWalkKey) row(alias string) string {
	columns := make([]string, 0, len(self.columns))
	for _, column := range self.columns {
		columns = append(columns, alias+"."+quoteLocationIdentifier(column))
	}
	return "(" + strings.Join(columns, ", ") + ")"
}

// Parameters $first.. as the key's row: each is sent as the text the bound
// statement read, and cast to the column's type.
func (self *locationWalkKey) parameterRow(first int) string {
	parameters := make([]string, 0, len(self.columns))
	for i, columnType := range self.types {
		parameters = append(parameters, fmt.Sprintf("$%d::text::%s", first+i, columnType))
	}
	return "(" + strings.Join(parameters, ", ") + ")"
}

// Quotes a catalog name for SQL.
func quoteLocationIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// What one statement of a walk does with the rows of its range that name a
// merged row.
type locationWalkStatement int

const (
	// rewrite them to name the kept row
	locationWalkRepoint locationWalkStatement = iota
	// count them by the merged row they name
	locationWalkCount
)

// The statement over one range of a walk, its parameters after the mapping
// and the bounds: lower is the cursor (nil from the first row) and upper the
// last key of the range (nil to the last row). Repoint takes the members and
// their kept rows as $1 and $2, count the ids as $1.
func locationWalkSql(
	reference *locationReference,
	key *locationWalkKey,
	statement locationWalkStatement,
	hasLower bool,
	hasUpper bool,
) string {
	conditions := []string{}
	parameterCount := 2
	if statement == locationWalkCount {
		parameterCount = 1
	}
	if hasLower {
		conditions = append(conditions, key.row("referencing")+" > "+key.parameterRow(parameterCount+1))
		parameterCount += len(key.columns)
	}
	if hasUpper {
		conditions = append(conditions, key.row("referencing")+" <= "+key.parameterRow(parameterCount+1))
		parameterCount += len(key.columns)
	}
	if reference.kind == locationReferenceHierarchy {
		// a region row names itself; only its cities move
		conditions = append(conditions, fmt.Sprintf("referencing.location_type = '%s'", LocationTypeCity))
	}
	column := "referencing." + quoteLocationIdentifier(reference.column)
	switch statement {
	case locationWalkCount:
		conditions = append([]string{column + " = ANY($1::uuid[])"}, conditions...)
		return fmt.Sprintf(
			`
				SELECT %[2]s, COUNT(*)
				FROM %[1]s AS referencing
				WHERE %[3]s
				GROUP BY %[2]s
			`,
			quoteLocationIdentifier(reference.table),
			column,
			strings.Join(conditions, " AND "),
		)
	default:
		conditions = append([]string{column + " = merged.member_id"}, conditions...)
		return fmt.Sprintf(
			`
				UPDATE %[1]s AS referencing
				SET %[2]s = merged.canonical_id
				FROM unnest($1::uuid[], $2::uuid[]) AS merged(member_id, canonical_id)
				WHERE %[3]s
			`,
			quoteLocationIdentifier(reference.table),
			quoteLocationIdentifier(reference.column),
			strings.Join(conditions, " AND "),
		)
	}
}

// The statement that finds the last key of the range after the cursor: the
// batchSize-th row after it, in key order, or none when fewer remain.
func locationWalkBoundSql(reference *locationReference, key *locationWalkKey, hasLower bool) string {
	textColumns := make([]string, 0, len(key.columns))
	for _, column := range key.columns {
		textColumns = append(textColumns, "referencing."+quoteLocationIdentifier(column)+"::text")
	}
	order := strings.Trim(key.row("referencing"), "()")
	condition := ""
	if hasLower {
		condition = "WHERE " + key.row("referencing") + " > " + key.parameterRow(2)
	}
	return fmt.Sprintf(
		`
			SELECT %[2]s
			FROM %[1]s AS referencing
			%[3]s
			ORDER BY %[4]s
			OFFSET $1 - 1
			LIMIT 1
		`,
		quoteLocationIdentifier(reference.table),
		strings.Join(textColumns, ", "),
		condition,
		order,
	)
}

// Whether a batch ended on one of its own bounds -- its statement timeout,
// the lock bound, a deadlock or a serialization failure -- rather than on a
// fault, while the run's ctx is live; such a batch is retried smaller.
func locationWalkBounded(ctx context.Context, r any) bool {
	err, ok := r.(error)
	if !ok || ctx.Err() != nil {
		return false
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case pgerrcode.QueryCanceled, pgerrcode.LockNotAvailable, pgerrcode.DeadlockDetected, pgerrcode.SerializationFailure:
		return true
	default:
		return false
	}
}

// One walk of one inventory column with one mapping.
type locationWalk struct {
	reference *locationReference
	key       *locationWalkKey
	statement locationWalkStatement
	// repoint: the members and their kept rows; count: the ids
	memberIds    []server.Id
	canonicalIds []server.Id
	settings     *LocationDeduplicationSettings
	// called with the cursor after every committed batch
	progress func(cursor []string)
	// test only: called with each batch's range before it runs
	observeBatch func(lower []string, upper []string)
}

// Walks the table from the cursor (nil from its first row) to its last row,
// and returns the rows rewritten, or for a count the rows counted by id. It
// raises when a batch fails other than on its bounds, or on its bounds more
// than WalkMaxAttempts times in a row, and when ctx ends; the progress
// callback has the last committed cursor.
func (self *locationWalk) run(ctx context.Context, cursor []string) (rewrittenCount int64, idCounts map[server.Id]int) {
	idCounts = map[server.Id]int{}
	batchSize := max(1, self.settings.WalkBatchSize)
	attempts := 0
	for {
		startTime := time.Now()
		var upper []string
		var batchRewrittenCount int64
		var batchIdCounts map[server.Id]int
		r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				upper = nil
				batchRewrittenCount = 0
				batchIdCounts = map[server.Id]int{}
				server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
					"SET LOCAL statement_timeout = %d",
					max(int64(1), self.settings.WalkStatementTimeout.Milliseconds()),
				)))
				// the range is read through the primary key or not at all
				server.RaisePgResult(tx.Exec(ctx, "SET LOCAL enable_seqscan = off"))

				boundArgs := []any{batchSize}
				for _, value := range cursor {
					boundArgs = append(boundArgs, value)
				}
				result, err := tx.Query(ctx, locationWalkBoundSql(self.reference, self.key, cursor != nil), boundArgs...)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						upper = make([]string, len(self.key.columns))
						values := make([]any, len(upper))
						for i := range upper {
							values[i] = &upper[i]
						}
						server.Raise(result.Scan(values...))
					}
				})
				if self.observeBatch != nil {
					self.observeBatch(cursor, upper)
				}

				args := []any{}
				switch self.statement {
				case locationWalkCount:
					args = append(args, self.memberIds)
				default:
					args = append(args, self.memberIds, self.canonicalIds)
				}
				for _, value := range cursor {
					args = append(args, value)
				}
				for _, value := range upper {
					args = append(args, value)
				}
				sql := locationWalkSql(self.reference, self.key, self.statement, cursor != nil, upper != nil)
				switch self.statement {
				case locationWalkCount:
					result, err := tx.Query(ctx, sql, args...)
					server.WithPgResult(result, err, func() {
						for result.Next() {
							var locationId server.Id
							var count int
							server.Raise(result.Scan(&locationId, &count))
							batchIdCounts[locationId] += count
						}
					})
				default:
					tag, err := tx.Exec(ctx, sql, args...)
					server.Raise(err)
					batchRewrittenCount = tag.RowsAffected()
				}
				// read committed: a row another transaction updates while the
				// batch runs is rechecked at its newest version, not refused
			}, server.TxReadCommitted)
		})
		if r != nil {
			if !locationWalkBounded(ctx, r) {
				panic(r)
			}
			attempts += 1
			if self.settings.WalkMaxAttempts <= attempts {
				panic(fmt.Errorf("%s.%s: %d batches in a row ended on their bounds: %v", self.reference.table, self.reference.column, attempts, r))
			}
			glog.Infof("[loc]%s.%s batch of %d rows ended on its bound, retrying smaller: %v\n", self.reference.table, self.reference.column, batchSize, r)
			batchSize = max(self.settings.WalkMinBatchSize, batchSize/2, 1)
			self.rest(ctx, time.Since(startTime))
			continue
		}
		attempts = 0
		rewrittenCount += batchRewrittenCount
		for locationId, count := range batchIdCounts {
			idCounts[locationId] += count
		}
		if upper == nil {
			// the range ran to the last row
			return
		}
		cursor = upper
		if self.progress != nil {
			self.progress(cursor)
		}
		// grow back after a smaller retry
		batchSize = min(max(1, self.settings.WalkBatchSize), 2*batchSize)
		self.rest(ctx, time.Since(startTime))
	}
}

// Rests between batches: at least WalkPause, and at least as long as the batch
// took, so a walk holds a connection at most half the time. Raises when ctx
// ends.
func (self *locationWalk) rest(ctx context.Context, batchDuration time.Duration) {
	pause := max(self.settings.WalkPause, batchDuration)
	if pause <= 0 {
		return
	}
	select {
	case <-ctx.Done():
		panic(ctx.Err())
	case <-time.After(pause):
	}
}

// The inventory columns a merge of locationType rows walks, in inventory
// order. The key columns (location_group_member, the network exclusions) are
// indexed by location and small, and are rewritten by their own statements.
func walkedLocationReferences(locationType LocationType) []*locationReference {
	references := []*locationReference{}
	for i := range locationReferences {
		reference := &locationReferences[i]
		if !reference.repoints(locationType) {
			continue
		}
		switch reference.kind {
		case locationReferenceUpdate, locationReferenceHierarchy:
			references = append(references, reference)
		}
	}
	return references
}

// The primary keys of the walked tables, read once per run.
type locationWalkKeys map[string]*locationWalkKey

// The key of a table, read on first use; raises for a table without one,
// which the inventory tests refuse.
func (self locationWalkKeys) get(ctx context.Context, table string) *locationWalkKey {
	if key, ok := self[table]; ok {
		return key
	}
	key := loadLocationWalkKey(ctx, table)
	if key == nil {
		panic(fmt.Errorf("location reference table %s has no primary key to walk", table))
	}
	self[table] = key
	return key
}
