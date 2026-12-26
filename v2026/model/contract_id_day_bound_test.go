package model

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A contract id minted at the millisecond, with the rest of its bytes set, the
// largest id of that millisecond.
func contractIdMintedAtWithLowBitsSet(at time.Time) server.Id {
	id := server.ContractIdFloor(at)
	for i := 6; i < len(id); i += 1 {
		id[i] = 0xff
	}
	return id
}

// Every contract id lies in its own day's bounds, which are exactly its
// partition day's: from the floor of the day's 00:00 UTC to the floor of the
// next day's, at the day's first and last millisecond and inside it.
func TestContractDaysOfIdsAreTheirPartitionDays(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	nextDay := day.AddDate(0, 0, 1)
	for _, mintedAt := range []time.Time{
		day,
		day.Add(time.Millisecond),
		day.Add(13*time.Hour + 37*time.Minute),
		nextDay.Add(-time.Millisecond),
	} {
		for _, contractId := range []server.Id{server.ContractIdFloor(mintedAt), contractIdMintedAtWithLowBitsSet(mintedAt)} {
			days := contractDaysOfIds(contractId)
			if days.lower != server.ContractIdFloor(day) || days.upper != server.ContractIdFloor(nextDay) {
				t.Fatalf("%s (minted %s): days [%s, %s), not [%s, %s)", contractId, mintedAt, days.lower, days.upper, server.ContractIdFloor(day), server.ContractIdFloor(nextDay))
			}
			if contractId.Cmp(days.lower) < 0 || days.upper.Cmp(contractId) <= 0 {
				t.Fatalf("%s lies outside its days [%s, %s)", contractId, days.lower, days.upper)
			}
			if !contractIdDay(contractId).Equal(day) {
				t.Fatalf("%s names the day %s, not %s", contractId, contractIdDay(contractId), day)
			}
		}
	}
	// the next day's first id begins the next day
	if days := contractDaysOfIds(server.ContractIdFloor(nextDay)); days.lower != server.ContractIdFloor(nextDay) {
		t.Fatalf("the next day's first id has days from %s", days.lower)
	}
}

// Several ids take the whole days from the earliest one's to the latest one's,
// in any order.
func TestContractDaysOfIdsSpanTheirDays(t *testing.T) {
	first := time.Date(2026, 11, 29, 23, 59, 59, 999_000_000, time.UTC)
	last := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	middle := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	days := contractDaysOfIds(server.ContractIdFloor(middle), server.ContractIdFloor(last), contractIdMintedAtWithLowBitsSet(first))
	if days.lower != server.ContractIdFloor(time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)) || days.upper != server.ContractIdFloor(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("days [%s, %s)", days.lower, days.upper)
	}
}

// An id of the last day a contract id can name, whose next day overflows the
// id's 48-bit millisecond, takes the largest id as its upper bound instead of a
// wrapped one, and still lies in its bounds.
func TestContractDaysOfTheLastDayEndAtTheLargestId(t *testing.T) {
	contractId := server.ContractIdFloor(contractIdTimeMax)
	days := contractDaysOfIds(contractId)
	if days.upper != contractIdMax {
		t.Fatalf("the last day's upper bound is %s", days.upper)
	}
	if contractId.Cmp(days.lower) < 0 || days.upper.Cmp(contractId) <= 0 {
		t.Fatalf("%s lies outside its days [%s, %s)", contractId, days.lower, days.upper)
	}
}

// A statement's equalities take the bound in parentheses, each one: never the
// head of a longer parameter, nor the tail of a qualified or longer name, and
// a template whose count drifts fails when it is built.
func TestBoundContractIdEqualitiesBoundsEachEquality(t *testing.T) {
	sql := `SELECT 1 FROM a WHERE contract_id=$1 AND x=$10 AND c.contract_id=$1 AND prior_contract_id=$1 OR contract_id=$10 OR contract_id=$1`
	bounded := boundContractIdEqualities(sql, "contract_id=$1", 2)
	bound := "(contract_id=$1 AND " + contractIdDaysBoundSql("contract_id") + ")"
	want := `SELECT 1 FROM a WHERE ` + bound + ` AND x=$10 AND c.contract_id=$1 AND prior_contract_id=$1 OR contract_id=$10 OR ` + bound
	if bounded != want {
		t.Fatalf("bounded:\n%s\nwant:\n%s", bounded, want)
	}
	qualified := boundContractIdEqualities(sql, "c.contract_id=$1", 1)
	if !strings.Contains(qualified, "(c.contract_id=$1 AND c.contract_id >= ALL (") {
		t.Fatalf("the qualified equality is not bounded by its own column: %s", qualified)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a drifted count builds")
		}
	}()
	boundContractIdEqualities(sql, "contract_id=$1", 3)
}

// A rendered statement names its days as one-element uuid arrays, and an
// unrendered one keeps placeholders that fail to parse.
func TestRenderContractIdDaysWritesTheDays(t *testing.T) {
	contractId := server.ContractIdFloor(time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC))
	template := `SELECT 1 FROM transfer_contract WHERE contract_id = $1 AND ` + contractIdDaysBoundSql("contract_id")
	rendered := renderContractIdDays(template, contractId)
	days := contractDaysOfIds(contractId)
	want := `SELECT 1 FROM transfer_contract WHERE contract_id = $1 AND contract_id >= ALL (` + contractIdArraySql(days.lower) + `) AND contract_id < ALL (` + contractIdArraySql(days.upper) + `)`
	if rendered != want {
		t.Fatalf("rendered:\n%s\nwant:\n%s", rendered, want)
	}
	if !strings.Contains(template, contractDaysLowerArraySql) || !strings.Contains(template, contractDaysUpperArraySql) {
		t.Fatalf("the template has no placeholders: %s", template)
	}
}
