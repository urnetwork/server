package monitor

// Signal compute-search implements SIGNALS.md §33.4 (CSRV-M12-06; DESIGN-COMPUTE §14.7, §21.5, §21.8): web search's
// pages, the broker's and searchsigner's, each a minute from Mimir while monitor.yml's compute block enables the search
// family (compute_signals.go), none naming a network (compute-10, compute-11):
//
//   - compute-search-lapses: lapsed search authorizations above 5% of at least 20 for 10 minutes, or in an hour at least
//     5 lapsed and none settled;
//   - compute-search-float-low: the payer float under one day of searches, or under $25;
//   - compute-search-failure-rate: one search engine's failure rate above 5% in an hour of at least 100 searches,
//     or every one of at least 5 failed;
//   - compute-search-payee-changed: a device's word that an engine asks to be paid at an address the signed policy
//     doesn't name;
//   - compute-search-engine-closed: the signer closed one engine, at its own daily cap or because a sanctions list
//     names its address;
//   - compute-search-volume-review: a network new to paying reached its search cap day after day;
//   - compute-search-payer-transfer: compute_search_watch's alarm, a USDC transfer from the payer that settles no
//     authorization the signer issued;
//   - compute-search-nonce-unknown: the signer's alarm, a used nonce it did not issue;
//   - compute-search-sanctions-record: a payee the screen refused, or an authorization settled outside the
//     facilitator;
//   - compute-search-screen-stale: the screen's lists unfetched for 24 hours;
//   - compute-search-base-disagree: Base's two sources disagreeing;
//   - compute-search-row-retained: compute_search_purge's alarm, a web search row past 72 hours;
//   - compute-search-admissions-persistent: the admissions' Redis keeps what it holds, and every search is refused;
//   - compute-search-sanctions-unrecorded: a sanctions record not written, or with no network to keep it with;
//   - compute-search-report-conflict: the ledger and the signer disagree on a search, so a charge may have no settlement;
//   - compute-search-signer-store, compute-search-signer-policy: the signer's store did not take a stop, or the
//     policy names another payer or key;
//   - compute-search-float-refill, compute-search-not-returned, compute-search-report-pull,
//     compute-search-outcomes-lost: warnings, not pages: each mends itself or is asked again, and its lasting form pages
//     under another class;
//   - compute-search-unattributed: a day's unattributed search value above $10 or 1% of its settled value, or a
//     search day that does not balance;
//   - compute-search-unsettled-high: the signer's value not yet final past 80% of max_unsettled.
//
// Its liveness is the authorizations' counter, which the broker publishes while it runs.

import (
	"strconv"
)

// SIGNALS.md §33.4's signal.
func NewComputeSearchSignal() Signal {
	return newComputeFamilySignal(computeSearchFamily())
}

// Keep the operator page and monitor finding on the same procedure (QD-1636 through QD-1638).
const (
	computeSearchAdmissionsPersistentAction = "That instance may link a network to a search and must keep nothing. Turn off its save and appendonly settings, delete the files it wrote and restart the brokers, each of which refuses every search until it starts again."
	computeSearchSanctionsUnrecordedAction  = "Keep the broker's and searchsigner's logs of that hour and tell counsel, as for compute-search-sanctions-record. A record that was not written suspends nobody: repair Postgres, and suspend the network's searches once the logs name it."
	computeSearchReportConflictAction       = "A network may have been charged for a search that never settled. Compare the day's kind-6 charges with the signer's day totals and refund what has no settlement. Read both logs for the step that differed."
	computeSearchSignerStoreAction          = "A stop held in memory alone ends with the process, so do not restart searchsigner before its store answers. Repair its database, then check that the standing stop is written."
	computeSearchSignerPolicyAction         = "searchsigner signs nothing under it, so every web search is refused. Compare the newest policy's search line with the signer's payer and public key, and publish a policy that names them, or restore the key it names."
)

// The search family.
func computeSearchFamily() *computeFamily {
	return &computeFamily{
		family: computeFamilySearch, number: "33.4", key: "compute-search", name: "Compute web search",
		probeId: "compute/search", liveness: computeMetricSearchAuthorizations, unobservableClass: "compute-search-unobservable",
		rules: []*computeRule{
			{
				class: "compute-search-lapses",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"authorized": computeIncrease(environment, computeMetricSearchAuthorizations, settings.SearchLapseWindow, "", `outcome="authorized"`),
						"lapsed":     computeIncrease(environment, computeMetricSearchAuthorizations, settings.SearchLapseWindow, "", `outcome="lapsed"`),
						// an authorization ends about half an hour after it was signed, so few of them are compared by their ends
						"hour_lapsed":  computeIncrease(environment, computeMetricSearchAuthorizations, settings.SearchFailureWindow, "", `outcome="lapsed"`),
						"hour_settled": computeIncrease(environment, computeMetricSearchAuthorizations, settings.SearchFailureWindow, "", `outcome="settled"`),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					authorized := values["authorized"]
					lapsed := values["lapsed"]
					hourLapsed := values["hour_lapsed"]
					hourSettled := values["hour_settled"]
					if settings.SearchAllFailedMinCount <= hourLapsed && hourSettled == 0 {
						return true, computeShareText("lapsed_in_an_hour", hourLapsed, hourLapsed), true
					}
					return settings.SearchLapseMinCount <= authorized && settings.SearchLapseShare < lapsed/authorized, computeShareText("lapsed", lapsed, authorized), true
				},
				symptom: "lapsed search authorizations pass 5% for 10 minutes, or all of an hour's lapsed",
				action:  "which engine they are for: Brave takes its payment only once a search ran, so lapses beside its own failures are no fault of ours; else the search signer's Base sources and the facilitator's settlements; holds lapse on their own through compute_search_tickets",
			},
			{
				class: "compute-search-float-low",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"days":    computeGaugeMin(environment, settings, computeMetricSearchFloatDays, ""),
						"balance": computeGaugeMin(environment, settings, computeMetricSearchFloat, ""),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					days, daysOk := values["days"]
					balance, balanceOk := values["balance"]
					fires := daysOk && days < settings.SearchFloatMinDays || balanceOk && balance < settings.SearchFloatMinNanoUsd
					observed := "float_days=" + strconv.FormatFloat(days, 'f', 2, 64) + " balance_nano_usd=" + strconv.FormatFloat(balance, 'f', 0, 64)
					return fires, observed, daysOk || balanceOk
				},
				symptom: "the payer float is under one day of searches, or under $25",
				action:  "compute_search_float's last refill and Coinbase's withdrawal to the payer address, or the transfer by hand where nothing refills it (COMPUTE-OPERATIONS.md, A low balance)",
			},
			{
				class: "compute-search-failure-rate",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"all": computeIncrease(environment, computeMetricSearchEngineOutcomes, settings.SearchFailureWindow, "engine", `class!~"passed_.*"`),
						"ok":  computeIncrease(environment, computeMetricSearchEngineOutcomes, settings.SearchFailureWindow, "engine", `class="ok"`),
					}
				},
				groupBy: "engine",
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					all := values["all"]
					failed := all - values["ok"]
					fires := settings.SearchFailureMinCount <= all && settings.SearchFailureShare < failed/all ||
						settings.SearchAllFailedMinCount <= all && values["ok"] == 0
					return fires, computeShareText("failed", failed, all), true
				},
				symptom: "a search engine's failure rate passes 5% in an hour of at least 100 searches, or every search failed",
				action:  "the engine's status; a device asks the other only where no payment left for the first; if it stays, close this one alone (sidecarctl compute provider gate, result fail); the month's rates go to the owner",
			},
			computeAlarmWarnRule("compute-search-payee-changed", []string{"search_payee_changed"},
				"a device says that a search engine asks to be paid at an address the signed policy does not name",
				"one device's word, which a changed client can make up: read the engine's own 402 by hand first; if it holds, devices use the other engine until a policy with the new address is signed",
			),
			computeAlarmWarnRule("compute-search-engine-closed", []string{"search_engine_day_cap", "search_engine_payee"},
				"the signer closed one search engine: its daily cap is reached, or a sanctions list names its address",
				"the other engine goes on; the cap opens again with the next UTC day, or by day_max_usd in searchsigner.yml; a listed address goes to counsel",
			),
			computeAlarmWarnRule("compute-search-volume-review", []string{"search_volume_review"},
				"a network reached its search cap on each of its last days soon after its first card purchase",
				"the shape of a stolen card spent on searches: `sidecarctl compute search-review <env>` names the networks; look at the card's payment, then lower the network's cap (sidecarctl compute search-cap) or suspend it",
			),
			computeAlarmRule("compute-search-payer-transfer", []string{"search_payer_transfer"},
				"a USDC transfer from the payer settles no authorization the signer issued",
				"compute_search_watch has stopped signing and refills: treat the payer key as leaked, the search payer's runbook",
			),
			computeAlarmRule("compute-search-nonce-unknown", []string{"search_nonce_unknown"},
				"a used nonce the signer did not issue",
				"compute_search_watch has stopped signing and refills: treat the payer key as leaked, the search payer's runbook",
			),
			computeAlarmRule("compute-search-sanctions-record", []string{"search_sanctions_record"},
				"a payee the screen refused, or an authorization settled outside the facilitator",
				"keep the sanctions record, tell counsel, and suspend the network's searches if its sidecar sent it",
			),
			{
				class: "compute-search-screen-stale",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{"age": computeGauge(environment, settings, computeMetricSearchScreenAge, "")}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					age, ok := values["age"]
					return ok && settings.SearchScreenStaleMax.Seconds() < age, "age_seconds=" + strconv.FormatFloat(age, 'f', 0, 64), ok
				},
				symptom: "the screen's lists are unfetched for 24 hours",
				action:  "compute_sanctions_list's fetch, each list's source; at 72 hours signing stops on its own",
			},
			computeAlarmRule("compute-search-base-disagree", []string{"search_base_disagree"},
				"Base's two sources disagree",
				"the signer holds what it reads twice; find the source that is behind or forked and let finality settle it",
			),
			computeAlarmRule("compute-search-row-retained", []string{"search_row_retained"},
				"a web search row is past 72 hours",
				"compute_search_purge's last run: no per-search row may outlive 72 hours",
			),
			computeAlarmRule("compute-search-admissions-persistent", []string{"search_admissions_persistent"},
				"the search admissions' Redis keeps snapshots or an append-only file, so every web search is refused",
				computeSearchAdmissionsPersistentAction,
			),
			computeAlarmRule("compute-search-sanctions-unrecorded", []string{"search_sanctions_record_write", "search_out_of_band_unknown"},
				"a sanctions record was not written, or no ticket names the network it belongs to",
				computeSearchSanctionsUnrecordedAction,
			),
			computeAlarmRule("compute-search-report-conflict", []string{"search_report_conflict", "search_signer_report"},
				"the broker's ledger and the search signer disagree on what became of a search",
				computeSearchReportConflictAction,
			),
			computeAlarmRule("compute-search-signer-store", []string{"search_signer_store"},
				"searchsigner's own database did not take a stop, which holds in memory alone",
				computeSearchSignerStoreAction,
			),
			computeAlarmRule("compute-search-signer-policy", []string{"search_signer_policy"},
				"the policy's search line does not read, or names another payer or key than searchsigner holds",
				computeSearchSignerPolicyAction,
			),
			computeAlarmWarnRule("compute-search-float-refill", []string{"search_float_refill"},
				"the funder refused or failed a refill of the payer's float",
				"this window is not asked again: read the funder's answer in searchsigner's log and refill by hand where the next window would come too late; compute-search-float-low pages under one day of searches",
			),
			computeAlarmWarnRule("compute-search-not-returned", []string{"search_claim_drop", "search_release", "search_rate_refund", "search_signer_ticket"},
				"a refused or answered web search's claim, hold, place in the rate or signer's ticket was not given back at once",
				"each ends by itself: a claim and the signer's ticket at its ttl, a hold through compute_search_tickets an hour past its window, a rate with its day; check the broker's Redis and Postgres, and searchsigner's Redis, where it goes on",
			),
			computeAlarmWarnRule("compute-search-report-pull", []string{"search_report_pull"},
				"the broker could not pull or answer the search signer's reports, or read its totals of the day before",
				"asked again every 10 seconds: check the signer's mTLS link, the broker's Redis and Postgres; charges wait meanwhile, and a hold left open pages as compute-op-stale",
			),
			computeAlarmWarnRule("compute-search-outcomes-lost", []string{"search_outcomes", "search_outcomes_lost", "search_outcomes_dropped"},
				"web search outcome counts are missing from the failure rate",
				"counts alone, nothing charged: check the broker's Redis and compute_search_outcomes; a dropped count is a modified client's, larger than its searches",
			),
			{
				class: "compute-search-unattributed",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"unattributed": computeGauge(environment, settings, computeMetricSearchUnattributed, ""),
						"settled":      computeGauge(environment, settings, computeMetricSearchSettled, ""),
						"unbalanced":   computeGauge(environment, settings, computeMetricSearchDayUnbalanced, ""),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					unattributed, ok := values["unattributed"]
					settled := values["settled"]
					unbalanced := values["unbalanced"]
					fires := ok && (settings.SearchUnattributedMaxNanoUsd < unattributed ||
						(0 < settled && settings.SearchUnattributedShare < unattributed/settled)) || 0 < unbalanced
					return fires, computeShareText("unattributed_nano_usd", unattributed, settled) + " unbalanced=" + strconv.FormatFloat(unbalanced, 'f', 0, 64), ok
				},
				symptom: "a day's unattributed search value passes $10 or 1% of its settled value, or a search day does not balance",
				action:  "the signer's day totals against the broker's charges for the day; unattributed settlements are URnetwork's cost",
			},
			{
				class: "compute-search-unsettled-high",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"unsettled": computeGauge(environment, settings, computeMetricSignerUnsettled, ""),
						"max":       computeGauge(environment, settings, computeMetricSignerMaxUnsettled, ""),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					unsettled, hasUnsettled := values["unsettled"]
					maxUnsettled, hasMax := values["max"]
					ok := hasUnsettled && hasMax && 0 < maxUnsettled
					return ok && settings.SignerUnsettledShare*maxUnsettled < unsettled, computeShareText("unsettled_nano_usd", unsettled, maxUnsettled), ok
				},
				symptom: "the signer's value not yet final passes 80% of max_unsettled",
				action:  "the signer stops at max_unsettled on its own; Base's finalized head, the facilitator's backlog",
			},
		},
	}
}
