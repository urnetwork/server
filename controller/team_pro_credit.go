package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/urnetwork/glog"

	"github.com/stripe/stripe-go/v85"
	stripebalance "github.com/stripe/stripe-go/v85/customerbalancetransaction"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The unused time of a Pro bought outside Stripe, credited to a Team that Stripe bills (DESIGN.md
// 20.5, 20.9; owner decision 922; plan TEAM-SALE.md's choice 4). Once an invoice of the Team's seats
// is paid, what is left of each such Pro goes to the Stripe customer's balance, which the Team's next
// invoice takes, and that Pro ends in favor of the Team's.
//
//	Google Play   its renewal is canceled first, so nobody pays for both
//	App Store     only the person can end a subscription there. The page says so before the purchase
//	              (GetNetworkTeamBilling's pro). While it goes on, each renewal is credited the same way
//	              with the Team's next invoice
//	the others    never renew by themselves
//
// Once a purchase: a credit names its purchase in its metadata and its idempotency key, and an
// earlier attempt's is found before another is made. The end of the Pro is what a redelivery reads:
// a purchase that has ended has nothing left.

// The metadata key that names the purchase a credit is for.
const stripeMetadataTeamProPurchase = "ur_team_pro_purchase"

// The page of a customer's balance that an earlier attempt's credit is looked for in. A customer has
// one entry a credit and one an invoice.
const teamProCreditPageSize = 100

// Credits every such Pro of the network. An error leaves the Team's invoice to Stripe's redelivery.
// connOwner is the reconciliation run's session, which holds its lock; nil takes one of the pool.
func stripeCreditTeamProPurchasesInConn(connOwner server.PgConn, ctx context.Context, networkId server.Id, customerId string, now time.Time) error {
	purchases := model.GetTeamProPurchasesInConn(connOwner, ctx, networkId, now)
	if len(purchases) == 0 {
		return nil
	}
	if customerId == "" {
		return fmt.Errorf("the team of network %s names no customer to credit", networkId)
	}
	for _, purchase := range purchases {
		if purchase.Market == model.SubscriptionMarketGoogle {
			if err := playCancelDeletionSubscriptions(ctx, []string{purchase.PurchaseToken}); err != nil {
				return err
			}
		}
		amount := purchase.UnusedCents(now)
		balanceTransactionId := ""
		if 0 < amount {
			var err error
			if balanceTransactionId, amount, err = stripeCreditTeamProPurchase(ctx, networkId, customerId, purchase, amount); err != nil {
				return err
			}
		}
		if _, err := model.EndTeamProPurchaseInConn(connOwner, ctx, networkId, purchase, map[string]any{
			"customer":            customerId,
			"balance_transaction": balanceTransactionId,
			"amount_cents":        amount,
			"paid_end_time":       purchase.EndTime.Format(time.RFC3339),
		}, now); err != nil {
			return err
		}
		glog.Infof("[stripe][team]network %s: its Pro from %s ended for its team, unused time credited: %d cents\n", networkId, purchase.Market, amount)
	}
	return nil
}

func stripeCreditTeamProPurchase(ctx context.Context, networkId server.Id, customerId string, purchase *model.TeamProPurchase, amount int64) (balanceTransactionId string, creditedAmount int64, returnErr error) {
	creditCtx, cancel := context.WithTimeout(ctx, stripeDunningSettingsFunc().StripeReadTimeout)
	defer cancel()
	// the purchase's period too: Play renews under one token
	reference := string(purchase.Market) + "/" + strconv.FormatInt(purchase.EndTime.Unix(), 10) + "/" + purchase.TransactionId
	client := stripebalance.Client{B: stripe.GetBackend(stripe.APIBackend), Key: stripeApiToken()}
	listParams := &stripe.CustomerBalanceTransactionListParams{Customer: stripe.String(customerId)}
	listParams.Context = creditCtx
	listParams.Limit = stripe.Int64(teamProCreditPageSize)
	list := client.List(listParams)
	for list.Next() {
		held := list.CustomerBalanceTransaction()
		if held.Metadata[stripeMetadataTeamProPurchase] == reference {
			return held.ID, -held.Amount, nil
		}
	}
	if err := list.Err(); err != nil {
		return "", 0, fmt.Errorf("the Stripe balance of network %s's customer: %w", networkId, err)
	}
	params := &stripe.CustomerBalanceTransactionParams{
		Customer: stripe.String(customerId),
		// a credit is negative: it lowers what the customer owes
		Amount:      stripe.Int64(-amount),
		Currency:    stripe.String(string(stripe.CurrencyUSD)),
		Description: stripe.String("Unused time of UR Pro"),
	}
	params.Context = creditCtx
	params.AddMetadata(stripeMetadataTeamProPurchase, reference)
	params.AddMetadata(stripeMetadataNetworkId, networkId.String())
	params.SetIdempotencyKey("team-pro-credit/" + networkId.String() + "/" + reference)
	credit, err := client.New(params)
	if err != nil {
		return "", 0, fmt.Errorf("the credit for network %s's Pro: %w", networkId, err)
	}
	return credit.ID, amount, nil
}
