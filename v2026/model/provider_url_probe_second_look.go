package model

import (
	"fmt"
	"time"
)

// A quota-full provider is renewed ProviderUrlProbeRenewalSpacing after its
// latest result whatever that result was, so one that stops carrying traffic
// after a good record is looked at again only 24 minutes later, and again 24
// minutes after that. The second look brings the next run forward while its
// record leaves open whether the provider failed or the run did: the newest
// run, or the newest two, carried nothing, and most runs before them did.
//
// A provider answers the question within two looks. After a third failure in a
// row it is renewed at the ordinary spacing again, and so is one whose second
// look carried. A look is an ordinary measured turn: the same draw, the same
// claim, the same judgement, one more run of the rolling quota.
//
// What bounds the extra turns: a look follows only one of the newest two runs,
// and at least providerUrlProbeSecondLookMinCarried of the latest ten carried,
// so at most three looks stand in any ten runs of one provider, and a fault
// that fails every run of the fleet costs each provider two extra turns, once.
// A provider with a TLS finding open keeps its capped pace
// (providerUrlProbeSecurityPacedAttemptSql).
//
// The deployment names the wait (ProviderEgressRules.UrlSecondLookSeconds);
// without one there is no second look and the deadline is the renewal's alone.

// The newest runs without traffic that call for another look; one more in a
// row is an answer.
const providerUrlProbeSecondLookMaxFailed = 2

// The runs of the latest ProviderUrlProbeRunTarget that carried traffic, for a
// failure to stand out against the record.
const providerUrlProbeSecondLookMinCarried = 7

// A run that carried nothing, over the unaliased history rows of the run
// window: a failure of the general catalog's that is held against the provider,
// on its first leg. A failure on a later leg alone (failed_later_legs) loaded
// its page over IPv4 HTTPS, and an outcome on probation or of a country site is
// no evidence that everything stopped.
func providerUrlProbeCarriedNothingSql() string {
	return "ok_count=0 AND failed_later_legs=0 AND NOT url_probation AND " + providerOnlineUrlSourceSql("")
}

// Whether the latest ten runs call for a second look: one boolean row for the
// provider, over exactly the rows providerUrlProbeRunWindowSql counts, false
// for a provider that is not quota-full.
func providerUrlProbeSecondLookSql(clientIdExpression, nowExpression string) string {
	return fmt.Sprintf(`SELECT COUNT(*)=%[1]d
			AND %[2]d <= COUNT(*) FILTER (WHERE ok_count=1 OR failed_later_legs<>0)
			AND COALESCE(MIN(turn) FILTER (WHERE NOT carried_nothing)-1, COUNT(*)) BETWEEN 1 AND %[3]d AS second_look
		FROM (SELECT ok_count, failed_later_legs, (%[4]s) AS carried_nothing,
				ROW_NUMBER() OVER (ORDER BY measured_at DESC) AS turn
			FROM provider_egress_health_history
			WHERE client_id=%[5]s AND url_probe AND url_probe_policy_version=%[6]d
			AND total_count=1 AND (ok_count=0 OR ok_count=1)
			AND measured_at > %[7]s::timestamp - interval '%[8]d seconds'
			AND measured_at <= %[7]s::timestamp
			ORDER BY measured_at DESC LIMIT %[1]d) AS latest_runs`,
		ProviderUrlProbeRunTarget, providerUrlProbeSecondLookMinCarried, providerUrlProbeSecondLookMaxFailed,
		providerUrlProbeCarriedNothingSql(), clientIdExpression, SelectedProviderUrlProbePolicyVersion(),
		nowExpression, int(ProviderEgressProbeRefreshAge/time.Second))
}

// When a quota-full provider's next run is due: its renewal, or its second look
// when that is earlier. The accepted-history writer stores it, admission tests
// it and re-parks a row found early at it, and completion gates a local retry
// on it, so all of them agree on dueness. LEAST ignores the NULL of a provider
// that needs no second look.
func providerUrlProbeQuotaFullDueAtSql(clientIdExpression, oldestRunExpression, latestResultExpression, nowExpression string) string {
	secondLookSeconds := GetProviderEgressRules().UrlSecondLookSeconds
	if secondLookSeconds <= 0 {
		return providerUrlProbeRenewalAtSql(oldestRunExpression, latestResultExpression)
	}
	return fmt.Sprintf(`LEAST(%s, (SELECT CASE WHEN look.second_look THEN %s + interval '%d seconds' END FROM (%s) AS look))`,
		providerUrlProbeRenewalAtSql(oldestRunExpression, latestResultExpression),
		latestResultExpression, secondLookSeconds,
		providerUrlProbeSecondLookSql(clientIdExpression, nowExpression))
}
