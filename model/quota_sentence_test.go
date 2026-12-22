package model

import (
	"testing"

	"github.com/urnetwork/sidecar"
)

// Keys no refusal of a person or a device carries: an allowance's floor, a share's weight, a pace that refuses with
// another key, and the platform's own breakers.
var limitSentenceUnsaidKeys = map[string]bool{
	"evs_unpaid_read_rate": true, "evs_closure_bytes_floor": true, "store_weight": true, "smtp_burst_window": true,
	"tls_visitor_concurrent": true, "tls_visitor_new_per_s": true, "tls_visitor_aggregate_multiple": true,
	"smtp_community_connections_per_hour": true, "smtp_community_median_multiple": true,
	"smtp_destination_connections_per_hour": true, "smtp_destination_concurrency": true,
	"smtp_hard_bounce_percent": true, "smtp_hard_bounce_floor": true,
	"breaker_restrict_rate": true, "breaker_community_rate": true, "breaker_all_rate": true,
	"breaker_clear_rate": true, "breaker_clear_days": true,
}

// DESIGN.md 20.7's Sentences: every limit a person can meet has words, so a key added to pro.yml's table without them
// fails here. The keys refused outside the table have theirs too.
func TestLimitSentencesNameEveryKey(t *testing.T) {
	for rowIndex := range proSidecarLimitRows {
		limitKey := proSidecarLimitRows[rowIndex].key
		if known := sidecar.LimitKeyKnown(limitKey); known == limitSentenceUnsaidKeys[limitKey] {
			t.Errorf("limit %s: the sentence table has words for it: %t", limitKey, known)
		}
	}
	for _, limitKey := range []string{
		TeamTierLimitKey, AbuseScreenReviewLimitKey, DnsVerificationLimitKey, quotaSpentLimitKey, quotaStorageLimitKey,
	} {
		if !sidecar.LimitKeyKnown(limitKey) {
			t.Errorf("limit %s has no sentence", limitKey)
		}
	}
}
