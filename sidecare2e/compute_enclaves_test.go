//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// A host-egress meter report delivered again after the Redis projection is
// lost keeps its original operation. The booker draws one charge and the
// device reads the charge through the normal compute API.
func TestComputeEnclaveHostEgressChargedOnceAfterProjectionLoss(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network := world.addNetwork(ctx, "enclave-meter", 1, nil)
		owner := network.Owner()
		networkId := owner.Sidecar().Identity().NetworkId
		const credit = 10 * computeLedgerCredit
		const charge = 2 * computeLedgerCredit
		const egressBytes = 2 * 1024 * 1024
		world.paidLot(ctx, networkId, credit)
		// Advance across an hour boundary so the fixture's egress hour has ended.
		interval := world.settings.EnclaveHostEgressInterval
		reportedAt := world.clock.Now().Truncate(interval).Add(interval)
		world.clock.AdvanceTo(reportedAt)
		enclaveId := sidecar.NewId()
		opKey, start, err := computeledger.ComputeOpKeyForEgressHour(world.settings, enclaveId, 1, reportedAt.Add(-time.Nanosecond))
		if err != nil {
			t.Fatal(err)
		}
		write := &computeledger.ComputeSettledWrite{
			NetworkId: networkId, OpKey: opKey, Kind: computemodel.ComputeChargeKindEnclaveHostEgress,
			SubjectRef: enclaveId, SidecarId: owner.Sidecar().Identity().SidecarId, MemberId: &owner.MemberId, EnclaveId: &enclaveId,
			Provider: int16(computeservice.ComputeProviderCodeReference), StartTime: start,
			Outcome: &computeledger.ComputeOutcome{
				AmountNanoUsd: charge, CostNanoUsd: charge / 2, Units: computemodel.ComputeUnits{EgressBytes: egressBytes},
				EndTime: reportedAt, SettleTime: reportedAt,
			},
		}
		first, err := computeledger.ComputeWriteSettled(world.env, ctx, world.settings, write)
		if err != nil || first == nil || !first.Written || first.Outcome == nil || first.Outcome.AmountNanoUsd != charge {
			t.Fatalf("first host-egress report: %+v, %v", first, err)
		}
		if err := world.clearLedgerProjection(ctx, network); err != nil {
			t.Fatalf("remove the network's ledger projection: %v", err)
		}
		projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || projection == nil || projection.Present {
			t.Fatalf("read after projection loss: %+v, %v", projection, err)
		}
		world.clock.Advance(time.Second)
		replayedOutcome := *write.Outcome
		replayedOutcome.SettleTime = world.clock.Now()
		replayedWrite := *write
		replayedWrite.Outcome = &replayedOutcome
		replay, err := computeledger.ComputeWriteSettled(world.env, ctx, world.settings, &replayedWrite)
		if err != nil || replay == nil || replay.Written || replay.Outcome == nil || *replay.Outcome != *first.Outcome || !replay.StartTime.Equal(start) {
			t.Fatalf("replayed host-egress report: %+v, %v, original %+v", replay, err, first)
		}
		if rebuilt, err := computeledger.ComputeRebuild(world.env, ctx, world.settings, networkId, world.inferenceBudgets); err != nil || !rebuilt {
			t.Fatalf("rebuild after projection loss: %t, %v", rebuilt, err)
		}
		projection, err = computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || projection == nil || !projection.Present || projection.Marked || projection.UnsettledNanoUsd != charge {
			t.Fatalf("rebuilt host-egress projection: %+v, %v", projection, err)
		}
		world.book(ctx, networkId, 1)
		world.book(ctx, networkId, 0)
		client := world.client(owner)
		charges, err := client.Charges(ctx, "")
		if err != nil || charges == nil || len(charges.Charges) != 1 || charges.NextCursor != "" {
			t.Fatalf("owner's charges after the replay: %+v, %v", charges, err)
		}
		row := charges.Charges[0].Charge
		if row == nil || row.ChargeId != opKey || row.Kind != sidecar.ComputeChargeKindEnclaveHostEgress ||
			row.EnclaveId == nil || *row.EnclaveId != enclaveId || row.SubjectRef != enclaveId ||
			row.AmountNanoUsd != charge || row.Units.EgressBytes != egressBytes || !row.StartTime.Equal(start) || !row.SettleTime.Equal(reportedAt) {
			t.Fatalf("booked host-egress charge: %+v", row)
		}
		balance, err := client.Balance(ctx)
		if err != nil || balance == nil || balance.BalanceNanoUsd != credit-charge || balance.AvailableNanoUsd != credit-charge || balance.HeldNanoUsd != 0 {
			t.Fatalf("owner's balance after one booked charge: %+v, %v", balance, err)
		}
	})
}
