package taskworker

import (
	"context"
	"strconv"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/controller/giftcardassets"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/server/taskworker/work"
)

// removedTaskTargets lists scheduled task functions that have been deleted
// or renamed in the codebase. Every start reaps their pending rows (see
// reapRetiredTasks): at claim time deploy version skew is indistinguishable
// from permanent removal, so the runner never gives up on them and cleanup
// must be explicit. Add the full function name whenever a scheduled function
// is deleted or renamed; TestRemovedTaskTargetsAreNotRegistered keeps live
// names off this list.
var removedTaskTargets = []string{
	// split into ScheduleRefreshFree/Pro/ReferralTransferBalances
	"github.com/urnetwork/server/controller.RefreshTransferBalances",
	// user_auth_attempt is dropped: auth attempts are counted in Redis
	// (model/auth_model_attempt.go), so nothing wrote or read the table
	"github.com/urnetwork/server/taskworker/work.RemoveExpiredAuthAttempts",
	// the legacy settlement queue retired with legacy_settlement_intent
	// (PARTITION-MAINTENANCE-PLAN.md, Part B): the 16 flush_legacy_settlements
	// shard dispatchers and the per-payer and per-source owner turns they
	// published
	"github.com/urnetwork/server/taskworker/work.FlushLegacySettlements",
	"github.com/urnetwork/server/model.ApplyLegacyPayerSettlements",
	"github.com/urnetwork/server/model.ApplyLegacySourceSettlements",
	// the capability probe retired once URL turns measured post-quantum and
	// windows (FP2-PROTOCOL.md §12.4); a chain that was not switched
	// off yet leaves a row here
	"github.com/urnetwork/server/taskworker/work.CapabilityProbe",
	// USDC provider payouts ended (owner decisions 2026-11-12 and 2026-11-13):
	// each payment's send and status check, under both of its names. Only a
	// pending payment was ever scheduled, and none is left.
	"github.com/urnetwork/server/controller.AdvancePayment",
	"bringyour.com/bringyour/controller.AdvancePayment",
	// the drain of the provider totals rows that settlement queued before
	// 2026-11-11 (BILLING-SPLIT.md): one chain without content of its own. The
	// rows it read are never listed here, because each held a credit.
	"github.com/urnetwork/server/model.DrainLegacyProviderTotals",
}

// Every statement of a startup scheduling or reap transaction ends on the
// server within this bound. Stopping a candidate, as warp does when its
// readiness poll times out, only closes its socket, and PostgreSQL notices
// that only after the running statement ends. An unbounded statement thus
// outlives its process while it holds, or queues for, the run-once rows that
// later candidates and live workers share. A timed-out scheduling attempt
// fails with a retryable startup read error, which the startup owner retries.
var taskworkerStartupStatementTimeout = 10 * time.Second

// Applies the bound to the caller's transaction only.
func boundStartupStatementsInTx(ctx context.Context, tx server.PgTx) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT set_config('statement_timeout', $1, true)`,
		strconv.FormatInt(taskworkerStartupStatementTimeout.Milliseconds(), 10),
	))
}

// InitTasks schedules the recurring tasks, then reaps retired rows. It backs
// the `init-tasks` subcommand. A serving worker schedules before readiness and
// reaps after admission instead (see startTaskworkerRuntime).
func InitTasks(ctx context.Context) {
	initTaskSchedule(ctx)
	reapRetiredTasks(ctx)
	controller.ApplyBlobRetention(ctx)
}

// Scheduling is the bounded startup work that readiness waits on. Its
// transaction holds every shared run-once row it upserts until commit, so it
// runs nothing else: retired-row cleanup is reapRetiredTasks, and long-lived
// retention observers start after the process acquires its runtime owner.
// After the commit the expiry sweep starts on a fresh pass; a row held by a
// run in flight is retried in the background (startup_close_expired.go).
func initTaskSchedule(ctx context.Context) {
	// Run-once upserts merge independently with live claim updates. A fixed
	// snapshot needlessly retries the entire initializer whenever a claim wins.
	server.Tx(ctx, func(tx server.PgTx) {
		boundStartupStatementsInTx(ctx, tx)
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()

		// **important** make sure the required functions are loaded in `InitTaskWorker`
		// work.ScheduleWarmEmail(clientSession, tx)
		work.ScheduleExportStats(clientSession, tx)
		work.ScheduleExportProvidersMap(clientSession, tx)
		work.ScheduleBackfillClock(clientSession, tx, server.NowUtc())
		work.ScheduleWebSearchAnalytics(clientSession, tx)
		work.ScheduleRemoveExpiredAuthCodes(clientSession, tx)
		// the feedback log uploads' rows and files and the crash reports past
		// their retention, whether or not MinIO's lifecycle scanner runs
		// (controller/blob_reaper.go)
		work.ScheduleRemoveExpiredUploads(clientSession, tx)
		work.ScheduleMaintainNetworkSessions(clientSession, tx)
		work.ScheduleSampleSessionLevels(clientSession, tx)
		controller.ScheduleAppleOfferCodeTopUp(clientSession, tx, server.NowUtc().Add(1*time.Hour))
		controller.ScheduleOnboardingResultsStep(clientSession, tx)
		controller.ScheduleOnboardingEmailTrackerSync(clientSession, tx, server.NowUtc())
		// the onboarding campaign sweep: its first run repairs the rows whose E1
		// was lost before E1 committed with the row
		controller.ScheduleOnboardingCampaignSweep(clientSession, tx, server.NowUtc())
		// the re-engagement scan (02:30 UTC; inert until reengagement.yml enables it)
		controller.ScheduleReengagementScan(clientSession, tx, controller.NextReengagementScanAt(server.NowUtc()))
		// the re-engagement results rollup (02:45 UTC, after the scan)
		controller.ScheduleReengagementResultsRollup(clientSession, tx, controller.NextReengagementResultsRollupAt(server.NowUtc()))
		// the service reminders (03:00 UTC; each kind off until reengagement.yml turns it on)
		controller.ScheduleServiceReminders(clientSession, tx, controller.NextServiceRemindersAt(server.NowUtc()))
		controller.ScheduleSubscriptionMetricsSync(clientSession, tx, server.NowUtc())
		controller.ScheduleDeliverAccountMessages(clientSession, tx)
		// the gift orders' retention (04:15 UTC): cards and personal data
		// 30 days after an order's last email
		controller.ScheduleGiftRetention(clientSession, tx, controller.NextGiftRetentionAt(server.NowUtc()))
		// moves queued gift years up when the paid Pro ahead of them ends early (hourly)
		controller.ScheduleRebaseQueuedGiftYears(clientSession, tx)
		// the hourly Stripe dunning sweep: owes the payment-failed notices a
		// webhook missed (controller/subscription_stripe_dunning_sweep.go)
		controller.ScheduleSweepStripeDunning(clientSession, tx)
		// the daily pass over the unsubscribes Brevo keeps
		// (controller/brevo_unsubscribe_sync.go)
		controller.ScheduleBrevoUnsubscribeSyncAtStart(clientSession, tx)
		// the hourly abandoned payment sheet sweep: cancels the sheets left
		// without a card for over a day
		// (controller/subscription_stripe_abandoned_sheet_sweep.go)
		controller.ScheduleSweepStripeAbandonedSheets(clientSession, tx)
		// work.SchedulePopulateAccountWallets(clientSession, tx)
		work.ScheduleOpenContractClosuresOnStartup(clientSession, tx)
		work.ScheduleCloseContractDeadlines(clientSession, tx)
		// drains the payers of grants that ended with escrow still unsettled
		model.ScheduleCloseStrandedGrantContracts(clientSession, tx)
		// idle until contract_close.yml enables it
		work.ScheduleReapScheduledContractCloses(clientSession, tx)
		for i := range work.DefaultCloseExpiredContractsBlockSize {
			work.ScheduleCloseExpiredContracts(clientSession, tx, i, false)
		}
		work.ScheduleCloseExpiredNetworkClientHandlers(clientSession, tx)
		work.ScheduleRemoveDisconnectedNetworkClients(clientSession, tx)
		work.ScheduleRemoveRetiredHostedNetworkClients(clientSession, tx)
		work.ScheduleRemoveRetiredHostedProxyClients(clientSession, tx)
		work.ScheduleSweepProxyExits(clientSession, tx)
		work.ScheduleRetryHeldProxyExits(clientSession, tx)
		// the replaced OpenVPN profiles and WireGuard peers past their
		// expire_time (hourly)
		work.ScheduleRemoveExpiredProxyOpenVpnProfiles(clientSession, tx)
		work.ScheduleRemoveExpiredProxyWgPeers(clientSession, tx)
		work.ScheduleRemoveGoneStClientKeyHistory(clientSession, tx)
		// registration v2's re-issue and v1 purge, idle while st.yml keeps
		// them off (controller/st_client_key_registration_v2.go)
		work.ScheduleReissueStClientKeyHistoryV2(clientSession, tx)
		work.SchedulePurgeStClientKeyHistoryV1(clientSession, tx)
		work.ScheduleRemoveExpiredSessionState(clientSession, tx)
		// the lingering origins' side table past its prune time
		// (model/contract_origin_linger.go)
		work.ScheduleRemoveExpiredContractOriginLinger(clientSession, tx)
		// the durable idempotency records past their expiry
		// (model/http_idempotency_record_retention.go)
		work.ScheduleRemoveExpiredHttpIdempotencyRecords(clientSession, tx)
		// the Services form's requests past their 12 months
		// (model/services_retention_model.go)
		work.ScheduleRemoveExpiredServicesRequests(clientSession, tx)
		// the clients of the agent keys that ended, or will, that no
		// transaction scheduled (model/agent_key_end.go)
		model.ScheduleAgentKeyEnds(clientSession, tx)
		work.ScheduleSweepOrphanNetworkClientData(clientSession, tx)
		// the location, latency and speed rows of closed connections, every
		// 30 s (owner decision 65; model/network_client_connection_dependents_sweep.go)
		work.ScheduleSweepClosedConnectionDependents(clientSession, tx)
		work.ScheduleSweepOrphanContractData(clientSession, tx)
		task.ScheduleTaskCleanup(clientSession, tx)
		work.ScheduleBackfillInitialTransferBalance(clientSession, tx)
		work.ScheduleIndexSearchLocations(clientSession, tx)
		// the three data grants run on three different schedules: free
		// daily, pro at each network's own subscription cycle (granted at
		// renewal, swept hourly), referral every referral period
		controller.ScheduleRefreshFreeTransferBalances(clientSession, tx)
		// half an hour into the day, a day that stopped is finished
		controller.ScheduleCheckFreeTransferBalances(clientSession, tx)
		controller.ScheduleRefreshProCycleTransferBalances(clientSession, tx)
		// each Embed allowance's month (hourly, and at the start of each
		// month; model/network_embed_grant_model.go)
		controller.ScheduleRefreshEmbedTransferBalances(clientSession, tx)
		// records each Pro (Founder) row's conversion, lapse and loss (hourly)
		controller.ScheduleSweepNetworkFounders(clientSession, tx)
		controller.ScheduleRefreshReferralTransferBalances(clientSession, tx)
		controller.ScheduleRebuildPointsLeaderboard(clientSession, tx)
		// the SN Top board: one snapshot per tempo (LEADERTOP.md §8)
		controller.ScheduleComputeSnTopSnapshot(clientSession, tx)
		controller.ScheduleAwardOperatorBlockPoints(clientSession, tx)
		work.ScheduleSetMissingConnectionLocations(clientSession, tx)
		work.ScheduleRemoveLocationLookupResults(clientSession, tx)
		work.ScheduleRemoveCompletedContracts(clientSession, tx)
		// runs at the code's horizon unless the runtime control
		// `{contract_horizon}control` sets another or turns it off
		work.ScheduleRemoveContractsPastHorizon(clientSession, tx)
		// idle until the runtime control `{contract_origin_unlink}control`
		// sets a mode
		work.ScheduleUnlinkContractOrigins(clientSession, tx)
		// the prober shard generations past their retention; idle until the
		// runtime control `{prober_retention}control` sets a mode
		work.ScheduleRemoveProberShardGenerations(clientSession, tx)
		// a settled prober pass's window clients an hour past its deadline,
		// in the same control's mode
		work.ScheduleRemoveProberShardWindows(clientSession, tx)
		work.ScheduleReconcileNetEscrow(clientSession, tx)
		work.ScheduleDbMaintenance(clientSession, tx, 0)
		// seeded only when its chain has no task (PARTITION-MAINTENANCE-PLAN.md A4)
		work.ScheduleMeasureDbBloat(clientSession, tx)
		work.ScheduleVacuumHotTables(clientSession, tx)
		work.ScheduleWarmNetworkGetProviderLocations(clientSession, tx)
		work.ScheduleRemoveExpiredWalletAuthChallenges(clientSession, tx)
		work.ScheduleRemoveExpiredWalletNonces(clientSession, tx)
		work.ScheduleRemoveExpiredProviderEgressLocations(clientSession, tx)
		work.ScheduleRemoveExpiredProviderUrlProbeRuns(clientSession, tx)
		work.ScheduleProberBootstrap(clientSession, tx)
		// no geolocation-source pin refresh: its sources are gone
		// (connect/GEOMAP.md D24), and a pending row drains through the
		// registered task below without scheduling a successor
		work.ScheduleProviderEgressProbeTasks(clientSession, tx)
		// active bandwidth samples in a shard of their own, apart from the
		// URL probe's sampled-only quality tunnels
		work.ScheduleProviderBandwidthProbe(clientSession, tx)
		work.ScheduleRefreshEgressDestinations(clientSession, tx)
		work.ScheduleRollupProviderEgressTallies(clientSession, tx)
		// a URL TLS finding excludes its provider only once judged its own
		// (model/provider_egress_tls_verdict.go)
		work.ScheduleJudgeProviderEgressTlsFindings(clientSession, tx)
		// a provider whose contracts carry nothing leaves every bucket and
		// count until it carries again (model/provider_zero_carry.go)
		work.ScheduleJudgeProviderZeroCarry(clientSession, tx)
		work.ScheduleSetProviderRealCountries(clientSession, tx)
		// URL outcomes measured while our own platform was overloaded are
		// recorded but not scored (model/provider_egress_url_overload.go)
		work.ScheduleJudgeProviderEgressUrlOverload(clientSession, tx)
		work.ScheduleExtenderProbe(clientSession, tx)
		work.ScheduleExtenderPublish(clientSession, tx)
		// the public seed bundle and its mirror check
		// (connect/EXTENDER-UPDATE2.md §2); idle until extender.yml enables
		// the seed block
		work.ScheduleExtenderSeed(clientSession, tx)
		// lag.dev measurement certificates and names (lag.dev/PLAN.md C5-C9);
		// both idle until extender.yml enables the measurement block
		work.ScheduleExtenderMeasurementIssue(clientSession, tx)
		work.ScheduleExtenderMeasurementDns(clientSession, tx)
		// probes of the measurement api, which the lag.dev sample reads
		// (lag.dev/PLAN.md A4); idle likewise
		work.ScheduleExtenderMeasurementProbe(clientSession, tx)
		work.ScheduleRemoveOldExtenderLatencies(clientSession, tx)
		work.ScheduleRemoveExpiredPings(clientSession, tx)
		work.ScheduleDeriveLocations(clientSession, tx)
		work.ScheduleRemoveExpiredBulkClientRemovalQuota(clientSession, tx)
		work.ScheduleRemoveOldAuditNetworkEvents(clientSession, tx)
		// §7.11's admin event log past its 400 days; a no-op without MG1
		work.ScheduleRemoveOldNetworkAdminEvents(clientSession, tx)
		// §8.9's acks past their 7 days; a no-op without MG2
		work.ScheduleRemoveOldNetworkAclAcks(clientSession, tx)
		// §8.11's invites past their window; a no-op without MG6
		work.ScheduleRemoveExpiredNetworkAclInvites(clientSession, tx)
		// §7.8's rev/ objects 20 minutes after their last write; deletes
		// nothing in a process with no first metadata cluster
		work.ScheduleSweepSidecarRev(clientSession, tx)
		// §18.8's ephemeral clients reaped every 60 s by their lease and
		// newest disconnect; not scheduled without MG1
		work.ScheduleReapEphemeralClients(clientSession, tx)
		// §7.9's log retention every hour, through the process's sequencer;
		// not scheduled without MG2
		work.ScheduleConfigLogRetention(clientSession, tx)
		// §7.6's verified domains looked up again once a day and dropped
		// after 7 failed days, a pass every hour; not scheduled without MG6
		work.ScheduleNetworkDomainRecheck(clientSession, tx)
		// §7.6's SCIM changes deleted past their 7 days, a pass every hour; not
		// scheduled without MG6
		work.ScheduleRemoveExpiredNetworkScimChanges(clientSession, tx)
		// the ends of memberships that waited for the team's admins, a pass every
		// five minutes; not scheduled without their group
		work.ScheduleEndWaitingNetworkMemberRemovals(clientSession, tx)
		// the joins of invited devices nobody admitted in 30 days, a pass every
		// hour; not scheduled without MG6
		work.ScheduleRemoveExpiredNetworkInviteJoins(clientSession, tx)
		// §7.11's admin events posted to each team's SIEM webhooks every 60 s,
		// a failing one retried for 24 hours; not scheduled without MG1 and MG6
		work.ScheduleNetworkAuditWebhookDelivery(clientSession, tx)
		// §21's actions owed an effect or a mailed record; not scheduled without MG5
		work.ScheduleAbuseActionPass(clientSession, tx)
		// §21's mail pass each minute, kicked at once by a suspension request: the
		// feedback loops' complaints as cases, SMTP's halts as cases and actions,
		// §21.4's suspension at the third halt in 30 days; not scheduled without
		// MG5
		work.ScheduleAbuseMailPass(clientSession, tx)
		// §21.8's review clocks each minute: cases past their clock counted,
		// open notices paged again under their case's key; not scheduled
		// without MG5
		work.ScheduleAbuseClockPass(clientSession, tx)
		// §21.5's breakers each 5 minutes: the shared measures sampled, the level and the listed sending addresses
		// written as abuse_action rows with no network; not scheduled without MG5 and MG9
		work.ScheduleAbuseBreakers(clientSession, tx)
		// §21.7's restricted rows past their until_time re-derived every hour;
		// not scheduled without MG5
		work.ScheduleAbuseStandingPass(clientSession, tx)
		// §21.6's scanners, each hourly: Web Risk over published hosts and
		// record names, abuse.yml's feeds, and the CT watch over each root;
		// each idles until abuse.yml turns it on, and none is scheduled
		// without MG5
		work.ScheduleAbuseWebRisk(clientSession, tx)
		work.ScheduleAbuseFeeds(clientSession, tx)
		work.ScheduleAbuseCtWatch(clientSession, tx)
		// §21.9's holds: each hour, holds past their expiry end (their evs
		// sweep queued, then their hold/ object, then their rows) and a live
		// row's missing object is put back; ends nothing in a process with no
		// first metadata cluster, and not scheduled without MG5
		work.ScheduleAbuseHoldPass(clientSession, tx)
		// §21.9's copied_rows: each minute, and at once when a hold is placed,
		// every pending hold copy resumes from its parts; not scheduled
		// without MG5
		work.ScheduleAbuseHoldCopy(clientSession, tx)
		// §21.10's ttls each hour: cases 13 months after they close, legal
		// requests and the access log at 3 years, held networks skipped; not
		// scheduled without MG5
		work.ScheduleAbuseRetention(clientSession, tx)
		// §21.7's closure growth once a day, late: a case, no action, for a
		// network whose closures take it past its storage limit; not scheduled
		// without MG2 and MG5
		work.ScheduleAbuseClosureGrowth(clientSession, tx)
		// tls-3's hours rolled up and dropped at 24 h, and its days at 13
		// months; not scheduled without MG5
		work.ScheduleTlsConnectionRollup(clientSession, tx)
		// §13.9's kills lifted once their until has passed, row and key; not
		// scheduled without MG5
		work.ScheduleTlsSuspensionSweep(clientSession, tx)
		// cert-1's rows deleted 30 days past their certificate's end; not
		// scheduled without MG5
		work.ScheduleTlsCertPurge(clientSession, tx)
		// certs' orders taken to their CAs, due certificates renewed from
		// their stored CSRs, and the revocation sweep (§13.8); each runs empty
		// passes until the process installs the engine, and none is scheduled
		// without MG5
		work.ScheduleTlsCertOrders(clientSession, tx)
		work.ScheduleTlsCertRenewals(clientSession, tx)
		work.ScheduleTlsCertRevocations(clientSession, tx)
		// §12.8's CAA walk and canary probe of each strong-mode custom host,
		// at setup and at its newest chain's half-life; empty passes until
		// certs is installed, and not scheduled without MG2, MG5 and MG6
		work.ScheduleTlsCaaChecks(clientSession, tx)
		// Team custom-domain certificates' sweep: renewals queued as successor
		// rows, expiry, spends dropped, warnings; no CA call; not scheduled
		// without MG2, MG5 and MG6
		work.ScheduleTlsCustomSweep(clientSession, tx)
		// §12's journal past 7 days, challenges and canaries past their hour,
		// and zone suspensions past their until; not scheduled without MG5
		work.ScheduleDnsMaintenance(clientSession, tx)
		// §12.7's edge records reconciled with each network's edge grants every
		// hour, what expired removed and what a lost sync missed written; not
		// scheduled without MG2 and MG5
		work.ScheduleDnsEdgeRecords(clientSession, tx)
		// mx-2's hours dropped at 24 h and mx-3's retired host keys at 30
		// days; not scheduled without MG7
		work.ScheduleMailRetention(clientSession, tx)
		// §14.14's four smtpedge jobs: smtp_send's days at 30 days once
		// §21.9's holds have copied them and the report tables and halts at
		// 13 months, the RUA check, sealed copies cleared at 30 days, and
		// retired DKIM selectors out of DNS at 7 days and their rows 30 days
		// later; not scheduled without MG5 and MG9
		controller.ScheduleSmtpRetention(clientSession, tx)
		controller.ScheduleSmtpReconcile(clientSession, tx)
		work.ScheduleSmtpSealedReports(clientSession, tx)
		work.ScheduleSmtpDkimExpiry(clientSession, tx)
		// §15.15's {mxr_} route projection, following the label map and
		// rebuilding a page a run; not scheduled without MG7
		work.ScheduleMailRouteProjection(clientSession, tx)
		work.ScheduleMailRecords(clientSession, tx)
		// §18.7's token pass every 60 s: slots whose master changed reconciled,
		// lost applies swept, removed rows deleted at 24 h; not scheduled
		// without MG8
		work.SchedulePushTokenPass(clientSession, tx)
		// §20.6's spent marks cleared once a network holds an in-window
		// balance with room, every 60 s; not scheduled without MG2
		work.ScheduleQuotaSpentPass(clientSession, tx)
		// §20.14's usage jobs: each closed day's stored bytes, the nightly
		// reconcile of storage_over, the connected sets and spent marks, and
		// the usage tables' retention; not scheduled without MG2
		work.ScheduleRollupServiceUsage(clientSession, tx)
		work.ScheduleReconcileSidecarCounters(clientSession, tx)
		work.ScheduleRemoveExpiredServiceUsage(clientSession, tx)
		// §20.6's service debits applied to their balances, one chain a
		// shard; not scheduled without MG2
		work.ScheduleFlushServiceDebits(clientSession, tx)
		// §20.9's Team periods written at their 00:00:00 UTC anchors; not
		// scheduled without MG6
		controller.ScheduleRefreshTeamTransferBalances(clientSession, tx)
		// §20.9's bought seats: the months no event opens, the seats that became
		// free and the plans that ended; not scheduled without MG6
		controller.ScheduleRefreshTeamSeats(clientSession, tx)
		// §20.9's Meters: Team's meter rows sent to Stripe, and the daily audit
		// of what was sent against Stripe's summaries; not scheduled without MG6
		work.ScheduleReportStripeMeters(clientSession, tx)
		work.ScheduleAuditStripeMeters(clientSession, tx)
		// §20.7's downgrade job, daily: what a network 14 days past its
		// downgrade holds over its tier's limits withheld, a renewal's release,
		// and storage_over; not scheduled without MG2, MG5 and MG6
		work.ScheduleApplyNetworkDowngrades(clientSession, tx)
		// §19.4's downgrade grace pass, hourly: a fall to Community's grace
		// started, its kind read, its warnings sent and its deletion queued as
		// sidecar.yml's downgrade_grace mode allows; not scheduled without MG2
		work.ScheduleDowngradeGracePass(clientSession, tx)
		// the network names' claims and cases, every minute; not scheduled
		// without their tables
		work.ScheduleNetworkNamePass(clientSession, tx)
		work.ScheduleRemoveOldAuditEvents(clientSession, tx)
		work.ScheduleSweepProviderAuditEvents(clientSession, tx)
		work.ScheduleRollupTransferAuditEvents(clientSession, tx)
		work.ScheduleRemoveOldClientReliabilityStats(clientSession, tx)
		work.ScheduleMaintainContractPartitions(clientSession, tx)
		// the close evidence row retention, its own chain since 2026-11-23
		work.ScheduleRemoveExpiredCloseEvidence(clientSession, tx)
		// the partition registry's runway and retention chains (server/db_partition_registry.go)
		work.ScheduleMaintainPartitionRunway(clientSession, tx)
		work.ScheduleMaintainPartitionRetention(clientSession, tx)
		work.ScheduleRollupClientReliabilityStats(clientSession, tx)
		work.ScheduleRollupClientDataUsage(clientSession, tx)
		// seeded only while degraded.yml enables the contract degradation valve
		work.ScheduleCheckContractDegradation(clientSession, tx)
		work.ScheduleUpdateClientReliabilityScores(clientSession, tx)
		work.ScheduleRemoveOldProvideKeyChanges(clientSession, tx)
		work.ScheduleUpdateNetworkReliabilityWindow(clientSession, tx)
		work.ScheduleRemoveOldClientLocationReliabilities(clientSession, tx)
		work.ScheduleRefreshCountryReliabilityMultipliers(clientSession, tx)
		work.ScheduleUpdateClientScores(clientSession, tx)
		work.ScheduleRemoveOldNetworkReliabilityWindow(clientSession, tx)
		work.ScheduleSyncInitialProductUpdates(clientSession, tx)
		work.ScheduleUpdateClientLocations(clientSession, tx)
		work.ScheduleUpdateReliabilities(clientSession, tx, server.NowUtc().Add(-1*time.Hour))
		work.ScheduleUpdateNetworkReliabilities(clientSession, tx)
		work.ScheduleCleanupExpiredPaymentIntents(clientSession, tx)
		work.ScheduleSweepVerifyTrails(clientSession, tx)
		work.ScheduleRollupVerifyProviderStats(clientSession, tx)
		work.ScheduleRemoveOldVerifyProviderStats(clientSession, tx)
		work.ScheduleRollupSearchProviderStats(clientSession, tx)
		work.ScheduleRemoveOldSearchProviderStats(clientSession, tx)
		// the provider list's hourly transfer rollup, its backfill included
		// (model/provider_transfer_rollup.go)
		work.ScheduleRollupProviderTransfer(clientSession, tx)
		work.ScheduleRefreshVerifyProxyEgress(clientSession, tx)
		work.ScheduleStSyncChain(clientSession, tx)
		// the SN top board's live binding census and on-chain incentive
		// (LEADERTOP.md §5.7, §6.2)
		work.ScheduleSnSyncFleetBindings(clientSession, tx)
		work.ScheduleSnReadIncentive(clientSession, tx)
		// the Top 200 claim: nothing is scheduled while binding is closed
		work.ScheduleSnFleetAuto(clientSession, tx)
		work.ScheduleSnFleetAutoRelay(clientSession, tx)
		work.ScheduleSnClaimRelay(clientSession, tx)
		work.SchedulePaymentReconcile(clientSession, tx)
		// crypto payments (controller/crypto_pay_scan.go): the scan and
		// address refill chains of the coins that are on, and the retention
		// unlink
		work.ScheduleCryptoPaymentScans(clientSession, tx)
		work.ScheduleCryptoPaymentUnlink(clientSession, tx)
		// Pay with Gamma (controller/gamma_biller.go): the biller and the
		// watcher, one chain
		work.ScheduleGammaBiller(clientSession, tx)
		// the weekly pay-in sweep (controller/payin_sweep.go): our crypto
		// pay-ins sold for USDC and sent to the demand wallet; shadow unless
		// payins.yml approves live
		work.SchedulePayinSweep(clientSession, tx)
		// lag.dev guest expiry and result retention (lag.dev/PLAN.md A2, A5)
		work.ScheduleSweepLag(clientSession, tx)
		// lag.dev drift tests: runs completed past their report wait, the
		// client_ip hashes of closed tokens, and retention
		// (lag.dev/DRIFTTEST.md E5, K3, R1)
		work.ScheduleSweepLagDrift(clientSession, tx)
		// the drift model's weekly calibration: κ, σ₀ and the relay
		// thresholds from lag.dev's tracks (lag.dev/DRIFTTEST.md V4)
		work.ScheduleLagDriftCalibration(clientSession, tx)
		// the watches of our domains' DNS records and of the certificates CT
		// logs for them (CLOUDFLARE.md G14 in the xops repo); env main only
		work.ScheduleDnsWatch(clientSession, tx)
		work.ScheduleCtWatch(clientSession, tx)
		// the watch of the fronts' post-quantum server keys: alerts on an
		// issue outside the daily schedule and on a key near its end
		// (connect PLATFORM-AUTH.md)
		work.SchedulePlatformAuthWatch(clientSession, tx)
		// the SES account's bounce and complaint rates from CloudWatch, for
		// the warp alert rules that warn before AWS's review lines; env main
		// only
		work.ScheduleSesWatch(clientSession, tx)
		// the HTTPS checks of our public sites' key URLs (CLOUDFLARE.md G14's
		// outside probe, in the xops repo); env main only
		work.ScheduleSiteWatch(clientSession, tx)
	}, server.TxReadCommitted)
	work.ScheduleSettlementAccountingTasks(ctx)
	// After the commit, in its own bounded transactions.
	startCloseExpiredContractsFreshPass(ctx)
}

// Removes pending rows that can never run again: removed targets, which
// otherwise reschedule on the skew backoff forever, and the chains of
// subsystems that configuration disables. Each family deletes in its own
// bounded transaction after scheduling has committed, so a slow or blocked
// reap holds no run-once row, and a serving worker runs it after admission.
// The consistency tradeoff: a retired row can be claimed before its reap. A
// removed target then fails with target-not-found and a disabled family's
// post does not reseed; the delete ignores claims either way. A family that
// fails or times out keeps its rows until the next start reaps them again.
func reapRetiredTasks(ctx context.Context) {
	reap := func(description string, remove func(server.PgTx) int64) {
		server.HandleError(func() {
			var removedCount int64
			server.Tx(ctx, func(tx server.PgTx) {
				boundStartupStatementsInTx(ctx, tx)
				removedCount = remove(tx)
			}, server.TxReadCommitted)
			if 0 < removedCount {
				glog.Infof("[taskworker]reaped %d pending %s\n", removedCount, description)
			}
		})
	}
	for _, functionName := range removedTaskTargets {
		reap("tasks for removed target "+functionName, func(tx server.PgTx) int64 {
			return task.RemovePendingTasksForFunctionInTx(ctx, tx, functionName)
		})
	}
	reap("verification tasks while the subnet is disabled", func(tx server.PgTx) int64 {
		return work.RemoveDisabledVerifyTasks(ctx, tx)
	})
	reap("provider egress probe tasks while probing is disabled", func(tx server.PgTx) int64 {
		return work.RemoveDisabledProviderEgressProbeTasks(ctx, tx)
	})
	reap("contract degradation checks while degraded.yml disables them", func(tx server.PgTx) int64 {
		return work.RemoveDisabledContractDegradationTasks(ctx, tx)
	})
}

// How often a production taskworker checks the bandwidth probe's chain;
// replaced by tests.
var providerBandwidthProbeEnsureInterval = 10 * time.Minute

// Every providerBandwidthProbeEnsureInterval until ctx ends, schedules the
// bandwidth probe's chain again when it has no task row while this
// taskworker's settings switch the probe on
// (work.EnsureProviderBandwidthProbe). The startup schedule covers the
// start; this brings back a chain that a pass on a taskworker with an older
// config, or maintenance, ended since.
func ensureProviderBandwidthProbeChain(ctx context.Context) {
	interval := providerBandwidthProbeEnsureInterval
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		server.HandleError(func() { work.EnsureProviderBandwidthProbe(ctx) })
	}
}

// InitTaskWorker preserves the historical exact Go signature, including
// assignability to func(context.Context) *task.TaskWorker. New callers that
// need non-default settings use InitTaskWorkerWithSettings.
func InitTaskWorker(ctx context.Context) *task.TaskWorker {
	return InitTaskWorkerWithSettings(ctx, nil)
}

// InitTaskWorkerWithSettings creates a TaskWorker with all task targets
// registered. One TaskWorker can be shared with many goroutines calling
// EvalTasks. Passing nil uses the defaults.
func InitTaskWorkerWithSettings(ctx context.Context, settings *task.TaskWorkerSettings) *task.TaskWorker {
	return initTaskWorkerWithSettings(ctx, settings, WorkloadProfileProduction)
}

// initTaskWorkerWithSettings selects targets before the worker can claim rows.
func initTaskWorkerWithSettings(ctx context.Context, settings *task.TaskWorkerSettings, profile WorkloadProfile) *task.TaskWorker {
	taskWorker := task.NewTaskWorker(ctx, taskWorkerSettingsForProfile(settings, profile))

	// the gift cards' fonts and scenes, which link into the taskworker only
	controller.InstallGiftCardAssets(giftcardassets.FS)

	// 2024.11.15 migration from "bringyour.com" to new package

	addProfileTargets(taskWorker, profile,
		task.NewTaskCleanupTaskTarget(),
		// task.NewTaskTargetWithPost(work.WarmEmail, work.WarmEmailPost),
		task.NewTaskTargetWithPost(
			work.ExportStats,
			work.ExportStatsPost,
			"bringyour.com/service/taskworker/work.ExportStats",
		),
		task.NewTaskTargetWithPost(
			work.ExportProvidersMap,
			work.ExportProvidersMapPost,
		),
		task.NewTaskTargetWithPost(
			work.BackfillClock,
			work.BackfillClockPost,
		),
		work.NewMaintainNetworkSessionsTaskTarget(),
		task.NewTaskTargetWithPost(
			work.SampleSessionLevels,
			work.SampleSessionLevelsPost,
		),
		task.NewTaskTargetWithPost(
			work.WebSearchAnalytics,
			work.WebSearchAnalyticsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredAuthCodes,
			work.RemoveExpiredAuthCodesPost,
			"bringyour.com/service/taskworker/work.RemoveExpiredAuthCodes",
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredUploads,
			work.RemoveExpiredUploadsPost,
		),
		// USDC provider payouts ended (owner decisions 2026-11-12 and
		// 2026-11-13); a queued row of these runs once as a no-op
		// (account_payment_work.go)
		task.NewTaskTargetWithPost(
			work.Payout,
			work.PayoutPost,
			"bringyour.com/service/taskworker/work.Payout",
		),
		task.NewTaskTargetWithPost(
			work.ProcessPendingPayouts,
			work.ProcessPendingPayoutsPost,
			"bringyour.com/service/taskworker/work.ProcessPendingPayouts",
		),
		task.NewTaskTargetWithPost(
			work.CancelHungAccountPayments,
			work.CancelHungAccountPaymentsPost,
		),
		task.NewTaskTargetWithPost(
			controller.DeliverAccountMessages,
			controller.DeliverAccountMessagesPost,
		),
		// a paid gift order's cards, then its emails (gift_delivery.go)
		task.NewTaskTargetWithPost(
			controller.GiftRenderCards,
			controller.GiftRenderCardsPost,
		),
		// the gift orders' daily retention
		task.NewTaskTargetWithPost(
			controller.GiftRetention,
			controller.GiftRetentionPost,
		),
		// the gift year queue's hourly reconciliation (gift_requeue_task.go)
		task.NewTaskTargetWithPost(
			controller.RebaseQueuedGiftYears,
			controller.RebaseQueuedGiftYearsPost,
		),
		// after a coin plan's credit: the other plans that renew
		// (crypto_other_plan.go)
		task.NewTaskTargetWithPost(
			controller.TurnOffOtherRenewals,
			controller.TurnOffOtherRenewalsPost,
		),
		// after the credit of a plan paid with gamma or by card: the same
		task.NewTaskTargetWithPost(
			controller.TurnOffRenewalsBesidePlan,
			controller.TurnOffRenewalsBesidePlanPost,
		),
		// after the credit of a card plan that starts later: its next charge
		task.NewTaskTargetWithPost(
			controller.MoveStripeRenewal,
			controller.MoveStripeRenewalPost,
		),
		// a card payment that went back whole: its subscription is canceled
		// (stripe_refund_cancel.go)
		task.NewTaskTargetWithPost(
			controller.CancelRefundedStripeSubscription,
			controller.CancelRefundedStripeSubscriptionPost,
		),
		task.NewTaskTargetWithPost(
			controller.SweepStripeDunning,
			controller.SweepStripeDunningPost,
		),
		task.NewTaskTargetWithPost(
			controller.SweepStripeAbandonedSheets,
			controller.SweepStripeAbandonedSheetsPost,
		),
		task.NewTaskTargetWithPost(
			controller.PlaySubscriptionRenewal,
			controller.PlaySubscriptionRenewalPost,
			"bringyour.com/bringyour/controller.PlaySubscriptionRenewal",
			"github.com/urnetwork/server/bringyour/controller.PlaySubscriptionRenewal",
		),
		task.NewTaskTargetWithPost(
			work.BackfillInitialTransferBalance,
			work.BackfillInitialTransferBalancePost,
			"bringyour.com/bringyour/controller.BackfillInitialTransferBalance",
		),
		task.NewTaskTargetWithPost(
			controller.PopulateAccountWallets,
			work.PopulateAccountWalletsPost,
			"bringyour.com/bringyour/controller.PopulateAccountWallets",
		),
		work.NewStartupContractClosureTaskTarget(),
		work.NewScheduledContractClosureTaskTarget(),
		work.NewContractDeadlineCloseTaskTarget(),
		work.NewScheduledContractCloseReapTaskTarget(),
		work.NewCloseExpiredContractsTaskTarget(),
		task.NewTaskTargetWithPost(
			work.CloseExpiredNetworkClientHandlers,
			work.CloseExpiredNetworkClientHandlersPost,
			"bringyour.com/service/taskworker/work.CloseExpiredNetworkClientHandlers",
		),
		task.NewTaskTargetWithPost(
			work.RemoveDisconnectedNetworkClients,
			work.RemoveDisconnectedNetworkClientsPost,
			"bringyour.com/service/taskworker/work.DeleteDisconnectedNetworkClients",
			"github.com/urnetwork/server/taskworker/work.DeleteDisconnectedNetworkClients",
		),
		task.NewTaskTargetWithPost(
			work.RemoveRetiredHostedNetworkClients,
			work.RemoveRetiredHostedNetworkClientsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveRetiredHostedProxyClients,
			work.RemoveRetiredHostedProxyClientsPost,
		),
		task.NewTaskTargetWithPost(
			work.SweepProxyExits,
			work.SweepProxyExitsPost,
		),
		task.NewTaskTargetWithPost(
			work.RetryHeldProxyExits,
			work.RetryHeldProxyExitsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredProxyOpenVpnProfiles,
			work.RemoveExpiredProxyOpenVpnProfilesPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredProxyWgPeers,
			work.RemoveExpiredProxyWgPeersPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveGoneStClientKeyHistory,
			work.RemoveGoneStClientKeyHistoryPost,
		),
		task.NewTaskTargetWithPost(
			work.ReissueStClientKeyHistoryV2,
			work.ReissueStClientKeyHistoryV2Post,
		),
		task.NewTaskTargetWithPost(
			work.PurgeStClientKeyHistoryV1,
			work.PurgeStClientKeyHistoryV1Post,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredSessionState,
			work.RemoveExpiredSessionStatePost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredContractOriginLinger,
			work.RemoveExpiredContractOriginLingerPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredHttpIdempotencyRecords,
			work.RemoveExpiredHttpIdempotencyRecordsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredServicesRequests,
			work.RemoveExpiredServicesRequestsPost,
		),
		task.NewTaskTargetWithPost(
			work.SweepOrphanNetworkClientData,
			work.SweepOrphanNetworkClientDataPost,
		),
		task.NewTaskTargetWithPost(
			work.SweepClosedConnectionDependents,
			work.SweepClosedConnectionDependentsPost,
		),
		model.NewLegacyNetEscrowMirrorTaskTarget(),
		model.NewQuarantineReservationReleaseTaskTarget(),
		model.NewClosePayerDueContractsTaskTarget(),
		model.NewCloseStrandedGrantContractsTaskTarget(),
		task.NewTaskTargetWithPost(
			model.RemoveNetworkClientsTask,
			model.RemoveNetworkClientsTaskPost,
		),
		task.NewTaskTargetWithPost(
			model.RemoveEndedAgentKeyClients,
			model.RemoveEndedAgentKeyClientsPost,
		),
		task.NewTaskTargetWithPost(
			work.SweepOrphanContractData,
			work.SweepOrphanContractDataPost,
		),
		task.NewTaskTargetWithPost(work.RefreshContractHoles, work.RefreshContractHolesPost),
		task.NewTaskTargetWithPost(
			work.IndexSearchLocations,
			work.IndexSearchLocationsPost,
			"github.com/urnetwork/server/model.IndexSearchLocations",
		),
		task.NewTaskTargetWithPost(
			controller.RefreshFreeTransferBalances,
			controller.RefreshFreeTransferBalancesPost,
			"bringyour.com/bringyour/controller.RefreshFreeTransferBalances",
		),
		task.NewTaskTargetWithPost(
			controller.CheckFreeTransferBalances,
			controller.CheckFreeTransferBalancesPost,
		),
		task.NewTaskTargetWithPost(
			controller.RebuildPointsLeaderboard,
			controller.RebuildPointsLeaderboardPost,
			"bringyour.com/bringyour/controller.RebuildPointsLeaderboard",
		),
		task.NewTaskTargetWithPost(
			controller.ComputeSnTopSnapshot,
			controller.ComputeSnTopSnapshotPost,
		),
		task.NewTaskTargetWithPost(
			controller.AwardOperatorBlockPoints,
			controller.AwardOperatorBlockPointsPost,
		),
		// retired: consumes the calendar-month grant's pending row without
		// granting or scheduling a successor
		task.NewTaskTargetWithPost(
			controller.RefreshProTransferBalances,
			controller.RefreshProTransferBalancesPost,
			"bringyour.com/bringyour/controller.RefreshProTransferBalances",
		),
		task.NewTaskTargetWithPost(
			controller.RefreshProCycleTransferBalances,
			controller.RefreshProCycleTransferBalancesPost,
		),
		task.NewTaskTargetWithPost(
			controller.RefreshEmbedTransferBalances,
			controller.RefreshEmbedTransferBalancesPost,
		),
		task.NewTaskTargetWithPost(
			controller.SweepNetworkFounders,
			controller.SweepNetworkFoundersPost,
		),
		task.NewTaskTargetWithPost(
			controller.RefreshReferralTransferBalances,
			controller.RefreshReferralTransferBalancesPost,
			"bringyour.com/bringyour/controller.RefreshReferralTransferBalances",
		),
		task.NewTaskTargetWithPost(
			controller.ProviderIntentCheck,
			controller.ProviderIntentCheckPost,
		),
		task.NewTaskTargetWithPost(
			work.SetMissingConnectionLocations,
			work.SetMissingConnectionLocationsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveLocationLookupResults,
			work.RemoveLocationLookupResultsPost,
		),
		work.NewRemoveCompletedContractsTaskTarget(),
		task.NewTaskTargetWithPost(
			work.RemoveContractsPastHorizon,
			work.RemoveContractsPastHorizonPost,
		),
		task.NewTaskTargetWithPost(
			work.UnlinkContractOrigins,
			work.UnlinkContractOriginsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveProberShardGenerations,
			work.RemoveProberShardGenerationsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveProberShardWindows,
			work.RemoveProberShardWindowsPost,
		),
		work.NewTransferDebitTaskTarget(),
		task.NewTaskTargetWithPost(
			work.ReconcileNetEscrow,
			work.ReconcileNetEscrowPost,
		),
		task.NewTaskTargetWithPost(
			work.DbMaintenance,
			work.DbMaintenancePost,
		),
		task.NewTaskTargetWithPost(
			work.MeasureDbBloat,
			work.MeasureDbBloatPost,
		),
		task.NewTaskTargetWithPost(
			work.VacuumHotTables,
			work.VacuumHotTablesPost,
		),
		task.NewTaskTargetWithPost(
			work.WarmNetworkGetProviderLocations,
			work.WarmNetworkGetProviderLocationsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredWalletAuthChallenges,
			work.RemoveExpiredWalletAuthChallengesPost,
			"github.com/urnetwork/server/taskworker/work.RemoveExpiredWalletAuthChallenges",
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredWalletNonces,
			work.RemoveExpiredWalletNoncesPost,
			"github.com/urnetwork/server/taskworker/work.RemoveExpiredWalletNonces",
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredProviderEgressLocations,
			work.RemoveExpiredProviderEgressLocationsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredProviderUrlProbeRuns,
			work.RemoveExpiredProviderUrlProbeRunsPost,
		),
		task.WithErrorRetryCap(task.NewTaskTargetWithPost(
			work.ProberBootstrap,
			work.ProberBootstrapPost,
		), work.ProberBootstrapTimeout),
		task.NewTaskTargetWithPost(
			work.RefreshGeolocationSourcePins,
			work.RefreshGeolocationSourcePinsPost,
		),
		work.NewProviderEgressProbeTaskTarget(),
		work.NewProviderEgressProbeDisabledTaskTarget(),
		work.NewProviderBandwidthProbeTaskTarget(),
		task.NewTaskTargetWithPost(work.RollupProviderEgressTallies, work.RollupProviderEgressTalliesPost),
		task.NewTaskTargetWithPost(
			work.RefreshEgressDestinations,
			work.RefreshEgressDestinationsPost,
		),
		task.NewTaskTargetWithPost(
			work.JudgeProviderEgressTlsFindings,
			work.JudgeProviderEgressTlsFindingsPost,
		),
		task.NewTaskTargetWithPost(
			work.JudgeProviderZeroCarry,
			work.JudgeProviderZeroCarryPost,
		),
		task.NewTaskTargetWithPost(
			work.SetProviderRealCountries,
			work.SetProviderRealCountriesPost,
		),
		task.NewTaskTargetWithPost(
			work.JudgeProviderEgressUrlOverload,
			work.JudgeProviderEgressUrlOverloadPost,
		),
		task.NewTaskTargetWithPost(
			work.ExtenderProbe,
			work.ExtenderProbePost,
		),
		task.NewTaskTargetWithPost(
			work.ExtenderPublish,
			work.ExtenderPublishPost,
		),
		// connect/EXTENDER-UPDATE2.md §2
		task.NewTaskTargetWithPost(
			work.ExtenderSeed,
			work.ExtenderSeedPost,
		),
		// lag.dev/PLAN.md C5-C9
		task.NewTaskTargetWithPost(
			work.ExtenderMeasurementIssue,
			work.ExtenderMeasurementIssuePost,
		),
		task.NewTaskTargetWithPost(
			work.ExtenderMeasurementDns,
			work.ExtenderMeasurementDnsPost,
		),
		// lag.dev/PLAN.md A4
		task.NewTaskTargetWithPost(
			work.ExtenderMeasurementProbe,
			work.ExtenderMeasurementProbePost,
		),
		task.NewTaskTarget(work.ExtenderMeasurementRecheck),
		task.NewTaskTargetWithPost(
			work.RemoveOldExtenderLatencies,
			work.RemoveOldExtenderLatenciesPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredPings,
			work.RemoveExpiredPingsPost,
		),
		task.NewTaskTargetWithPost(
			work.DeriveLocations,
			work.DeriveLocationsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredBulkClientRemovalQuota,
			work.RemoveExpiredBulkClientRemovalQuotaPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldAuditNetworkEvents,
			work.RemoveOldAuditNetworkEventsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldNetworkAdminEvents,
			work.RemoveOldNetworkAdminEventsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldNetworkAclAcks,
			work.RemoveOldNetworkAclAcksPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredNetworkAclInvites,
			work.RemoveExpiredNetworkAclInvitesPost,
		),
		// §7.8's rev/ writes a removal owes, retried until each lands, and
		// their deletion 20 minutes after the last write
		task.NewTaskTargetWithPost(
			model.WriteSidecarRevTask,
			model.WriteSidecarRevTaskPost,
		),
		// a suspended member's open contracts, and what the ends that wait for
		// signatures leave of a team's admins (owner decision 1446)
		task.NewTaskTargetWithPost(
			model.CloseSuspendedMemberContracts,
			model.CloseSuspendedMemberContractsPost,
		),
		task.NewTaskTargetWithPost(
			model.NoticeNetworkAdminsStanding,
			model.NoticeNetworkAdminsStandingPost,
		),
		task.NewTaskTargetWithPost(
			work.EndWaitingNetworkMemberRemovals,
			work.EndWaitingNetworkMemberRemovalsPost,
		),
		// the mark that stops the access tokens of the applications an ended
		// member approved, retried until Redis takes it
		task.NewTaskTargetWithPost(
			model.MarkOauthApplicationsEnd,
			model.MarkOauthApplicationsEndPost,
		),
		task.NewTaskTargetWithPost(
			work.SweepSidecarRev,
			work.SweepSidecarRevPost,
		),
		// §18.8's ephemeral reap (model.ReapEphemeralClients)
		task.NewTaskTargetWithPost(
			work.ReapEphemeralClients,
			work.ReapEphemeralClientsPost,
		),
		// §7.9's ticks, which reaps schedule a network at a time, and the
		// log's retention
		task.NewTaskTargetWithPost(
			model.AppendConfigLogTickTask,
			model.AppendConfigLogTickTaskPost,
		),
		// a recovery window's end, which the sequencer schedules a proposal
		// at a time (model.AppendConfigLogActivationTask; QD-745)
		task.NewTaskTargetWithPost(
			model.AppendConfigLogActivationTask,
			model.AppendConfigLogActivationTaskPost,
		),
		task.NewTaskTargetWithPost(
			work.ConfigLogRetention,
			work.ConfigLogRetentionPost,
		),
		// §7.6's daily domain recheck (model.RecheckNetworkDomains)
		task.NewTaskTargetWithPost(
			work.NetworkDomainRecheck,
			work.NetworkDomainRecheckPost,
		),
		// §7.6's SCIM queue past its 7 days (model.RemoveExpiredNetworkScimChanges)
		task.NewTaskTargetWithPost(
			work.RemoveExpiredNetworkScimChanges,
			work.RemoveExpiredNetworkScimChangesPost,
		),
		// §7.5's joins past their 30 days (model.RemoveExpiredNetworkInviteJoins)
		task.NewTaskTargetWithPost(
			work.RemoveExpiredNetworkInviteJoins,
			work.RemoveExpiredNetworkInviteJoinsPost,
		),
		// §7.11's webhook delivery (model.DeliverNetworkAuditWebhooks)
		task.NewTaskTargetWithPost(
			work.NetworkAuditWebhookDelivery,
			work.NetworkAuditWebhookDeliveryPost,
		),
		// §7.10's effects of each landed entry, which the sequencer schedules
		// a network at a time (model.ApplyConfigLogEffects)
		task.NewTaskTargetWithPost(
			model.ApplyConfigLogEffectsTask,
			model.ApplyConfigLogEffectsTaskPost,
		),
		// §8.6's second close of the contracts of what an entry suspended,
		// parked or revoked, which those effects schedule
		task.NewTaskTarget(model.CloseConfigLogSubjectContractsTask),
		// §7.10's records of a removed mail receiver in a root that was restoring, which its effects schedule
		task.NewTaskTarget(model.WriteRemovedMailRecordsTask),
		task.NewTaskTargetWithPost(
			work.AbuseActionPass,
			work.AbuseActionPassPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseMailPass,
			work.AbuseMailPassPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseClockPass,
			work.AbuseClockPassPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseBreakers,
			work.AbuseBreakersPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseStandingPass,
			work.AbuseStandingPassPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseWebRisk,
			work.AbuseWebRiskPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseFeeds,
			work.AbuseFeedsPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseCtWatch,
			work.AbuseCtWatchPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseHoldPass,
			work.AbuseHoldPassPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseHoldCopy,
			work.AbuseHoldCopyPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseRetention,
			work.AbuseRetentionPost,
		),
		task.NewTaskTargetWithPost(
			work.AbuseClosureGrowth,
			work.AbuseClosureGrowthPost,
		),
		task.NewTaskTarget(controller.LegalHoldPlacementTask),
		// a hold's placed, renewed or ended record for the legal-request
		// mailbox, owed in the transaction that commits it
		task.NewTaskTargetWithPost(
			controller.MailLegalHoldRecordTask,
			controller.MailLegalHoldRecordTaskPost,
		),
		task.NewTaskTargetWithPost(
			work.TlsConnectionRollup,
			work.TlsConnectionRollupPost,
		),
		task.NewTaskTargetWithPost(
			work.TlsSuspensionSweep,
			work.TlsSuspensionSweepPost,
		),
		task.NewTaskTargetWithPost(
			work.TlsCertPurge,
			work.TlsCertPurgePost,
		),
		task.NewTaskTargetWithPost(
			work.TlsCertOrders,
			work.TlsCertOrdersPost,
		),
		task.NewTaskTargetWithPost(
			work.TlsCertRenewals,
			work.TlsCertRenewalsPost,
		),
		task.NewTaskTargetWithPost(
			work.TlsCertRevocations,
			work.TlsCertRevocationsPost,
		),
		task.NewTaskTargetWithPost(
			work.TlsCaaChecks,
			work.TlsCaaChecksPost,
		),
		task.NewTaskTargetWithPost(
			work.TlsCustomSweep,
			work.TlsCustomSweepPost,
		),
		// a delegated DNS-01 challenge api handed over (QD-1165), queued by its capture
		task.NewTaskTargetWithPost(
			controller.TlsCustomChallengeWork,
			controller.TlsCustomChallengeWorkPost,
		),
		task.NewTaskTargetWithPost(
			work.DnsMaintenance,
			work.DnsMaintenancePost,
		),
		// §12.7's hourly pass over the edge grants (model.ReconcileDnsEdgeRecords)
		task.NewTaskTargetWithPost(
			work.DnsEdgeRecords,
			work.DnsEdgeRecordsPost,
		),
		// §19.10's labels step (DNS-M5-16), scheduled by the restore's frame
		task.NewTaskTargetWithPost(
			work.DnsCtReplay,
			work.DnsCtReplayPost,
		),
		task.NewTaskTargetWithPost(
			work.MailRetention,
			work.MailRetentionPost,
		),
		// §14.14's smtpedge jobs (SMTP-M9-17)
		task.NewTaskTargetWithPost(
			controller.SmtpRetention,
			controller.SmtpRetentionPost,
		),
		task.NewTaskTargetWithPost(
			controller.SmtpReconcileTask,
			controller.SmtpReconcileTaskPost,
		),
		task.NewTaskTargetWithPost(
			work.SmtpSealedReports,
			work.SmtpSealedReportsPost,
		),
		task.NewTaskTargetWithPost(
			work.SmtpDkimExpiry,
			work.SmtpDkimExpiryPost,
		),
		task.NewTaskTargetWithPost(work.MailRecords, work.MailRecordsPost),
		task.NewTaskTargetWithPost(
			work.MailRouteProjection,
			work.MailRouteProjectionPost,
		),
		task.NewTaskTargetWithPost(
			work.PushTokenPass,
			work.PushTokenPassPost,
		),
		// §20.6's spent pass (model.ClearSpentNetworks)
		task.NewTaskTargetWithPost(
			work.QuotaSpentPass,
			work.QuotaSpentPassPost,
		),
		// §20.14's usage jobs (model.RollupServiceUsage,
		// model.ReconcileSidecarCounters, model.RemoveExpiredServiceUsage)
		task.NewTaskTargetWithPost(
			work.RollupServiceUsage,
			work.RollupServiceUsagePost,
		),
		task.NewTaskTargetWithPost(
			work.ReconcileSidecarCounters,
			work.ReconcileSidecarCountersPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredServiceUsage,
			work.RemoveExpiredServiceUsagePost,
		),
		// §20.6's service debit flush (model.FlushServiceDebits), its commit
		// post keeping each shard's idle mark
		task.NewTaskTargetWithCommitPost(
			work.FlushServiceDebits,
			work.FlushServiceDebitsCommitPost,
		),
		// §20.9's Team periods (model.RefreshTeamTransferBalances)
		task.NewTaskTargetWithPost(
			controller.RefreshTeamTransferBalances,
			controller.RefreshTeamTransferBalancesPost,
		),
		// §20.9's bought seats (controller.RefreshTeamSeats)
		task.NewTaskTargetWithPost(
			controller.RefreshTeamSeats,
			controller.RefreshTeamSeatsPost,
		),
		// §20.9's Meters (controller.ReportStripeMeters,
		// controller.AuditStripeMeters)
		task.NewTaskTargetWithPost(
			work.ReportStripeMeters,
			work.ReportStripeMetersPost,
		),
		task.NewTaskTargetWithPost(
			work.AuditStripeMeters,
			work.AuditStripeMetersPost,
		),
		// §20.7's downgrade job (model.ApplyNetworkDowngrades)
		task.NewTaskTargetWithPost(
			work.ApplyNetworkDowngrades,
			work.ApplyNetworkDowngradesPost,
		),
		// §19.4's downgrade grace pass (model.RunDowngradeGracePass)
		task.NewTaskTargetWithPost(
			work.DowngradeGracePass,
			work.DowngradeGracePassPost,
		),
		// the network names' pass (controller.RunNetworkNamePass)
		task.NewTaskTargetWithPost(
			work.NetworkNamePass,
			work.NetworkNamePassPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldAuditEvents,
			work.RemoveOldAuditEventsPost,
		),
		task.NewTaskTargetWithPost(
			work.SweepProviderAuditEvents,
			work.SweepProviderAuditEventsPost,
		),
		task.NewTaskTargetWithPost(
			work.RollupTransferAuditEvents,
			work.RollupTransferAuditEventsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldClientReliabilityStats,
			work.RemoveOldClientReliabilityStatsPost,
		),
		task.NewTaskTargetWithPost(
			work.MaintainContractPartitions,
			work.MaintainContractPartitionsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveExpiredCloseEvidence,
			work.RemoveExpiredCloseEvidencePost,
		),
		task.NewTaskTargetWithPost(
			work.MaintainPartitionRunway,
			work.MaintainPartitionRunwayPost,
		),
		task.NewTaskTargetWithPost(
			work.MaintainPartitionRetention,
			work.MaintainPartitionRetentionPost,
		),
		task.NewTaskTargetWithPost(
			work.RollupClientReliabilityStats,
			work.RollupClientReliabilityStatsPost,
		),
		task.NewTaskTargetWithPost(
			work.RollupClientDataUsage,
			work.RollupClientDataUsagePost,
		),
		task.NewTaskTargetWithPost(
			work.CheckContractDegradation,
			work.CheckContractDegradationPost,
		),
		task.NewTaskTargetWithPost(
			work.UpdateClientReliabilityScores,
			work.UpdateClientReliabilityScoresPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldProvideKeyChanges,
			work.RemoveOldProvideKeyChangesPost,
		),
		task.NewTaskTargetWithPost(
			work.UpdateNetworkReliabilityWindow,
			work.UpdateNetworkReliabilityWindowPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldClientLocationReliabilities,
			work.RemoveOldClientLocationReliabilitiesPost,
		),
		task.NewTaskTargetWithPost(
			work.RefreshCountryReliabilityMultipliers,
			work.RefreshCountryReliabilityMultipliersPost,
		),
		task.NewTaskTargetWithPost(
			work.UpdateClientScores,
			work.UpdateClientScoresPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldNetworkReliabilityWindow,
			work.RemoveOldNetworkReliabilityWindowPost,
		),
		task.NewTaskTargetWithPost(
			work.SyncInitialProductUpdates,
			work.SyncInitialProductUpdatesPost,
		),
		task.NewTaskTargetWithPost(
			controller.SyncProductUpdatesForUser,
			controller.SyncProductUpdatesForUserPost,
		),
		task.NewTaskTargetWithPost(
			controller.RemoveProductUpdates,
			controller.RemoveProductUpdatesPost,
		),
		// the product-updates email of a network with no email login: its
		// double opt-in's confirmation email, and an ended address's removal
		// from Brevo's list
		task.NewTaskTargetWithPost(
			controller.SendProductUpdatesEmailConfirmation,
			controller.SendProductUpdatesEmailConfirmationPost,
		),
		task.NewTaskTargetWithPost(
			controller.RemoveProductUpdatesEmailFromLists,
			controller.RemoveProductUpdatesEmailFromListsPost,
		),
		// the cleanup after an account deletion, queued by every deletion in
		// its own transaction (owner 2026-11-16)
		task.NewTaskTargetWithPost(
			controller.RemoveDeletedNetworkData,
			controller.RemoveDeletedNetworkDataPost,
		),
		// the onboarding email campaign: one task per network and step, and the
		// daily App Store one-time offer code top-up
		task.NewTaskTargetWithPost(
			controller.OnboardingCampaignStep,
			controller.OnboardingCampaignStepPost,
		),
		task.NewTaskTargetWithPost(
			controller.AppleOfferCodeTopUp,
			controller.AppleOfferCodeTopUpPost,
		),
		// the nightly onboarding results rollup, in steps: outcome events, the
		// trial backstop, onboarding_results_daily, guardrails
		task.NewTaskTargetWithPost(
			controller.OnboardingResultsStep,
			controller.OnboardingResultsStepPost,
		),
		// the task the steps replaced: ends a row an earlier release scheduled
		task.NewTaskTarget(controller.OnboardingResultsRollup),
		task.NewTaskTargetWithPost(
			controller.OnboardingEmailTrackerSync,
			controller.OnboardingEmailTrackerSyncPost,
		),
		// re-schedules running campaign rows whose next step lost its task
		task.NewTaskTargetWithPost(
			controller.OnboardingCampaignSweep,
			controller.OnboardingCampaignSweepPost,
		),
		// the daily pass over the unsubscribes Brevo keeps
		task.NewTaskTargetWithPost(
			controller.BrevoUnsubscribeSync,
			controller.BrevoUnsubscribeSyncPost,
		),
		// the re-engagement program: the daily scan that opens episodes, and
		// one task per network, episode and step
		task.NewTaskTargetWithPost(
			controller.ReengagementScan,
			controller.ReengagementScanPost,
		),
		task.NewTaskTargetWithPost(
			controller.ReengagementStep,
			controller.ReengagementStepPost,
		),
		// a reader's yes to the outbound answer page's call invite, emailed to
		// the support inbox
		task.NewTaskTargetWithPost(
			controller.OutboundCallEmail,
			controller.OutboundCallEmailPost,
		),
		// the nightly re-engagement results rollup (02:45 UTC):
		// reengagement_results_daily over the last rollup_days cohort days
		task.NewTaskTargetWithPost(
			controller.ReengagementResultsRollup,
			controller.ReengagementResultsRollupPost,
		),
		// crypto Pro and store trials about to end, through the account mailer
		task.NewTaskTargetWithPost(
			controller.ServiceReminders,
			controller.ServiceRemindersPost,
		),
		task.NewTaskTargetWithPost(
			controller.SubscriptionMetricsSync,
			controller.SubscriptionMetricsSyncPost,
		),
		task.NewTaskTargetWithPost(
			work.UpdateClientLocations,
			work.UpdateClientLocationsPost,
		),
		task.NewTaskTargetWithPost(
			work.UpdateReliabilities,
			work.UpdateReliabilitiesPost,
		),
		task.NewTaskTargetWithPost(
			work.UpdateNetworkReliabilities,
			work.UpdateNetworkReliabilitiesPost,
		),
		task.NewTaskTargetWithPost(
			work.CleanupExpiredPaymentIntents,
			work.CleanupExpiredPaymentIntentsPost,
		),
		task.NewTaskTargetWithPost(
			work.SweepVerifyTrails,
			work.SweepVerifyTrailsPost,
		),
		task.NewTaskTargetWithPost(
			work.RollupVerifyProviderStats,
			work.RollupVerifyProviderStatsPost,
		),
		task.NewTaskTargetWithPost(
			work.RollupSearchProviderStats,
			work.RollupSearchProviderStatsPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldSearchProviderStats,
			work.RemoveOldSearchProviderStatsPost,
		),
		task.NewTaskTargetWithPost(
			work.RollupProviderTransfer,
			work.RollupProviderTransferPost,
		),
		task.NewTaskTargetWithPost(
			work.RemoveOldVerifyProviderStats,
			work.RemoveOldVerifyProviderStatsPost,
		),
		work.NewRefreshVerifyProxyEgressTaskTarget(),
		task.NewTaskTargetWithPost(
			work.StSyncChain,
			work.StSyncChainPost,
		),
		task.NewTaskTargetWithPost(
			work.StEpochClose,
			work.StEpochClosePost,
		),
		task.NewTaskTargetWithPost(
			work.StCommitRoot,
			work.StCommitRootPost,
		),
		task.NewTaskTargetWithPost(
			work.StDeposit,
			work.StDepositPost,
		),
		task.NewTaskTargetWithPost(
			work.StDepositLateEntry,
			work.StDepositLateEntryPost,
		),
		task.NewTaskTargetWithPost(
			work.StMakeup,
			work.StMakeupPost,
		),
		task.NewTaskTargetWithPost(
			work.StFinalizePoke,
			work.StFinalizePokePost,
		),
		task.NewTaskTargetWithPost(
			work.StLedgerV2Step,
			work.StLedgerV2StepPost,
		),
		task.NewTaskTargetWithPost(
			work.StLedgerV2UsageStep,
			work.StLedgerV2UsageStepPost,
		),
		// sn CAPTURETHEFLAG.md §4.2, §4.3
		task.NewTaskTargetWithPost(
			work.StCtfDataStep,
			work.StCtfDataStepPost,
		),
		// sn CAPTURETHEFLAG.md §11.2
		task.NewTaskTargetWithPost(
			work.StCtfDriverStep,
			work.StCtfDriverStepPost,
		),
		task.NewTaskTargetWithPost(
			work.StV1Sweep,
			work.StV1SweepPost,
		),
		// LEADERTOP.md §5.7, §6.2
		task.NewTaskTargetWithPost(
			work.SnSyncFleetBindings,
			work.SnSyncFleetBindingsPost,
		),
		task.NewTaskTargetWithPost(
			work.SnReadIncentive,
			work.SnReadIncentivePost,
		),
		// the settlement v2 claim relay (apple BTEASY.md, "Claim relay")
		task.NewTaskTargetWithPost(
			work.SnClaimRelay,
			work.SnClaimRelayPost,
		),
		task.NewTaskTargetWithPost(
			work.SnFleetAuto,
			work.SnFleetAutoPost,
		),
		task.NewTaskTargetWithPost(
			work.SnFleetAutoRelay,
			work.SnFleetAutoRelayPost,
		),
		task.NewTaskTargetWithPost(
			work.PaymentReconcile,
			work.PaymentReconcilePost,
		),
		// crypto payments (controller/crypto_pay_scan.go)
		task.NewTaskTargetWithPost(
			work.CryptoPaymentScan,
			work.CryptoPaymentScanPost,
		),
		task.NewTaskTargetWithPost(
			work.CryptoAddressRefill,
			work.CryptoAddressRefillPost,
		),
		task.NewTaskTargetWithPost(
			work.CryptoPaymentUnlink,
			work.CryptoPaymentUnlinkPost,
		),
		task.NewTaskTargetWithPost(
			work.CryptoPaymentUnlinkFinal,
			work.CryptoPaymentUnlinkFinalPost,
		),
		// Pay with Gamma (controller/gamma_biller.go)
		task.NewTaskTargetWithPost(
			work.GammaBiller,
			work.GammaBillerPost,
		),
		// the weekly pay-in sweep (controller/payin_sweep.go)
		task.NewTaskTargetWithPost(
			work.PayinSweep,
			work.PayinSweepPost,
		),
		// lag.dev/PLAN.md A2, A5
		task.NewTaskTargetWithPost(
			work.SweepLag,
			work.SweepLagPost,
		),
		// lag.dev/DRIFTTEST.md E5, K3, R1
		task.NewTaskTargetWithPost(
			work.SweepLagDrift,
			work.SweepLagDriftPost,
		),
		// lag.dev/DRIFTTEST.md V4
		task.NewTaskTargetWithPost(
			work.LagDriftCalibration,
			work.LagDriftCalibrationPost,
		),
		// CLOUDFLARE.md G14 in the xops repo
		task.NewTaskTargetWithPost(
			work.DnsWatch,
			work.DnsWatchPost,
		),
		task.NewTaskTargetWithPost(
			work.CtWatch,
			work.CtWatchPost,
		),
		// connect PLATFORM-AUTH.md
		task.NewTaskTargetWithPost(
			work.PlatformAuthWatch,
			work.PlatformAuthWatchPost,
		),
		// the SES reputation watch (taskworker/work/ses_watch.go)
		task.NewTaskTargetWithPost(
			work.SesWatch,
			work.SesWatchPost,
		),
		// the site watch (taskworker/work/site_watch.go)
		task.NewTaskTargetWithPost(
			work.SiteWatch,
			work.SiteWatchPost,
		),
		// the sidecar engines' jobs by name, evs's among them, each bound
		// before the worker claims (evs_jobs.go)
		sidecarTasks.Target(),
	)

	return taskWorker
}
