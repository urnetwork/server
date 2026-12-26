package model

import (
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// Only a refund's own end of the window counts for a REFUND_REVERSED: the
// REFUND notification's revoked event that ended something, or the reconcile's
// end when the store reported the transaction revoked (a status 5, or the
// history leg's end of a revoked transaction). A family-sharing REVOKE,
// a REFUND that found nothing left to end, and an expiry the reconcile ended
// are not the refund's to give back. A refund is one whether or not it ended
// something.
func TestAppleRefundEndedEventCountsOnlyARefundsEnd(t *testing.T) {
	cases := []struct {
		action  string
		details string
		ended   bool
		refund  bool
	}{
		{PaymentReconcileActionRevoked, `{"notification_type":"REFUND","subtype":"","ended":true}`, true, true},
		{PaymentReconcileActionRevoked, `{"notification_type":"REFUND","subtype":"","ended":false}`, false, true},
		{PaymentReconcileActionRevoked, `{"notification_type":"REVOKE","subtype":"","ended":true}`, false, false},
		{PaymentReconcileActionEnded, `{"status":5}`, true, true},
		// the history leg's end of a transaction a REFUND notification named
		// and the store reports revoked
		{PaymentReconcileActionEnded, `{"leg":"history","notification_type":"REFUND","revoked":true}`, true, true},
		{PaymentReconcileActionEnded, `{"leg":"history","revoked":false}`, false, false},
		{PaymentReconcileActionEnded, `{"status":2}`, false, false},
		{PaymentReconcileActionEnded, `{}`, false, false},
		{PaymentReconcileActionDisputed, `{"ended":true}`, false, false},
		{PaymentReconcileActionRevoked, `not json`, false, false},
	}
	for _, c := range cases {
		connect.AssertEqual(t, appleRefundEndedEvent(c.action, c.details), c.ended)
		refund, _ := appleRefundEvent(c.action, c.details)
		connect.AssertEqual(t, refund, c.refund)
	}
}
