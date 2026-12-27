//go:build sidecar_pending

package main

import (
	"crypto/sha256"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

// The status an operator reads counts the enclaves that run, as the balance check's page does: the command's own reader
// takes their rates from their rows.
func TestComputePayoutStatusReadsTheRunningEnclaves(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		const dollar = model.ComputeCreditNanoUsd
		ctx := t.Context()
		defer server.Config.PushSimpleResource(computeservice.GammaTreasuryConfigFileName, []byte("providers:\n  cathedral: {method: manual, floor_usd: 20}\n"))()
		now := server.NowUtc()
		bootstrapSha256 := sha256.Sum256([]byte("synthetic bootstrap"))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_enclave (enclave_id, incarnation, network_id, sponsor_sidecar_id, shape, provider, role, label,
					egress_mode, price_per_hour_nano_usd, bootstrap_sha256, state, try_count, state_time, create_time,
					charge_member_id, charge_catalog_version, charge_price_read, charge_cost_per_hour_nano_usd)
				VALUES ($1, 1, $2, $3, 'cpu-2', $4, $5, 'none', 'auto', $6, $7, $8, 1, $9, $9, $10, 1, 1, $6)
			`, server.Id(sidecar.NewEnclaveId()), server.NewId(), server.NewId(), int16(computeservice.ComputeProviderCodeCathedral),
				int16(protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS), 2*dollar, bootstrapSha256[:], int16(protocol.EnclaveState_ENCLAVE_STATE_RUNNING), now, server.NewId()))
		})
		envName, err := sidecarctlProcessEnv()
		if err != nil {
			tb.Fatal(err)
		}
		// the reader holds the whole process to reads
		defer server.Testing_ReleasePgReadOnly()
		status, err := readServerComputePayoutStatus(ctx, envName, now, 1)
		if err != nil {
			tb.Fatal(err)
		}
		if forecast := status.forecasts[computeservice.ComputeProviderIdCathedral]; forecast == nil || forecast.DailyNanoUsd != 48*dollar {
			tb.Fatalf("the forecast with an enclave at 2 dollars an hour: %+v", forecast)
		}
	})
}
