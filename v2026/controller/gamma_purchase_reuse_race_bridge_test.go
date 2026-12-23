package controller

import (
	"github.com/urnetwork/server/v2026/session"
)

// Issues a purchase start as POST /pay/gamma/intent does, its answer recorded
// in the purchase's transaction when its request holds a key's claim (none
// here): the result, or the error of a copy whose key another copy took over,
// which these tests never meet (gamma_purchase_reuse_race_db_test.go).
func gammaReuseTestIssue(clientSession *session.ClientSession, start *gammaPurchaseStart) (*GammaPaymentIntentResult, error) {
	return start.issue(clientSession, nil, func(result *GammaPaymentIntentResult) any {
		return result
	})
}
