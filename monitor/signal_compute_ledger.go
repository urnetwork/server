package monitor

// Signal compute-ledger implements SIGNALS.md §33.1 (CSRV-M12-06; DESIGN-COMPUTE §14.7, §9.7, §9.13): the compute
// ledger's pages from compute_settle's, compute_op_recover's, and compute_rollup_day's
// metrics, each a minute from Mimir while monitor.yml's compute block enables the ledger (compute_signals.go):
//
//   - compute-settlement-lag: the oldest settled operation row unbooked past 60 s;
//   - compute-op-stale: an operation row open past 24 hours, or settled and unbooked past 60 s;
//   - compute-rollup-mismatch: compute_rollup_day's alarm, a day's rollup differing from its charges or a network's
//     totals from its day rows and pruned sums;
//   - compute-other-plan: a store that has not turned another plan's renewal off, or moved the new plan's next bill,
//     in eight tries (§48.6);
//   - compute-suspend-missed: a suspension or resumption the network's enclaves did not take;
//   - compute-notice-unowed: a billing notice in a process that sends none;
//   - compute-abuse-hold-unprojected, compute-abuse-hold-enclaves, compute-sales-unheard, compute-purchase-review,
//     compute-broker-route-fault: warnings, not pages: a hold the brokers read late, a hold whose network's enclaves
//     still ran when its command answered, a broker that does not hear whether credit may be sold, a purchase a person
//     reviews, and a broker handler's own fault, whose request was refused;
//   - compute-cache-day: a model below the cache floor or down ten points from its previous week.
//
// Its liveness is the settlement lag's gauge, which the broker publishes while it runs.

import (
	"strconv"
)

// SIGNALS.md §33.1's signal.
func NewComputeLedgerSignal() Signal {
	return newComputeFamilySignal(computeLedgerFamily())
}

// Keep the operator page and monitor finding on the same procedure (QD-1636 through QD-1638).
const (
	computeSuspendMissedAction = "The ledger holds the state and the enclaves' side failed: a suspended network's enclaves may run on unpaid, or a paying one's stay stopped. compute_suspend's next pass tries a standing suspension again; a resumption waits for the account's next change. Read the process's log for the store that failed, and compare the network's enclave rows with its account."
	computeNoticeUnowedAction  = "People were not told of a low balance, a suspension or a deletion of their storage. The process started without its notifier (server's controller.InstallComputeNotices): roll it back, then read which accounts changed state since and tell them before any deletion date passes."
)

// The ledger's family.
func computeLedgerFamily() *computeFamily {
	return &computeFamily{
		family: computeFamilyLedger, number: "33.1", key: "compute-ledger", name: "Compute ledger",
		probeId: "compute/ledger", liveness: computeMetricSettlementLag, unobservableClass: "compute-ledger-unobservable",
		rules: []*computeRule{
			{
				class: "compute-settlement-lag",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{"lag": computeGauge(environment, settings, computeMetricSettlementLag, "")}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					lag, ok := values["lag"]
					return ok && settings.SettlementLagMax.Seconds() < lag, "lag_seconds=" + strconv.FormatFloat(lag, 'f', 0, 64), ok
				},
				symptom: "settlement lags past 60 s",
				action:  "compute_settle on taskworker: its last run, Postgres's health, a network fence held; restart the job's chain, never edit a hold in Redis",
			},
			{
				class: "compute-op-stale",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"open":    computeGauge(environment, settings, computeMetricOpOldestSeconds, "", `state="open"`),
						"settled": computeGauge(environment, settings, computeMetricOpOldestSeconds, "", `state="settled"`),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					open, hasOpen := values["open"]
					settled, hasSettled := values["settled"]
					observed := "open_seconds=" + strconv.FormatFloat(open, 'f', 0, 64) + " settled_seconds=" + strconv.FormatFloat(settled, 'f', 0, 64)
					return settings.OpOpenMax.Seconds() < open || settings.OpSettledUnbookedMax.Seconds() < settled, observed, hasOpen && hasSettled
				},
				symptom: "an operation row is open past 24 hours, or settled and unbooked past 60 s",
				action:  "compute_op_recover's and compute_settle's last runs; a row open 24 hours is released at no charge, its cost URnetwork's: let the job do it",
			},
			computeAlarmRule(
				"compute-rollup-mismatch",
				[]string{"rollup_day", "rollup_total"},
				"a day's spend rollup differs from its charges, or a network's totals from its day rows and pruned sums",
				"compute_rollup_day's alarm names the day and network; take no partition by hand, and file the difference with the rows that show it",
			),
			computeAlarmRule(
				"compute-other-plan",
				[]string{"other_plan"},
				"a store has not ended another compute plan's renewal, or moved the new plan's next bill past its paid days, in eight tries",
				"compute_other_plan's rows of 8 tries and more name the network, the store and the days owed; end the renewal or move the bill in the store's own console before it bills, and refund a month billed twice",
			),
			computeAlarmRule("compute-suspend-missed", []string{"suspend_listener"},
				"a network's suspension or resumption did not reach its enclaves",
				computeSuspendMissedAction,
			),
			computeAlarmRule("compute-notice-unowed", []string{"notice_unowed"},
				"a billing notice was owed and this process has nothing that sends one",
				computeNoticeUnowedAction,
			),
			computeAlarmWarnRule("compute-abuse-hold-unprojected", []string{"abuse_hold_projection"},
				"an abuse hold or its end did not reach the brokers at once",
				"the hold is committed and every broker reads it once the old projection expires: check Redis, and run the hold's command again to project it now",
			),
			computeAlarmWarnRule("compute-abuse-hold-enclaves", []string{"abuse_hold_listener"},
				"a network held for abuse still had enclaves running when the hold's command answered",
				"the hold stands and the compute block goes on stopping them: read its log for the provider that does not take the stop, and run the hold's command again until it answers stopped",
			),
			computeAlarmWarnRule("compute-sales-unheard", []string{"sales_questions"},
				"a broker does not hear the questions whether a network may buy compute credit",
				"where no other broker answers, credit, compute plans and pay as you go read \"Not on sale right now\" for everybody: the broker's log says why Redis refused its subscription; the broker asks for it only at its start, so repair Redis and restart it",
			),
			computeAlarmWarnRule("compute-purchase-review", []string{"purchase_flagged", "purchase_refused", "purchase_mismatch", "purchase_refund_partial", "purchase_dispute_won", "purchase_card_detached", "purchase_closed_refunded", "paygo_setup_unused"},
				"a purchase of compute credit waits for a person's review",
				"api's log names the kind: settle a partial refund or a dispute won with an adjustment, review a flagged store purchase or a refused payer, and find what made a payment no checkout of ours made; a detached card, a closed network's refund or a pay as you go setup that could not be used, whose page says why, needs nothing more",
			),
			computeAlarmWarnRule("compute-broker-route-fault", []string{"refusal_code", "hijack_route", "stream_route", "stream_deadline"},
				"a broker route answered in a way its row does not allow and was refused",
				"a fault of the release, never of a caller: the broker's log names the route; the request was refused whole, so file it, and roll the release back where §31's failure signals rise with it",
			),
			{
				class:   "compute-cache-day",
				groupBy: "model",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{"alarm": computeGauge(environment, settings, computeMetricCacheDay, "model")}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					alarm, ok := values["alarm"]
					return alarm > 0, "alarm=" + strconv.FormatFloat(alarm, 'f', 0, 64), ok
				},
				symptom: "a model's cached input share is below 80% or down ten points from its seven-day median",
				action:  "compare the model's last two bench reports and template probe, then check provider routing and cache lifetime",
			},
		},
	}
}
