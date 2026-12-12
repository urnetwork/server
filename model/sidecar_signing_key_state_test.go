//go:build sidecar_pending

package model

// §5.15's GET /sidecar/signing-key past the identity rows (owner decision 821; D-TEAM-44; question
// sig-plan-key-lookup-scope): the verified state at the log's tip names the Genesis owner's key and each
// admission's, which the look-up finds by hash for a network with no sidecar_identity row, on Postgres and T2's
// FakeBlobs through api's sequencer (testAdmissionLog).

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The Genesis owner's key and an admitted device's are found by hash with no identity row; a hash the state names
// no key by, and another network's look-up, find nothing; a found key is kept, so it is answered while the state
// cannot be read, and an unknown hash then answers the state's error rather than nothing.
func TestSidecarSigningKeyFindsTheTipStatesKeys(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestAdmissionLog(t)
		unreadable := false
		defer Testing_SetSidecarSigningKeyState(func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, error) {
			if unreadable {
				return nil, errors.New("the store is down")
			}
			return self.sequencer.CaughtUpState(ctx, networkId)
		})()

		deviceKey := testAdmissionIdentityKey(t)
		admit := self.world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			Header:            self.world.Header(),
			NetworkId:         sidecar.Id(self.networkId).Bytes(),
			SidecarId:         sidecar.NewId().Bytes(),
			IdentityPublicKey: deviceKey,
			IdentityAlg:       SidecarIdentityAlgDouble,
			MemberId:          sidecar.Id(self.ownerUserId).Bytes(),
		})
		if _, err := self.post(admit); err != nil {
			t.Fatalf("the admission: %v", err)
		}

		for name, publicKey := range map[string][]byte{
			"the Genesis owner's":   self.world.OwnerIdentityPublicKey(),
			"the admitted device's": deviceKey,
		} {
			if len(publicKey) == 0 {
				t.Fatalf("%s key is empty", name)
			}
			found, err := GetSidecarSigningKey(self.ctx, self.networkId, bridge.SigningKeyHash(publicKey))
			if err != nil || !bytes.Equal(found, publicKey) {
				t.Errorf("%s key: %x, %v", name, found, err)
			}
		}
		unknown := bridge.SigningKeyHash(testAdmissionIdentityKey(t))
		if found, err := GetSidecarSigningKey(self.ctx, self.networkId, unknown); found != nil || err != nil {
			t.Errorf("a key the state does not name: %x, %v", found, err)
		}
		if found, err := GetSidecarSigningKey(self.ctx, server.NewId(), bridge.SigningKeyHash(deviceKey)); found != nil || err != nil {
			t.Errorf("another network's look-up: %x, %v", found, err)
		}

		unreadable = true
		if found, err := GetSidecarSigningKey(self.ctx, self.networkId, bridge.SigningKeyHash(deviceKey)); err != nil || !bytes.Equal(found, deviceKey) {
			t.Errorf("a kept key with the state unreadable: %x, %v", found, err)
		}
		if found, err := GetSidecarSigningKey(self.ctx, self.networkId, unknown); found != nil || err == nil {
			t.Errorf("an unknown key with the state unreadable: %x, %v", found, err)
		}
	})
}
