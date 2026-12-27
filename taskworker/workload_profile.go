package taskworker

// Workload profiles constrain a worker's scheduling and claims without changing
// task implementations or deleting rows owned by another workload.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/server/taskworker/work"
)

// WorkloadProfile selects an explicit task set. The zero value retains the
// complete production scheduler, registry, and unknown-target retry behavior.
type WorkloadProfile string

const (
	WorkloadProfileProduction     WorkloadProfile = ""
	WorkloadProfileSubnetOperator WorkloadProfile = "subnet-operator"
)

// Validate rejects misspelled profiles before startup can access the environment.
func (self WorkloadProfile) Validate() error {
	switch self {
	case WorkloadProfileProduction, WorkloadProfileSubnetOperator:
		return nil
	default:
		return fmt.Errorf("unknown taskworker workload profile %q", self)
	}
}

// InitTasksForProfile arms only the chosen workload. A subnet operator leaves
// retained retail, external probing, and removed-target rows untouched; its
// claim filter also covers jobs independently enqueued by API/controller calls.
// Production then reaps retired rows, as a serving production worker does
// after admission.
func InitTasksForProfile(ctx context.Context, profile WorkloadProfile) error {
	if err := initTaskScheduleForProfile(ctx, profile); err != nil {
		return err
	}
	if profile == WorkloadProfileProduction {
		reapRetiredTasks(ctx)
	}
	controller.ApplyBlobRetention(ctx)
	return nil
}

// The retry owner may recheck these original RunOnce rows without creating a
// metrics collector, retention reaper or execution loop on a failed attempt.
func initTaskScheduleForProfile(ctx context.Context, profile WorkloadProfile) error {
	if err := profile.Validate(); err != nil {
		return err
	}
	if profile == WorkloadProfileProduction {
		initTaskSchedule(ctx)
		return nil
	}
	// Match production's per-statement conflict handling and statement bound
	// for live queue rows; startup scheduling does not require a shared
	// snapshot across tasks.
	server.Tx(ctx, func(tx server.PgTx) {
		boundStartupStatementsInTx(ctx, tx)
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		debitName := work.NewTransferDebitTaskTarget().TargetFunctionName()
		for _, definition := range subnetOperatorTasks() {
			if definition.schedule != nil {
				if definition.target.TargetFunctionName() == debitName {
					continue
				}
				definition.schedule(clientSession, tx)
			}
		}
	}, server.TxReadCommitted)
	work.ScheduleSettlementAccountingTasks(ctx)
	// After the commit, in its own bounded transactions.
	startCloseExpiredContractsFreshPass(ctx)
	return nil
}

// InitTaskWorkerForProfile preserves the production dispatch and finalization
// machinery while selecting the registry and an opt-in queue claim boundary.
func InitTaskWorkerForProfile(ctx context.Context, settings *task.TaskWorkerSettings, profile WorkloadProfile) (*task.TaskWorker, error) {
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	// The settlement v2 driver's steps build ledgers with the server's builder.
	controller.InstallStLedgerBuilder()
	return initTaskWorkerWithSettings(ctx, settings, profile), nil
}

// addProfileTargets preserves canonical names, post hooks and legacy aliases
// from the production registry for every admitted target.
func addProfileTargets(worker *task.TaskWorker, profile WorkloadProfile, targets ...task.Target) {
	if profile == WorkloadProfileProduction {
		worker.AddTargets(targets...)
		return
	}
	allowedFunctionNames := map[string]bool{}
	for _, definition := range subnetOperatorTasks() {
		allowedFunctionNames[definition.target.TargetFunctionName()] = true
	}
	for _, target := range targets {
		if allowedFunctionNames[target.TargetFunctionName()] {
			worker.AddTargets(target)
		}
	}
}

// subnetOperatorTask couples startup scheduling to claim/dispatch admission.
// A nil schedule denotes API-enqueued or parent-enqueued work, not a disabled
// task. Post retries are additionally scoped to this registry by task's claim.
type subnetOperatorTask struct {
	target   task.Target
	schedule func(*session.ClientSession, server.PgTx)
}

// subnetOperatorTasks covers the operator's transfer, provider, verification,
// settlement and evidence lifecycle. Retail billing/subscriptions/onboarding,
// public geolocation/prober/extender discovery, and web analytics are separate
// workloads. Existing simulator fixtures provide provider locations and proxy
// identities; verification's proxy-egress refresh remains active below.
func subnetOperatorTasks() []subnetOperatorTask {
	return []subnetOperatorTask{
		{target: task.NewTaskTarget(work.ExportStats), schedule: work.ScheduleExportStats},
		{target: task.NewTaskTarget(work.ExportProvidersMap), schedule: work.ScheduleExportProvidersMap},
		{target: task.NewTaskTarget(work.BackfillClock), schedule: func(clientSession *session.ClientSession, tx server.PgTx) {
			work.ScheduleBackfillClock(clientSession, tx, server.NowUtc())
		}},
		{target: task.NewTaskTarget(work.RemoveExpiredAuthCodes), schedule: work.ScheduleRemoveExpiredAuthCodes},
		{target: work.NewMaintainNetworkSessionsTaskTarget(), schedule: work.ScheduleMaintainNetworkSessions},
		{target: work.NewStartupContractClosureTaskTarget(), schedule: work.ScheduleOpenContractClosuresOnStartup},
		{target: work.NewScheduledContractClosureTaskTarget()},
		{target: work.NewContractDeadlineCloseTaskTarget(), schedule: work.ScheduleCloseContractDeadlines},
		{target: work.NewScheduledContractCloseReapTaskTarget(), schedule: work.ScheduleReapScheduledContractCloses},
		{target: work.NewCloseExpiredContractsTaskTarget(), schedule: func(clientSession *session.ClientSession, tx server.PgTx) {
			for i := range work.DefaultCloseExpiredContractsBlockSize {
				work.ScheduleCloseExpiredContracts(clientSession, tx, i, false)
			}
		}},
		{target: task.NewTaskTarget(work.CloseExpiredNetworkClientHandlers), schedule: work.ScheduleCloseExpiredNetworkClientHandlers},
		{target: task.NewTaskTarget(work.RemoveDisconnectedNetworkClients), schedule: work.ScheduleRemoveDisconnectedNetworkClients},
		{target: task.NewTaskTarget(work.RemoveRetiredHostedNetworkClients), schedule: work.ScheduleRemoveRetiredHostedNetworkClients},
		{target: task.NewTaskTarget(work.RemoveRetiredHostedProxyClients), schedule: work.ScheduleRemoveRetiredHostedProxyClients},
		{target: task.NewTaskTarget(work.SweepProxyExits), schedule: work.ScheduleSweepProxyExits},
		{target: task.NewTaskTarget(work.RetryHeldProxyExits), schedule: work.ScheduleRetryHeldProxyExits},
		// the replaced OpenVPN profiles and WireGuard peers of its hosted proxies
		// past their expire_time
		{target: task.NewTaskTarget(work.RemoveExpiredProxyOpenVpnProfiles), schedule: work.ScheduleRemoveExpiredProxyOpenVpnProfiles},
		{target: task.NewTaskTarget(work.RemoveExpiredProxyWgPeers), schedule: work.ScheduleRemoveExpiredProxyWgPeers},
		{target: task.NewTaskTarget(work.RemoveGoneStClientKeyHistory), schedule: work.ScheduleRemoveGoneStClientKeyHistory},
		{target: task.NewTaskTarget(work.ReissueStClientKeyHistoryV2), schedule: work.ScheduleReissueStClientKeyHistoryV2},
		{target: task.NewTaskTarget(work.PurgeStClientKeyHistoryV1), schedule: work.SchedulePurgeStClientKeyHistoryV1},
		{target: task.NewTaskTarget(work.RemoveExpiredSessionState), schedule: work.ScheduleRemoveExpiredSessionState},
		{target: task.NewTaskTarget(work.RemoveExpiredContractOriginLinger), schedule: work.ScheduleRemoveExpiredContractOriginLinger},
		// the durable idempotency records, wherever the api writes them
		{target: task.NewTaskTarget(work.RemoveExpiredHttpIdempotencyRecords), schedule: work.ScheduleRemoveExpiredHttpIdempotencyRecords},
		// the Services form's requests, whose route every api serves
		{target: task.NewTaskTarget(work.RemoveExpiredServicesRequests), schedule: work.ScheduleRemoveExpiredServicesRequests},
		{target: task.NewTaskTarget(work.SweepOrphanNetworkClientData), schedule: work.ScheduleSweepOrphanNetworkClientData},
		// a closed connection's location, latency and speed rows, which its
		// disconnect leaves (owner decision 65)
		{target: task.NewTaskTarget(work.SweepClosedConnectionDependents), schedule: work.ScheduleSweepClosedConnectionDependents},
		{target: task.NewTaskTarget(model.RemoveNetworkClientsTask)},
		// Queued by a removal or reap of a sidecar-bound client (§7.8's rev/);
		// its deletion sweep is production's alone.
		{target: task.NewTaskTarget(model.WriteSidecarRevTask)},
		// Queued by the end of a team's member.
		{target: task.NewTaskTarget(model.MarkOauthApplicationsEnd)},
		// the subnet operator's api makes agent keys too
		{target: task.NewTaskTarget(model.RemoveEndedAgentKeyClients), schedule: model.ScheduleAgentKeyEnds},
		{target: model.NewLegacyProviderTotalsTaskTarget()},
		// armed by work.ScheduleSettlementAccountingTasks, as in production
		{target: model.NewLegacyProviderTotalsDrainTaskTarget()},
		{target: model.NewLegacyNetEscrowMirrorTaskTarget()},
		// Queued by a contract quarantine in its commit.
		{target: model.NewQuarantineReservationReleaseTaskTarget()},
		// Requested by a payer's refused admission or stranded Pending.
		{target: model.NewClosePayerDueContractsTaskTarget()},
		// Drains the payers of grants that ended with escrow still unsettled.
		{target: model.NewCloseStrandedGrantContractsTaskTarget(), schedule: model.ScheduleCloseStrandedGrantContracts},
		{target: task.NewTaskTarget(work.SweepOrphanContractData), schedule: work.ScheduleSweepOrphanContractData},
		// Drain a previously queued retired refresher; startup never seeds it.
		{target: task.NewTaskTarget(work.RefreshContractHoles)},
		{target: task.NewTaskTarget(task.TaskCleanup), schedule: task.ScheduleTaskCleanup},
		{target: task.NewTaskTarget(work.BackfillInitialTransferBalance), schedule: work.ScheduleBackfillInitialTransferBalance},
		{target: task.NewTaskTarget(work.IndexSearchLocations), schedule: work.ScheduleIndexSearchLocations},
		{target: task.NewTaskTarget(controller.RefreshFreeTransferBalances), schedule: controller.ScheduleRefreshFreeTransferBalances},
		{target: task.NewTaskTarget(controller.CheckFreeTransferBalances), schedule: controller.ScheduleCheckFreeTransferBalances},
		{target: task.NewTaskTarget(controller.RebuildPointsLeaderboard), schedule: controller.ScheduleRebuildPointsLeaderboard},
		{target: task.NewTaskTarget(controller.ComputeSnTopSnapshot), schedule: controller.ScheduleComputeSnTopSnapshot},
		{target: task.NewTaskTarget(work.RemoveCompletedContracts), schedule: work.ScheduleRemoveCompletedContracts},
		{target: task.NewTaskTarget(work.RemoveContractsPastHorizon), schedule: work.ScheduleRemoveContractsPastHorizon},
		{target: task.NewTaskTarget(work.UnlinkContractOrigins), schedule: work.ScheduleUnlinkContractOrigins},
		{target: task.NewTaskTarget(work.ReconcileNetEscrow), schedule: work.ScheduleReconcileNetEscrow},
		{target: work.NewTransferDebitTaskTarget(), schedule: work.ScheduleFlushTransferDebits},
		{target: task.NewTaskTarget(work.DbMaintenance), schedule: func(clientSession *session.ClientSession, tx server.PgTx) {
			work.ScheduleDbMaintenance(clientSession, tx, 0)
		}},
		// the churn tables' vacuum, which DbMaintenance no longer runs
		{target: task.NewTaskTarget(work.VacuumHotTables), schedule: work.ScheduleVacuumHotTables},
		{target: task.NewTaskTarget(work.WarmNetworkGetProviderLocations), schedule: work.ScheduleWarmNetworkGetProviderLocations},
		{target: task.NewTaskTarget(work.RemoveExpiredWalletAuthChallenges), schedule: work.ScheduleRemoveExpiredWalletAuthChallenges},
		{target: task.NewTaskTarget(work.RemoveExpiredWalletNonces), schedule: work.ScheduleRemoveExpiredWalletNonces},
		{target: task.NewTaskTarget(work.RemoveExpiredProviderEgressLocations), schedule: work.ScheduleRemoveExpiredProviderEgressLocations},
		{target: task.NewTaskTarget(work.RemoveExpiredProviderUrlProbeRuns), schedule: work.ScheduleRemoveExpiredProviderUrlProbeRuns},
		{target: task.NewTaskTarget(work.RemoveExpiredBulkClientRemovalQuota), schedule: work.ScheduleRemoveExpiredBulkClientRemovalQuota},
		{target: task.NewTaskTarget(work.RemoveOldAuditNetworkEvents), schedule: work.ScheduleRemoveOldAuditNetworkEvents},
		{target: task.NewTaskTarget(work.RemoveOldAuditEvents), schedule: work.ScheduleRemoveOldAuditEvents},
		{target: task.NewTaskTarget(work.SweepProviderAuditEvents), schedule: work.ScheduleSweepProviderAuditEvents},
		{target: task.NewTaskTarget(work.RollupTransferAuditEvents), schedule: work.ScheduleRollupTransferAuditEvents},
		{target: task.NewTaskTarget(work.RemoveOldClientReliabilityStats), schedule: work.ScheduleRemoveOldClientReliabilityStats},
		{target: task.NewTaskTarget(work.MaintainContractPartitions), schedule: work.ScheduleMaintainContractPartitions},
		{target: task.NewTaskTarget(work.RemoveExpiredCloseEvidence), schedule: work.ScheduleRemoveExpiredCloseEvidence},
		{target: task.NewTaskTarget(work.RollupClientReliabilityStats), schedule: work.ScheduleRollupClientReliabilityStats},
		{target: task.NewTaskTarget(work.RollupClientDataUsage), schedule: work.ScheduleRollupClientDataUsage},
		// creates contracts too; seeded only while degraded.yml enables it
		{target: task.NewTaskTarget(work.CheckContractDegradation), schedule: work.ScheduleCheckContractDegradation},
		{target: task.NewTaskTarget(work.UpdateClientReliabilityScores), schedule: work.ScheduleUpdateClientReliabilityScores},
		{target: task.NewTaskTarget(work.RemoveOldProvideKeyChanges), schedule: work.ScheduleRemoveOldProvideKeyChanges},
		{target: task.NewTaskTarget(work.UpdateNetworkReliabilityWindow), schedule: work.ScheduleUpdateNetworkReliabilityWindow},
		{target: task.NewTaskTarget(work.RemoveOldClientLocationReliabilities), schedule: work.ScheduleRemoveOldClientLocationReliabilities},
		{target: task.NewTaskTarget(work.UpdateClientScores), schedule: work.ScheduleUpdateClientScores},
		{target: task.NewTaskTarget(work.RemoveOldNetworkReliabilityWindow), schedule: work.ScheduleRemoveOldNetworkReliabilityWindow},
		{target: task.NewTaskTarget(work.UpdateClientLocations), schedule: work.ScheduleUpdateClientLocations},
		{target: task.NewTaskTarget(work.UpdateReliabilities), schedule: func(clientSession *session.ClientSession, tx server.PgTx) {
			work.ScheduleUpdateReliabilities(clientSession, tx, server.NowUtc().Add(-1*time.Hour))
		}},
		{target: task.NewTaskTarget(work.UpdateNetworkReliabilities), schedule: work.ScheduleUpdateNetworkReliabilities},
		{target: task.NewTaskTarget(work.SweepVerifyTrails), schedule: work.ScheduleSweepVerifyTrails},
		{target: task.NewTaskTarget(work.RollupVerifyProviderStats), schedule: work.ScheduleRollupVerifyProviderStats},
		{target: task.NewTaskTarget(work.RemoveOldVerifyProviderStats), schedule: work.ScheduleRemoveOldVerifyProviderStats},
		{target: task.NewTaskTarget(work.RefreshVerifyProxyEgress), schedule: work.ScheduleRefreshVerifyProxyEgress},
		{target: task.NewTaskTarget(work.RollupSearchProviderStats), schedule: work.ScheduleRollupSearchProviderStats},
		{target: task.NewTaskTarget(work.RemoveOldSearchProviderStats), schedule: work.ScheduleRemoveOldSearchProviderStats},
		// the provider list's transfer rollup, wherever the api serves the list
		{target: task.NewTaskTarget(work.RollupProviderTransfer), schedule: work.ScheduleRollupProviderTransfer},
		{target: task.NewTaskTarget(work.StSyncChain), schedule: work.ScheduleStSyncChain},
		{target: task.NewTaskTarget(work.StEpochClose)},
		{target: task.NewTaskTarget(work.StCommitRoot)},
		{target: task.NewTaskTarget(work.StDeposit)},
		{target: task.NewTaskTarget(work.StDepositLateEntry)},
		{target: task.NewTaskTarget(work.StMakeup)},
		{target: task.NewTaskTarget(work.StFinalizePoke)},
		{target: task.NewTaskTarget(work.StLedgerV2Step)},
		{target: task.NewTaskTarget(work.StLedgerV2UsageStep)},
		{target: task.NewTaskTarget(work.StCtfDataStep)},
		{target: task.NewTaskTarget(work.StCtfDriverStep)},
		{target: task.NewTaskTarget(work.StV1Sweep)},
		{target: task.NewTaskTarget(work.SnSyncFleetBindings), schedule: work.ScheduleSnSyncFleetBindings},
		{target: task.NewTaskTarget(work.SnClaimRelay), schedule: work.ScheduleSnClaimRelay},
		{target: task.NewTaskTarget(work.SnReadIncentive), schedule: work.ScheduleSnReadIncentive},
		{target: task.NewTaskTarget(work.SnFleetAuto), schedule: work.ScheduleSnFleetAuto},
		{target: task.NewTaskTarget(work.SnFleetAutoRelay), schedule: work.ScheduleSnFleetAutoRelay},
	}
}
