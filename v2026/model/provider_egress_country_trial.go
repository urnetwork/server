package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The trial of a country site that is not scored yet.
//
// Its loads are made beside a turn's general load (egresshealth
// url_country_check.go), so they cost the provider no scored check, no place in
// the rolling quota and no history row. Each is paired with that general load:
// one outcome against one, of the same provider, tunnel and minute. Only turns
// of the ordinary schedule make one, so a share of the provider's recent general
// outcomes, which holds the repeats after its failures too, would expect too
// little of the site.
//
// The outcomes of a scored site are drawn in place of a general one and stay
// paired with the provider's eight hours (addProviderEgressCountrySiteTallyInTx).

// The comparison a trial's pairs are made by. A site whose trial began under an
// older one begins again: a site is judged on one comparison, for the whole
// window. Raise it whenever what a pair compares changes.
const ProviderEgressCountryTrialVersion = 1

// Where the pairs of a site are kept: by whether it is scored.
const (
	providerEgressCountryScoredTallyTable = "provider_egress_country_site_tally"
	providerEgressCountryTrialTallyTable  = "provider_egress_country_trial_tally"
)

// Judges the later legs of a turn's country check by place, exactly as the legs of
// a turn that drew the site (JudgeProviderEgressLegs): a leg that reached the site
// is the place evidence that confirms the site's declared protocols, which a site
// on trial can gather from its checks alone. The caller's record is not modified.
func JudgeProviderEgressCountryCheckLegs(ctx context.Context, health *ProviderEgressHealth) *ProviderEgressHealth {
	if health == nil || !health.UrlProbeEvidence.HasCountryCheck() {
		return health
	}
	check := *health.UrlProbeEvidence.CountryCheck
	judgedCheck := JudgeProviderEgressLegs(ctx, &ProviderEgressHealth{
		ClientId: health.ClientId, OKCount: check.OkCount, Total: check.TotalCount, UrlProbeEvidence: check.Evidence,
	})
	check.OkCount, check.Evidence = judgedCheck.OKCount, judgedCheck.UrlProbeEvidence
	evidence := *health.UrlProbeEvidence
	evidence.CountryCheck = &check
	judged := *health
	judged.UrlProbeEvidence = &evidence
	return &judged
}

// Keeps what a stored turn's country check found: the certificates it met, and,
// beside a general load that is a sample of its provider, the pair of the two
// outcomes for the site's trial. It is a transaction of its own after the turn's
// has committed, so nothing that goes wrong here can cost the provider its
// counted check; what fails is counted and lost, and never raised.
func recordProviderEgressHealthCountryCheck(ctx context.Context, health *ProviderEgressHealth, stored ProviderEgressHealthStored) {
	if !stored.Stored || health.CountryCheckCountryCode == "" || !health.UrlProbeEvidence.HasCountryCheck() {
		return
	}
	// a security recheck is no sample of the provider, so it is no partner
	paired := health.UrlSource == ProviderEgressUrlSourceGeneral && health.Total == 1 && !stored.Recheck &&
		health.UrlProbeEvidence.PolicyVersion == SelectedProviderUrlProbePolicyVersion()
	RunProviderEgressCountryCheckStep(ctx, ProviderEgressCountryCheckStepPair, DefaultProviderEgressCountryCheckSettings(), func(ctx context.Context) {
		server.Tx(ctx, func(tx server.PgTx) {
			for _, event := range health.UrlProbeEvidence.CountryCheck.Evidence.Security {
				setProviderEgressUrlSecurityInTx(ctx, tx, health.ClientId, event)
			}
			if paired {
				addProviderEgressCountryTrialTallyInTx(ctx, tx, health, health.UrlProbeEvidence.HttpsOk(health.OKCount))
			}
		}, server.TxReadCommitted, server.OptNoRetry())
	})
}

// Adds the turn's country check to the trial's tally, paired with the turn's own
// general load, whose IPv4 HTTPS leg passed or not: the pair judges the site, so
// both sides count that leg alone. A provider with no network is no evidence, and
// is not tallied. A day without a partition is an error like any other: the
// registry creates the days, and its runway probe pages before one is missing.
func addProviderEgressCountryTrialTallyInTx(ctx context.Context, tx server.PgTx, health *ProviderEgressHealth, generalOk bool) {
	check := health.UrlProbeEvidence.CountryCheck
	count := func(value bool) int {
		if value {
			return 1
		}
		return 0
	}
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO `+providerEgressCountryTrialTallyTable+` AS tally (
			tally_day, name, country_code, client_id, network_id, load_count, ok_count,
			paired_load_count, paired_ok_count, expected_ok_sum, tls_failure_count, update_time
		)
		SELECT $1::date, $2::varchar, $3::varchar, client.client_id, client.network_id, 1, $5::integer,
			1, $5::integer, $6::double precision, $7::integer, $8::timestamp
		FROM network_client AS client
		WHERE client.client_id = $4
		ON CONFLICT (name, country_code, client_id, tally_day) DO UPDATE SET
			load_count = tally.load_count + 1,
			ok_count = tally.ok_count + EXCLUDED.ok_count,
			paired_load_count = tally.paired_load_count + 1,
			paired_ok_count = tally.paired_ok_count + EXCLUDED.paired_ok_count,
			expected_ok_sum = tally.expected_ok_sum + EXCLUDED.expected_ok_sum,
			tls_failure_count = tally.tls_failure_count + EXCLUDED.tls_failure_count,
			update_time = EXCLUDED.update_time`,
		check.Evidence.MeasuredAt.UTC().Truncate(24*time.Hour), check.Evidence.Destination.Name, health.CountryCheckCountryCode, health.ClientId,
		count(check.HttpsOk()), float64(count(generalOk)), count(check.TlsFailure), server.NowUtc(),
	))
}
