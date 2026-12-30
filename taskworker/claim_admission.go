// Placement policy is explicit at the production worker owner. The generic
// task scheduler remains unlimited unless its constructor is given a limit.
package taskworker

import (
	"maps"
	"slices"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/server/taskworker/work"
)

// The debit flush owns one run-once chain per shard, and behind an older
// backlog of one function it waited over a minute per claim, one rotation turn
// in about two hundred. It takes one of every eight ordinary turns, a sixteenth
// of all claims, while it is due; the rest stays oldest first.
const financialOwnerClaimSharePeriod = 8

// Provider-probe shard passes per instance follow the configured URL geometry,
// so co-located tunnel pools stay within one instance's URL concurrency while
// every configured shard can run on fewer instances than shards. One legacy
// mirror repair bounds cold history work moved off the financial page, and one
// payer drain bounds the closes payers' requests add. Each worker has
// independent capacity, and caller-owned settings and maps remain unchanged. A
// saturated limit makes every claim filter that target's rows out of the
// oldest-first candidate scan, so only targets that never dominate the queue
// are limited.
func taskWorkerSettingsForProfile(settings *task.TaskWorkerSettings, profile WorkloadProfile) *task.TaskWorkerSettings {
	if settings == nil {
		settings = task.DefaultTaskWorkerSettings()
	}
	ownerSettings := *settings
	// The issuer alone publishes signed revocations and verified ticks.
	// Both worker profiles leave its durable writes, including retained rows.
	ownerSettings.ExcludedClaimFunctions = slices.Clone(settings.ExcludedClaimFunctions)
	for _, issuerTarget := range model.AuthorizationIssuerTargets() {
		ownerSettings.ExcludedClaimFunctions = append(ownerSettings.ExcludedClaimFunctions, issuerTarget.TargetFunctionName())
	}
	// All entry points, including InitTaskWorker/EvalTasks, need the same
	// indexed admission lanes as Run. A close backlog must not hide its
	// downstream financial owners or recurring maintenance.
	ownerSettings.FairClaimFunctions = true
	ownerSettings.TargetClaimLimits = maps.Clone(settings.TargetClaimLimits)
	if ownerSettings.TargetClaimLimits == nil {
		ownerSettings.TargetClaimLimits = map[string]int{}
	}
	ownerSettings.TargetClaimLimits[task.NewTaskTarget(model.ApplyLegacyNetEscrowMirror).TargetFunctionName()] = 1
	// A payer drain writes in owner turns like the deadline pass. One per
	// worker bounds the closes payers' requests add to the primary, whatever
	// the number of payers waiting.
	ownerSettings.TargetClaimLimits[model.NewClosePayerDueContractsTaskTarget().TargetFunctionName()] = 1
	ownerSettings.TargetClaimShares = maps.Clone(settings.TargetClaimShares)
	if ownerSettings.TargetClaimShares == nil {
		ownerSettings.TargetClaimShares = map[string]int{}
	}
	ownerSettings.TargetClaimShares[task.NewTaskTarget(work.FlushTransferDebits).TargetFunctionName()] = financialOwnerClaimSharePeriod
	if profile == WorkloadProfileProduction {
		name := task.NewTaskTarget(work.ProviderEgressProbe).TargetFunctionName()
		ownerSettings.TargetClaimLimits[name] = work.ProviderEgressProbeInstancePassLimit()
	} else if profile == WorkloadProfileSubnetOperator {
		ownerSettings.ClaimRegisteredTargetsOnly = true
	}
	return &ownerSettings
}
