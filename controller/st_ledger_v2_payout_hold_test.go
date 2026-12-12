package controller

// st_ledger_v2_payout_hold_test.go — the owner's payout holds without a
// database: st.yml's payout_holds block as the live loader reads it, the
// rows and census rows a hold moves, and the root over held rows, which the
// validator's audit approves with every other share unchanged.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/holiman/uint256"
	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/ledger"
	"github.com/urfoundation/sn/protocol"
	"github.com/urfoundation/sn/ss58"

	"github.com/urnetwork/server"
)

// A coldkey whose bytes are all b, and its ss58 address.
func payoutHoldColdkey(b byte) [32]byte {
	var coldkey [32]byte
	for i := range coldkey {
		coldkey[i] = b
	}
	return coldkey
}

func payoutHoldSs58(t testing.TB, coldkey [32]byte, prefix uint16) string {
	t.Helper()
	address, err := ss58.Encode(coldkey, prefix)
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// A payout_holds entry as st.yml writes it.
func payoutHoldEntry(networkId string, epochs string, payTo string, reason string) string {
	return fmt.Sprintf("  - network_id: %q\n    epochs: %s\n    pay_to: %q\n    reason: %q\n", networkId, epochs, payTo, reason)
}

// The block is read as the live loader reads st.yml: absent and empty hold
// nothing; each entry holds its network in each epoch it names, paying its
// pay_to; the testnet profile reads only testnet-payout-holds. Any malformed
// entry refuses the whole block, so no entry is ever dropped.
func TestStLedgerV2PayoutHoldsParse(t *testing.T) {
	held, other := server.NewId(), server.NewId()
	payTo := payoutHoldColdkey(0xa1)
	address := payoutHoldSs58(t, payTo, ss58.BittensorPrefix)

	for _, document := range []string{"enabled: false\n", "enabled: false\npayout_holds: []\n"} {
		holds, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, document))
		if err != nil || holds.covers(9) || holds.at(held, 9) != nil || len(holds.list()) != 0 {
			t.Fatalf("%q holds %+v, %v", document, holds, err)
		}
	}

	cfg := stAmendmentTestConfig(t, "enabled: false\npayout_holds:\n"+
		payoutHoldEntry(held.String(), "[11, 9]", " "+address+" ", "security inbox 72")+
		payoutHoldEntry(other.String(), "[9]", fmt.Sprintf("0x%x", payTo), "another"))
	holds, err := stLedgerV2PayoutHolds(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !holds.covers(9) || !holds.covers(11) || holds.covers(10) || holds.at(held, 10) != nil || holds.at(server.NewId(), 9) != nil {
		t.Fatalf("holds %+v", holds)
	}
	if hold := holds.at(held, 11); hold == nil || hold.PayTo != payTo || hold.Reason != "security inbox 72" || hold.PayToSs58() != address {
		t.Fatalf("hold %+v", hold)
	}
	// the hex form the database keeps names the same coldkey
	if hold := holds.at(other, 9); hold == nil || hold.PayTo != payTo || hold.PayToSs58() != address {
		t.Fatalf("hex hold %+v", hold)
	}
	listed, err := StLedgerV2PayoutHolds(cfg)
	if err != nil || len(listed) != 3 {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	for i := 1; i < len(listed); i++ {
		if c := listed[i-1].NetworkId.Cmp(listed[i].NetworkId); 0 < c || (c == 0 && listed[i].Epoch <= listed[i-1].Epoch) {
			t.Fatalf("not in network then epoch order: %+v", listed)
		}
	}

	var file stVaultFile
	if err := yaml.Unmarshal([]byte("payout_holds:\n"+payoutHoldEntry(held.String(), "[9]", address, "mainnet")+"testnet-payout-holds:\n"+payoutHoldEntry(other.String(), "[3]", address, "testnet")), &file); err != nil {
		t.Fatal(err)
	}
	testnet, err := stConfigForProfile("testnet", file, []string{"http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if holds, err := stLedgerV2PayoutHolds(testnet); err != nil || holds.at(other, 3) == nil || holds.covers(9) {
		t.Fatalf("testnet reads %+v, %v", holds, err)
	}

	zero := payoutHoldSs58(t, [32]byte{}, ss58.BittensorPrefix)
	polkadot := payoutHoldSs58(t, payTo, 0)
	for name, block := range map[string]string{
		"a mapping":            "payout_holds:\n  network_id: " + held.String() + "\n",
		"a bad network id":     "payout_holds:\n" + payoutHoldEntry("not-a-network", "[9]", address, "r"),
		"the zero network id":  "payout_holds:\n" + payoutHoldEntry(server.Id{}.String(), "[9]", address, "r"),
		"no epochs":            "payout_holds:\n" + payoutHoldEntry(held.String(), "[]", address, "r"),
		"a scalar epoch":       "payout_holds:\n" + payoutHoldEntry(held.String(), "9", address, "r"),
		"epoch 0":              "payout_holds:\n" + payoutHoldEntry(held.String(), "[0]", address, "r"),
		"an epoch held twice":  "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", address, "r") + payoutHoldEntry(held.String(), "[10, 9]", address, "r"),
		"no pay_to":            "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", "", "r"),
		"a pay_to typo":        "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", address[:len(address)-1]+"x", "r"),
		"another ss58 network": "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", polkadot, "r"),
		"the zero coldkey":     "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", zero, "r"),
		"the zero hex coldkey": "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", "0x"+strings.Repeat("00", 32), "r"),
		"short hex":            "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", fmt.Sprintf("0x%x", payTo[:31]), "r"),
		"not hex":              "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", "0x"+strings.Repeat("zz", 32), "r"),
		"no reason":            "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", address, " "),
		"two lines of reason":  "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", address, "one\ntwo"),
		"a long reason":        "payout_holds:\n" + payoutHoldEntry(held.String(), "[9]", address, strings.Repeat("r", stPayoutHoldReasonMaxLength+1)),
		"a misspelled pay_to":  "payout_holds:\n  - network_id: " + held.String() + "\n    epochs: [9]\n    payto: " + address + "\n    reason: r\n",
	} {
		holds, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, "enabled: false\n"+block))
		if !errors.Is(err, ErrStLedgerV2PayoutHoldsRefused) || holds != nil {
			t.Fatalf("%s: holds %+v, %v", name, holds, err)
		}
		if _, err := StLedgerV2PayoutHolds(stAmendmentTestConfig(t, "enabled: false\n"+block)); !errors.Is(err, ErrStLedgerV2PayoutHoldsRefused) {
			t.Fatalf("%s: listed %v", name, err)
		}
	}
}

// A hold on network N in epoch 9: N's rows that have a coldkey pay the hold's
// pay_to, keeping their usage and head flags; N's row without a coldkey stays
// unpaid; every other row, of another network, of no known network, or one
// that already names pay_to, is unchanged. Another epoch, and no holds,
// change nothing.
func TestStLedgerV2HoldRowsMovesOnlyTheHeldNetworksPaidRows(t *testing.T) {
	held, other := server.NewId(), server.NewId()
	selected, payTo, otherKey := payoutHoldColdkey(0xb0), payoutHoldColdkey(0xa1), payoutHoldColdkey(0xc0)
	holds, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, "enabled: false\npayout_holds:\n"+
		payoutHoldEntry(held.String(), "[9]", payoutHoldSs58(t, payTo, ss58.BittensorPrefix), "test")))
	if err != nil {
		t.Fatal(err)
	}
	clients := make([]server.Id, 6)
	for i := range clients {
		clients[i] = server.NewId()
	}
	slices.SortFunc(clients, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	networkIds := map[server.Id]server.Id{clients[0]: held, clients[1]: held, clients[2]: held, clients[3]: other, clients[4]: other}
	var zero [32]byte
	rows := []protocol.LedgerUsageRow{
		ledgerV2Row(clients[0], selected, 300, false),
		ledgerV2Row(clients[1], selected, 50, true),
		ledgerV2Row(clients[2], zero, 20, false),
		ledgerV2Row(clients[3], otherKey, 700, false),
		ledgerV2Row(clients[4], payTo, 5, false),
		// a row whose client's network is unknown keeps its coldkey
		ledgerV2Row(clients[5], selected, 1, false),
	}
	original := slices.Clone(rows)

	for _, epoch := range []uint64{8, 10} {
		if tallies := stLedgerV2HoldRows(epoch, holds, networkIds, rows); tallies != nil || !reflect.DeepEqual(rows, original) {
			t.Fatalf("epoch %d moved rows: %+v", epoch, tallies)
		}
	}
	empty, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, "enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if tallies := stLedgerV2HoldRows(9, empty, networkIds, rows); tallies != nil || !reflect.DeepEqual(rows, original) {
		t.Fatalf("no holds moved rows: %+v", tallies)
	}

	tallies := stLedgerV2HoldRows(9, holds, networkIds, rows)
	want := slices.Clone(original)
	want[0].Coldkey, want[1].Coldkey = payTo, payTo
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows %+v\nwant %+v", rows, want)
	}
	if ledger.EligibleUsage(rows) != ledger.EligibleUsage(original) {
		t.Fatal("the eligible usage moved")
	}
	if len(tallies) != 1 {
		t.Fatalf("tallies %+v", tallies)
	}
	tally := tallies[0]
	if tally.hold.NetworkId != held || tally.rows != 2 || tally.bytes != 350 || tally.eligibleBytes != 300 || tally.unpaidRows != 1 || tally.payToRows != 1 ||
		!reflect.DeepEqual(tally.replaced, map[[32]byte]bool{selected: true}) || tally.replacedSs58() != payoutHoldSs58(t, selected, ss58.BittensorPrefix) {
		t.Fatalf("tally %+v", tally)
	}
}

// A valid census row: active with a unit, or inactive without one.
func payoutHoldCensusRow(extenderId server.Id, clientId server.Id, coldkey [32]byte, unit byte) ledger.CensusRow {
	row := ledger.CensusRow{ExtenderID: [16]byte(extenderId), ClientID: [16]byte(clientId), Coldkey: coldkey}
	if unit != 0 {
		row.Flags, row.Family, row.Unit[0] = ledger.CensusActive, ledger.UnitIPv4, unit
	}
	return row
}

// A hold reaches the held network's census rows by their extender records'
// network: every row of a client with such a row pays pay_to, so a client's
// rows still name one coldkey, a row without a coldkey keeps none, and the
// rows of other networks and the captured census are unchanged. A client in
// two held networks paying different coldkeys is refused.
func TestStLedgerV2HoldCensusRowsMovesTheHeldNetworksClients(t *testing.T) {
	held, other, second := server.NewId(), server.NewId(), server.NewId()
	selected, payTo, otherKey := payoutHoldColdkey(0xb0), payoutHoldColdkey(0xa1), payoutHoldColdkey(0xc0)
	address := payoutHoldSs58(t, payTo, ss58.BittensorPrefix)
	holds, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, "enabled: false\npayout_holds:\n"+payoutHoldEntry(held.String(), "[9]", address, "test")))
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]server.Id, 7)
	for i := range ids {
		ids[i] = server.NewId()
	}
	slices.SortFunc(ids, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	// clients ids[0..2], extenders ids[3..6], in sort order within a client
	var zero [32]byte
	census := []ledger.CensusRow{
		payoutHoldCensusRow(ids[3], ids[0], selected, 1),
		// the same client's other record, of no known network
		payoutHoldCensusRow(ids[4], ids[0], selected, 0),
		payoutHoldCensusRow(ids[5], ids[1], zero, 2),
		payoutHoldCensusRow(ids[6], ids[2], otherKey, 3),
	}
	if err := ledger.CheckCensusRows(census); err != nil {
		t.Fatal(err)
	}
	original := slices.Clone(census)
	extenderNetworkIds := map[server.Id]server.Id{ids[3]: held, ids[5]: held, ids[6]: other}

	if got, tallies, err := stLedgerV2HoldCensusRows(10, holds, extenderNetworkIds, census); err != nil || tallies != nil || !reflect.DeepEqual(got, original) {
		t.Fatalf("epoch 10: %+v %+v %v", got, tallies, err)
	}
	got, tallies, err := stLedgerV2HoldCensusRows(9, holds, extenderNetworkIds, census)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(original)
	want[0].Coldkey, want[1].Coldkey = payTo, payTo
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(census, original) {
		t.Fatalf("census %+v\nwant %+v\ncaptured %+v", got, want, census)
	}
	if err := ledger.CheckCensusRows(got); err != nil {
		t.Fatal(err)
	}
	if len(tallies) != 1 || tallies[0].rows != 2 || tallies[0].unpaidRows != 1 || !reflect.DeepEqual(tallies[0].replaced, map[[32]byte]bool{selected: true}) {
		t.Fatalf("tallies %+v", tallies)
	}

	twice, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, "enabled: false\npayout_holds:\n"+payoutHoldEntry(held.String(), "[9]", address, "a")+
		payoutHoldEntry(second.String(), "[9]", payoutHoldSs58(t, otherKey, ss58.BittensorPrefix), "b")))
	if err != nil {
		t.Fatal(err)
	}
	extenderNetworkIds[ids[4]] = second
	if _, _, err := stLedgerV2HoldCensusRows(9, twice, extenderNetworkIds, census); err == nil || !strings.Contains(err.Error(), "pay different coldkeys") {
		t.Fatalf("a client in two held networks: %v", err)
	}
}

// Builds and audits the first root of a pool over one epoch's rows, as the
// validator would approve it.
func payoutHoldRoot(t *testing.T, rows []protocol.LedgerUsageRow, funding uint64) (*ledger.Ledger, *ledger.Result) {
	t.Helper()
	ctx := context.Background()
	funded := *uint256.NewInt(funding)
	built, err := ledger.Build(ctx, ledger.BuildInput{NoID: 1, Epoch: 9, FirstEpoch: 9, Epochs: []ledger.EpochInput{{Epoch: 9, Rows: rows}},
		FundedThrough: map[uint64]uint256.Int{9: funded}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := ledger.Verify(ctx, ledger.VerifyInput{NoID: 1, FirstEpoch: 9, Seq: 1, Pending: built.Commit, FundedThrough: map[uint64]uint256.Int{9: funded},
		Fetcher: built.Objects, Custody: ledger.NewMemoryCustody(), Heads: ledgerV2Heads{9: {}}, MaxFetchBytes: ledger.DefaultMaxFetchBytes})
	if err != nil {
		t.Fatal(err)
	}
	return built, result
}

// Each account's cumulative by coldkey.
func payoutHoldAccounts(built *ledger.Ledger) map[[32]byte]uint64 {
	accounts := map[[32]byte]uint64{}
	for _, account := range built.Accounts {
		accounts[account.Coldkey] = account.Cumulative.Uint64()
	}
	return accounts
}

// The root over held rows: the held network's share, which its selected
// coldkey would have taken, goes whole to pay_to, which has no account
// without the hold; the selected coldkey gets no account; every other
// coldkey's share and the total are the same; and the validator's audit
// approves the root, tight at the epoch's funding. With no hold naming the
// epoch the root is byte-identical to the root without holds.
func TestStLedgerV2PayoutHoldRootStaysTightAndKeepsOtherShares(t *testing.T) {
	held, other := server.NewId(), server.NewId()
	selected, payTo, otherKey := payoutHoldColdkey(0xb0), payoutHoldColdkey(0xa1), payoutHoldColdkey(0xc0)
	clients := []server.Id{server.NewId(), server.NewId(), server.NewId(), server.NewId()}
	slices.SortFunc(clients, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	networkIds := map[server.Id]server.Id{clients[0]: held, clients[1]: held, clients[2]: other}
	var zero [32]byte
	// usage 500 held, 700 other: the odd funding leaves one rao to the larger
	// remainder, the held network's
	plain := []protocol.LedgerUsageRow{
		ledgerV2Row(clients[0], selected, 300, false),
		ledgerV2Row(clients[1], selected, 200, false),
		ledgerV2Row(clients[2], otherKey, 700, false),
		ledgerV2Row(clients[3], zero, 100, false),
	}
	const funding = 1_000_003
	plainRoot, plainResult := payoutHoldRoot(t, plain, funding)
	if plainResult.Action() != ledger.ActionApprove {
		t.Fatalf("plain audit %s: %v", plainResult.Check, plainResult.Err)
	}
	if want := map[[32]byte]uint64{selected: 416_668, otherKey: 583_335}; !reflect.DeepEqual(payoutHoldAccounts(plainRoot), want) {
		t.Fatalf("plain accounts %v", payoutHoldAccounts(plainRoot))
	}

	document := "enabled: false\npayout_holds:\n" + payoutHoldEntry(held.String(), "[9]", payoutHoldSs58(t, payTo, ss58.BittensorPrefix), "test")
	holds, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, document))
	if err != nil {
		t.Fatal(err)
	}
	rows := slices.Clone(plain)
	stLedgerV2HoldRows(9, holds, networkIds, rows)
	heldRoot, heldResult := payoutHoldRoot(t, rows, funding)
	if heldResult.Check != ledger.CheckNone || heldResult.Action() != ledger.ActionApprove {
		t.Fatalf("held audit %s: %v", heldResult.Check, heldResult.Err)
	}
	if want := map[[32]byte]uint64{payTo: 416_668, otherKey: 583_335}; !reflect.DeepEqual(payoutHoldAccounts(heldRoot), want) {
		t.Fatalf("held accounts %v", payoutHoldAccounts(heldRoot))
	}
	if !heldRoot.Commit.Total.Eq(&plainRoot.Commit.Total) || heldRoot.Commit.Total.Uint64() != funding || heldRoot.Commit.LeafCount != plainRoot.Commit.LeafCount {
		t.Fatalf("held commit %+v, plain %+v", heldRoot.Commit, plainRoot.Commit)
	}

	for _, document := range []string{
		"enabled: false\n",
		"enabled: false\npayout_holds: []\n",
		"enabled: false\npayout_holds:\n" + payoutHoldEntry(held.String(), "[10]", payoutHoldSs58(t, payTo, ss58.BittensorPrefix), "another epoch"),
		"enabled: false\npayout_holds:\n" + payoutHoldEntry(server.NewId().String(), "[9]", payoutHoldSs58(t, payTo, ss58.BittensorPrefix), "another network"),
	} {
		holds, err := stLedgerV2PayoutHolds(stAmendmentTestConfig(t, document))
		if err != nil {
			t.Fatal(err)
		}
		rows := slices.Clone(plain)
		stLedgerV2HoldRows(9, holds, networkIds, rows)
		root, _ := payoutHoldRoot(t, rows, funding)
		if string(root.Header) != string(plainRoot.Header) || root.Commit != plainRoot.Commit {
			t.Fatalf("%q: the root is not byte-identical", document)
		}
	}
}
