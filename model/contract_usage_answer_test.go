// The settlement's answers about a contract's user (contract_usage_answer.go):
// their stored form, how the epoch reader compares them with the names, and
// that an epoch read from the answers alone is the epoch read from the names.
package model

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Every answer a close can give reads back as it was given, for no provider up
// to the most an answer holds.
func TestContractUsageAnswerRoundTrips(t *testing.T) {
	for _, count := range []int{0, 1, 2, 3, 17, contractUsageAnswerMaxProviders} {
		every := uint64(1)<<count - 1
		for _, ownShares := range []uint64{0, every, every >> 1, every &^ 1, every & 0x5555555555555555} {
			for _, funding := range []contractUsageFunding{contractUsageUnfunded, contractUsageFunded, contractUsageMeasurement} {
				for _, payerIsOrigin := range []bool{false, true} {
					if payerIsOrigin && funding == contractUsageUnfunded {
						continue
					}
					given := &contractUsageAnswer{funding: funding, payerIsOrigin: payerIsOrigin, ownShares: ownShares}
					value := given.encode()
					read, err := decodeContractUsageAnswer(value, count)
					if err != nil || value <= 0 || *read != *given {
						t.Fatalf("%d providers: %+v stored as %d reads %+v, %v", count, *given, value, read, err)
					}
					// answers a later release adds change nothing here
					for bit := contractUsageAnswerOtherBit; bit < contractUsageAnswerSharesBit; bit++ {
						read, err := decodeContractUsageAnswer(value|1<<bit, count)
						if err != nil {
							t.Fatal(err)
						}
						read.judgement = contractUserJudgement{}
						if *read != *given {
							t.Fatalf("%d providers: bit %d changes %+v to %+v", count, bit, *given, *read)
						}
					}
				}
			}
		}
	}
}

// A value no close gives is refused, never taken for an answer.
func TestContractUsageAnswerRefusesDamagedValues(t *testing.T) {
	funded := int64(contractUsageFunded)
	for name, c := range map[string]struct {
		value int64
		count int
	}{
		"zero":                                {value: 0, count: 1},
		"no funding":                          {value: 1 << contractUsageAnswerSharesBit, count: 1},
		"negative":                            {value: -1, count: 1},
		"the least value":                     {value: math.MinInt64, count: 1},
		"a payer of an unfunded contract":     {value: int64(contractUsageUnfunded) | 1<<contractUsageAnswerPayerBit, count: 1},
		"a share past the snapshot's":         {value: funded | 1<<(contractUsageAnswerSharesBit+1), count: 1},
		"a share of an empty snapshot":        {value: funded | 1<<contractUsageAnswerSharesBit, count: 0},
		"more providers than an answer holds": {value: funded, count: contractUsageAnswerMaxProviders + 1},
	} {
		if answer, err := decodeContractUsageAnswer(c.value, c.count); err == nil {
			t.Errorf("%s: read as %+v", name, *answer)
		}
	}
}

// A close gives no answer when it knows no usage origin, when a name is gone
// already, and when the snapshot has more providers than an answer holds.
func TestContractUsageAnswerIsNotGiven(t *testing.T) {
	id := contractPayoutTestId
	zero := server.Id{}
	payer := id(101)
	provider := contractProviderUsage{ClientId: id(2), NetworkId: id(102), ByteCount: 1}
	for name, c := range map[string]struct {
		origin *contractUsageOrigin
		count  int
	}{
		"a legacy direction":    {count: 1},
		"a removed origin":      {origin: &contractUsageOrigin{payerNetworkId: &payer}, count: 1},
		"a removed payer":       {origin: &contractUsageOrigin{networkId: payer, payerNetworkId: &zero}, count: 1},
		"one provider too many": {origin: &contractUsageOrigin{networkId: payer, payerNetworkId: &payer}, count: contractUsageAnswerMaxProviders + 1},
	} {
		if answer := newContractUsageAnswer(c.origin, slices.Repeat([]contractProviderUsage{provider}, c.count), nil); answer != nil {
			t.Errorf("%s: answered %+v", name, *answer)
		}
	}
	if answer := newContractUsageAnswer(&contractUsageOrigin{networkId: payer, payerNetworkId: &payer}, slices.Repeat([]contractProviderUsage{provider}, contractUsageAnswerMaxProviders), nil); answer == nil {
		t.Error("the most providers an answer holds have no answer")
	}
	// an open contract of a restored backup has neither its user nor a payer
	restored := newContractUsageAnswer(&contractUsageOrigin{}, []contractProviderUsage{provider}, nil)
	if restored == nil || *restored != (contractUsageAnswer{funding: contractUsageUnfunded}) {
		t.Errorf("a contract without its user's side is answered %+v", restored)
	}
}

// The answer stands beside the snapshot, never in it: validators and older
// releases refuse a snapshot with a field they do not know. A snapshot that
// carries what the close answers from stores exactly the published fields.
func TestContractUsageAnswerLeavesTheSnapshotUnchanged(t *testing.T) {
	id := contractPayoutTestId
	payer := id(101)
	snapshot, err := newContractUsageSnapshot(100, []ContractParticipant{{ClientId: id(2), NetworkId: id(102)}, {ClientId: id(3), NetworkId: payer}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.origin = &contractUsageOrigin{networkId: payer, payerNetworkId: &payer}
	after, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("the stored snapshot changed: %s, was %s", after, before)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(after, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 3 || fields["version"] == nil || fields["byte_count"] == nil || fields["providers"] == nil {
		t.Fatalf("the stored snapshot's fields are %s", after)
	}
	if _, err := decodeContractUsageSnapshot(after); err != nil {
		t.Fatal(err)
	}
}

// One synthetic contract as the epoch reader reads it.
type usageAnswerTestContract struct {
	row      stEpochUsageRow
	snapshot *contractUsageSnapshot
	parties  []server.Id
}

// The row with its answer and without its names, as a close that removes them
// leaves it. A payer that is not the origin stays when keepPayer says so.
func (self *usageAnswerTestContract) withoutNames(measurementNetworkIds map[server.Id]bool, keepPayer bool) *stEpochUsageRow {
	row := self.row
	value := newContractUsageAnswer(&contractUsageOrigin{networkId: *row.originNetworkId, payerNetworkId: row.payerNetworkId}, self.snapshot.Providers, measurementNetworkIds).encode()
	row.answer = &value
	if row.payerNetworkId != nil && !(keepPayer && *row.payerNetworkId != *row.originNetworkId) {
		row.payerNetworkId = &server.Id{}
	}
	row.originNetworkId = &server.Id{}
	return &row
}

// The networks and clients of the random epochs: few enough that payers,
// origins and hops often meet.
const (
	usageAnswerTestNetworks         = 9
	usageAnswerTestClientsByNetwork = 4
)

func usageAnswerTestNetwork(n int) server.Id { return contractPayoutTestId(byte(100 + n)) }

func randomUsageAnswerTestContract(t testing.TB, r *rand.Rand, index int) *usageAnswerTestContract {
	t.Helper()
	origin := usageAnswerTestNetwork(r.IntN(usageAnswerTestNetworks))
	participants := []ContractParticipant{}
	for _, client := range r.Perm(usageAnswerTestNetworks * usageAnswerTestClientsByNetwork)[:1+r.IntN(5)] {
		participants = append(participants, ContractParticipant{ClientId: contractPayoutTestId(byte(1 + client)), NetworkId: usageAnswerTestNetwork(client / usageAnswerTestClientsByNetwork)})
	}
	snapshot, err := newContractUsageSnapshot(ByteCount(r.IntN(5)*r.IntN(1_000_003)), participants)
	if err != nil {
		t.Fatal(err)
	}
	contract := &usageAnswerTestContract{snapshot: snapshot}
	createTime := stExtenderTestCreateTime
	contract.row = stEpochUsageRow{contractId: contractPayoutTestId(byte(index)), live: true, originNetworkId: &origin, createTime: &createTime}
	switch r.IntN(10) {
	case 0:
		// no balance funded it
	case 1:
		// a payer that is not the origin
		payer := usageAnswerTestNetwork(r.IntN(usageAnswerTestNetworks))
		contract.row.payerNetworkId = &payer
	default:
		payer := origin
		contract.row.payerNetworkId = &payer
	}
	for _, participant := range participants {
		if r.IntN(2) == 0 {
			contract.parties = append(contract.parties, participant.ClientId)
		}
	}
	return contract
}

// An epoch's result as bytes: every provider's usage in client id order, the
// pool with its parts and counts, and each client's pooled shares.
func usageAnswerTestResult(t testing.TB, reader *stEpochAmendedUsage, relay *stEpochRelayReader) string {
	t.Helper()
	usages, pool := reader.result()
	pooled := map[string]ByteCount{}
	for clientId, bytes := range pool.ClientIdPooledBytes {
		pooled[clientId.String()] = bytes
	}
	pool.ClientIdPooledBytes = nil
	relayed := map[string]ByteCount{}
	for clientId, bytes := range relay.relay.ClientIdRelayBytes {
		relayed[clientId.String()] = bytes
	}
	encoded, err := json.Marshal([]any{usages, pool, pooled, relayed, relay.relay.Contracts})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// Random epochs of contracts between own and other networks, with extender
// parties, platform endpoints, unfunded, measurement and third-party payers:
// read from the names, from names with answers, and from the answers alone,
// the result is the same bytes. While the names are there every answer says
// the same as they do.
func TestStEpochFromAnswersEqualsTheEpochFromNames(t *testing.T) {
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	// a fixed-size generator with a logged seed, so a failure can be run again
	r := rand.New(rand.NewPCG(seed, 25))
	amendment := StExtenderAmendment{FirstEpoch: 8, PlatformEndpoints: StPlatformEndpointSet{
		contractPayoutTestId(1): {{ClientId: contractPayoutTestId(1), NetworkId: usageAnswerTestNetwork(0), Kind: StPlatformEndpointTlsEdge, RegisterTime: stExtenderTestCreateTime.AddDate(0, 0, -1)}},
	}}
	measurement := map[server.Id]bool{usageAnswerTestNetwork(3): true}
	pooledContracts := uint64(0)
	for range 200 {
		named, both, answered := newStEpochAmendedUsage(8, amendment, measurement), newStEpochAmendedUsage(8, amendment, measurement), newStEpochAmendedUsage(8, amendment, measurement)
		namedRelay, bothRelay, answeredRelay := newStEpochRelayReader(8, amendment, measurement), newStEpochRelayReader(8, amendment, measurement), newStEpochRelayReader(8, amendment, measurement)
		for index := range 40 {
			contract := randomUsageAnswerTestContract(t, r, index)
			withoutNames := contract.withoutNames(measurement, true)
			withBoth := contract.row
			withBoth.answer = withoutNames.answer
			if contract.snapshot.ByteCount != 0 {
				if _, compared, err := stContractOriginOf(&withBoth, contract.snapshot, measurement); err != nil || compared != stUsageAnswerSame {
					t.Fatalf("contract %d: the answer compares %q with the names, %v", index, compared, err)
				}
			}
			platformPayerUnknown := false
			for _, provider := range contract.snapshot.Providers {
				platformPayerUnknown = platformPayerUnknown || amendment.PlatformEndpoints.holds(provider.ClientId, *contract.row.createTime)
			}
			if platformPayerUnknown {
				// a platform endpoint's share is pooled whatever its network, so
				// its close keeps the payer: TestStEpochCountsUnnamedPayersAsOne
				withoutNames.payerNetworkId = contract.row.payerNetworkId
			}
			for _, read := range []struct {
				reader *stEpochAmendedUsage
				relay  *stEpochRelayReader
				row    *stEpochUsageRow
			}{{named, namedRelay, &contract.row}, {both, bothRelay, &withBoth}, {answered, answeredRelay, withoutNames}} {
				if err := read.reader.add(read.row, contract.snapshot); err != nil {
					t.Fatalf("contract %d: %v", index, err)
				}
				if err := read.relay.add(read.row, contract.snapshot, contract.parties); err != nil {
					t.Fatalf("contract %d's relay: %v", index, err)
				}
			}
		}
		want := usageAnswerTestResult(t, named, namedRelay)
		if got := usageAnswerTestResult(t, both, bothRelay); got != want {
			t.Fatalf("names with answers give\n%s\nnames alone\n%s", got, want)
		}
		if got := usageAnswerTestResult(t, answered, answeredRelay); got != want {
			t.Fatalf("the answers alone give\n%s\nthe names\n%s", got, want)
		}
		pooledContracts += named.pool.Contracts
	}
	if pooledContracts == 0 {
		t.Fatal("no random contract had a pooled share")
	}
}

// The names decide while the row has them, whatever the answer says; a row
// without names is refused unless its answer can stand in for them.
func TestStContractOriginOfPrefersTheNames(t *testing.T) {
	id := contractPayoutTestId
	origin, other, provider := id(101), id(102), id(103)
	zero := server.Id{}
	snapshot, err := newContractUsageSnapshot(100, []ContractParticipant{{ClientId: id(1), NetworkId: origin}, {ClientId: id(2), NetworkId: provider}})
	if err != nil {
		t.Fatal(err)
	}
	answerOf := func(payer *server.Id) *int64 {
		value := newContractUsageAnswer(&contractUsageOrigin{networkId: origin, payerNetworkId: payer}, snapshot.Providers, nil).encode()
		return &value
	}
	damaged := int64(-1)
	for name, c := range map[string]struct {
		origin   *server.Id
		payer    *server.Id
		answer   *int64
		compared string
		refused  string
	}{
		"names and their answer":            {origin: &origin, payer: &origin, answer: answerOf(&origin), compared: stUsageAnswerSame},
		"names without an answer":           {origin: &origin, payer: &origin, compared: stUsageAnswerAbsent},
		"names and another payer's answer":  {origin: &origin, payer: &origin, answer: answerOf(nil), compared: stUsageAnswerDiffers},
		"names and another origin's answer": {origin: &other, payer: &other, answer: answerOf(&origin), compared: stUsageAnswerDiffers},
		"names and a damaged answer":        {origin: &origin, payer: &origin, answer: &damaged, compared: stUsageAnswerDiffers},
		"no names, an answer":               {origin: &zero, payer: &zero, answer: answerOf(&origin), compared: stUsageAnswerUsed},
		"no names, no answer":               {origin: &zero, payer: &zero, refused: "lost its usage origin"},
		"no names, a damaged answer":        {origin: &zero, payer: &zero, answer: &damaged, refused: "invalid contract usage answer"},
		"a legacy direction":                {payer: &origin, refused: "no usage origin"},
	} {
		row := &stEpochUsageRow{contractId: id(250), live: true, originNetworkId: c.origin, payerNetworkId: c.payer, answer: c.answer}
		read, compared, err := stContractOriginOf(row, snapshot, nil)
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%s: %v, want a refusal %q", name, err, c.refused)
			}
			continue
		}
		if err != nil || compared != c.compared {
			t.Errorf("%s: compares %q, %v, want %q", name, compared, err, c.compared)
			continue
		}
		wantOwn := []bool{true, false}
		if c.origin == &other {
			wantOwn = []bool{false, false}
		}
		if read.funding != contractUsageFunded || !slices.Equal(read.ownShares, wantOwn) {
			t.Errorf("%s: read as funding %d with own shares %v", name, read.funding, read.ownShares)
		}
	}
}

// A pooled share counts its payer among the epoch's distinct ones by the name
// its close kept. Payers that neither a row nor its answer names count as one
// between them: they never hold back the epoch, and their bytes are pooled as
// any others.
func TestStEpochCountsUnnamedPayersAsOne(t *testing.T) {
	id := contractPayoutTestId
	origin, payer := id(101), id(102)
	snapshot, err := newContractUsageSnapshot(100, []ContractParticipant{{ClientId: id(1), NetworkId: origin}})
	if err != nil {
		t.Fatal(err)
	}
	createTime := stExtenderTestCreateTime
	contract := &usageAnswerTestContract{snapshot: snapshot, row: stEpochUsageRow{contractId: id(250), live: true, originNetworkId: &origin, payerNetworkId: &payer, createTime: &createTime}}
	for _, c := range []struct {
		keepPayer []bool
		payers    uint64
	}{{[]bool{true}, 1}, {[]bool{true, true}, 1}, {[]bool{false}, 1}, {[]bool{false, false}, 1}, {[]bool{false, true, false}, 2}} {
		reader := newStEpochAmendedUsage(8, StExtenderAmendment{FirstEpoch: 8}, nil)
		for _, keepPayer := range c.keepPayer {
			if err := reader.add(contract.withoutNames(nil, keepPayer), snapshot); err != nil {
				t.Fatal(err)
			}
		}
		if _, pool := reader.result(); uint64(pool.Payers) != c.payers || pool.IntraNetwork != ByteCount(100*len(c.keepPayer)) || pool.Contracts != uint64(len(c.keepPayer)) {
			t.Fatalf("payers kept %v: pool %+v", c.keepPayer, pool)
		}
	}
}
