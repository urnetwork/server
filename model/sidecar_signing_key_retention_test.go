//go:build sidecar_pending

package model

// api's verifier past retention (D-TEAM-44): rows hold a signing key's hash, so once retention took a device's
// admission, a cold sequencer, as after api restarts, holds only the hash its base's rows name. It finds a bound
// device's key through the network's sidecar_identity rows (sidecarSigningKeyIdentityFetcher), and a device with no
// identity row stays without one, its statements refused. On Postgres and T2's FakeBlobs (testAdmissionLog).

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// A RepoCreate signed by a device's own key at the tip the world last saw.
func testRetainedKeysRepoCreate(t testing.TB, self *testAdmissionLog, deviceId sidecar.Id, deviceKey *bridge.SigningSeamKey) []byte {
	t.Helper()
	signedType := bridge.SignedType_SIGNED_REPO_CREATE
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.RepoCreate{
		Header: self.world.Header(), RepoId: sidecar.NewId().Bytes(), Kind: protocol.RepoKind_REPO_KIND_GENERAL,
	})
	if err != nil {
		t.Fatal(err)
	}
	purpose, ok := sidecar.ConfigStatementPurpose(signedType)
	if !ok {
		t.Fatalf("no purpose for %s", signedType)
	}
	signed, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
		Body: body, SignerId: deviceId.Bytes(), Signature: deviceKey.Sign(purpose, signedType, body), Type: uint32(signedType),
	})
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// Two devices of the owner's member are admitted, one bound (its sidecar_identity row) and one not; two folds over
// the rows that admit them, then retention keeps the older base and takes the admissions. A cold sequencer finds the
// bound device's key by its row's hash and takes its statement; it finds no key for the other and refuses its
// statement, failing closed.
func TestConfigLogVerifierFindsIdentityRowKeysPastRetention(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		Testing_ResetSidecarSigningKeyCache()
		t.Cleanup(Testing_ResetSidecarSigningKeyCache)
		self := newTestAdmissionLog(t)
		boundId, unboundId := sidecar.NewId(), sidecar.NewId()
		boundKey, unboundKey := bridge.TestSigningKey("retained "+boundId.String()), bridge.TestSigningKey("retained "+unboundId.String())
		for deviceId, deviceKey := range map[sidecar.Id]*bridge.SigningSeamKey{boundId: boundKey, unboundId: unboundKey} {
			if _, err := self.post(self.world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
				Header: self.world.Header(), NetworkId: sidecar.Id(self.networkId).Bytes(), SidecarId: deviceId.Bytes(),
				IdentityPublicKey: deviceKey.PublicKey(), IdentityAlg: SidecarIdentityAlgDouble, MemberId: sidecar.Id(self.ownerUserId).Bytes(),
			})); err != nil {
				t.Fatalf("the admission: %v", err)
			}
		}
		// the bound device's identity row, as POST /sidecar/bind keeps it
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, $4, 'active', $5)
			`, server.Id(boundId), self.networkId, boundKey.PublicKey(), SidecarIdentityAlgDouble, server.NowUtc()))
		})
		admittedAt := self.world.Header().GetAt().GetVersion()

		for range 2 {
			rows, err := proto.MarshalOptions{Deterministic: true}.Marshal(self.sequencerState(t).Rows())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := self.world.PostFold(testConfigLogSuiteSequencer{sequencer: self.sequencer}, rows); err != nil {
				t.Fatal(err)
			}
		}
		retention, err := self.sequencer.Core().Retain(self.ctx, sidecar.Id(self.networkId), self.world.Clock().Now(),
			&sidecar.ConfigSequencerRetentionSettings{DeleteMaxCount: 1000, ListPageCount: 500})
		if err != nil || retention.DeletedCount == 0 || retention.Point <= admittedAt {
			t.Fatalf("retention kept the admissions: %+v %v", retention, err)
		}

		settings := DefaultConfigLogSettings()
		settings.Clock = self.world.Clock()
		cold := NewConfigLogSequencer(self.cluster, settings, nil)
		state, err := cold.CaughtUpState(self.ctx, self.networkId)
		if err != nil || state == nil {
			t.Fatalf("the cold state: %v", err)
		}
		if row := state.SidecarRow(boundId); row == nil || len(row.GetIdentityKeySha256()) != bridge.SigningKeyHashSize {
			t.Fatalf("the bound device's row: %v", row)
		}
		if key := state.IdentityKey(boundId); !bytes.Equal(key, boundKey.PublicKey()) {
			t.Errorf("the bound device's key: %x", key)
		}
		if key := state.IdentityKey(unboundId); key != nil {
			t.Errorf("a key no identity row holds: %x", key)
		}

		pin, err := cold.AppendStatement(self.ctx, self.networkId, testRetainedKeysRepoCreate(t, self, boundId, boundKey))
		if err != nil {
			t.Fatalf("the bound device's statement: %v", err)
		}
		self.world.SetTip(pin)
		_, err = cold.AppendStatement(self.ctx, self.networkId, testRetainedKeysRepoCreate(t, self, unboundId, unboundKey))
		configLogError := &ConfigLogError{}
		if !errors.As(err, &configLogError) || configLogError.Status != http.StatusForbidden {
			t.Errorf("the unbound device's statement: %v", err)
		}
	})
}
