package model

// Exercises the existing site-loss adoption writer used as a reference by
// D-TEAM-36. This is a HOME-7 precursor rather than a store-migration test.

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A destination interruption on either side of its final projection write
// leaves an immutable prefix to retry, which no fresh reader takes for a log:
// the sequencer publishes the Genesis only once every entry is confirmed, as a
// log moves between holders only whole (D-TEAM-36), so only the retry makes
// the full source authority, its last revocation included, readable.
func TestConfigReseedAdoptionRetriesAroundFinalRevocation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		source := newReseedWorld(t, true)
		ctx, networkId := t.Context(), source.networkId
		laptopId := server.NewId()
		source.admit(laptopId, server.Id(source.world.OwnerMemberId()))
		prefixTip := source.tip
		source.post(source.world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			Header:    source.world.Header(),
			SidecarId: sidecar.Id(laptopId).Bytes(),
			Reason:    bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		}))
		completeTip := source.tip
		owner := source.kept(source.ownerSidecarId)
		member := source.kept(source.memberSidecarId)
		adoption, err := AdoptConfigRun(completeTip, []*ConfigReseedUpload{owner, member})
		if err != nil || adoption == nil || !proto.Equal(adoption.Tip, completeTip) {
			t.Fatalf("verify the source's signed log: %v, %v", adoption, err)
		}
		if err := CheckConfigReseedPushes(adoption, source.world.ConfigPushes(0, adoption.NewestBase().GetConfigVersion())); err != nil {
			t.Fatalf("verify the source config walk before any destination write: %v", err)
		}

		clock := source.world.Clock()
		faults := sidecartest.NewFaultQueue()
		blobs := sidecartest.NewFakeBlobs(clock, faults, nil, sidecartest.DefaultFakeBlobsSettings())
		target, err := blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		settings := DefaultConfigLogSettings()
		settings.Clock = clock
		laptop := sidecar.Id(laptopId)
		finalKey := sidecar.ConfigEntryKey(sidecar.Id(networkId), completeTip.GetVersion())
		arm := func(op string, result sidecartest.FaultResult) {
			t.Helper()
			if _, err := faults.Add(&sidecartest.FaultPlan{Op: op, KeyPrefix: finalKey, Result: result}); err != nil {
				t.Fatal(err)
			}
		}
		checkRead := func(sequencer *ConfigLogSequencer, tip *bridge.AuthPin, revokedAt uint64) {
			t.Helper()
			read, err := sequencer.Read(ctx, networkId, 0)
			if err != nil {
				t.Fatalf("read projection at %d: %v", tip.GetVersion(), err)
			}
			if read.More || !proto.Equal(read.Tip, tip) || !bytes.Equal(read.SignedGenesis, owner.SignedGenesis) ||
				!slices.EqualFunc(read.Entries, owner.Entries[:tip.GetVersion()], bytes.Equal) || !slices.EqualFunc(read.Rows, owner.Rows, bytes.Equal) {
				t.Fatalf("projection at %d does not carry the source's exact signed bytes and rows", tip.GetVersion())
			}
			state, err := sequencer.CaughtUpState(ctx, networkId)
			if err != nil || state == nil || !proto.Equal(state.Pin(), tip) || !state.OnChain(prefixTip) {
				t.Fatalf("independently verify projection at %d: %v, %v", tip.GetVersion(), state, err)
			}
			if row := state.SidecarRow(laptop); row == nil || row.GetRevokedAt() != revokedAt {
				t.Fatalf("laptop revocation at projection %d: got %v, want revoked_at %d", tip.GetVersion(), row, revokedAt)
			}
		}
		checkSource := func() {
			t.Helper()
			checkRead(NewConfigLogSequencer(source.sequencer.cluster, settings, nil), completeTip, completeTip.GetVersion())
		}
		// entries without their Genesis: a fresh reader refuses them as a log
		checkPartial := func(when string) {
			t.Helper()
			if read, err := NewConfigLogSequencer(target, settings, nil).Read(ctx, networkId, 0); !errors.Is(err, ErrConfigLogGenesisMissing) {
				t.Fatalf("%s: a partial adoption read as a log: %v, %v", when, read, err)
			}
		}

		// Two attempts fail, first before the last entry and then after it
		// reaches the target but before the writer can confirm the outcome.
		arm(sidecartest.FaultOpPut, sidecartest.Held)
		if err := NewConfigLogSequencer(target, settings, nil).WriteAdoptedRun(ctx, networkId, adoption); !errors.Is(err, sidecar.ErrBlobHeld) {
			t.Fatalf("interrupt before the final entry: %v", err)
		}
		if _, err := target.Head(ctx, finalKey); !errors.Is(err, sidecar.ErrBlobNotFound) {
			t.Fatalf("the held final entry changed the target: %v", err)
		}
		checkPartial("held before the final entry")
		checkSource()

		arm(sidecartest.FaultOpPut, sidecartest.ApplyThenDrop)
		// the writer reads the final key twice before its PUT, comparing the
		// store's objects and then creating once, so the third read is the one
		// that would confirm the dropped answer
		if _, err := faults.Add(&sidecartest.FaultPlan{Op: sidecartest.FaultOpGet, KeyPrefix: finalKey, Nth: 3, Result: sidecartest.FailBeforeApply}); err != nil {
			t.Fatal(err)
		}
		if err := NewConfigLogSequencer(target, settings, nil).WriteAdoptedRun(ctx, networkId, adoption); err == nil {
			t.Fatal("an unconfirmed final object was reported as a successful write")
		}
		if pending := faults.Unfired(); len(pending) != 0 {
			t.Fatalf("an interruption missed its write or verification: %v", pending)
		}
		// the final entry reached the target, its Genesis did not
		if _, err := target.Head(ctx, finalKey); err != nil {
			t.Fatalf("the dropped final entry is not on the target: %v", err)
		}
		checkPartial("the final entry unconfirmed")
		checkSource()

		// A later writer must recognize the committed bytes instead of allocating
		// another position. No source object is required to be removed to retry.
		if err := NewConfigLogSequencer(target, settings, nil).WriteAdoptedRun(ctx, networkId, adoption); err != nil {
			t.Fatalf("retry after the unconfirmed write: %v", err)
		}
		checkRead(NewConfigLogSequencer(target, settings, nil), completeTip, completeTip.GetVersion())
		checkSource()
	})
}
