package monitor

// Signal compute-providers implements SIGNALS.md §33.2 (CSRV-M12-06; DESIGN-COMPUTE §14.7, §4, §5, §6.6, §6.7, §10):
// the providers' and the treasury's pages, each a minute from Mimir while monitor.yml's compute block enables the
// providers family (compute_signals.go), each provider its own target by its catalog id:
//
//   - compute-provider-failing: a provider failing every call for 5 minutes;
//   - compute-attestation-failures: attestation failures above 5% of a provider's attestations for 10 minutes;
//   - compute-provider-balance-low: compute_provider_balance's page (GAMMA-M12-10), a provider's balance under its
//     method's page line of its forecast (gamma 3 days, a prepaid account 5, QD-1776) or unreadable after its tries;
//   - compute-gamma-unknown-spend: the legacy gamma_unknown_spend alarm for an unexplained wallet movement;
//   - compute-provider-uncredited: a gamma payment uncredited after 48 hours, its provider suspended (§10.9);
//   - compute-direct-settle-unread: a direct provider compute_direct_settle cannot ask about its calls (§14.5, §6.6);
//   - compute-direct-zero-retention: a provider did not show the zero retention the policy requires (§6.6, QD-1475);
//   - compute-direct-receipts, compute-direct-receipts-suspend: a provider taken out of the catalog for its day's
//     failed receipts, or that should have been (§6.6);
//   - compute-direct-mismatch-flag: a mismatch the ledger did not keep, which §9.11's refusal counts by;
//   - compute-direct-settlement-key: the broker's settlement key does not read, so it authorizes no direct call (§6.6);
//   - compute-direct-substitution, compute-direct-mismatch: warnings, not pages, as one overrun is (§14.7): a device's
//     lie makes a mismatch as well as a provider does;
//   - compute-chutes-uncounted: a warning, a Chutes answer without its count, which is not passed on and costs nothing;
//   - compute-reconcile-gap: compute_reconcile's gap over 1%;
//   - compute-dispute-rate: disputes from at least 3 networks past 0.5% of a provider's requests in a day;
//   - compute-dispute-day: the same line by the ledger's own count of the UTC day, which outlives a broker's restart;
//   - compute-provider-balance-unpaged: a low balance the broker could not record for compute-provider-balance-low;
//   - compute-canary-gap: compute_canary's gap over 2%;
//   - compute-margin-low: a provider's realized margin under 5% for a week, business hours;
//   - compute-direct-worst-case-rise: a direct provider's costliest worst case above its value an hour before;
//   - compute-model-instances-low: a provider's listed TEE model served by fewer than E7's 2 instances (§4.3).
//
// Its liveness is the calls' counter, which the broker publishes while it runs.

import (
	"strconv"
)

// SIGNALS.md §33.2's signal.
func NewComputeProvidersSignal() Signal {
	return newComputeFamilySignal(computeProvidersFamily())
}

// A per-provider gauge's rule: fires where the gauge is past the line, below it when below is true.
func computeProviderGaugeRule(class string, metric string, line func(settings *ComputeMonitorSettings) float64, below bool, symptom string, action string) *computeRule {
	return &computeRule{
		class:   class,
		groupBy: "provider",
		expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
			if below {
				return map[string]string{"value": computeGaugeMin(environment, settings, metric, "provider")}
			}
			return map[string]string{"value": computeGauge(environment, settings, metric, "provider")}
		},
		judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
			value, ok := values["value"]
			observed := "value=" + strconv.FormatFloat(value, 'g', 6, 64) + " line=" + strconv.FormatFloat(line(settings), 'g', 6, 64)
			if below {
				return ok && value < line(settings), observed, ok
			}
			return ok && line(settings) < value, observed, ok
		},
		symptom: symptom,
		action:  action,
	}
}

// Keep the operator page and monitor finding on the same procedure (QD-1636 through QD-1638).
const (
	computeProviderBalanceAction        = "Check sidecarctl compute payout status. For gamma use sidecarctl compute treasury topup to reach 7 days. Fund a manual account to 14 days and record the payment once with sidecarctl compute payout record. Chutes USDC requires K-112."
	computeModelInstancesAction         = "compute_provider_prices' log names the model, which stays listed and takes no new work. Ask the provider for more instances of it: the first hourly read that counts 2 lists it again. Record E7 at the provider's next G-PROV-any."
	computeProviderUncreditedAction     = "The provider is suspended until the payment is settled, which sidecarctl compute payout status lists first. Raise it with the provider, mark it with sidecarctl compute payout record --method=gamma --credited, at 0 dollars where it is written off, then run sidecarctl compute provider resume."
	computeDirectSettleUnreadAction     = "taskworker's compute_direct_settle log names the provider and what is missing: its api_key_hotkey in compute_gamma.yml, its direct line in the compute policy, its row's gate, or taskworker's signer for its K_P. Nobody is charged meanwhile, and each hold goes back when its call's day ends. Give what is missing, or take the provider out of the policy."
	computeDirectZeroRetentionAction    = "The broker's log names the provider. A prompt may have been kept against the signed policy. If the provider's own account of the call confirms it, suspend it with sidecarctl compute provider suspend, raise it under its agreement, and resume it only once it answers. A modified client can also cause one alarm, so compare networks first."
	computeDirectReceiptsAction         = "The broker suspended the provider, which takes no new direct call. Read its log for the day's counts, compare the receipts with the provider's usage records and raise the fault with it. Resume it with sidecarctl compute provider resume once the review explains them."
	computeDirectReceiptsSuspendAction  = "The provider still takes calls, and the broker does not try again that UTC day. Suspend it now with sidecarctl compute provider suspend, then review its receipts as for compute-direct-receipts. The broker's log says why the row was not written."
	computeDirectMismatchFlagAction     = "A mismatch has no compute_direct_mismatch row, so §9.11's rule does not count it. Read the broker's log for the Postgres fault and repair it. The call's charge row keeps the served model: review the provider's calls of that minute there."
	computeDirectSettlementKeyAction    = "Every direct call is refused, and none in flight settles from its device, until the compute block reads compute-settlement-tag.yml from its vault: one member, key, the base64 of 32 random bytes. Restore the file, the same key where calls are open: the block reads it again by itself. compute_direct_settle goes on settling meanwhile."
	computeDisputeDayAction             = "The broker's log names the provider and the counts, which the ledger keeps across restarts where compute-dispute-rate's gauges start over. Review the charges held in compute_dispute and the canary's results. A provider over-reporting leaves the catalog by the policy's next line."
	computeProviderBalanceUnpagedAction = "compute-provider-balance-low may stay silent for this provider. The broker's log names it: treat the balance as low, read sidecarctl compute payout status and fund it as for compute-provider-balance-low."
	computeGammaUnknownSpendAction      = "Confirm the payment stop and signer acknowledgment. Reconcile finalized wallet counts against operator receipts and follow the two-operator clear procedure."
)

// The providers' family.
func computeProvidersFamily() *computeFamily {
	return &computeFamily{
		family: computeFamilyProviders, number: "33.2", key: "compute-providers", name: "Compute providers",
		probeId: "compute/providers", liveness: computeMetricProviderCalls, unobservableClass: "compute-providers-unobservable",
		rules: []*computeRule{
			{
				class:   "compute-provider-failing",
				groupBy: "provider",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"calls": computeIncrease(environment, computeMetricProviderCalls, settings.ProviderFailingWindow, "provider"),
						"ok":    computeIncrease(environment, computeMetricProviderCalls, settings.ProviderFailingWindow, "provider", `outcome="ok"`),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					calls, ok := values["calls"]
					succeeded := values["ok"]
					return ok && 0 < calls && succeeded <= 0, computeShareText("ok", succeeded, calls), ok
				},
				symptom: "a provider is failing every call for 5 minutes",
				action:  "read the provider's status and compute_canary's last run; calls fail with a named error, never another model; a suspended account is the provider adapters' runbook",
			},
			{
				class:   "compute-attestation-failures",
				groupBy: "provider",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"all":    computeIncrease(environment, computeMetricAttestations, settings.AttestationFailureWindow, "provider"),
						"failed": computeIncrease(environment, computeMetricAttestations, settings.AttestationFailureWindow, "provider", `result="failed"`),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					all, ok := values["all"]
					failed := values["failed"]
					return ok && 0 < all && settings.AttestationFailureShare < failed/all, computeShareText("failed", failed, all), ok
				},
				symptom: "attestation failures pass 5% of a provider's attestations for 10 minutes",
				action:  "find the failing check in the metric's reason; a provider's new image not yet in the policy is a sitting the same day; never widen a profile to pass it",
			},
			{
				// the check's decision as it made it, its days beside it where a read gave them: the page line
				// depends on the provider's method, which the check knows and the monitor does not
				class:   "compute-provider-balance-low",
				groupBy: "provider",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						"page": computeGauge(environment, settings, computeMetricProviderBalancePage, "provider"),
						"days": computeGaugeMin(environment, settings, computeMetricProviderBalanceDays, "provider"),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					page, ok := values["page"]
					observed := "page=" + strconv.FormatFloat(page, 'g', 6, 64) + " days=unknown"
					if days, read := values["days"]; read {
						observed = "page=" + strconv.FormatFloat(page, 'g', 6, 64) + " days=" + strconv.FormatFloat(days, 'f', 2, 64)
					}
					return ok && 1 <= page, observed, ok
				},
				symptom: "a gamma balance under 3 days, a manual account under 5 days, an unreadable balance or a Chutes hold shortfall",
				action:  computeProviderBalanceAction,
			},
			computeAlarmRule(
				"compute-chain-stopped",
				[]string{"compute_chain_stopped", "compute_chain_watch_unreadable", "compute_chain_stop_delivery"},
				"the payment stop stands, the signer has not acknowledged, or a wallet count cannot be verified",
				"read sidecarctl compute chains status, inspect the signer and compare wallet counts with recorded transactions before authorizing a clear",
			),
			computeAlarmRule(
				"compute-gamma-unknown-spend",
				[]string{"gamma_unknown_spend"},
				"an unexplained finalized gamma wallet movement",
				computeGammaUnknownSpendAction,
			),
			computeAlarmRule(
				"compute-provider-uncredited",
				[]string{"compute_provider_uncredited"},
				"a gamma payment stands uncredited 48 hours after it was paid, and its provider takes no new work",
				computeProviderUncreditedAction,
			),
			computeAlarmRule(
				"compute-direct-settle-unread",
				[]string{"direct_settle_unread"},
				"compute_direct_settle cannot ask a direct provider about its calls, so one whose receipt is lost stays held, uncharged, for up to 24 hours",
				computeDirectSettleUnreadAction,
			),
			computeAlarmRule(
				"compute-direct-zero-retention",
				[]string{"direct_zero_retention"},
				"a direct provider did not show zero retention on a call the policy requires it of",
				computeDirectZeroRetentionAction,
			),
			computeAlarmRule(
				"compute-direct-receipts",
				[]string{"direct_receipts"},
				"a direct provider's receipts failed past 0.5% of a UTC day's calls, from at least 3 networks, and it left the catalog",
				computeDirectReceiptsAction,
			),
			computeAlarmRule(
				"compute-direct-receipts-suspend",
				[]string{"direct_receipts_suspend"},
				"a direct provider whose receipts failed was not suspended and still takes calls",
				computeDirectReceiptsSuspendAction,
			),
			computeAlarmRule(
				"compute-direct-mismatch-flag",
				[]string{"direct_mismatch_flag"},
				"a direct call's model mismatch was not kept with the ledger",
				computeDirectMismatchFlagAction,
			),
			computeAlarmRule(
				"compute-direct-settlement-key",
				[]string{"settlement_key"},
				"the broker's settlement key does not read, so every direct call is refused",
				computeDirectSettlementKeyAction,
			),
			computeAlarmWarnRule(
				"compute-direct-substitution",
				[]string{"direct_substitution"},
				"a direct provider served a model it listed only after the call was admitted",
				"the provider's own substitution, never the network's: read the broker's log for the provider and raise it with it; one that goes on leaves the catalog",
			),
			computeAlarmWarnRule(
				"compute-direct-mismatch",
				[]string{"direct_mismatch"},
				"a direct provider served another model than the call declared",
				"review the call's compute_direct_mismatch row: the network's own, which stands against its direct calls, or the provider's substitution or no fault, which is dismissed",
			),
			computeAlarmWarnRule(
				"compute-chutes-uncounted",
				[]string{"chutes_usage"},
				"a Chutes answer came without its count of tokens, so none of it went on and it costs nothing",
				"one alone can be an app's request that hides the count; where many come, Chutes changed the form of its count: compare a raw answer with what the broker reads, and suspend it with sidecarctl compute provider suspend until the broker reads it",
			),
			computeProviderGaugeRule("compute-reconcile-gap", computeMetricReconcileGap,
				func(settings *ComputeMonitorSettings) float64 { return settings.ReconcileGapShare }, false,
				"a reconciliation gap passes 1%",
				"compute_reconcile's report: the provider's bill against our charges and spends; a billing fault is raised with the provider before the next week's transfer",
			),
			computeAlarmRule("compute-dispute-day", []string{"dispute_page"},
				"the ledger's count of a provider's disputes passed the page's line for the UTC day",
				computeDisputeDayAction,
			),
			computeAlarmRule("compute-provider-balance-unpaged", []string{"compute_provider_balance"},
				"the broker could not record that a provider's balance is low",
				computeProviderBalanceUnpagedAction,
			),
			{
				class:   "compute-dispute-rate",
				groupBy: "provider",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					return map[string]string{
						// counted as its disputes are: a provider called now and then has calls whose series were born
						// in the window, which increase() leaves out, and a share of fewer calls than there were
						"calls":    computeCounted(environment, settings, computeMetricProviderCalls, settings.DisputeWindow, "provider"),
						"disputes": computeCounted(environment, settings, computeMetricDisputes, settings.DisputeWindow, "provider"),
						"networks": computeGauge(environment, settings, computeMetricDisputeNetworks, "provider"),
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					calls, ok := values["calls"]
					disputes := values["disputes"]
					networks := values["networks"]
					fires := ok && 0 < calls && settings.DisputeShare < disputes/calls && settings.DisputeMinNetworks <= networks
					return fires, computeShareText("disputes", disputes, calls) + " networks=" + strconv.FormatFloat(networks, 'f', 0, 64), ok
				},
				symptom: "disputes from at least 3 networks pass 0.5% of a provider's requests in a day",
				action:  "compare the provider's usage with the devices'; a provider over-reporting leaves the catalog by the policy's next line, its disclosure re-read",
			},
			computeProviderGaugeRule("compute-canary-gap", computeMetricCanaryGap,
				func(settings *ComputeMonitorSettings) float64 { return settings.CanaryGapShare }, false,
				"the canary's gap passes 2%",
				"compute_canary's run against the provider's usage and its bill; as the disputes page",
			),
			computeProviderGaugeRule("compute-margin-low", computeMetricMargin,
				func(settings *ComputeMonitorSettings) float64 { return settings.MarginMinShare }, true,
				"a provider's realized margin is under 5% for a week",
				"compute_reconcile's weekly margins; a price change is the owner's, through the catalog's next prices",
			),
			{
				class:   "compute-direct-worst-case-rise",
				groupBy: "provider",
				expressions: func(environment string, settings *ComputeMonitorSettings) map[string]string {
					selector := sidecarStorageSelector(environment, computeMetricDirectWorstCase)
					return map[string]string{
						"now":    computeGauge(environment, settings, computeMetricDirectWorstCase, "provider"),
						"before": "max by (provider) (" + selector + " offset " + strconv.FormatInt(int64(settings.DirectWorstCaseWindow.Seconds()), 10) + "s)",
					}
				},
				judge: func(settings *ComputeMonitorSettings, values map[string]float64) (bool, string, bool) {
					now, ok := values["now"]
					before, hasBefore := values["before"]
					// a provider with no value an hour ago has risen from none, which its first price read is not
					return ok && hasBefore && before < now, "now=" + strconv.FormatFloat(now, 'f', 0, 64) + " before=" + strconv.FormatFloat(before, 'f', 0, 64), ok
				},
				symptom: "a direct provider's costliest worst case is rising",
				action:  "compute_provider_prices' exposure rule: hold the provider out of direct at the next sitting if the rise outruns the holds",
			},
			computeProviderGaugeRule("compute-model-instances-low", computeMetricModelsUnavailable,
				func(settings *ComputeMonitorSettings) float64 { return 0 }, false,
				"a listed model runs on fewer than 2 of its provider's instances, so it takes no new work",
				computeModelInstancesAction,
			),
		},
	}
}
