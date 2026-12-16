package taskworker

import (
	"testing"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/server/taskworker/work"
)

// The spent pass, the usage jobs, the service debit flush, the Team grant job, Team's meter jobs and the downgrade job are sidecar billing, so only the
// production registry claims them, as the sidecar engines' jobs: a subnet operator hosts no sidecar
// service, so it marks no network spent, journals no service debit and has no Team.
func TestQuotaTasksAreProductionOnly(t *testing.T) {
	names := []string{
		task.NewTaskTarget(work.QuotaSpentPass).TargetFunctionName(),
		task.NewTaskTarget(work.RollupServiceUsage).TargetFunctionName(),
		task.NewTaskTarget(work.ReconcileSidecarCounters).TargetFunctionName(),
		task.NewTaskTarget(work.RemoveExpiredServiceUsage).TargetFunctionName(),
		task.NewTaskTarget(work.FlushServiceDebits).TargetFunctionName(),
		task.NewTaskTarget(controller.RefreshTeamTransferBalances).TargetFunctionName(),
		task.NewTaskTarget(work.ReportStripeMeters).TargetFunctionName(),
		task.NewTaskTarget(work.AuditStripeMeters).TargetFunctionName(),
		task.NewTaskTarget(work.ApplyNetworkDowngrades).TargetFunctionName(),
		task.NewTaskTarget(work.DowngradeGracePass).TargetFunctionName(),
	}
	for _, profile := range []WorkloadProfile{WorkloadProfileProduction, WorkloadProfileSubnetOperator} {
		worker, err := InitTaskWorkerForProfile(t.Context(), nil, profile)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if present := worker.HasTarget(name); present != (profile == WorkloadProfileProduction) {
				t.Errorf("%s registration profile=%q present=%t", name, profile, present)
			}
		}
		worker.Close()
	}
	for _, operatorTask := range subnetOperatorTasks() {
		for _, name := range names {
			if operatorTask.target.TargetFunctionName() == name {
				t.Errorf("the subnet operator workload schedules %s", name)
			}
		}
	}
}
