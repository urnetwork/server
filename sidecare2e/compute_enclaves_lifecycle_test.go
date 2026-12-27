//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M14-03 over the whole path (compute_world_enclaves_test.go): the enclave's life at its sponsor's device, a
// room that fails its check tried again as a new incarnation, and a launch its device left unfinished.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
)

// A person launches an enclave after its provider's disclosure and the other device's approval. It attests, enrolls as
// their device and serves. A stop lets it revoke itself before its room is destroyed, a start is a new incarnation, and
// a removal takes the admission, the room and the settings with it.
func TestComputeEnclaveLifecycle(t *testing.T) {
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		laptop, _ := world.addSponsor(ctx, "enclave-life")
		const name = "atlas-bench"
		spec := laptop.newSpec(name)

		// the provider's disclosure comes first: before it nothing is filed, held or made
		review, err := laptop.launch(ctx, spec)
		if !errors.Is(err, sidecar.ErrDisclosureRequired) || review == nil || !review.NeedsDisclosure || review.DisclosureVersion != 2 || review.HourNanoUsd != enclaveWorldHourNanoUsd {
			t.Fatalf("a launch before the provider's disclosure: %+v, %v", review, err)
		}
		if rooms := world.rooms.all(); len(rooms) != 0 {
			t.Fatalf("%d rooms were made before the disclosure", len(rooms))
		}
		laptop.acknowledge(ctx)

		first := laptop.mustLaunch(ctx, spec)
		rooms := world.rooms.all()
		if len(rooms) != 1 {
			t.Fatalf("one approved launch made %d rooms", len(rooms))
		}
		networkId := laptop.networkId()
		for label, private := range map[string][]byte{
			"name": []byte(name), "network id": []byte(sidecar.EvsKeyId(networkId)), "device id": []byte(sidecar.EvsKeyId(laptop.device.Sidecar().Identity().SidecarId)),
		} {
			if bytes.Contains(rooms[0].body, private) {
				t.Errorf("the provider read the enclave's %s", label)
			}
		}
		// the key the room proves is the one its own incarnation registered, which every device of the member dials by
		hostKey, err := rooms[0].hostKey(ctx)
		if err != nil {
			t.Fatal(err)
		}
		keyId := sha256.Sum256(hostKey)
		if err := laptop.device.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		registered := laptop.device.Follower().Client().State().RegisteredKey(keyId[:])
		if registered == nil || !bytes.Equal(registered.GetSigner(), first.SidecarId.Bytes()) || !bytes.Equal(registered.GetPublicKey(), hostKey) {
			t.Fatalf("the room's host key in the config log: %+v", registered)
		}

		// a stop keeps the room until the incarnation has signed its own revocation
		laptop.change(ctx, first, false)
		laptop.awaitState(ctx, first.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		<-rooms[0].done
		if rooms[0].bootErr != nil || !rooms[0].revokedFirst {
			t.Fatalf("the stopped guest ended with %v, revoked before its room was deleted %t", rooms[0].bootErr, rooms[0].revokedFirst)
		}
		if row := laptop.row(ctx, first.SidecarId); row.GetRevokedAt() == 0 {
			t.Fatal("the stopped incarnation is still admitted")
		}
		if record := world.record(ctx, networkId, first); !record.VmGone || rooms[0].state() != "deleted" {
			t.Fatalf("the stopped room is %s, gone %t", rooms[0].state(), record.VmGone)
		}

		// a start provisions again: another room, another identity, one more incarnation
		// The provisioner asks a silent room until its context ends, so a guest that failed to boot is told of early.
		startCtx, cancelStart := context.WithTimeout(ctx, enclaveWorldStartTimeout)
		defer cancelStart()
		second, err := laptop.lifecycle.Start(startCtx, first, sidecar.SidecarActConfirmed)
		if err != nil {
			t.Fatalf("start the stopped enclave: %v\n%s", err, world.rooms.describe())
		}
		if second.EnclaveId != first.EnclaveId || second.Incarnation != 2 || second.SidecarId == first.SidecarId {
			t.Fatalf("the start gave %+v after %+v", second, first)
		}
		laptop.requireRunning(ctx, second.EnclaveId, second.Incarnation)
		if _, err := laptop.lifecycle.Start(ctx, first, sidecar.SidecarActConfirmed); err == nil {
			t.Fatal("the first incarnation started again")
		}
		if rooms = world.rooms.all(); len(rooms) != 2 || rooms[0].key == rooms[1].key {
			t.Fatalf("a launch and a start made %d rooms", len(rooms))
		}

		// a removal of the running enclave, which the other device approves as a deletion
		laptop.change(ctx, second, true)
		if row := laptop.row(ctx, second.SidecarId); row.GetRevokedAt() == 0 {
			t.Fatal("the removed incarnation is still admitted")
		}
		if rooms[1].state() != "deleted" {
			t.Fatal("the removed enclave's room still runs")
		}
		if record := world.record(ctx, networkId, second); !record.VmGone || record.RemovedTime.IsZero() {
			t.Fatalf("the removed enclave at the broker: %+v", record)
		}
		if saved := laptop.saved(ctx, second.EnclaveId, second.Incarnation); saved != nil {
			t.Fatal("the removed enclave's settings are still in the vault")
		}
		if len(world.rooms.all()) != 2 {
			t.Fatal("something started the removed enclave")
		}
	})
}

// A room whose answer does not bind its identity is destroyed at once and never provisioned. Nothing but the device
// tries again, each time as a new incarnation, and the third failure is the last.
func TestComputeEnclaveRetriesAsNewIncarnations(t *testing.T) {
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		laptop, _ := world.addSponsor(ctx, "enclave-retry")
		laptop.acknowledge(ctx)
		maxTries := sidecar.DefaultEnclaveSettings().TryMaxCount

		// fail launches spec against an impostor room and answers the enclave
		fail := func(spec sidecar.EnclaveLaunchSpec, incarnation uint64) sidecar.Id {
			t.Helper()
			world.rooms.impersonate(1)
			made := len(world.rooms.all())
			review, err := laptop.launch(ctx, spec)
			if err == nil || review == nil || review.Incarnation != incarnation {
				t.Fatalf("incarnation %d with another room's identity: %+v, %v", incarnation, review, err)
			}
			rooms := world.rooms.all()
			if len(rooms) != made+1 {
				t.Fatalf("incarnation %d made %d rooms", incarnation, len(rooms)-made)
			}
			target := sidecar.EnclaveLifecycleTarget{EnclaveId: review.EnclaveId, Incarnation: incarnation}
			record := world.record(ctx, laptop.networkId(), target)
			if record == nil || record.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || !record.VmGone || rooms[made].state() != "deleted" {
				t.Fatalf("incarnation %d after its refused answer: %+v, its room %s", incarnation, record, rooms[made].state())
			}
			if identity := rooms[made].guest.Sidecar().Identity(); identity != nil {
				t.Fatalf("the refused room enrolled as %s", identity.SidecarId)
			}
			saved := laptop.saved(ctx, review.EnclaveId, incarnation)
			if saved == nil || saved.Tries != int(incarnation) || saved.SidecarId != nil {
				t.Fatalf("try %d in the sponsor's settings: %+v", incarnation, saved)
			}
			return review.EnclaveId
		}

		// three tries are all one enclave gets
		doomed := laptop.newSpec("doomed-bench")
		doomedId := fail(doomed, 1)
		again := sidecar.EnclaveLaunchSpec{Name: doomed.Name, StartId: doomedId}
		for incarnation := uint64(2); incarnation <= uint64(maxTries); incarnation += 1 {
			fail(again, incarnation)
		}
		if _, err := laptop.launch(ctx, again); err == nil {
			t.Fatalf("a launch after %d failures was tried", maxTries)
		}

		// a second enclave fails once and then runs, under its second incarnation
		lucky := laptop.newSpec("lucky-bench")
		luckyId := fail(lucky, 1)
		running := laptop.mustLaunch(ctx, sidecar.EnclaveLaunchSpec{Name: lucky.Name, StartId: luckyId})
		if saved := laptop.saved(ctx, luckyId, 2); running.Incarnation != 2 || saved.Tries != 2 {
			t.Fatalf("the retry that ran: %+v, %+v", running, saved)
		}
		// the broker never replaced a room itself
		if made := len(world.rooms.all()); made != maxTries+2 {
			t.Fatalf("%d launches made %d rooms", maxTries+2, made)
		}
	})
}

// A launch its device left after the admission is never finished by another device: the secrets of its steps stay with
// the device that made them (QD-1669). The sponsor's other device is refused at the broker, waits for the abandoned
// room to end at its timeout and begins again from the first step, as a new incarnation.
func TestComputeEnclaveResumedByAnotherDevice(t *testing.T) {
	const attestingTimeout = 15 * time.Second
	runComputeEnclaveTest(t, func(settings *computeservice.EnclaveOrchestratorSettings) {
		settings.Enclave.AttestingTimeout = attestingTimeout
	}, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		laptop, phone := world.addSponsor(ctx, "enclave-handover")
		laptop.acknowledge(ctx)

		// the laptop closes once the guest is admitted, before any key or setting leaves it
		launchCtx, closeLaptop := context.WithCancel(ctx)
		defer closeLaptop()
		func() {
			laptop.stateLock.Lock()
			defer laptop.stateLock.Unlock()
			laptop.beforeBundle = func(ctx context.Context) error {
				closeLaptop()
				<-ctx.Done()
				return ctx.Err()
			}
		}()
		spec := laptop.newSpec("handover-bench")
		review, err := laptop.launch(launchCtx, spec)
		if err == nil || review == nil {
			t.Fatalf("the interrupted launch finished: %+v", review)
		}
		abandoned := phone.awaitSaved(ctx, review.EnclaveId, 1, sidecar.EnclaveStepAdmitted)
		if abandoned.SidecarId == nil {
			t.Fatalf("the phone reads the interrupted launch as %+v", abandoned)
		}
		target := sidecar.EnclaveLifecycleTarget{EnclaveId: review.EnclaveId, Incarnation: 1, SidecarId: *abandoned.SidecarId}
		if record := world.record(ctx, phone.networkId(), target); record == nil || record.State != protocol.EnclaveState_ENCLAVE_STATE_ATTESTING {
			t.Fatalf("the interrupted launch at the broker: %+v", record)
		}

		// a bundle from the phone does not reach the room the laptop opened
		bootstrapSha256 := sidecar.EnclaveBootstrapSha256(abandoned.Bootstrap)
		if status, _ := phone.send(ctx, http.MethodPost, enclaveWorldPath(review.EnclaveId)+"/provision", &protocol.EnclaveProvisionRequest{
			Incarnation: 1, BootstrapSha256: bootstrapSha256[:], SealedBundle: bytes.Repeat([]byte{7}, 2048),
		}); status != http.StatusForbidden {
			t.Fatalf("the phone provisioned the laptop's room: %d", status)
		}
		// nor does a second room start beside it
		again := sidecar.EnclaveLaunchSpec{Name: spec.Name, StartId: review.EnclaveId}
		if _, err := phone.launch(ctx, again); err == nil {
			t.Fatal("the phone started the enclave while its first room still stood")
		}
		if made := len(world.rooms.all()); made != 1 {
			t.Fatalf("%d rooms beside the interrupted launch", made-1)
		}

		phone.awaitState(ctx, review.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_FAILED)
		phone.awaitDestroyed(ctx, target)
		room := world.rooms.all()[0]
		if room.state() != "deleted" || room.guest.Sidecar().Identity() != nil {
			t.Fatalf("the abandoned room is %s", room.state())
		}
		running := phone.mustLaunch(ctx, again)
		if running.Incarnation != 2 || running.SidecarId == target.SidecarId {
			t.Fatalf("the phone's own launch: %+v", running)
		}
		if rooms := world.rooms.all(); len(rooms) != 2 || rooms[0].key == rooms[1].key {
			t.Fatalf("the interrupted launch and the phone's made %d rooms", len(rooms))
		}
	})
}

// Two creates at once get a room each: the second may come while the guest of the first is still being started, before
// its room is among those made.
func TestComputeEnclaveRoomsAtOnce(t *testing.T) {
	rooms := &enclaveRooms{rooms: map[string]*enclaveRoom{}}
	first, made := rooms.take("dana", nil, "dana-1")
	if !made {
		t.Fatal("the first create made no room")
	}
	second, made := rooms.take("erin", nil, "erin-1")
	if !made || second.id == first.id {
		t.Fatalf("the second create made %t the room %q beside %q", made, second.id, first.id)
	}
	rooms.created = append(rooms.created, first)
	if again, made := rooms.take("dana", nil, "dana-1"); made || again != first {
		t.Errorf("the first create asked again made %t the room %q", made, again.id)
	}
}
