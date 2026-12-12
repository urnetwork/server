package controller

// A transaction the App Store marks upgraded (isUpgraded: the subscription
// went on as another transaction, with a prorated refund of the rest) is
// never credited, on any path: the credit gate refuses it like a revoked one
// (appleCreditSubscriptionTransactionInTx). Needs the test database
// (server.DefaultTestEnv). Every network and transaction is synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The reported shape: a client reports, with the session network's own
// account token, the old transaction of a subscription the customer upgraded
// (a restore can list it). It was credited as a full new period, so the
// network held Pro to the old transaction's expiry next to the new one's, and
// the old price counted as a sale though Apple refunded the rest of it. Now
// the endpoint answers invalid and nothing is credited.
func TestAppleUpgradedTransactionWithTheSessionTokenIsNotCreditedDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, networkId := verifyTestSession(ctx, t, "upgradedowntoken")

		now := server.NowUtc().Truncate(time.Millisecond)
		originalTransactionId, transactionIdPrefix := signedInBindingTestIds("upgraded")
		claims := signedInBindingTestClaims(
			originalTransactionId,
			transactionIdPrefix+"1",
			signedInBindingTestMonthlyProductId,
			now.Add(-2*time.Hour),
			now.Add(30*24*time.Hour),
			4990,
			"PURCHASE",
		)
		claims["appAccountToken"] = networkId.String()
		claims["isUpgraded"] = true

		connect.AssertEqual(t, signedInBindingTestReport(t, claims, clientSession), VerifyPurchaseStatusInvalid)
		_, credited := model.GetAppleTransactionNetworkId(ctx, transactionIdPrefix+"1")
		connect.AssertEqual(t, credited, false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
		connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketApple), 0)
	})
}
