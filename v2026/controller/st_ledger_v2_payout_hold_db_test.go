package controller

// st_ledger_v2_payout_hold_db_test.go — the owner's payout holds through the
// settlement v2 build with the real database and object store, configured by
// st.yml text through the live loader: a network whose consent chain names an
// unauthorized wallet for one epoch, its rows and extender census rows held to
// pay_to, the root the validator approves, the retained resolutions, the
// records, the counted rows, builds without a hold on the epoch, which are
// byte-identical, and the refusals. Like the entry-point tests, these name no
// payout hold API, so on a tree without the holds they build and fail on their
// assertions.

import (
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/urfoundation/sn/v2026/amendment"
	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A network's consent chain, one generation per [coldkey seed, from epoch],
// each linked to the one before, as a network that changes its wallet signs it.
func payoutHoldNetworkChain(t testing.TB, consents *ledgerV2Consents, networkId server.Id, generations ...[2]uint64) {
	t.Helper()
	var previous [32]byte
	for index, generation := range generations {
		statement := protocol.NetworkWalletMappingStatement{Domain: consents.domain, UserId: [16]byte{1}, NetworkId: [16]byte(networkId), Coldkey: consents.public(t, uint32(generation[0])),
			Generation: uint64(index) + 1, PreviousHash: previous, Nonce: consents.nonce(), IssuedAt: consents.expiresAt - 120, ExpiresAt: consents.expiresAt,
			FromEpoch: generation[1], ThroughEpoch: generation[1] + 1000}
		if err := protocol.SignProspectiveNetworkWalletMapping(&statement, consents.boundary, consents.rootKey); err != nil {
			t.Fatal(err)
		}
		message, err := statement.Message()
		if err != nil {
			t.Fatal(err)
		}
		original := protocol.WalletMappingConsent{Message: message, Signature: consents.sign(t, uint32(generation[0]), message)}
		previous = consents.retain(t, ledgerV2ConsentNetwork, networkId.Bytes(), uint64(index)+1, message, original, statement.Nonce)
	}
}

// The testnet block holding a network's rows in epochs, paying payTo.
func payoutHoldBlock(t testing.TB, networkId server.Id, epochs string, payTo [32]byte, reason string) string {
	t.Helper()
	return "testnet-payout-holds:\n" + payoutHoldEntry(networkId.String(), epochs, payoutHoldSs58(t, payTo, ss58.BittensorPrefix), reason)
}

// The rows builds have counted as held for an epoch and kind.
func payoutHoldCounted(t testing.TB, epoch uint64, kind string) float64 {
	t.Helper()
	value, _ := payoutHoldMetric(t, "urnetwork_st_ledger_v2_payout_hold_rows_total", map[string]string{"epoch": fmt.Sprintf("%d", epoch), "kind": kind})
	return value
}

// The held-network fixture: network held's chain names its owner's wallet A
// from epoch 1, wallet B from epoch 2 (the unauthorized change) and A again
// from epoch 3; network other names C; network unmapped names none. Each of
// epochs 1 to 3 has one contract with held's two providers, other's and
// unmapped's. h is the hold's pay_to.
type payoutHoldFixture struct {
	*ledgerV2BuildFixture
	held, other, unmapped server.Id
	h1, h2, o1, u1        server.Id
	a, b, c, h            [32]byte
}

func newPayoutHoldFixture(t testing.TB) *payoutHoldFixture {
	t.Helper()
	f := &payoutHoldFixture{ledgerV2BuildFixture: newLedgerV2BuildFixture(t),
		held: server.NewId(), other: server.NewId(), unmapped: server.NewId(),
		h1: server.NewId(), h2: server.NewId(), o1: server.NewId(), u1: server.NewId()}
	payoutHoldNetworkChain(t, f.consents, f.held, [2]uint64{31, 1}, [2]uint64{32, 2}, [2]uint64{31, 3})
	f.consents.networkChain(t, f.other, 33, 1)
	f.consents.flush(t)
	f.a, f.b, f.c, f.h = f.consents.public(t, 31), f.consents.public(t, 32), f.consents.public(t, 33), f.consents.public(t, 34)
	for epoch := uint64(1); epoch <= 3; epoch++ {
		f.contract(ledgerV2BuildAuthority(epoch).StartTime.Add(time.Minute),
			ledgerV2BuildUsage{f.h1, f.held, 300}, ledgerV2BuildUsage{f.h2, f.held, 200}, ledgerV2BuildUsage{f.o1, f.other, 700}, ledgerV2BuildUsage{f.u1, f.unmapped, 100})
	}
	return f
}

// The first root, covering epochs 1 to 3, with epoch 2's odd funding.
func (self *payoutHoldFixture) input() *StLedgerV2BuildInput {
	return &StLedgerV2BuildInput{NoId: 1, Epoch: 3, Epochs: []*StLedgerV2CoveredEpoch{ledgerV2Covered(1, 1_200, nil), ledgerV2Covered(2, 1_000_003, nil), ledgerV2Covered(3, 2_400, nil)}}
}

func (self *payoutHoldFixture) amount(build *StLedgerV2Build, epoch uint64, coldkey [32]byte) uint64 {
	return ledgerV2Amounts(build.Amounts)[fmt.Sprintf("%d %x", epoch, coldkey[:4])]
}

// The defect: a network consent takes effect from its first epoch for good,
// so the root pays epoch 2's share of the held network's rows to wallet B,
// the unauthorized consent's. With the owner's hold on the network in epoch
// 2, those rows pay pay_to instead: B gets no account and nothing in any
// epoch, pay_to gets exactly the share B took, and every other coldkey's
// amounts and the total are unchanged. Epochs 1 and 3, outside the hold, pay
// A as before. The validator's audit approves the root, tight at the
// funding; the retained resolutions keep the consent chain's B; the build
// counts the two held rows, and a report-only read holds them without
// counting; and the recorded rows rebuild the root byte-identically once the
// hold is gone, so later roots keep paying pay_to.
func TestStLedgerV2BuilderPaysAHeldNetworksRowsToTheHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newPayoutHoldFixture(t)
		input := f.input()
		plain, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		// without a hold: the unauthorized consent takes epoch 2
		if f.amount(plain, 2, f.b) != 416_668 || f.amount(plain, 2, f.c) != 583_335 || f.amount(plain, 1, f.a) != 500 || f.amount(plain, 3, f.a) != 1_000 {
			t.Fatalf("plain amounts %v", ledgerV2Amounts(plain.Amounts))
		}

		payoutHoldStYml(t, f.cfg, payoutHoldBlock(t, f.held, "[2]", f.h, "test hold"))
		counted := payoutHoldCounted(t, 2, "provider")
		build, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		root := f.publish(input, build, 0)
		var zero [32]byte
		if got, want := f.rows(build.Epochs[1]), ledgerV2SortedRows(ledgerV2Row(f.h1, f.h, 300, false), ledgerV2Row(f.h2, f.h, 200, false),
			ledgerV2Row(f.o1, f.c, 700, false), ledgerV2Row(f.u1, zero, 100, false)); !reflect.DeepEqual(got, want) {
			t.Fatalf("epoch 2 rows %+v\nwant %+v", got, want)
		}
		for _, index := range []int{0, 2} {
			if got, want := f.rows(build.Epochs[index]), ledgerV2SortedRows(ledgerV2Row(f.h1, f.a, 300, false), ledgerV2Row(f.h2, f.a, 200, false),
				ledgerV2Row(f.o1, f.c, 700, false), ledgerV2Row(f.u1, zero, 100, false)); !reflect.DeepEqual(got, want) {
				t.Fatalf("epoch %d rows %+v\nwant %+v", build.Epochs[index].Epoch, got, want)
			}
		}
		want := ledgerV2Amounts(plain.Amounts)
		delete(want, fmt.Sprintf("2 %x", f.b[:4]))
		want[fmt.Sprintf("2 %x", f.h[:4])] = 416_668
		if got := ledgerV2Amounts(build.Amounts); !reflect.DeepEqual(got, want) {
			t.Fatalf("held amounts %v, want %v", got, want)
		}
		if want := ledgerV2SortedAccounts(ledgerV2Account(f.a, 1_500), ledgerV2Account(f.c, 700+583_335+1_400), ledgerV2Account(f.h, 416_668)); !reflect.DeepEqual(build.Accounts, want) {
			t.Fatalf("accounts %v\nwant %v", build.Accounts, want)
		}
		if root.Total.Uint64() != 1_200+1_000_003+2_400 {
			t.Fatalf("root %+v", root)
		}
		if result := f.audit(input, root, ledgerV2Heads{1: {}, 2: {}, 3: {}}); result.Check != ledger.CheckNone || result.Action() != ledger.ActionApprove {
			t.Fatalf("audit %s: %v", result.Check, result.Err)
		}
		for _, resolution := range model.GetStPayoutWalletResolutions(f.ctx, f.cfg.DeploymentKey(), 2, f.cfg.NoId) {
			if (resolution.ClientId == f.h1 || resolution.ClientId == f.h2) && resolution.Coldkey != f.b {
				t.Fatalf("epoch 2 resolution %+v does not keep the consent chain's wallet", resolution)
			}
		}
		if got := payoutHoldCounted(t, 2, "provider") - counted; got != 2 {
			t.Fatalf("the build counted %v held rows, want 2", got)
		}

		// a report-only read holds the same rows and counts none
		counted = payoutHoldCounted(t, 2, "provider")
		rows, _, _, err := stLedgerV2AmendedEpochRows(f.ctx, 2, model.StExtenderAmendment{}, nil, false, model.StEpochUsageSlices{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := rows, f.rows(build.Epochs[1]); !reflect.DeepEqual(got, want) {
			t.Fatalf("report-only rows %+v\nwant %+v", got, want)
		}
		if got := payoutHoldCounted(t, 2, "provider"); got != counted {
			t.Fatalf("a report-only read counted %v held rows", got-counted)
		}

		payoutHoldStYml(t, f.cfg, "testnet-payout-holds: []\n")
		records := model.GetStLedgerV2EpochRows(f.ctx, f.cfg.DeploymentKey(), 1, 1, 3)
		again := &StLedgerV2BuildInput{NoId: 1, Epoch: 3, Epochs: []*StLedgerV2CoveredEpoch{ledgerV2Covered(1, 1_200, records[1]), ledgerV2Covered(2, 1_000_003, records[2]), ledgerV2Covered(3, 2_400, records[3])}}
		rebuilt, err := stLedgerV2Builder{}.Build(f.ctx, again)
		if err != nil {
			t.Fatal(err)
		}
		if string(rebuilt.Header) != string(build.Header) || !reflect.DeepEqual(rebuilt.Accounts, build.Accounts) {
			t.Fatal("the recorded held rows were not rebuilt byte-identically")
		}
	})
}

// Only a hold that names the epoch and a network with paid rows moves
// anything: an absent block, an empty one, and holds that name another
// network, another epoch or a network without a wallet build the same root,
// byte for byte, while a hold on the epoch's held network moves its share.
func TestStLedgerV2BuilderWithoutAHoldOnTheEpochIsByteIdentical(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newPayoutHoldFixture(t)
		input := f.input()
		plain, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		for name, document := range map[string]string{
			"an empty block":    "testnet-payout-holds: []\n",
			"another network":   payoutHoldBlock(t, server.NewId(), "[1, 2, 3]", f.h, "another network"),
			"another epoch":     payoutHoldBlock(t, f.held, "[4]", f.h, "another epoch"),
			"an unpaid network": payoutHoldBlock(t, f.unmapped, "[1, 2, 3]", f.h, "a network without a wallet"),
		} {
			payoutHoldStYml(t, f.cfg, document)
			build, err := stLedgerV2Builder{}.Build(f.ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			if string(build.Header) != string(plain.Header) || !reflect.DeepEqual(build.Chunks, plain.Chunks) || !reflect.DeepEqual(build.Accounts, plain.Accounts) ||
				!reflect.DeepEqual(build.Amounts, plain.Amounts) {
				t.Fatalf("%s: the build is not byte-identical", name)
			}
		}

		payoutHoldStYml(t, f.cfg, payoutHoldBlock(t, f.held, "[2]", f.h, "the epoch's held network"))
		held, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if string(held.Header) == string(plain.Header) || f.amount(held, 2, f.h) != f.amount(plain, 2, f.b) || f.amount(held, 2, f.b) != 0 {
			t.Fatalf("a hold on the epoch's network moved nothing: %v", ledgerV2Amounts(held.Amounts))
		}
	})
}

// A malformed block refuses every epoch's new rows rather than pay the
// coldkey a hold was meant to keep from them: the build is refused, and so is
// the rows read, before the epoch's boundaries are read from the chain.
func TestStLedgerV2BuilderRefusesAMalformedPayoutHoldsBlock(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newPayoutHoldFixture(t)
		input := f.input()
		for name, document := range payoutHoldMalformedBlocks(t, f.held, f.h) {
			payoutHoldStYml(t, f.cfg, document)
			if build, err := (stLedgerV2Builder{}).Build(f.ctx, input); err == nil || !strings.Contains(err.Error(), "payout_holds is refused") {
				t.Fatalf("%s: the build was not refused: %v, %v", name, err, build != nil)
			}
			f.chain.authorityCalls = 0
			if rows, err := stLedgerV2NewEpochRows(f.ctx, 2); err == nil || !strings.Contains(err.Error(), "payout_holds is refused") || f.chain.authorityCalls != 0 {
				t.Fatalf("%s: the rows read %d rows, %d boundary reads: %v", name, len(rows), f.chain.authorityCalls, err)
			}
		}
	})
}

// Retains an extender record of client in network, active at address since
// created.
func payoutHoldExtender(f *ledgerV2BuildFixture, client server.Id, network server.Id, address string, created time.Time) {
	extenderId := server.NewId()
	model.Testing_CreateNetworkExtender(f.ctx, &model.NetworkExtender{
		ExtenderId: extenderId, NetworkId: network, ClientId: client, PublicKey: extenderId.Bytes(), CreateTime: created,
		TcpPort: 443, UdpPort: 443, DnsPort: 53, DnsTld: "ur.xyz.", CountryCode: "us", Active: true,
	}, []*model.NetworkExtenderAddress{{ExtenderId: extenderId, IpVersion: 4, Ip: netip.MustParseAddr(address), Carriers: []string{"tcp"}, ActivateTime: created, Active: true}})
}

// A builder fixture under the extender pool amendment from E_x = 2, whose
// census keys units with a test key.
func payoutHoldExtenderFixture(t testing.TB) *ledgerV2BuildFixture {
	t.Helper()
	f := newLedgerV2BuildFixture(t)
	settings := model.DefaultVerifySettings()
	settings.EgressHashKey = []byte("sn25 extender census test key")
	SetVerifySettings(settings)
	t.Cleanup(func() { SetVerifySettings(nil) })
	line, err := amendment.NewExtenders(f.cfg.ChainId, uint16(f.cfg.Netuid), f.cfg.NoId, 2).Line()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.cfg.Amendments.Encode([]string{line}); err != nil {
		t.Fatal(err)
	}
	return f
}

// From E_x = 2, a hold on the extender's network in epoch 2 moves its
// provider row and its census row, by the extender record's network, to
// pay_to: pay_to takes the whole of what the extender's coldkey took in
// epoch 2, its row's share and its pool share, while epoch 1, outside the
// hold, pays the extender's coldkey as before. The captured census keeps the
// selected coldkey, the published one names pay_to, the build counts the
// census row, and the validator's audit at E_x approves the root.
func TestStLedgerV2BuilderHoldsAHeldNetworksExtenderCensusRows(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := payoutHoldExtenderFixture(t)
		own, ext, receiver := server.NewId(), server.NewId(), server.NewId()
		ownNetwork, extNetwork, origin := server.NewId(), server.NewId(), server.NewId()
		f.consents.providerChain(t, own, ownNetwork, [2]uint64{11, 1})
		f.consents.providerChain(t, ext, extNetwork, [2]uint64{16, 1})
		f.consents.flush(t)
		ownKey, extKey, payTo := f.consents.public(t, 11), f.consents.public(t, 16), f.consents.public(t, 34)
		payoutHoldExtender(f, ext, extNetwork, "198.51.100.9", ledgerV2BuildTime(150))
		payoutHoldExtender(f, receiver, origin, "203.0.113.7", ledgerV2BuildTime(150))
		other := server.NewId()
		for _, authority := range []*StPayoutEpochAuthority{ledgerV2BuildAuthority(1), ledgerV2BuildAuthority(2)} {
			f.pooledContract(authority.StartTime.Add(time.Minute), origin, &origin, ledgerV2BuildUsage{receiver, origin, 500}, ledgerV2BuildUsage{ext, extNetwork, 500})
			f.pooledContract(authority.StartTime.Add(2*time.Minute), other, &other, ledgerV2BuildUsage{own, ownNetwork, 1000})
		}
		if outcome := stLedgerV2CaptureExtenderCensus(f.ctx, f.cfg, f.chain, 2); outcome.Status != model.StPublishStatusConfirmed {
			t.Fatalf("census capture %+v", outcome)
		}

		payoutHoldStYml(t, f.cfg, payoutHoldBlock(t, extNetwork, "[2]", payTo, "test hold"))
		counted := payoutHoldCounted(t, 2, "census")
		input := &StLedgerV2BuildInput{NoId: 1, Epoch: 2, Epochs: []*StLedgerV2CoveredEpoch{ledgerV2Covered(1, 1_500, nil), ledgerV2Covered(2, 2_000, nil)}}
		build, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		root := f.publish(input, build, 0)
		var zero [32]byte
		if got, want := f.rows(build.Epochs[0]), ledgerV2SortedRows(ledgerV2Row(own, ownKey, 1000, false), ledgerV2Row(ext, extKey, 500, false), ledgerV2Row(receiver, zero, 500, false)); !reflect.DeepEqual(got, want) {
			t.Fatalf("epoch 1 rows %+v\nwant %+v", got, want)
		}
		if got, want := f.rows(build.Epochs[1]), ledgerV2SortedRows(ledgerV2Row(own, ownKey, 1000, false), ledgerV2Row(ext, payTo, 500, false)); !reflect.DeepEqual(got, want) {
			t.Fatalf("epoch 2 rows %+v\nwant %+v", got, want)
		}
		// pay_to takes the extender's row and its pool share; its coldkey
		// keeps epoch 1
		want := map[string]uint64{fmt.Sprintf("1 %x", ownKey[:4]): 1000, fmt.Sprintf("1 %x", extKey[:4]): 500, fmt.Sprintf("2 %x", ownKey[:4]): 1000, fmt.Sprintf("2 %x", payTo[:4]): 1000}
		if got := ledgerV2Amounts(build.Amounts); !reflect.DeepEqual(got, want) {
			t.Fatalf("amounts %v, want %v", got, want)
		}
		header, err := ledger.DecodeHeader(build.Header)
		if err != nil {
			t.Fatal(err)
		}
		component := header.Epochs[1].Extenders
		if component == nil || len(component.Census) != 1 {
			t.Fatalf("epoch 2 extenders %+v", component)
		}
		published, err := GetStLedgerV2Object(f.ctx, component.Census[0].String())
		if err != nil {
			t.Fatal(err)
		}
		census, err := ledger.DecodeCensusChunks([][]byte{published})
		if err != nil {
			t.Fatal(err)
		}
		captured, err := stLedgerV2CapturedCensus(f.ctx, f.cfg, 2)
		if err != nil || len(captured) != len(census) {
			t.Fatalf("captured %d rows, published %d: %v", len(captured), len(census), err)
		}
		for i, row := range census {
			if server.Id(row.ClientID) != ext {
				continue
			}
			if !row.Eligible() || row.Coldkey != payTo || captured[i].Coldkey != extKey {
				t.Fatalf("the extender's census row %+v, captured %+v", row, captured[i])
			}
		}
		if got := payoutHoldCounted(t, 2, "census") - counted; got != 1 {
			t.Fatalf("the build counted %v held census rows, want 1", got)
		}
		if result := f.auditFrom(input, root, ledgerV2Heads{1: {}, 2: {}}, 2); result.Check != ledger.CheckNone || result.Action() != ledger.ActionApprove {
			t.Fatalf("audit from epoch 2: %s: %v", result.Check, result.Err)
		}
	})
}

// A census client with extender records in two held networks whose holds pay
// different coldkeys has no one coldkey to name, so the epoch's census, and
// with it the build, is refused rather than pay either wallet the client's
// share. A single hold on the client's network builds, and pays its share.
func TestStLedgerV2BuilderRefusesACensusClientHeldTwice(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := payoutHoldExtenderFixture(t)
		dual, receiver := server.NewId(), server.NewId()
		dualNetwork, secondNetwork, origin := server.NewId(), server.NewId(), server.NewId()
		f.consents.providerChain(t, dual, dualNetwork, [2]uint64{16, 1})
		f.consents.flush(t)
		payTo, secondPayTo := f.consents.public(t, 34), f.consents.public(t, 35)
		payoutHoldExtender(f, dual, dualNetwork, "198.51.100.9", ledgerV2BuildTime(150))
		payoutHoldExtender(f, dual, secondNetwork, "198.51.100.20", ledgerV2BuildTime(150))
		payoutHoldExtender(f, receiver, origin, "203.0.113.7", ledgerV2BuildTime(150))
		for _, authority := range []*StPayoutEpochAuthority{ledgerV2BuildAuthority(1), ledgerV2BuildAuthority(2)} {
			f.pooledContract(authority.StartTime.Add(time.Minute), origin, &origin, ledgerV2BuildUsage{receiver, origin, 500}, ledgerV2BuildUsage{dual, dualNetwork, 500})
		}
		if outcome := stLedgerV2CaptureExtenderCensus(f.ctx, f.cfg, f.chain, 2); outcome.Status != model.StPublishStatusConfirmed {
			t.Fatalf("census capture %+v", outcome)
		}
		input := &StLedgerV2BuildInput{NoId: 1, Epoch: 2, Epochs: []*StLedgerV2CoveredEpoch{ledgerV2Covered(1, 500, nil), ledgerV2Covered(2, 1_000, nil)}}

		payoutHoldStYml(t, f.cfg, "testnet-payout-holds:\n"+payoutHoldEntry(dualNetwork.String(), "[2]", payoutHoldSs58(t, payTo, ss58.BittensorPrefix), "first")+
			payoutHoldEntry(secondNetwork.String(), "[2]", payoutHoldSs58(t, secondPayTo, ss58.BittensorPrefix), "second"))
		if build, err := (stLedgerV2Builder{}).Build(f.ctx, input); err == nil || !strings.Contains(err.Error(), "pay different coldkeys") {
			t.Fatalf("a census client held twice was built: %v, %v", err, build != nil)
		}

		payoutHoldStYml(t, f.cfg, payoutHoldBlock(t, dualNetwork, "[2]", payTo, "one hold"))
		build, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if got := ledgerV2Amounts(build.Amounts)[fmt.Sprintf("2 %x", payTo[:4])]; got != 1_000 {
			t.Fatalf("one hold: amounts %v", ledgerV2Amounts(build.Amounts))
		}
	})
}
