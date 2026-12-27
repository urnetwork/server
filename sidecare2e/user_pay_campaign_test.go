//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Follow one campaign lot from the redemption race through real billing.
// The only paid return goes through the signed fake Stripe event handler.
package sidecare2e

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/sidecart3"
)

const (
	userPayRoomHourly  = 300_000_000
	userPayRoomSeconds = 120
	userPayRoomDebit   = userPayRoomSeconds * userPayRoomHourly / 3600
)

// See the file's comment.
func runUserPayCampaign(ctx context.Context, run *userPayRun, world *computeLedgerStripeFixture, closing *caseClose) {
	t := world.t
	settings := DefaultWorldTeamSettings()
	settings.Name = "dana-pay-campaign"
	settings.OwnerDeviceCount, settings.ReposFirst = 2, true
	settings.OwnerDeviceSettings = world.configureStripeBuyer
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	note := closing.tierNote(ctx, t, team.WorldNetwork)
	device, second := team.Owner.Devices()[0], team.Owner.Devices()[1]
	cleo, err := world.NewPerson(ctx, "cleo-campaign")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, device, cleo.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, cleo, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, device, member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 1)
	if err != nil || len(devices) != 1 {
		t.Fatalf("Cleo's device: %v", err)
	}
	tagged, err := team.AddTagged(ctx, device, "ci", 1)
	if err != nil || len(tagged) != 1 {
		t.Fatalf("enroll the runner: %v", err)
	}
	for _, d := range []*sidecart3.T3Device{device, second, devices[0], tagged[0]} {
		world.awaitApiProjection(ctx, d)
	}
	owner, reader := world.client(device), world.client(second)
	limited, runner := world.client(devices[0]), world.client(tagged[0])
	networkId := sidecar.Id(team.NetworkId)
	computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: networkId})

	const amount = 5 * computeLedgerCredit
	code := world.promo(ctx, amount)
	other := world.promo(ctx, amount)
	for _, client := range []*sidecar.ComputeClient{limited, runner} {
		got, err := client.Redeem(ctx, code.Code)
		requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalMayNotBuy)
		if got != nil {
			t.Fatal("an unauthorized holder obtained a promotion")
		}
	}
	world.checkPromoCredit(ctx, owner, nil, 0)
	results := redeemComputePromoTogether(ctx, [2]string{code.Code, code.Code}, [2]*sidecar.ComputeClient{owner, reader})
	for _, result := range results {
		if result.err != nil || result.redemption == nil || !result.redemption.ExpireTime.Equal(world.clock.Now().Add(30*24*time.Hour)) {
			t.Fatalf("expected one thirty-day promotion: %+v, %v", result.redemption, result.err)
		}
	}
	promo := results[0].redemption
	if results[1].redemption.LotId != promo.LotId {
		t.Fatal("the retry created a second promotion lot")
	}
	run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
	_, err = limited.Redeem(ctx, other.Code)
	requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalMayNotBuy)
	_, err = reader.Redeem(ctx, other.Code)
	requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalRedeemedRecently)
	world.checkPromoCredit(ctx, reader, promo, amount)
	checkUserPaySearchTerms(ctx, world, device, reader, limited, runner)
	refuseUserPayPromoSearch(ctx, world, device)
	world.checkPromoCredit(ctx, owner, promo, amount)
	const modelDebit = computeLedgerCredit
	call := world.settleInference(ctx, device, modelDebit)
	world.book(ctx, networkId, 1)
	begin := world.clock.Now().UTC().Truncate(world.settings.EnclaveInterval).Add(world.settings.EnclaveInterval)
	world.clock.AdvanceTo(begin)
	enclaves := newPayEnclaves(world.computeLedgerWorld, device, userPayRoomHourly)
	room := enclaves.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
	key := enclaves.closeFirstSlot(ctx, room, userPayRoomSeconds*time.Second)
	world.book(ctx, networkId, 1)
	enclaves.meter(ctx)
	world.book(ctx, networkId, 0)
	const remainder = amount - modelDebit - userPayRoomDebit
	checkUserPayWallet(ctx, world, reader, remainder, remainder)
	const paid = 10 * computeLedgerCredit
	const debit = 2 * computeLedgerCredit
	intent, lot := world.purchase(ctx, owner, &sidecar.ComputeCheckoutArgs{Credits: 10})
	// Exercise the funding boundary below the separate terms gate.
	searchId := settleUserPaySearch(ctx, world, device, debit)
	world.book(ctx, networkId, 1)
	readUserPaySpend(ctx, t, reader, map[sidecar.Id]userPayCharge{
		call.OpKey: {kind: sidecar.ComputeChargeKindInference, member: device.MemberId, amount: modelDebit, units: sidecar.ComputeUnits{InputTokens: 100, OutputTokens: 20}},
		key:        {kind: sidecar.ComputeChargeKindEnclaveRun, member: device.MemberId, amount: userPayRoomDebit, units: sidecar.ComputeUnits{Seconds: userPayRoomSeconds}},
		searchId:   {kind: sidecar.ComputeChargeKindWebSearch, member: device.MemberId, amount: debit, units: sidecar.ComputeUnits{Searches: 1}},
	})
	checkUserPayWallet(ctx, world, reader, remainder+paid-debit, remainder)
	_, err = owner.Refund(ctx, promo.LotId)
	requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalNotRefundable)
	if world.stripe.RequestCount("POST /v1/refunds") != 0 {
		t.Fatal("a promotional refund reached the processor")
	}
	returnUserPayCredit(ctx, world, owner, reader, intent, lot.LotId, paid, paid-debit)
	checkUserPayWallet(ctx, world, reader, remainder, remainder)
	refuseUserPayPromoSearch(ctx, world, device)
	closing.expectWallets(ctx, t, &payWallet{
		network: team.WorldNetwork, credited: amount + paid, givenBack: paid - debit, files: []*caseRepoFile{note},
		kindSpent: map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: modelDebit, computemodel.ComputeChargeKindEnclaveRun: userPayRoomDebit,
			computemodel.ComputeChargeKindWebSearch: debit,
		},
		statements: []string{"repo_create(directory)", "sidecar_admit", "repo_create", "repo_grant", "member_admit", "sidecar_admit", "sidecar_admit"},
	})
}

func checkUserPayWallet(ctx context.Context, world *computeLedgerStripeFixture, reader *sidecar.ComputeClient, balance, promo int64) {
	world.t.Helper()
	view, err := reader.Balance(ctx)
	if err != nil || view == nil || view.AvailableNanoUsd != balance || view.BalanceNanoUsd != balance || view.HeldNanoUsd != 0 || view.PromoNanoUsd != promo {
		world.t.Fatalf("expected %d available including %d promotional and no holds: %+v, %v", balance, promo, view, err)
	}
}

func returnUserPayCredit(ctx context.Context, world *computeLedgerStripeFixture, owner, reader *sidecar.ComputeClient, intent string, lot sidecar.Id, paid, remaining int64) {
	t := world.t
	t.Helper()
	refund, err := owner.Refund(ctx, lot)
	if err != nil || refund == nil || refund.LotId != lot || refund.RefundedNanoUsd != remaining {
		t.Fatalf("return exactly the unspent credit: %+v, %v", refund, err)
	}
	deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
	replayed, err := reader.Refund(ctx, lot)
	if err != nil || replayed == nil || *replayed != *refund || world.stripe.RequestCount("POST /v1/refunds") != 1 {
		t.Fatalf("the replay changed the return: %+v, %v", replayed, err)
	}
	world.checkCharge(intent, paid, remaining)
}

func refuseUserPayPromoSearch(ctx context.Context, world *computeLedgerStripeFixture, device *sidecart3.T3Device) {
	t := world.t
	t.Helper()
	identity := device.Sidecar().Identity()
	requestId := sidecar.NewId()
	op, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, identity.NetworkId, requestId, 1, world.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	ledger := computeservice.NewComputeSearchLedger(world.env, world.settings)
	answer, err := ledger.Hold(ctx, &computeservice.ComputeSearchHoldRequest{
		NetworkId: identity.NetworkId, RequestId: requestId, Attempt: 1, OpKey: op, Minute: minute,
		MemberId: &device.MemberId, SidecarId: identity.SidecarId, CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: computeLedgerCredit,
	})
	if err != nil || answer == nil || answer.Admitted || answer.Finished || answer.Refusal == nil ||
		answer.Refusal.Code != computeservice.ComputeRefusalInsufficientQuota || answer.Refusal.Reason != string(computeledger.ComputeRefusalBalance) {
		t.Fatalf("expected a paid balance refusal for promotional credit: %+v, %v", answer, err)
	}
	if row, err := computemodel.ComputeOpGet(world.env, ctx, identity.NetworkId, op); row != nil || !errors.Is(err, computemodel.ErrComputeOpNotFound) {
		t.Fatalf("refused search left a chargeable operation: %+v, %v", row, err)
	}
}

// Publish only on the isolated hook build. The ordinary host must refuse an
// unpublished version and must not manufacture a customer's consent.
func checkUserPaySearchTerms(ctx context.Context, world *computeLedgerStripeFixture, device *sidecart3.T3Device, reader, member, runner *sidecar.ComputeClient) {
	t := world.t
	t.Helper()
	owner := world.client(device)
	networkId := device.Sidecar().Identity().NetworkId
	search := computeservice.NewComputeSearchLedger(world.env, world.settings)
	view, err := owner.Terms(ctx)
	if err != nil || view == nil || !view.MayAccept || view.SearchAccepted || view.SearchCurrent {
		t.Fatalf("the Owner's original search terms: %+v, %v", view, err)
	}
	if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || accepted {
		t.Fatalf("acceptance was present before the Owner acted: %t, %v", accepted, err)
	}
	if !userPayPublishedClause {
		// this build's own publication: none, or the release's text, which nobody here was shown
		version, refusal := int64(1), sidecar.ComputeRefusalTermsUnpublished
		stock := computemodel.ComputeTermsWebSearchClause()
		if (view.WebSearchClause == nil) != (stock == nil) {
			t.Fatal("the ordinary host doesn't publish this build's web search clause")
		}
		if stock != nil {
			if view.WebSearchClause.Version != stock.Version || view.WebSearchClause.Text != stock.Text {
				t.Fatal("the ordinary host publishes another web search clause than this build's")
			}
			version, refusal = stock.Version+1, sidecar.ComputeRefusalTermsChanged
		}
		_, err := owner.AcceptTerms(ctx, version)
		requireComputeRefusal(t, err, http.StatusConflict, refusal)
		if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || accepted {
			t.Fatalf("a clause that nobody was shown authorized search: %t, %v", accepted, err)
		}
		return
	}
	clause := view.WebSearchClause
	if clause == nil || clause.Version != 1 || clause.Text == "" {
		t.Fatal("missing the isolated search publication")
	}
	for _, client := range []*sidecar.ComputeClient{member, runner} {
		_, err := client.AcceptTerms(ctx, clause.Version)
		requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalRoleRequired)
	}
	if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || accepted {
		t.Fatalf("the wrong user authorized search: %t, %v", accepted, err)
	}
	if _, err := owner.AcceptTerms(ctx, clause.Version); err != nil {
		t.Fatal(err)
	}
	durable, err := reader.Terms(ctx)
	if err != nil || durable == nil || !durable.SearchAccepted || !durable.SearchCurrent {
		t.Fatalf("read the current agreement: %+v, %v", durable, err)
	}
	record := durable.AcceptedClause(sidecar.ComputeTermsClauseWebSearch)
	if record == nil || record.Version != clause.Version || record.MemberId != device.MemberId || !record.AcceptTime.Equal(world.clock.Now()) {
		t.Fatalf("wrong acceptance receipt: %+v", record)
	}
	if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || !accepted {
		t.Fatalf("the enrolled Owner's agreement is unavailable: %t, %v", accepted, err)
	}
}
