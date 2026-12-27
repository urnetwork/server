package model

import (
	"testing"

	"github.com/urnetwork/sidecar"
)

// Every limit that this package refuses with is in the core's one list of refusals, whose rows the apps and `ur` have
// words for: which limit it is, how much of it is used, and what helps.
func TestEveryRefusalsKeyHasItsWords(t *testing.T) {
	for _, limitKey := range []string{
		sidecar.QuotaLimitKeyConcurrentClients,
		sidecar.AclTlsEndpointsLimitKey,
		ConfigAdmissionsLimitKey,
		quotaStorageLimitKey,
		quotaSpentLimitKey,
		QuotaLimitKeyComputeBalance,
		TeamTierLimitKey,
		networkAclShareLimitKey,
		DnsEntriesLimitKey,
		DnsProbationEntriesLimitKey,
		DnsChangesPerHourLimitKey,
		DnsVerificationLimitKey,
		SmtpDkimSelectorsLimitKey,
		AbuseScreenReviewLimitKey,
	} {
		if _, ok := sidecar.QuotaRefusalKeyOf(limitKey); !ok {
			t.Errorf("a refusal of %s has no row in sidecar.QuotaRefusalKeys", limitKey)
		}
	}
}
