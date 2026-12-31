// The parts of a contract's record that leave its user out, without a
// database.
package model

import (
	"testing"

	"github.com/urnetwork/server"
)

// Which end is the user: the usage origin's, both when the two are of one
// network, and neither when the direction is not known.
func TestContractUserSides(t *testing.T) {
	user, provider := server.NewId(), server.NewId()
	yes, no := true, false
	for name, c := range map[string]struct {
		source, destination server.Id
		originIsSource      *bool
		wantSource          bool
		wantDestination     bool
	}{
		"an ordinary contract":     {user, provider, &yes, true, false},
		"a return contract":        {provider, user, &no, false, true},
		"the user's own devices":   {user, user, &yes, true, true},
		"their return":             {user, user, &no, true, true},
		"a legacy direction":       {user, provider, nil, false, false},
		"a legacy one of one user": {user, user, nil, false, false},
	} {
		if source, destination := contractUserSides(c.source, c.destination, c.originIsSource); source != c.wantSource || destination != c.wantDestination {
			t.Errorf("%s: source %t, destination %t", name, source, destination)
		}
	}
}

// Nameless earnings rows hold no balance, keep the earnings of each balance
// and network apart, share one id for one balance, and are the same whenever
// they are made again.
func TestContractSweepsWithoutTheirBalances(t *testing.T) {
	id := contractPayoutTestId
	contractId := server.NewId()
	payouts := map[participantSweepKey]*participantSweepPayout{}
	for balance := range byte(3) {
		for network := range byte(2) {
			payouts[participantSweepKey{balanceId: id(10 + balance), networkId: id(20 + network)}] = &participantSweepPayout{payoutByteCount: ByteCount(100*int(balance) + int(network))}
		}
	}
	named, nameless := contractSweeps(contractId, payouts, false), contractSweeps(contractId, payouts, true)
	if len(named) != len(payouts) || len(nameless) != len(payouts) {
		t.Fatalf("%d and %d rows of %d", len(named), len(nameless), len(payouts))
	}
	balanceStoredIds := map[server.Id]server.Id{}
	rows := map[participantSweepKey]bool{}
	for i, sweep := range nameless {
		if payout := payouts[participantSweepKey{balanceId: named[i].balanceId, networkId: named[i].networkId}]; payout != named[i].participantSweepPayout || payout != sweep.participantSweepPayout || sweep.networkId != named[i].networkId {
			t.Fatalf("row %d is not its balance's and network's", i)
		}
		if stored, ok := balanceStoredIds[named[i].balanceId]; ok && stored != sweep.balanceId {
			t.Fatal("one balance has two ids")
		}
		balanceStoredIds[named[i].balanceId] = sweep.balanceId
		rows[participantSweepKey{balanceId: sweep.balanceId, networkId: sweep.networkId}] = true
	}
	if len(rows) != len(payouts) {
		t.Fatalf("%d rows share a key", len(payouts)-len(rows))
	}
	for balanceId, stored := range balanceStoredIds {
		if _, ok := balanceStoredIds[stored]; ok || stored == balanceId || stored == (server.Id{}) {
			t.Fatal("a row names a balance")
		}
	}
	for range 20 {
		for i, sweep := range contractSweeps(contractId, payouts, true) {
			if *sweep != *nameless[i] {
				t.Fatal("the same earnings give other rows")
			}
		}
	}
	if other := contractSweeps(server.NewId(), payouts, true); other[0].balanceId == nameless[0].balanceId {
		t.Fatal("two contracts share a row's id")
	}
}

// The judge's answer survives its place in the usage answer beside every other
// answer.
func TestContractUserJudgementRoundTrips(t *testing.T) {
	for state := range contractUserProber + 1 {
		for day := range uint8(2) {
			for mark := range uint8(contractUserJudgementMarks) {
				given := &contractUsageAnswer{
					funding: contractUsageMeasurement, payerIsOrigin: true, ownShares: 1<<contractUsageAnswerMaxProviders - 1,
					judgement: contractUserJudgement{state: state, day: day, mark: mark},
				}
				if read, err := decodeContractUsageAnswer(given.encode(), contractUsageAnswerMaxProviders); err != nil || *read != *given {
					t.Fatalf("%+v reads %+v, %v", *given, read, err)
				}
				given.ownShares = 0
				if read, err := decodeContractUsageAnswer(given.encode(), 0); err != nil || *read != *given {
					t.Fatalf("%+v reads %+v, %v", *given, read, err)
				}
			}
		}
	}
	if contractUserJudgementMarkBit+3 != contractUsageAnswerSharesBit-contractUsageAnswerOtherBit {
		t.Fatal("the judgement does not end where the shares begin")
	}
}
