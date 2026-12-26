//go:build sidecar_pending

package controller

import (
	"slices"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// With api's listener installed as its Run does, compute_suspend answers `stopped` for a network whose agents' computer
// is stopped and whose search and mail computer runs on, and never that nothing was there to ask (`none`).
func TestComputeSuspendAnswersForTheNetworksComputers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil), Metrics: sidecartest.NewFakeMetrics(nil), Clock: sidecar.RealClock{}}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		processEnv := abuseComputeHoldDeps.env
		abuseComputeHoldDeps.env = func() operator.Env { return env }
		defer func() { abuseComputeHoldDeps.env = processEnv }()
		InstallComputeAbuseHoldRooms()
		// a second api in one process, as a harness has, registers nothing twice
		InstallComputeAbuseHoldRooms()
		networkId, staff := server.NewId(), &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleReviewer}}
		server.Tx(ctx, func(tx server.PgTx) {
			for role, state := range map[protocol.EnclaveRole]protocol.EnclaveState{
				protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS:  protocol.EnclaveState_ENCLAVE_STATE_STOPPED,
				protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER: protocol.EnclaveState_ENCLAVE_STATE_RUNNING,
			} {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO compute_enclave (enclave_id, incarnation, network_id, sponsor_sidecar_id, shape, provider, role, label,
						egress_mode, price_per_hour_nano_usd, bootstrap_sha256, state, try_count, state_time, create_time)
					VALUES ($1, 1, $2, $3, 'cpu-2', 1, $4, '', 'auto', 1, $5, $6, 1, now(), now())
				`, server.NewId(), networkId, server.NewId(), int16(role), slices.Repeat([]byte{1}, 32), int16(state)))
			}
		})
		act := func(kind string, more string) any {
			tb.Helper()
			result, err := AbuseStaffAction(ctx, staff, []byte(`{"kind":"`+kind+`","network_id":"`+networkId.String()+`"`+more+`}`))
			if err != nil {
				tb.Fatal(err)
			}
			return result.Result
		}
		if view := act(AbuseStaffKindComputeSuspend, `,"reason":"spam"`).(*AbuseStaffComputeHoldView); !view.Held || view.Enclaves != "stopped" {
			tb.Fatalf("the suspension answered %+v", view)
		}
		if view := act(AbuseStaffKindComputeHold, "").(*AbuseStaffComputeHoldRead); !view.Held || view.Reason != "spam" || view.HoldTimeMs == 0 || view.ResumeTimeMs != 0 {
			tb.Fatalf("support reads %+v", view)
		}
		if view := act(AbuseStaffKindComputeResume, "").(*AbuseStaffComputeHoldView); view.Held || view.Enclaves != "untouched" {
			tb.Fatalf("the resume answered %+v", view)
		}
		if view := act(AbuseStaffKindComputeHold, "").(*AbuseStaffComputeHoldRead); view.Held || view.ResumeTimeMs == 0 {
			tb.Fatalf("after the hold support reads %+v", view)
		}
	})
}
