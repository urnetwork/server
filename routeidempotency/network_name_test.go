package routeidempotency

import (
	"testing"

	"github.com/urnetwork/server/router"
)

// Each act on the network's name takes a key, and its kept answer is the
// person's who acted: an X handle, or a proof that a claim is made with, goes to
// no other member of the network who sends the same key.
func TestNetworkNameActsKeepTheirAnswersForThePersonWhoActed(t *testing.T) {
	entries := Entries()
	for _, key := range []string{
		"POST /network/name/x-finish",
		"POST /network/name/claim",
		"POST /network/name/claim-cancel",
		"POST /network/name/hand-over",
		"POST /network/name/object",
	} {
		entry := entries[key]
		if entry.Policy == nil {
			t.Errorf("%s takes no key, so the repeat of a lost answer reads as a failure", key)
			continue
		}
		policy := entry.Policy()
		if policy.Scope != router.IdempotencyScopeCaller || !policy.BindMembership {
			t.Errorf("%s: scope %d, bound to the member's sign-in %t: another member could read its answer", key, policy.Scope, policy.BindMembership)
		}
		if policy.RecordedBody != nil || policy.FingerprintInRecordKey {
			t.Errorf("%s: a repeat gets another answer than the first, or another body runs under its key", key)
		}
	}
}
