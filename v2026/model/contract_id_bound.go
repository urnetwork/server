// Contract ids lead with their 48-bit creation millisecond (connect.NewId), so
// a lower bound on the id is a lower bound on the creation time. A read of
// unexpired or open contracts bounds the id below, which keeps it to the newest
// entries of each index that has the id as a key, and to the newest partitions
// once the contract tables are partitioned by contract_id
// (CONTRACT-PARTITION.md). PostgreSQL does not carry an inequality across a
// join equality, so each joined contract table repeats the bound.
//
// The bound is rendered inline, not as a call to contract_id_floor: that
// function comes from a migration that production applies as a separate
// operator step, and a hot read must not depend on deploy order. The rendered
// expression is the function's body, so the two agree for every timestamptz.
//
// A hot read of unexpired contracts bounds the id twice
// (unexpiredContractIdBoundSql):
//   - by the floor on statement_timestamp(), which decides the rows;
//   - by the partition days that hold every id the floor admits, computed in
//     the process and rendered into the statement as literals before it runs
//     (unexpiredContractDaysAt), which only prune.
//
// PostgreSQL prunes partitions at plan time only by constants. With the floor
// alone, each read planned every partition of the partitioned layout and
// locked it and its indexes, 106-141 locks against 16-21 on the plain table,
// beyond the 64 fast-path slots (C1 readiness, 2026-11-17). The day literals
// prune the plan PostgreSQL caches to the partition of the current day, and of
// the day before or after while the window crosses midnight (23:30 to 01:30
// UTC). A statement's text changes when a day boundary enters or leaves the
// window, at 23:30 and at 01:30 UTC, so each connection plans it afresh twice a
// day: five custom plans, then the cached generic one. The floor stays the
// deciding bound: a bound parameter in its place prunes no cached plan, since
// a generic plan keeps every partition and never costs less than a pruned one,
// and PostgreSQL estimates a range on a parameter at 0.5% of the table, which
// turns cached plans on the plain tables to the contract id indexes
// (TestCompanionCoveredRequestActualQueryAvoidsEligibleMaximum). PostgreSQL
// estimates the floor by its value, as before, and the days hold it.
//
// The day bounds are one-element ALL arrays, `>= ALL (ARRAY['…'::uuid])` and
// `< ALL (ARRAY['…'::uuid])`, not plain comparisons. PostgreSQL prunes by them
// at plan time all the same, but an ALL array is never an index condition, and
// the planner does not pair it with the floor into a range. A new day's leaf
// reads never analyzed until its first ANALYZE, a minute or more into the day
// (ClearEmptyLeafStatistics, AnalyzeOpenLeaves), and with no statistics
// PostgreSQL estimates a two-sided range at 0.5% of a table, the same as an
// equality. With the floor and a plain upper day bound as that range, the plans
// made for the removed client's read, which binds one endpoint, added the range
// on the new day's transfer_contract leaf's primary key to its endpoint index
// (a BitmapAnd); every contract the day had made was in the range, so each
// execution read all of their primary key entries, until the leaf's first
// ANALYZE. On Main that saturated the database for 4 to 13 minutes after
// midnight (2026-11-28 to 2026-11-30). With no statistics a one-sided bound is
// estimated at a third, so every read keeps to the index of its endpoints; with
// statistics the floor decides the estimate, as before
// (TestUnexpiredContractReadsReadANewDaysUnanalyzedLeafByTheirEndpoints).
package model

import (
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A contract's id leads with the millisecond its creator minted it, and its
// create_time is the database clock of its insert (clock_timestamp() in every
// creation path). The id precedes the insert by the admission wait, and the
// hosts' clocks differ by their skew, so the two agree to within this margin
// either way.
const ContractIdCreateTimeMargin = 15 * time.Minute

// An unexpired contract's id is at least the smallest id of this long ago: the
// lifetime plus the margin for the id preceding the database creation clock.
// Every creation path sets the deadline to the creation clock plus the
// lifetime, and a deadline is only ever lowered afterwards. An open contract
// older than this is past its deadline, and closing it belongs to the
// force-close sweep.
const unexpiredContractIdAge = DefaultContractExpiration + ContractIdCreateTimeMargin

// The contract id range [lower, upper) that holds every contract created in
// [start, end). A read of a create_time window bounds the contract id by it,
// so it reads a range of the primary key instead of needing an index on
// create_time, and keeps its create_time predicate, so the window is still
// exact.
//
// Write that predicate as (…) IS TRUE, which keeps the window out of every
// index condition and keeps its selectivity estimate. PostgreSQL cannot
// interpolate inside a uuid histogram bucket, so it estimates any contract id
// range at 0.5% of the table. A bare create_time range is an index condition
// of transfer_contract_destination_id_create_time through a skip scan, one
// descent per destination (332k on Main), and once no index leads with
// create_time the planner would prefer that over the primary key range. With
// create_time a filter, the primary key range is the only index path, with or
// without an index on create_time.
func ContractIdCreateTimeRange(start time.Time, end time.Time) (lower server.Id, upper server.Id) {
	return server.ContractIdFloor(start.Add(-ContractIdCreateTimeMargin)), server.ContractIdFloor(end.Add(ContractIdCreateTimeMargin))
}

// ContractIdCreateTimeRange's lower bound for a timestamptz SQL expression: the
// smallest id a contract created at or after start can have.
func ContractIdCreatedFromSql(startExpression string) string {
	return contractIdFloorSql(fmt.Sprintf(
		`(%s) - interval '%d milliseconds'`,
		startExpression,
		ContractIdCreateTimeMargin.Milliseconds(),
	))
}

// ContractIdCreateTimeRange's upper bound for a timestamptz SQL expression:
// every contract created before end has a smaller id.
func ContractIdCreatedBeforeSql(endExpression string) string {
	return contractIdFloorSql(fmt.Sprintf(
		`(%s) + interval '%d milliseconds'`,
		endExpression,
		ContractIdCreateTimeMargin.Milliseconds(),
	))
}

// The smallest contract id of the millisecond of a timestamptz SQL expression,
// contract_id_floor's body. A timestamp without time zone would be read as UTC
// here but converted in the session time zone by contract_id_floor, so callers
// pass timestamptz.
func contractIdFloorSql(timeExpression string) string {
	return fmt.Sprintf(
		`(lpad(to_hex(floor(extract(epoch FROM (%s)) * 1000)::bigint), 12, '0') || '00000000000000000000')::uuid`,
		timeExpression,
	)
}

// The smallest id an unexpired contract can have at the start of the statement.
// The interval has no day part, so the session time zone cannot change it.
var unexpiredContractIdFloorSql = contractIdFloorSql(fmt.Sprintf(
	`statement_timestamp() - interval '%d milliseconds'`,
	unexpiredContractIdAge.Milliseconds(),
))

// Where a statement takes the bounds of its contract days: SQL comments, so a
// statement run without rendering them fails to parse instead of reading
// unbounded. The array forms render as one-element uuid arrays, for the hot
// reads' ALL bounds (unexpiredContractIdBoundSql), whose empty `ALL ()` fails
// to parse the same way.
const (
	contractDaysLowerSql      = `/*contract days: lower*/`
	contractDaysUpperSql      = `/*contract days: upper*/`
	contractDaysLowerArraySql = `/*contract days: lower array*/`
	contractDaysUpperArraySql = `/*contract days: upper array*/`
)

// A hot read's bound on a contract id column: the floor, which decides the
// rows, and the unexpired contract days, which only prune, each a one-element
// ALL array (see the file comment). The statement runs rendered with
// unexpiredContractDaysAt.
func unexpiredContractIdBoundSql(column string) string {
	return fmt.Sprintf(
		`%[1]s >= %[2]s AND %[1]s >= ALL (%[3]s) AND %[1]s < ALL (%[4]s)`,
		column,
		unexpiredContractIdFloorSql,
		contractDaysLowerArraySql,
		contractDaysUpperArraySql,
	)
}

// The contract ids [lower, upper) of whole partition days (CONTRACT-PARTITION.md,
// "Partition key and bounds": daily, from 00:00 UTC; server.ContractPartitionGranularity).
type contractDays struct {
	lower server.Id
	upper server.Id
}

// The fewest whole partition days that hold every id minted in [start, end].
func contractDaysHolding(start time.Time, end time.Time) contractDays {
	return contractDays{
		lower: server.ContractIdFloor(server.ContractPartitionDayStart(start)),
		upper: server.ContractIdFloor(server.ContractPartitionGranularity.NextRangeStart(server.ContractPartitionDayStart(end))),
	}
}

// The days that hold every id an unexpired read admits at now, by this
// process's clock. The floor reads the database clock, which may differ from
// this one by the margin either way, so the days cover the margin once more on
// each side: they start with the day of now less the unexpired age and the
// margin (90 minutes), and end with the day of now plus twice the margin (30
// minutes). An id after them was minted by a host more than twice the margin
// ahead of this one.
func unexpiredContractDaysAt(now time.Time) contractDays {
	return contractDaysHolding(
		now.Add(-unexpiredContractIdAge-ContractIdCreateTimeMargin),
		now.Add(2*ContractIdCreateTimeMargin),
	)
}

// The statement with the days' bounds written in as uuid literals, and as
// one-element uuid arrays where it takes their array forms.
func (self contractDays) render(sql string) string {
	return strings.NewReplacer(
		contractDaysLowerSql, contractIdLiteralSql(self.lower),
		contractDaysUpperSql, contractIdLiteralSql(self.upper),
		contractDaysLowerArraySql, contractIdArraySql(self.lower),
		contractDaysUpperArraySql, contractIdArraySql(self.upper),
	).Replace(sql)
}

// A contract id as a uuid literal.
func contractIdLiteralSql(contractId server.Id) string {
	return "'" + contractId.String() + "'::uuid"
}

// A contract id as a one-element uuid array.
func contractIdArraySql(contractId server.Id) string {
	return "ARRAY[" + contractIdLiteralSql(contractId) + "]"
}
