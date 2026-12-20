package model

// A statement that reads or writes one contract by its id bounds the contract
// tables' contract_id by the partition day of that id, so PostgreSQL prunes
// every other partition when it plans the statement, in a generic plan as in a
// custom one.
//
// The contract tables are partitioned by contract_id, a day a partition
// (CONTRACT-PARTITION.md "Partition key and bounds"). `contract_id = $1` alone
// prunes at plan time only in a custom plan. The generic plan that PostgreSQL
// caches for a prepared statement after its fifth execution keeps every
// partition and prunes when the executor starts, and before it starts,
// PostgreSQL 18 locks every relation of the plan: every partition of every
// contract table the statement names. On Main on 2026-12-01 the contract
// lifecycle transactions held 57 to 107 relation locks each, a contract insert's
// transaction 7.5 of the 11 transfer_contract partitions on average, and the
// count grows by a partition a day until the contract horizon retires them
// (18 days on Main). The extra locks and executor work raised the database CPU
// per transaction by 90% at the same transaction rate between 2026-11-22 and
// 2026-12-01 (incident 2026-12-01, CONTRACT-DAY-BOUNDS-REVIEW.md).
//
// The bounds are the hot reads' one-element ALL arrays (contract_id_bound.go):
// PostgreSQL prunes partitions by them at plan time, they are never index
// conditions, and the planner does not pair them into a range estimate, so a
// statement keeps the plan its contract id equality gives it. A contract id
// always lies in its own day's bounds (its leading 48 bits are its minting
// millisecond, the partition key's day is the day of that millisecond), so the
// bounds never remove a row the statement would otherwise read: on the plain
// tables before the cutover, and on the legacy partition, they are filters
// that every row of the id passes.

import (
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The bound of a statement's contract id column to the partition days of the
// contract ids it names, rendered with contractDaysOfIds. Unrendered, the
// statement fails to parse (`ALL ()`), as the hot reads' do.
func contractIdDaysBoundSql(column string) string {
	return fmt.Sprintf(
		`%[1]s >= ALL (%[2]s) AND %[1]s < ALL (%[3]s)`,
		column,
		contractDaysLowerArraySql,
		contractDaysUpperArraySql,
	)
}

// The largest contract id, the upper bound of a day whose end a contract id
// cannot name: the 48-bit millisecond of the id runs out at 10889-08-02.
var contractIdMax = server.Id{
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
}

// The last millisecond a contract id can lead with.
var contractIdTimeMax = server.ContractIdTime(contractIdMax)

// The whole partition days that hold every one of the contract ids: from the
// day of the earliest id's minting millisecond to the end of the day of the
// latest's. Each id lies in [lower, upper). An id minted in the last day a
// contract id can name has the largest id as its upper bound, which excludes
// only that largest id itself, an id no host mints.
func contractDaysOfIds(contractIds ...server.Id) contractDays {
	if len(contractIds) == 0 {
		panic(fmt.Errorf("contract days of no contract id"))
	}
	earliest := server.ContractIdTime(contractIds[0])
	latest := earliest
	for _, contractId := range contractIds[1:] {
		mintedAt := server.ContractIdTime(contractId)
		if mintedAt.Before(earliest) {
			earliest = mintedAt
		}
		if latest.Before(mintedAt) {
			latest = mintedAt
		}
	}
	lowerDay := server.ContractPartitionDayStart(earliest)
	upperDay := server.ContractPartitionGranularity.NextRangeStart(server.ContractPartitionDayStart(latest))
	days := contractDays{
		lower: server.ContractIdFloor(lowerDay),
		upper: contractIdMax,
	}
	if !contractIdTimeMax.Before(upperDay) {
		days.upper = server.ContractIdFloor(upperDay)
	}
	return days
}

// The statement with each of its `count` occurrences of a contract id
// equality, such as `contract_id=$1`, replaced by the equality and the bound of
// the same column, in parentheses, so each read of a long statement takes the
// bound without restating it. The count is the statement's own, checked once
// when the template is built, so an edit that adds or drops an equality fails at
// process start instead of reading unbounded. The column is the equality's
// left side, qualified or not.
func boundContractIdEqualities(sql string, equality string, count int) string {
	column, _, ok := strings.Cut(equality, "=")
	column = strings.TrimSpace(column)
	if !ok || column == "" {
		panic(fmt.Errorf("not a contract id equality: %q", equality))
	}
	bound := "(" + equality + " AND " + contractIdDaysBoundSql(column) + ")"
	var out strings.Builder
	found := 0
	rest := sql
	for {
		i := strings.Index(rest, equality)
		if i < 0 {
			break
		}
		end := i + len(equality)
		// `contract_id=$1` must not match the head of `contract_id=$10`, nor the
		// tail of `c.contract_id=$1` or `prior_contract_id=$1`
		if end < len(rest) && '0' <= rest[end] && rest[end] <= '9' || 0 < i && contractIdEqualityContinues(rest[i-1]) {
			out.WriteString(rest[:end])
			rest = rest[end:]
			continue
		}
		out.WriteString(rest[:i])
		out.WriteString(bound)
		rest = rest[end:]
		found += 1
	}
	out.WriteString(rest)
	if found != count {
		panic(fmt.Errorf("the statement has %d of %q, not %d", found, equality, count))
	}
	return out.String()
}

// Whether a byte before an equality's column makes it part of a longer name: a
// qualifier's dot, or an identifier character.
func contractIdEqualityContinues(b byte) bool {
	return b == '.' || b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// The statement bound to the partition days of the contract ids it names.
func renderContractIdDays(sql string, contractIds ...server.Id) string {
	return contractDaysOfIds(contractIds...).render(sql)
}

// The day a contract id names, for logs and tests.
func contractIdDay(contractId server.Id) time.Time {
	return server.ContractPartitionDayStart(server.ContractIdTime(contractId))
}
