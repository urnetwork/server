//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// One Team wallet keeps purchased and promotional credit distinct through
// holder refusals, synthetic inference spend and an attended private refund.
package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// A tagged runner and a scoped Team OAuth client cannot use the Owner's code.
// The Owner's second device reads both lots and both charges after a refund.
func TestE2eUserPay2MockCampaignRefundProvenance(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newPayStripeClose(t, "PAY-2")
	requireLoopbackOnly(t, "the campaign and refund fixture")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		settings := DefaultWorldTeamSettings()
		settings.Name = "pay2-campaign-refund"
		settings.OwnerDeviceCount, settings.ReposFirst = 2, true
		settings.OwnerDeviceSettings = world.configureStripeBuyer
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("enroll the billing Team: %v", err)
		}
		note := closing.tierNote(ctx, t, team.WorldNetwork)
		device, readerDevice := team.Owner.Devices()[0], team.Owner.Devices()[1]
		if device.Sidecar().Identity().SidecarId == readerDevice.Sidecar().Identity().SidecarId {
			t.Fatal("the billing reader needs a separate enrolled device")
		}
		tagged, err := team.AddTagged(ctx, device, "ci", 1)
		if err != nil || len(tagged) != 1 {
			t.Fatalf("enroll the Team's tagged runner: %v", err)
		}
		world.awaitApiProjection(ctx, tagged[0])
		owner, reader, runner := world.client(device), world.client(readerDevice), world.client(tagged[0])
		networkId := sidecar.Id(team.NetworkId)
		computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: networkId})

		// The scoped credential is issued by the public OAuth flow. Its audit
		// read proves that it has a working scope on this Team.
		const scope = model.ApiKeyScopeLogsRead
		api := world.T3().Api()
		status, body, err := api.Call(ctx, http.MethodPost, "/network/oauth-clients", team.Owner.Root, &model.CreateNetworkOauthClientArgs{
			Scopes: []string{scope},
		})
		var created model.CreateNetworkOauthClientResult
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &created) != nil || created.Error != nil ||
			created.OauthClientId == nil || created.ClientId == "" || created.ClientSecret == "" || !slices.Equal(created.Scopes, []string{scope}) {
			t.Fatalf("create the logs-scoped Team OAuth client: HTTP %d", status)
		}
		defer installUserCiOauthSigner(t)()
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {scope}}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(device.Settings.AuthUrl, "/")+"/oauth/token", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal("create the Team OAuth exchange request")
		}
		request.SetBasicAuth(created.ClientId, created.ClientSecret)
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, err := api.Transport().RoundTrip(request)
		if err != nil {
			t.Fatal("exchange the Team OAuth credentials through the private issuer")
		}
		var token oauth.TokenResponse
		decodeErr := json.NewDecoder(response.Body).Decode(&token)
		response.Body.Close()
		if response.StatusCode != http.StatusOK || decodeErr != nil || token.AccessToken == "" ||
			token.TokenType != "Bearer" || token.Scope != scope || token.RefreshToken != "" {
			t.Fatalf("the grant did not issue the requested scoped token: HTTP %d", response.StatusCode)
		}
		claims, err := oauth.VerifyOauthClientToken(token.AccessToken)
		if err != nil || claims == nil || claims.NetworkId != team.NetworkId || claims.MemberId != server.Id(team.Owner.MemberId) ||
			claims.OauthClientId != *created.OauthClientId || claims.Scope != scope {
			t.Fatal("the OAuth credential did not bind the expected Team, member and scope")
		}
		credential := "Bearer " + token.AccessToken
		status, body, err = api.Call(ctx, http.MethodGet, "/network/admin-events", credential, nil)
		var audit model.GetNetworkAdminEventsResult
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &audit) != nil {
			t.Fatalf("the logs-scoped credential could not read the Team's audit: HTTP %d", status)
		}
		oneTeamAuditEvent(t, audit.Events, model.AdminEventActionOauthClientCreate, *created.OauthClientId)

		const stripeCredits = 10
		const purchasedAmount = stripeCredits * computeLedgerCredit
		const paidSpend = 3 * computeLedgerCredit
		const paidRemaining = purchasedAmount - paidSpend
		const promotionAmount = 3 * computeLedgerCredit
		const promotionSpend = computeLedgerCredit
		const promotionRemaining = promotionAmount - promotionSpend
		readWallet := func(client *sidecar.ComputeClient, balance, promotion int64) *sidecar.ComputeBalance {
			t.Helper()
			view, err := client.Balance(ctx)
			if err != nil || view == nil || view.BalanceNanoUsd != balance || view.AvailableNanoUsd != balance ||
				view.PromoNanoUsd != promotion || view.HeldNanoUsd != 0 {
				t.Fatalf("wallet = %+v, %v, want %d available and %d promotional with zero held", view, err, balance, promotion)
			}
			return view
		}
		readLots := func(months ...string) map[sidecar.Id]*sidecar.ComputeLotRow {
			t.Helper()
			lots := make(map[sidecar.Id]*sidecar.ComputeLotRow)
			for _, month := range months {
				statement, err := reader.Statement(ctx, month)
				if err != nil || statement == nil || statement.Month != month {
					t.Fatalf("read the enrolled device's statement for %s: %v", month, err)
				}
				for _, lot := range statement.Lots {
					if lot == nil || lots[lot.LotId] != nil {
						t.Fatalf("the %s statement has a missing or duplicate lot", month)
					}
					lots[lot.LotId] = lot
				}
			}
			return lots
		}
		intent, paid := world.purchase(ctx, owner, &sidecar.ComputeCheckoutArgs{Credits: stripeCredits})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		// Synthetic reports pass through the real hold, settlement and booking paths.
		paidDebit := world.settleInference(ctx, device, paidSpend)
		world.book(ctx, networkId, 1)
		paidMonth := paid.CreateTime.UTC().Format("2006-01")
		beforeCampaign := readLots(paidMonth)
		if lot := beforeCampaign[paid.LotId]; len(beforeCampaign) != 1 || lot == nil || lot.RemainingNanoUsd != paidRemaining {
			t.Fatalf("the first inference debit did not draw only from the paid lot: %+v", lot)
		}
		before := readWallet(reader, paidRemaining, 0)
		if readWallet(runner, paidRemaining, 0).MayBuy {
			t.Fatal("the enrolled tagged runner's wallet advertises permission to buy")
		}
		campaign := world.promo(ctx, promotionAmount)
		if campaign == nil || campaign.Code == "" {
			t.Fatal("the operator did not issue a private campaign code")
		}
		checkRefusals := func() {
			t.Helper()
			got, err := runner.Redeem(ctx, campaign.Code)
			requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalMayNotBuy)
			if got != nil {
				t.Fatal("the tagged runner received a promotion lot")
			}
			status, body, err := api.Call(ctx, http.MethodPost, "/compute/promo/redeem", credential, struct {
				Code string `json:"code"`
			}{Code: campaign.Code})
			var refusal struct {
				Code  string     `json:"code"`
				LotId sidecar.Id `json:"lot_id"`
			}
			if err != nil || status != http.StatusUnauthorized || json.Unmarshal(body, &refusal) != nil ||
				refusal.Code != "unauthenticated" || refusal.LotId != (sidecar.Id{}) {
				t.Fatalf("the compute route did not refuse the logs-scoped OAuth credential: HTTP %d", status)
			}
		}
		checkRefusals()
		if got := readWallet(reader, paidRemaining, 0); got.Version != before.Version {
			t.Fatal("the refused campaign requests changed the wallet version")
		}
		redeemedAt := world.clock.Now()
		expiry := redeemedAt.Add(30 * 24 * time.Hour)
		redeemed, err := owner.Redeem(ctx, campaign.Code)
		if err != nil || redeemed == nil || redeemed.LotId == (sidecar.Id{}) || redeemed.LotId == paid.LotId ||
			redeemed.CreditNanoUsd != promotionAmount || !redeemed.ExpireTime.Equal(expiry) {
			t.Fatalf("the Owner's campaign redemption = %+v, %v", redeemed, err)
		}
		funded := readWallet(reader, paidRemaining+promotionAmount, promotionAmount)
		replayed, err := reader.Redeem(ctx, campaign.Code)
		if err != nil || replayed == nil || replayed.LotId != redeemed.LotId ||
			replayed.CreditNanoUsd != redeemed.CreditNanoUsd || !replayed.ExpireTime.Equal(redeemed.ExpireTime) {
			t.Fatalf("the second Owner device did not receive the original redemption: %+v, %v", replayed, err)
		}
		checkRefusals()
		if got := readWallet(reader, paidRemaining+promotionAmount, promotionAmount); got.Version != funded.Version {
			t.Fatal("the redemption replay or refused requests changed the funded wallet version")
		}
		promotionDebit := world.settleInference(ctx, device, promotionSpend)
		world.book(ctx, networkId, 1)
		months := []string{paidMonth}
		if promotionMonth := redeemedAt.UTC().Format("2006-01"); promotionMonth != paidMonth {
			months = append(months, promotionMonth)
		}
		checkLots := func(remainingPaid int64) {
			t.Helper()
			lots := readLots(months...)
			paidLot, promotionLot := lots[paid.LotId], lots[redeemed.LotId]
			if len(lots) != 2 {
				t.Fatalf("the reader sees %d statement lots, want one paid lot and one promotion", len(lots))
			}
			if paidLot == nil || paidLot.Kind != sidecar.ComputeLotKindPurchase || paidLot.Market != sidecar.ComputeMarketStripe ||
				paidLot.AmountNanoUsd != purchasedAmount || paidLot.RemainingNanoUsd != remainingPaid || !paidLot.CreateTime.Equal(paid.CreateTime) ||
				paidLot.ReversedTime != nil {
				t.Fatalf("the original paid statement lot = %+v, want %d remaining", paidLot, remainingPaid)
			}
			if promotionLot == nil || promotionLot.Kind != sidecar.ComputeLotKindPromotion ||
				promotionLot.Market != sidecar.ComputeMarketPromotion || promotionLot.AmountNanoUsd != promotionAmount ||
				promotionLot.RemainingNanoUsd != promotionRemaining || promotionLot.ExpireTime == nil || !promotionLot.ExpireTime.Equal(expiry) ||
				promotionLot.ReversedTime != nil || promotionLot.LapsedNanoUsd != nil {
				t.Fatalf("the promotional statement lot = %+v, want %d remaining at the original expiry", promotionLot, promotionRemaining)
			}
		}
		checkLots(paidRemaining)
		beforeRefund := readWallet(reader, paidRemaining+promotionRemaining, promotionRemaining)
		const refundRoute = "POST /v1/refunds"
		promotionalRefund, err := owner.Refund(ctx, redeemed.LotId)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalNotRefundable)
		if promotionalRefund != nil {
			t.Fatal("the promotional lot returned a refund receipt")
		}
		if got := readWallet(reader, paidRemaining+promotionRemaining, promotionRemaining); got.Version != beforeRefund.Version ||
			world.stripe.RequestCount(refundRoute) != 0 {
			t.Fatal("refusing a promotional refund changed the wallet or called the processor")
		}
		refund, err := owner.Refund(ctx, paid.LotId)
		if err != nil || refund == nil || refund.LotId != paid.LotId || refund.RefundedNanoUsd != paidRemaining {
			t.Fatalf("refund the original lot's unspent paid credit: %+v, %v", refund, err)
		}
		reconciled := readWallet(reader, promotionRemaining, promotionRemaining)
		checkLots(0)
		deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
		repeat, err := reader.Refund(ctx, paid.LotId)
		if err != nil || repeat == nil || *repeat != *refund || world.stripe.RequestCount(refundRoute) != 1 {
			t.Fatalf("refund and signed webhook replay should return one original refund: %+v, %v", repeat, err)
		}
		world.checkCharge(intent, purchasedAmount, paidRemaining)
		world.book(ctx, networkId, 0)
		if after := readWallet(reader, promotionRemaining, promotionRemaining); after.Version != reconciled.Version {
			t.Fatal("refund replay changed the reconciled wallet version")
		}
		checkLots(0)
		charges, err := reader.Charges(ctx, "")
		if err != nil || charges == nil || charges.NextCursor != "" || len(charges.Charges) != 2 {
			t.Fatalf("the reader did not retain both inference charges: %v", err)
		}
		chargeIdAmounts := map[sidecar.Id]int64{paidDebit.OpKey: paidSpend, promotionDebit.OpKey: promotionSpend}
		for _, entry := range charges.Charges {
			if entry == nil || entry.Charge == nil {
				t.Fatal("the reader received an empty inference charge")
			}
			charge := entry.Charge
			if amount, ok := chargeIdAmounts[charge.ChargeId]; !ok || charge.AmountNanoUsd != amount || charge.Kind != sidecar.ComputeChargeKindInference ||
				charge.SidecarId != device.Sidecar().Identity().SidecarId || charge.MemberId == nil || *charge.MemberId != device.MemberId {
				t.Fatalf("unexpected booked inference charge after the lot refund: %+v", charge)
			}
			delete(chargeIdAmounts, charge.ChargeId)
		}
		closing.expectWallets(ctx, t, &payWallet{
			network: team.WorldNetwork, credited: purchasedAmount + promotionAmount, givenBack: paidRemaining, files: []*caseRepoFile{note},
			kindSpent:  map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: paidSpend + promotionSpend},
			statements: []string{"repo_create(directory)", "sidecar_admit", "repo_create", "repo_grant", "sidecar_admit"},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}
