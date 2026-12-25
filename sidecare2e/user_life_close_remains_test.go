//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-4: the enclaves and the providers' connections of an account that is deleted.

package sidecare2e

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	life4EnclaveText         = "Sam's agent keeps the harbor tides."
	life4EnclaveNeighborText = "Ana's agent waters the beans."
)

// LIFE-4's "every enclave ends". Sam deletes his account over the route his app uses while his agents' enclave runs,
// and the broker's next review removes the room at its provider and lets nobody start another on the account. Its record
// goes with its own 90 days. Ana's enclave, at the same provider, runs on.
func TestE2eUserLife4EnclavesEnd(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-4", userVariantHosted)
	requireLoopbackOnly(t, "the account deletion fixture")
	closing := newLife4Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		defer server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: "+userLife4CloseStripeToken+"\n"))()
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()

		// evs takes one of his first writes and its answer is lost, so his device sends it again
		disturbed := run.Disturb(t, world.World, 0, 1, userLostPush(1+int(run.Seed%2)))
		sam := newLife4HostedAccount(ctx, t, world.World, "life-room-sam", life4EnclaveText)
		disturbed()
		ana := newLife4HostedAccount(ctx, t, world.World, "life-room-ana", life4EnclaveNeighborText)
		// one broker and one provider serve both, and a launch is priced for the device that asks
		rooms := newPayEnclaves(world, ana.device, computeEnclaveHourNanoUsd)
		launch := func(account *life4HostedAccount) computeservice.EnclaveIncarnation {
			t.Helper()
			world.awaitApiProjection(ctx, account.device)
			world.paidLot(ctx, account.device.Sidecar().Identity().NetworkId, 10*computeLedgerCredit)
			rooms.device = account.device
			return rooms.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false).Ref
		}
		anaRoom, samRoom := launch(ana), launch(sam)
		review := func() {
			t.Helper()
			if err := rooms.rooms.ReviewRooms(ctx); err != nil {
				t.Fatalf("the broker's review: %v", err)
			}
		}
		review()
		rooms.requireRoom(ctx, samRoom, protocol.EnclaveState_ENCLAVE_STATE_RUNNING, false)

		if err := sam.device.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		sam.network.Retire(sam.device)
		deleteUserLife4ThroughHttp(ctx, t, world.T3().Api(), sam.person)
		account, err := computemodel.ComputeAccountGet(world.env, ctx, samRoom.NetworkId)
		if err != nil || account == nil || account.State != computemodel.ComputeAccountStateClosed {
			t.Fatalf("Sam's compute account after the deletion: %+v, %v", account, err)
		}
		review()
		removed := rooms.requireRoom(ctx, samRoom, protocol.EnclaveState_ENCLAVE_STATE_DELETED, true)
		if removed.RemovedTime.IsZero() {
			t.Errorf("Sam's enclave has no time of removal: %+v", removed)
		}
		rooms.requireRoom(ctx, anaRoom, protocol.EnclaveState_ENCLAVE_STATE_RUNNING, false)

		// an approval he signed before he left starts nothing now
		again := computeservice.EnclaveIncarnation{NetworkId: samRoom.NetworkId, EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1}
		request, err := rooms.request(again, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
		if err != nil {
			t.Fatal(err)
		}
		if created, err := rooms.rooms.Create(ctx, request); err == nil {
			t.Errorf("a closed account started an enclave: %+v", created)
		}
		if vms, err := rooms.provider.ListVms(ctx); err != nil || len(vms) != 2 {
			t.Errorf("the provider made %d rooms, %v, want Ana's and Sam's", len(vms), err)
		}

		sweep := func(after time.Duration) *computeservice.EnclaveRecord {
			t.Helper()
			world.clock.AdvanceTo(removed.RemovedTime.Add(after))
			if _, err := rooms.rooms.SweepRemoved(ctx); err != nil {
				t.Fatalf("the broker's sweep: %v", err)
			}
			record, err := rooms.store.Read(ctx, samRoom)
			if err != nil && !errors.Is(err, computeservice.ErrEnclaveNotFound) {
				t.Fatal(err)
			}
			return record
		}
		if sweep(rooms.settings.RemovedRetention-time.Hour) == nil {
			t.Error("the record of Sam's enclave went before its time")
		}
		if record := sweep(rooms.settings.RemovedRetention + time.Hour); record != nil {
			t.Errorf("the record of Sam's enclave outlasts its retention: %+v", record)
		}
		closing.finish(ctx, t)
		run.Complete()
	})
}

// LIFE-4's connections, which must be revoked at their providers when their account ends.
func TestE2eUserLife4ConnectionsEnd(t *testing.T) {
	t.Skip("not run: nothing revokes a deleted account's connections at their providers. Their credentials are on the " +
		"network's devices, and only a member's own Disconnect, Replace or Leave there revokes one")
}
