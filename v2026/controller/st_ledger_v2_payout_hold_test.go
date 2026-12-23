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

	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
)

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

	for name, document := range payoutHoldMalformedBlocks(t, held, payTo) {
		cfg := ledgerV2TestConfig()
		payoutHoldStYml(t, cfg, document)
		holds, err := stLedgerV2PayoutHolds(cfg)
		if !errors.Is(err, ErrStLedgerV2PayoutHoldsRefused) || holds != nil {
			t.Fatalf("%s: holds %+v, %v", name, holds, err)
		}
		if _, err := StLedgerV2PayoutHolds(cfg); !errors.Is(err, ErrStLedgerV2PayoutHoldsRefused) {
			t.Fatalf("%s: listed %v", name, err)
		}
	}
}

// A hold names its own end once (sn EPOCH-CLOSE-AUTONOMY.md A9). Before, every
// held epoch had to be listed, so a hold that continued needed a vault edit
// each epoch, and one forgotten lapsed. Now from_epoch alone holds every epoch
// from it until the entry is removed, and with through_epoch the hold lapses by
// itself after it; the listed form reads exactly as before, alone or beside a
// range; two entries of a network may not hold a common epoch; an entry in the
// listed form alone still ignores a key it does not know.
func TestStLedgerV2PayoutHoldRangesLastOrLapseWithNoEdit(t *testing.T) {
	open, bounded, listed := server.NewId(), server.NewId(), server.NewId()
	payTo := payoutHoldColdkey(0xa1)
	address := payoutHoldSs58(t, payTo, ss58.BittensorPrefix)
	cfg := stAmendmentTestConfig(t, "enabled: false\npayout_holds:\n"+
		payoutHoldRange(open.String(), "from_epoch: 9", address, "open")+
		payoutHoldRange(bounded.String(), "from_epoch: 9\n    through_epoch: 11", address, "bounded")+
		// the listed form alone still ignores a key it does not know, even one
		// that names an epoch, as it always has
		payoutHoldRange(listed.String(), "epochs: [7, 9]\n    ticket: 72\n    until_epoch: 9", address, "listed")+
		// a listed hold continued with a range in the same entry
		payoutHoldRange(listed.String(), "epochs: [12]\n    from_epoch: 14", address, "continued"))
	holds, err := stLedgerV2PayoutHolds(cfg)
	if err != nil {
		t.Fatal(err)
	}
	held := func(networkId server.Id, epochs ...uint64) []uint64 {
		out := []uint64{}
		for _, epoch := range epochs {
			if hold := holds.at(networkId, epoch); hold != nil {
				if hold.PayTo != payTo || hold.Epoch != epoch || hold.NetworkId != networkId {
					t.Fatalf("hold %+v", hold)
				}
				out = append(out, epoch)
			}
		}
		return out
	}
	epochs := []uint64{6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 1_000}
	if got := held(open, epochs...); !slices.Equal(got, []uint64{9, 10, 11, 12, 13, 14, 15, 1_000}) {
		t.Fatalf("from_epoch 9 holds %v", got)
	}
	if got := held(bounded, epochs...); !slices.Equal(got, []uint64{9, 10, 11}) {
		t.Fatalf("epochs 9 through 11 hold %v", got)
	}
	if got := held(listed, epochs...); !slices.Equal(got, []uint64{7, 9, 12, 14, 15, 1_000}) {
		t.Fatalf("the listed and continued hold %v", got)
	}
	if !holds.covers(1_000) || holds.covers(6) || holds.covers(8) {
		t.Fatalf("covers 1000 %t, 6 %t, 8 %t", holds.covers(1_000), holds.covers(6), holds.covers(8))
	}
	if got := holds.networks(10); len(got) != 2 || !slices.Contains(got, open) || !slices.Contains(got, bounded) {
		t.Fatalf("networks held in 10: %v", got)
	}
	if got := holds.heldNetworks(); len(got) != 3 {
		t.Fatalf("held networks %v", got)
	}
	rules, err := StLedgerV2PayoutHoldRules(cfg)
	if err != nil || len(rules) != 4 {
		t.Fatalf("rules %+v, %v", rules, err)
	}
	described := map[string]string{}
	for _, rule := range rules {
		ends := "no end"
		if rule.Ends {
			ends = fmt.Sprintf("lapses after %d", rule.LastEpoch)
		}
		described[rule.Reason] = fmt.Sprintf("%s from %d, %s", rule.Epochs, rule.FirstEpoch, ends)
	}
	want := map[string]string{
		"open":      "every epoch from 9 until the entry is removed from 9, no end",
		"bounded":   "epochs 9 through 11 from 9, lapses after 11",
		"listed":    "epochs 7, 9 from 7, lapses after 9",
		"continued": "epochs 12 and every epoch from 14 until the entry is removed from 12, no end",
	}
	if !reflect.DeepEqual(described, want) {
		t.Fatalf("rules %v, want %v", described, want)
	}
	// the per-epoch list lists a hold with no end through its first epoch
	listedHolds, err := StLedgerV2PayoutHolds(cfg)
	if err != nil {
		t.Fatal(err)
	}
	count := map[server.Id]int{}
	for _, hold := range listedHolds {
		count[hold.NetworkId]++
	}
	if count[open] != 1 || count[bounded] != 3 || count[listed] != 4 {
		t.Fatalf("listed %v", count)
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
