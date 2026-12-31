// The week proof's own rules without a database (st_week_proof.go): a
// contract without its user holds no name, equal weeks are equal, every wrong
// or missing answer is found and named by its kind, the state goes on, and the
// proof rests, waits and refuses as it says.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// An amended epoch whose client 1 is a platform endpoint and whose network 3
// measures, as TestStEpochFromAnswersEqualsTheEpochFromNames has it.
func weekProofTestSpec(answers StWeekProofAnswers) *StWeekProofSpec {
	return &StWeekProofSpec{
		Epoch: 8, StartTime: stExtenderTestCreateTime, EndTime: stExtenderTestCreateTime.Add(time.Hour), Answers: answers,
		Amendment: StExtenderAmendment{FirstEpoch: 8, PlatformEndpoints: StPlatformEndpointSet{
			contractPayoutTestId(1): {{ClientId: contractPayoutTestId(1), NetworkId: usageAnswerTestNetwork(0), Kind: StPlatformEndpointTlsEdge, RegisterTime: stExtenderTestCreateTime.AddDate(0, 0, -1)}},
		}},
		MeasurementNetworkIds: map[server.Id]bool{usageAnswerTestNetwork(3): true},
	}
}

func newWeekProofTestSlice(spec *StWeekProofSpec) *stWeekProofSlice {
	return &stWeekProofSlice{spec: spec, named: spec.newUsageReader(), nameless: spec.newUsageReader()}
}

func newWeekProofTestRelaySlice(spec *StWeekProofSpec) *stWeekProofSlice {
	return &stWeekProofSlice{spec: spec, namedRelay: spec.newRelayReader(), namelessRelay: spec.newRelayReader()}
}

func weekProofTestKinds(differences []*StWeekProofDifference) []string {
	kinds := []string{}
	for _, difference := range differences {
		kinds = append(kinds, difference.Kind)
	}
	return kinds
}

// The answer the contract's names give, as its close stores it.
func (self *usageAnswerTestContract) storeAnswer(spec *StWeekProofSpec) {
	value := newContractUsageAnswer(&contractUsageOrigin{networkId: *self.row.originNetworkId, payerNetworkId: self.row.payerNetworkId}, self.snapshot.Providers, spec.MeasurementNetworkIds).encode()
	self.row.answer = &value
}

// One contract of origin, paid by payer, with one share of bytes per provider.
func weekProofTestContract(t testing.TB, origin server.Id, payer *server.Id, bytes ByteCount, providers ...ContractParticipant) *usageAnswerTestContract {
	t.Helper()
	snapshot, err := newContractUsageSnapshot(bytes, providers)
	if err != nil {
		t.Fatal(err)
	}
	createTime := stExtenderTestCreateTime
	contract := &usageAnswerTestContract{snapshot: snapshot, row: stEpochUsageRow{contractId: contractPayoutTestId(250), live: true, originNetworkId: &origin, payerNetworkId: payer, createTime: &createTime}}
	for _, provider := range providers {
		contract.parties = append(contract.parties, provider.ClientId)
	}
	return contract
}

// Random weeks of own, foreign, unfunded, measurement and third-party
// contracts with platform endpoints and extender parties: both sides are equal,
// with derived and with stored answers, and each side is the settlement's own
// reader over the same rows.
func TestStWeekProofOfRandomWeeksIsEqual(t *testing.T) {
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	// a fixed-size generator with a logged seed, so a failure can be run again
	r := rand.New(rand.NewPCG(seed, 31))
	for _, answers := range []StWeekProofAnswers{StWeekProofDerivedAnswers, StWeekProofStoredAnswers} {
		spec := weekProofTestSpec(answers)
		met := StWeekProofCounts{}
		for range 200 {
			usage, relay := newWeekProofTestSlice(spec), newWeekProofTestRelaySlice(spec)
			settled, settledRelay := spec.newUsageReader(), spec.newRelayReader()
			for index := range 40 {
				contract := randomUsageAnswerTestContract(t, r, index)
				if answers == StWeekProofStoredAnswers {
					contract.storeAnswer(spec)
				}
				if err := errors.Join(usage.takeUsage(&contract.row, contract.snapshot), relay.takeRelay(&contract.row, contract.snapshot, contract.parties),
					settled.add(&contract.row, contract.snapshot), settledRelay.add(&contract.row, contract.snapshot, contract.parties)); err != nil {
					t.Fatalf("contract %d: %v", index, err)
				}
			}
			if differences := slices.Concat(usage.differences(spec.StartTime), relay.differences(spec.StartTime)); len(differences) != 0 {
				t.Fatalf("%s answers: %v", answers, weekProofTestKinds(differences))
			}
			if named, want := usageAnswerTestResult(t, usage.named, relay.namedRelay), usageAnswerTestResult(t, settled, settledRelay); named != want {
				t.Fatalf("%s answers: the named side reads\n%s\nthe settlement\n%s", answers, named, want)
			}
			if len(usage.counts.LeftOut) != 0 || len(usage.counts.AnswersDiffer) != 0 {
				t.Fatalf("%s answers: %+v", answers, usage.counts)
			}
			met.merge(&usage.counts)
		}
		if met.OtherPayers.Bytes == 0 || met.PlatformPayers.Bytes == 0 || met.Read.Contracts != 200*40 || (met.AnswersSame == 0) != (answers == StWeekProofDerivedAnswers) {
			t.Fatalf("%s answers: the weeks miss a case: %+v", answers, met)
		}
	}
}

// The row the nameless reader gets holds what a contract without its user
// holds and nothing else: every other field is empty, one added later as well.
func TestStWeekProofRowHoldsNoName(t *testing.T) {
	spec := weekProofTestSpec(StWeekProofStoredAnswers)
	user := usageAnswerTestNetwork(5)
	contract := weekProofTestContract(t, user, &user, 100, ContractParticipant{ClientId: contractPayoutTestId(30), NetworkId: usageAnswerTestNetwork(6)})
	contract.storeAnswer(spec)
	closedAt := stExtenderTestCreateTime.Add(time.Minute)
	contract.row.closedAt, contract.row.data, contract.row.duplicate = &closedAt, []byte("{}"), true
	named := reflect.ValueOf(contract.row)
	for i := range named.NumField() {
		if named.Field(i).IsZero() {
			t.Fatalf("the fixture's row has no %s, which this test would not miss", named.Type().Field(i).Name)
		}
	}
	nameless, leftOut := spec.withoutNames(&contract.row, contract.snapshot, nil)
	if leftOut != "" {
		t.Fatal(leftOut)
	}
	if *nameless.originNetworkId != (server.Id{}) || *nameless.payerNetworkId != (server.Id{}) {
		t.Fatalf("the row names %s, paid by %s", nameless.originNetworkId, nameless.payerNetworkId)
	}
	row := reflect.ValueOf(*nameless)
	for i := range row.NumField() {
		if name := row.Type().Field(i).Name; !row.Field(i).IsZero() && !slices.Contains([]string{"closedAt", "createTime", "live", "answer", "originNetworkId", "payerNetworkId"}, name) {
			t.Errorf("the row still holds %s", name)
		}
	}
	// the settlement's row itself keeps its names
	if *contract.row.originNetworkId != user || *contract.row.payerNetworkId != user {
		t.Fatal("the proof changed the settlement's row")
	}
}

// Each wrong bit of a stored answer is found twice: beside the names, by what
// it says, and in the sums, by what it moves. The names in the row would have
// given the right sums, so a nameless side that could still see them would
// find nothing here.
func TestStWeekProofFindsEachWrongAnswer(t *testing.T) {
	user, other, measuring := usageAnswerTestNetwork(5), usageAnswerTestNetwork(6), usageAnswerTestNetwork(3)
	ownProvider := ContractParticipant{ClientId: contractPayoutTestId(30), NetworkId: user}
	provider := ContractParticipant{ClientId: contractPayoutTestId(31), NetworkId: other}
	platform := ContractParticipant{ClientId: contractPayoutTestId(1), NetworkId: usageAnswerTestNetwork(0)}
	for _, c := range []struct {
		name     string
		contract *usageAnswerTestContract
		wrong    func(answer *contractUsageAnswer)
		answer   []string
		sums     []string
	}{
		{name: "an own share said to be foreign", contract: weekProofTestContract(t, user, &user, 100, ownProvider, provider),
			wrong: func(answer *contractUsageAnswer) { answer.ownShares = 0 }, answer: []string{StWeekProofAnswerShares},
			sums: []string{StWeekProofProviderBytes, StWeekProofPooledBytes, StWeekProofIntraNetworkBytes, StWeekProofPoolContracts, StWeekProofPoolPayers}},
		{name: "a foreign share said to be own", contract: weekProofTestContract(t, user, &user, 100, provider),
			wrong: func(answer *contractUsageAnswer) { answer.ownShares = 1 }, answer: []string{StWeekProofAnswerShares},
			sums: []string{StWeekProofProviderBytes, StWeekProofPooledBytes, StWeekProofIntraNetworkBytes, StWeekProofPoolContracts, StWeekProofPoolPayers}},
		{name: "the own share of the other provider", contract: weekProofTestContract(t, user, &user, 100, ownProvider, provider),
			wrong: func(answer *contractUsageAnswer) { answer.ownShares ^= 3 }, answer: []string{StWeekProofAnswerShares},
			sums: []string{StWeekProofProviderBytes, StWeekProofPooledBytes, StWeekProofPoolPayers}},
		{name: "a paid contract said to be unfunded", contract: weekProofTestContract(t, user, &user, 100, ownProvider),
			wrong:  func(answer *contractUsageAnswer) { answer.funding, answer.payerIsOrigin = contractUsageUnfunded, false },
			answer: []string{StWeekProofAnswerFunding, StWeekProofAnswerPayer},
			sums:   []string{StWeekProofIntraNetworkBytes, StWeekProofPoolContracts, StWeekProofPoolPayers, StWeekProofUnfundedBytes, StWeekProofUnfundedContracts}},
		{name: "an unfunded contract said to be paid", contract: weekProofTestContract(t, user, nil, 100, ownProvider),
			wrong: func(answer *contractUsageAnswer) { answer.funding = contractUsageFunded }, answer: []string{StWeekProofAnswerFunding},
			sums: []string{StWeekProofIntraNetworkBytes, StWeekProofPoolContracts, StWeekProofPoolPayers, StWeekProofUnfundedBytes, StWeekProofUnfundedContracts}},
		{name: "a paid contract said to measure", contract: weekProofTestContract(t, user, &user, 100, ownProvider),
			wrong: func(answer *contractUsageAnswer) { answer.funding = contractUsageMeasurement }, answer: []string{StWeekProofAnswerFunding},
			sums: []string{StWeekProofIntraNetworkBytes, StWeekProofPoolContracts, StWeekProofPoolPayers, StWeekProofMeasurementBytes, StWeekProofMeasurementContracts}},
		{name: "a measuring contract said to be paid", contract: weekProofTestContract(t, measuring, &measuring, 100, ContractParticipant{ClientId: contractPayoutTestId(32), NetworkId: measuring}),
			wrong: func(answer *contractUsageAnswer) { answer.funding = contractUsageFunded }, answer: []string{StWeekProofAnswerFunding},
			sums: []string{StWeekProofIntraNetworkBytes, StWeekProofPoolContracts, StWeekProofPoolPayers, StWeekProofMeasurementBytes, StWeekProofMeasurementContracts}},
		{name: "a user who paid said not to have", contract: weekProofTestContract(t, user, &user, 100, ownProvider),
			wrong: func(answer *contractUsageAnswer) { answer.payerIsOrigin = false }, answer: []string{StWeekProofAnswerPayer},
			sums: []string{StWeekProofPoolPayers}},
		{name: "a platform endpoint's share said to be own", contract: weekProofTestContract(t, user, &user, 100, platform),
			// its close would then have let the payer's name go
			wrong: func(answer *contractUsageAnswer) { answer.ownShares = 1 }, answer: []string{StWeekProofAnswerShares},
			sums: []string{StWeekProofPoolPayers}},
	} {
		spec := weekProofTestSpec(StWeekProofStoredAnswers)
		c.contract.storeAnswer(spec)
		slice := newWeekProofTestSlice(spec)
		if err := slice.takeUsage(&c.contract.row, c.contract.snapshot); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if differences := slice.differences(spec.StartTime); len(differences) != 0 || slice.counts.AnswersSame != 1 {
			t.Fatalf("%s: with the right answer: %v, %+v", c.name, weekProofTestKinds(differences), slice.counts)
		}
		answer, err := decodeContractUsageAnswer(*c.contract.row.answer, len(c.contract.snapshot.Providers))
		if err != nil {
			t.Fatal(err)
		}
		c.wrong(answer)
		wrong := answer.encode()
		c.contract.row.answer = &wrong
		slice = newWeekProofTestSlice(spec)
		if err := slice.takeUsage(&c.contract.row, c.contract.snapshot); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := weekProofTestKinds(slice.differences(spec.StartTime)); !slices.Equal(got, c.sums) {
			t.Errorf("%s: the sums differ in %q, want %q", c.name, got, c.sums)
		}
		if got := StWeekProofKinds(slice.counts.AnswersDiffer); !slices.Equal(got, slices.Sorted(slices.Values(c.answer))) || slice.counts.AnswersSame != 0 {
			t.Errorf("%s: the answers differ in %q, want %q", c.name, got, c.answer)
		}
	}
}

// The settlement's reader logs its first wrong answer by contract. A proof
// counts it, and its log names no contract.
func TestStWeekProofLogsNoContract(t *testing.T) {
	user := usageAnswerTestNetwork(5)
	spec := weekProofTestSpec(StWeekProofStoredAnswers)
	contract := weekProofTestContract(t, user, &user, 100, ContractParticipant{ClientId: contractPayoutTestId(31), NetworkId: usageAnswerTestNetwork(6)})
	contract.row.contractId = server.NewId()
	contract.row.answer = new((&contractUsageAnswer{funding: contractUsageFunded, payerIsOrigin: true, ownShares: 1}).encode())
	logged := func(add func() error) bool {
		t.Helper()
		var err error
		text := captureStderr(t, func() { err = add() })
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(text, contract.row.contractId.String())
	}
	if !logged(func() error {
		return newStEpochAmendedUsage(spec.Epoch, spec.Amendment, spec.MeasurementNetworkIds).add(&contract.row, contract.snapshot)
	}) {
		t.Fatal("the settlement's reader logs no contract, so this test shows nothing")
	}
	slice := newWeekProofTestSlice(spec)
	if logged(func() error { return slice.takeUsage(&contract.row, contract.snapshot) }) || slice.counts.AnswersDiffer[StWeekProofAnswerShares] == nil {
		t.Fatalf("the proof logged the contract, or missed it: %+v", slice.counts)
	}
}

// A share of an extender said to be on the user's network is missing from its
// relayed bytes.
func TestStWeekProofFindsAWrongAnswerInTheRelayedBytes(t *testing.T) {
	user := usageAnswerTestNetwork(5)
	spec := weekProofTestSpec(StWeekProofStoredAnswers)
	contract := weekProofTestContract(t, user, &user, 100, ContractParticipant{ClientId: contractPayoutTestId(31), NetworkId: usageAnswerTestNetwork(6)})
	contract.storeAnswer(spec)
	relay := newWeekProofTestRelaySlice(spec)
	if err := relay.takeRelay(&contract.row, contract.snapshot, contract.parties); err != nil {
		t.Fatal(err)
	}
	if relay.namedRelay.relay.Bytes() != 100 || len(relay.differences(spec.StartTime)) != 0 {
		t.Fatalf("%d relayed bytes, %v", relay.namedRelay.relay.Bytes(), weekProofTestKinds(relay.differences(spec.StartTime)))
	}
	wrong := *contract.row.answer | 1<<contractUsageAnswerSharesBit
	contract.row.answer = &wrong
	relay = newWeekProofTestRelaySlice(spec)
	if err := relay.takeRelay(&contract.row, contract.snapshot, contract.parties); err != nil {
		t.Fatal(err)
	}
	differences := relay.differences(spec.StartTime)
	if got := weekProofTestKinds(differences); !slices.Equal(got, []string{StWeekProofRelayBytes, StWeekProofRelayContracts}) || differences[0].Count != 1 || differences[0].Bytes != 100 {
		t.Fatalf("%v", differences)
	}
}

// A contract that has no answer to read is in neither sum and is counted by its
// reason; one that carried nothing needs none; a damaged answer is refused by
// the settlement's reader, which is a difference; and a contract whose names are
// gone already compares nothing, whatever its answer says.
func TestStWeekProofCountsWhatItLeavesOut(t *testing.T) {
	user, zero := usageAnswerTestNetwork(5), server.Id{}
	provider := ContractParticipant{ClientId: contractPayoutTestId(31), NetworkId: usageAnswerTestNetwork(6)}
	many := []ContractParticipant{}
	for i := range contractUsageAnswerMaxProviders + 1 {
		many = append(many, ContractParticipant{ClientId: contractPayoutTestId(byte(20 + i)), NetworkId: usageAnswerTestNetwork(6)})
	}
	take := func(answers StWeekProofAnswers, contract *usageAnswerTestContract) *stWeekProofSlice {
		t.Helper()
		slice := newWeekProofTestSlice(weekProofTestSpec(answers))
		if err := slice.takeUsage(&contract.row, contract.snapshot); err != nil {
			t.Fatal(err)
		}
		return slice
	}
	for _, c := range []struct {
		name     string
		answers  StWeekProofAnswers
		contract *usageAnswerTestContract
		change   func(row *stEpochUsageRow)
		leftOut  string
	}{
		{name: "no stored answer", answers: StWeekProofStoredAnswers, contract: weekProofTestContract(t, user, &user, 100, provider), leftOut: StWeekProofNoAnswer},
		{name: "too many providers", answers: StWeekProofDerivedAnswers, contract: weekProofTestContract(t, user, &user, 1000, many...), leftOut: StWeekProofTooManyProviders},
		{name: "names gone", answers: StWeekProofStoredAnswers, contract: weekProofTestContract(t, user, &user, 100, provider),
			change: func(row *stEpochUsageRow) {
				row.answer, row.originNetworkId, row.payerNetworkId = new(int64(2)), &zero, &zero
			},
			leftOut: StWeekProofAlreadyNameless},
	} {
		if c.change != nil {
			c.change(&c.contract.row)
		}
		slice := take(c.answers, c.contract)
		left := slice.counts.LeftOut[c.leftOut]
		if len(slice.counts.LeftOut) != 1 || left == nil || left.Contracts != 1 || left.Bytes != uint64(c.contract.snapshot.ByteCount) {
			t.Errorf("%s: left out %v", c.name, StWeekProofKinds(slice.counts.LeftOut))
		}
		if len(slice.named.clientIdUsages) != 0 || len(slice.nameless.clientIdUsages) != 0 {
			t.Errorf("%s: a side counted it", c.name)
		}
	}

	empty := take(StWeekProofStoredAnswers, weekProofTestContract(t, user, &user, 0, provider))
	if empty.counts.EmptyUnanswered != 1 || len(empty.counts.LeftOut) != 0 || len(empty.differences(time.Time{})) != 0 || len(empty.nameless.clientIdUsages) != 1 {
		t.Errorf("a contract without bytes and answer: %+v", empty.counts)
	}

	damaged := weekProofTestContract(t, user, &user, 100, provider)
	damaged.row.answer = new(int64(0))
	slice := take(StWeekProofStoredAnswers, damaged)
	if got := weekProofTestKinds(slice.differences(time.Time{})); len(got) == 0 || got[0] != StWeekProofRefused || slice.counts.AnswersDiffer[StWeekProofAnswerDamaged] == nil {
		t.Errorf("a damaged answer: %q, %v", got, StWeekProofKinds(slice.counts.AnswersDiffer))
	}
}

// A contract the settlement itself refuses ends the proof with the settlement's
// refusal, whose text names no contract.
func TestStWeekProofPassesOnTheSettlementsRefusal(t *testing.T) {
	spec := weekProofTestSpec(StWeekProofDerivedAnswers)
	user := usageAnswerTestNetwork(5)
	contract := weekProofTestContract(t, user, &user, 100, ContractParticipant{ClientId: contractPayoutTestId(31), NetworkId: usageAnswerTestNetwork(6)})
	contract.row.contractId = server.NewId()
	contract.row.originNetworkId = nil
	err := newWeekProofTestSlice(spec).takeUsage(&contract.row, contract.snapshot)
	if err == nil || !strings.Contains(err.Error(), "no usage origin") || !strings.Contains(err.Error(), contract.row.contractId.String()) {
		t.Fatalf("the settlement's reader says %v", err)
	}
	read := stWeekProofReadError("contracts", spec.StartTime, &stEpochUsageRefusal{err: err})
	if text := read.Error(); strings.Contains(text, contract.row.contractId.String()) || !strings.Contains(text, "refused by the settlement's own read") || !strings.Contains(text, "no usage origin") {
		t.Fatalf("the proof says %s", text)
	}
	if !errors.Is(read, err) {
		t.Fatal("the refusal itself is lost")
	}
}

// Payers are compared one by one, so two that change places are a difference
// though their number is the same; and the totals and the saved state hold a
// mark in place of each, the unnamed one apart.
func TestStWeekProofComparesPayersOneByOne(t *testing.T) {
	spec := weekProofTestSpec(StWeekProofDerivedAnswers)
	named, nameless := spec.newUsageReader(), spec.newUsageReader()
	named.payerNetworkIds[usageAnswerTestNetwork(1)], nameless.payerNetworkIds[usageAnswerTestNetwork(2)] = true, true
	differences := stWeekProofUsageDifferences(named, nameless)
	if len(differences) != 1 || differences[0].Kind != StWeekProofPoolPayers || differences[0].Count != 2 {
		t.Fatalf("%v", differences)
	}
	one, two := stWeekProofPayerMark(usageAnswerTestNetwork(1)), stWeekProofPayerMark(usageAnswerTestNetwork(2))
	if one == two || one == usageAnswerTestNetwork(1) || one == (server.Id{}) || stWeekProofPayerMark(server.Id{}) != (server.Id{}) || one != stWeekProofPayerMark(usageAnswerTestNetwork(1)) {
		t.Fatalf("marks %s and %s", one, two)
	}
}

// A proof with something of everything in its totals.
func newWeekProofTestProof(t testing.TB, spec *StWeekProofSpec, settings *StWeekProofSettings) *StWeekProof {
	t.Helper()
	proof, err := NewStWeekProof(spec, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(5, 31))
	usage, relay := newWeekProofTestSlice(spec), newWeekProofTestRelaySlice(spec)
	for index := range 200 {
		contract := randomUsageAnswerTestContract(t, r, index)
		if err := errors.Join(usage.takeUsage(&contract.row, contract.snapshot), relay.takeRelay(&contract.row, contract.snapshot, contract.parties)); err != nil {
			t.Fatal(err)
		}
	}
	usage.counts.of(&usage.counts.LeftOut, StWeekProofNoAnswer).add(7)
	proof.counts.merge(&usage.counts)
	proof.named, proof.nameless, proof.namedRelay, proof.namelessRelay = usage.named, usage.nameless, relay.namedRelay, relay.namelessRelay
	proof.usageThrough, proof.relayThrough = spec.StartTime.Add(20*time.Minute), spec.StartTime.Add(-time.Hour)
	proof.differ([]*StWeekProofDifference{{Kind: StWeekProofPoolPayers, Count: 1, Slice: spec.StartTime}})
	proof.differ([]*StWeekProofDifference{{Kind: StWeekProofPoolPayers, Count: 2, Slice: spec.StartTime.Add(time.Minute)}, {Kind: StWeekProofProviderBytes, Count: 1, Bytes: 5, Slice: spec.StartTime.Add(time.Minute)}})
	proof.times = StWeekProofTimes{Read: time.Minute, Rest: time.Second, Brake: time.Hour, Longest: 3 * time.Second, Slices: 4}
	return proof
}

// The saved state goes on exactly where it was, with the first difference and
// the sum of each kind, and no other proof takes it: another window, other
// answers, another list of measurement networks, a damaged file.
func TestStWeekProofStateGoesOn(t *testing.T) {
	spec, settings := weekProofTestSpec(StWeekProofDerivedAnswers), DefaultStWeekProofSettings()
	proof := newWeekProofTestProof(t, spec, settings)
	state, err := proof.save()
	if err != nil {
		t.Fatal(err)
	}
	again, err := NewStWeekProof(weekProofTestSpec(StWeekProofDerivedAnswers), settings, state)
	if err != nil {
		t.Fatal(err)
	}
	result := func(proof *StWeekProof) string {
		encoded, err := json.Marshal(proof.Result())
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded) + usageAnswerTestResult(t, proof.named, proof.namedRelay) + usageAnswerTestResult(t, proof.nameless, proof.namelessRelay)
	}
	if got, want := result(again), result(proof); got != want {
		t.Fatalf("the state reads\n%s\nof\n%s", got, want)
	}
	found := again.Result()
	if found.Equal || found.Complete || found.First == nil || found.First.Count != 1 || len(found.Differences) != 2 || found.Differences[0].Count != 3 || !found.Differences[0].Slice.Equal(spec.StartTime) {
		t.Fatalf("differences %v, first %v", found.Differences, found.First)
	}

	otherEnd, otherAnswers, otherList := weekProofTestSpec(StWeekProofDerivedAnswers), weekProofTestSpec(StWeekProofStoredAnswers), weekProofTestSpec(StWeekProofDerivedAnswers)
	otherEnd.EndTime = otherEnd.EndTime.Add(time.Second)
	otherList.MeasurementNetworkIds[usageAnswerTestNetwork(4)] = true
	for name, other := range map[string]*StWeekProofSpec{"another end": otherEnd, "other answers": otherAnswers, "another list": otherList} {
		if _, err := NewStWeekProof(other, settings, state); err == nil {
			t.Errorf("%s: went on", name)
		}
	}
	damaged := &stWeekProofState{}
	if err := json.Unmarshal(state, damaged); err != nil {
		t.Fatal(err)
	}
	damaged.Named, damaged.Nameless = damaged.Nameless, damaged.Named
	swapped, err := json.Marshal(damaged)
	if err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string][]byte{"its sides swapped": swapped, "cut short": state[:len(state)/2], "empty": {}} {
		if _, err := NewStWeekProof(spec, settings, state); err == nil {
			t.Errorf("%s: went on", name)
		}
	}
}

// Only a complete proof with no difference, nothing left out and no answer
// beside the names is equal.
func TestStWeekProofIsEqualOnlyWhenNothingSpeaksAgainstIt(t *testing.T) {
	proof := func(change func(proof *StWeekProof)) *StWeekProofResult {
		t.Helper()
		proof, err := NewStWeekProof(weekProofTestSpec(StWeekProofStoredAnswers), DefaultStWeekProofSettings(), nil)
		if err != nil {
			t.Fatal(err)
		}
		proof.usageThrough, proof.relayThrough = proof.spec.EndTime, proof.spec.EndTime
		change(proof)
		return proof.Result()
	}
	if result := proof(func(*StWeekProof) {}); !result.Complete || !result.Equal {
		t.Fatalf("a proof read whole with nothing found: %+v", result)
	}
	for name, change := range map[string]func(proof *StWeekProof){
		"the contracts unread": func(proof *StWeekProof) { proof.usageThrough = proof.usageThrough.Add(-time.Second) },
		"the relay unread":     func(proof *StWeekProof) { proof.relayThrough = proof.relayThrough.Add(-time.Second) },
		"a slice's difference": func(proof *StWeekProof) {
			proof.differ([]*StWeekProofDifference{{Kind: StWeekProofPoolPayers, Count: 1}})
		},
		"totals apart":        func(proof *StWeekProof) { proof.named.pool.Contracts++ },
		"relay totals apart":  func(proof *StWeekProof) { proof.namelessRelay.relay.Contracts++ },
		"a contract left out": func(proof *StWeekProof) { proof.counts.of(&proof.counts.LeftOut, StWeekProofNoAnswer).add(1) },
		"an answer apart":     func(proof *StWeekProof) { proof.counts.of(&proof.counts.AnswersDiffer, StWeekProofAnswerPayer).add(1) },
	} {
		if result := proof(change); result.Equal {
			t.Errorf("%s: equal", name)
		}
	}
}

// A proof on a clock of the test's own: what it waits passes at once.
func newWeekProofTestClock(t testing.TB, settings *StWeekProofSettings) (proof *StWeekProof, clock *time.Time) {
	t.Helper()
	proof, err := NewStWeekProof(weekProofTestSpec(StWeekProofDerivedAnswers), settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock = new(time.Date(2027, 1, 4, 6, 0, 0, 0, time.UTC))
	proof.now = func() time.Time { return *clock }
	proof.wait = func(ctx context.Context, duration time.Duration) error {
		*clock = clock.Add(duration)
		return ctx.Err()
	}
	proof.savedTime = *clock
	// no plan is asked for in these tests, which have no database
	proof.plannedDay = proof.spec.StartTime.UTC().Truncate(24 * time.Hour)
	return
}

// After each slice the proof rests as long as its share of the time asks, and
// saves its state when one is due, in the rest's time.
func TestStWeekProofRests(t *testing.T) {
	settings := DefaultStWeekProofSettings()
	settings.ReadShare, settings.SaveEvery = 0.25, 30*time.Second
	proof, clock := newWeekProofTestClock(t, settings)
	began := *clock
	saves := 0
	save := func(state []byte) error {
		saves++
		*clock = clock.Add(time.Second)
		return nil
	}
	for range 3 {
		err := proof.slice(t.Context(), save, proof.spec.StartTime, proof.spec.EndTime, func(ctx context.Context, start time.Time, end time.Time) error {
			*clock = clock.Add(4 * time.Second)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := clock.Sub(began); elapsed != 3*16*time.Second || proof.times.Read != 12*time.Second || proof.times.Rest != 36*time.Second || proof.times.Slices != 3 || saves != 1 {
		t.Fatalf("%s for %+v with %d saves", elapsed, proof.times, saves)
	}
}

// The brake is asked before the first slice and then at most every BrakeEvery;
// while it gives a reason, or can't tell, the proof waits and asks again, and
// it goes on by itself.
func TestStWeekProofWaitsWhileItsBrakeSaysSo(t *testing.T) {
	settings := DefaultStWeekProofSettings()
	settings.ReadShare, settings.BrakeEvery, settings.BrakePause = 1, time.Minute, 2*time.Minute
	asked := 0
	settings.Brake = func(ctx context.Context) (string, error) {
		asked++
		switch asked {
		case 1:
			return "loaded", nil
		case 2:
			return "", errors.New("no answer")
		}
		return "", nil
	}
	proof, clock := newWeekProofTestClock(t, settings)
	began := *clock
	reads := []time.Duration{}
	for range 4 {
		err := proof.slice(t.Context(), nil, proof.spec.StartTime, proof.spec.EndTime, func(ctx context.Context, start time.Time, end time.Time) error {
			reads = append(reads, clock.Sub(began))
			*clock = clock.Add(25 * time.Second)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{240 * time.Second, 265 * time.Second, 290 * time.Second, 315 * time.Second}; !slices.Equal(reads, want) || asked != 4 || proof.times.Brake != 4*time.Minute {
		t.Fatalf("slices at %v after %d questions, %s waited", reads, asked, proof.times.Brake)
	}
}

// A proof that is told to stop, while it waits, rests or reads, says that it
// stopped and not that it failed.
func TestStWeekProofStopsWhenItIsTold(t *testing.T) {
	for _, during := range []string{"brake", "read", "rest"} {
		ctx, cancel := context.WithCancel(t.Context())
		settings := DefaultStWeekProofSettings()
		settings.Brake = func(ctx context.Context) (string, error) {
			if during == "brake" {
				cancel()
				return "", ctx.Err()
			}
			return "", nil
		}
		proof, clock := newWeekProofTestClock(t, settings)
		if during == "rest" {
			proof.wait = func(ctx context.Context, duration time.Duration) error {
				cancel()
				return ctx.Err()
			}
		}
		err := proof.slice(ctx, nil, proof.spec.StartTime, proof.spec.EndTime, func(ctx context.Context, start time.Time, end time.Time) error {
			*clock = clock.Add(time.Second)
			if during == "read" {
				cancel()
				return fmt.Errorf("a read cut short: %w", ctx.Err())
			}
			return nil
		})
		if !errors.Is(err, ErrStWeekProofStopped) {
			t.Errorf("stopped in its %s: %v", during, err)
		}
		cancel()
	}
	proof, _ := newWeekProofTestClock(t, DefaultStWeekProofSettings())
	failed := errors.New("a statement past its bound")
	if err := proof.slice(t.Context(), nil, proof.spec.StartTime, proof.spec.EndTime, func(context.Context, time.Time, time.Time) error { return failed }); !errors.Is(err, failed) || errors.Is(err, ErrStWeekProofStopped) {
		t.Fatalf("a failed read: %v", err)
	}
}

// A plan that reads a contract table whole, partition or not, is refused past
// the cost an empty partition has; the same read of another table and an index
// read of any cost are not. The printed plan names tables, indexes and costs,
// and says partitions that are read alike once.
func TestStWeekProofRefusesAPlanOfAWholeTable(t *testing.T) {
	partition := func(nodeType string, relation string, cost float64) *stWeekProofPlanNode {
		return &stWeekProofPlanNode{NodeType: nodeType, Relation: relation, TotalCost: cost, PlanRows: 10}
	}
	plan := func(nodes ...*stWeekProofPlanNode) *StWeekProofPlan {
		return &StWeekProofPlan{Statement: "contracts", root: &stWeekProofPlanNode{NodeType: "Append", TotalCost: 1, Plans: []*stWeekProofPlanNode{{NodeType: "Append", Plans: nodes}}}}
	}
	for _, c := range []struct {
		plan    *StWeekProofPlan
		refused bool
	}{
		{plan(partition("Seq Scan", "transfer_contract_p20270101", 1e6)), true},
		{plan(partition("Index Scan", "transfer_contract_p20270101", 1e6), partition("Parallel Seq Scan", "contract_extender", 1e5)), true},
		{plan(partition("Seq Scan", "st_provider_usage_archive_default", 30_000)), true},
		{plan(partition("Seq Scan", "transfer_contract_default", 10)), false},
		{plan(partition("Bitmap Heap Scan", "transfer_contract_p20270101", 1e6)), false},
		{plan(partition("Seq Scan", "st_platform_endpoint", 1e6)), false},
	} {
		if err := c.plan.check(DefaultStWeekProofSettings().MaxScanCost); (err != nil) != c.refused {
			t.Errorf("%s\n: %v", c.plan, err)
		}
	}
	text := plan(partition("Index Scan", "transfer_contract_a", 5), partition("Index Scan", "transfer_contract_b", 5), partition("Index Scan", "transfer_contract_c", 5), partition("Seq Scan", "contract_extender", 7)).String()
	if !strings.Contains(text, "Index Scan on transfer_contract_a cost 5 rows 10 (and 2 more alike)") || strings.Contains(text, "transfer_contract_b") || !strings.Contains(text, "Seq Scan on contract_extender cost 7") {
		t.Fatal(text)
	}
}

// What a proof can't be asked for.
func TestStWeekProofRefusesInputsItCannotRead(t *testing.T) {
	for name, change := range map[string]func(spec *StWeekProofSpec, settings *StWeekProofSettings){
		"an empty window":           func(spec *StWeekProofSpec, _ *StWeekProofSettings) { spec.EndTime = spec.StartTime },
		"an epoch without names":    func(spec *StWeekProofSpec, _ *StWeekProofSettings) { spec.Epoch = 7 },
		"unknown answers":           func(spec *StWeekProofSpec, _ *StWeekProofSettings) { spec.Answers = "guessed" },
		"no slice":                  func(_ *StWeekProofSpec, settings *StWeekProofSettings) { settings.Span = 0 },
		"no time to read":           func(_ *StWeekProofSpec, settings *StWeekProofSettings) { settings.ReadShare = 0 },
		"more than all of its time": func(_ *StWeekProofSpec, settings *StWeekProofSettings) { settings.ReadShare = 1.5 },
		"a brake without a pause": func(_ *StWeekProofSpec, settings *StWeekProofSettings) {
			settings.Brake, settings.BrakePause = func(context.Context) (string, error) { return "", nil }, 0
		},
	} {
		spec, settings := weekProofTestSpec(StWeekProofDerivedAnswers), DefaultStWeekProofSettings()
		change(spec, settings)
		if _, err := NewStWeekProof(spec, settings, nil); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}
