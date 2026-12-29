//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Shared web mandate and block assertions. All HTTP uses the synthetic
// owner's signed session and the loopback processor in the isolated world.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
)

// A pass of the server's billing job. It asks the broker whether credit is sold and waits for the answer as the API does
// (computeSellerClock): on the case's own clock, which stands, that wait would never end.
func (self *computeLedgerWorld) billingPass(ctx context.Context, cursor *operator.Id) (*computeledger.ComputeAutoRenewRunResult, error) {
	return computeledger.ComputeAutoRenewRun(operator.GlobalEnv(), ctx, self.settings, cursor)
}

// The isolated worker must visit just this account once across all pages.
func runPayMockTopupWorker(ctx context.Context, world *computeLedgerStripeFixture, outcome string) {
	world.t.Helper()
	count := 0
	var cursor *operator.Id
	for {
		result, err := world.billingPass(ctx, cursor)
		if err != nil || result == nil || result.NetworkCount != result.Results[outcome] {
			world.t.Fatalf("meter worker outcome %q: %+v, %v", outcome, result, err)
		}
		count += result.NetworkCount
		if result.Cursor == nil {
			break
		}
		cursor = result.Cursor
	}
	if count != 1 {
		world.t.Fatalf("meter worker saw %d accounts for %q, want one", count, outcome)
	}
}

// Makes the owner's member vault, where a device keeps its agents' sessions and its enclaves' settings, and binds the
// first device's record to it.
func createUserPayVault(ctx context.Context, world *World, network *WorldNetwork) {
	t := world.t
	t.Helper()
	device := network.Owner()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatalf("create %s's member vault: %v", device.Name, err)
	}
	awaitWorldRepoKeys(t, ctx, world, network, vaultId)
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
}

const (
	pay3Block = 5 * computeLedgerCredit
	pay3Cap   = 3 * pay3Block
)

// Only the synthetic network owner's signed web session may set up the
// meter. All HTTP goes to the world's local API and the loopback store.
func enablePay3Meter(ctx context.Context, world *computeLedgerStripeFixture, buyer *WorldNetwork, client *sidecar.ComputeClient) {
	t := world.t
	t.Helper()
	rail, ok := computeledger.ComputeRegisteredPaygoStripe().(*controller.ComputeServerStripe)
	if !ok || rail == nil {
		t.Fatal("the private Stripe adapter was not installed")
	}
	customer, err := rail.ComputeStripeCustomer(ctx, buyer.NetworkId, buyer.OwnerUserId)
	if err != nil || customer == "" {
		t.Fatalf("locate the owner's synthetic customer: %v", err)
	}
	world.stripe.OpenPaygo(customer, "", 0)
	token := session.NewByJwt(buyer.NetworkId, buyer.OwnerUserId, buyer.Name, false, false).Testing_Sign()
	origin := api.DefaultComputeApiMountSettings().PaygoOrigin
	if origin == "" {
		t.Fatal("missing signed-in origin")
	}
	post := func(site string, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"on":true,"threshold_nano_usd":%d,"cap_nano_usd":%d}`, pay3Block, pay3Cap)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, world.apiOrigin()+"/compute/paygo", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		if site != "" {
			request.Header.Set("Origin", site)
		}
		response, err := world.apiClient().Do(request)
		if err != nil {
			t.Fatalf("private web setup: %v", err)
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("private web setup returned %d, want %d", response.StatusCode, want)
		}
		if want == http.StatusOK {
			var answer struct {
				CheckoutUrl string `json:"checkout_url"`
				State       string `json:"state"`
			}
			if err := json.NewDecoder(response.Body).Decode(&answer); err != nil || answer.State != "off" ||
				!strings.HasPrefix(answer.CheckoutUrl, world.checkoutUrlBase+"cs") {
				t.Fatal("setup did not return a private checkout with the meter still off")
			}
		}
	}
	const sessions = "POST /v1/checkout/sessions"
	const attempts = "POST /v1/payment_intents"
	before := world.stripe.RequestCount(sessions)
	intentCount := world.stripe.RequestCount(attempts)
	post("https://example.org", http.StatusForbidden)
	if world.stripe.RequestCount(sessions) != before || world.stripe.RequestCount(attempts) != intentCount {
		t.Fatal("another site's page opened a setup session")
	}
	post(origin, http.StatusOK)
	if world.stripe.RequestCount(sessions) != before+1 || world.stripe.RequestCount(attempts) != intentCount {
		t.Fatal("the web mandate must open exactly one setup session without a payment")
	}
	if err := world.stripe.CompletePaygo(); err != nil {
		t.Fatal(err)
	}
	deliverComputeStripeEvent(t, ctx, world.stripe, "checkout.session.completed")
	requirePay3Meter(ctx, world, client, "on", 0)
}

// Check the public device view and the independent fake processor together.
func requirePay3Meter(ctx context.Context, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, state string, blocks int) {
	t := world.t
	t.Helper()
	subscription, seats, billAt, count := world.stripe.PaygoUsage()
	row, err := client.Paygo(ctx)
	if err != nil || row == nil || row.State != state || row.ThresholdNanoUsd != pay3Block ||
		row.BlockNanoUsd != pay3Block || row.BillAtNanoUsd != world.settings.PaygoBillAtNanoUsd || row.CapNanoUsd != pay3Cap || row.PeriodBlocksNanoUsd != int64(blocks)*pay3Block ||
		subscription == "" || seats != 0 || billAt != world.settings.PaygoBillAtNanoUsd/pay3Block || count != blocks {
		t.Fatalf("meter state %+v, %v, %d units, want %s and %d units", row, err, count, state, blocks)
	}
}
