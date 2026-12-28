//go:build sidecar_pending

package controller

// A pre-approved auth key's device files its own admission (§5.6, §7.8, §8.9), through POST /network/enroll,
// SidecarBind and POST /network/config/delta on real keys, client rows and bindings, with T2's FakeBlobs for the log:
// the statement its bundle's Delegation signed lands for the client the key minted, once; the same Delegation's
// statement for another sidecar, with other tags or another ephemeral mark, by a client no pre-approved key minted, by
// one not bound yet and after the key is revoked is config_unadmitted; and what the route lets through the log still
// judges, here the Delegation's count.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A personal network whose log holds its owner's Delegation of one tag, and its owner's session.
type preApprovedTestNet struct {
	ctx           context.Context
	networkId     server.Id
	ownerSession  *session.ClientSession
	world         *sidecartest.ConfigLogSuiteWorld
	tagId         sidecar.Id
	delegationKey *bridge.SigningKey
	delegationId  [sha256.Size]byte
	notAfter      int64
}

// The suite world's bases through the route, as the session posts them.
type preApprovedTestBases struct {
	sidecartest.ConfigLogSequencer
	session *session.ClientSession
}

// Publishes the base through the route's controller, as the session's device.
func (self preApprovedTestBases) AppendBase(ctx context.Context, networkId sidecar.Id, signedHeader []byte, rows []byte, genesis []byte, configPushes [][]byte) (*bridge.AuthPin, error) {
	pin, err := NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes}, self.session)
	if err != nil {
		return nil, err
	}
	return &bridge.AuthPin{Version: pin.N, Chain: pin.Chain}, nil
}

// A network with one bound device and a pre-approved key that admits maxAdmits.
func newPreApprovedTestNet(t testing.TB, maxAdmits uint32) *preApprovedTestNet {
	t.Helper()
	ctx := context.Background()
	deviceSession, userId := newSidecarBindTestClient(t, ctx, "pre-approved")
	networkId := deviceSession.ByJwt.NetworkId
	holdTestNetworkLog(t, ctx, networkId)
	t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", networkId)))
	keys := newSidecarBindTestKeys(t)
	if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, deviceSession, 1)}, deviceSession); err != nil {
		t.Fatal(err)
	}
	world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(networkId), sidecar.Id(userId), sidecar.Id(keys.sidecarId))
	installTestConfigLogSequencer(t, world.Clock())
	signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
	base, err := NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes}, deviceSession)
	if err != nil || base.N != 1 {
		t.Fatalf("base 1: %v %+v", err, base)
	}
	world.SetTip(&bridge.AuthPin{Version: base.N, Chain: base.Chain})

	// the owner owns the key's tag, as the log asks of a Delegation's signer
	tagId := sidecar.NewId()
	tagRows, err := world.TagOwnerRows(tagId)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.PostFold(preApprovedTestBases{session: deviceSession}, tagRows); err != nil {
		t.Fatalf("the tag's owner: %v", err)
	}

	readerKey := make([]byte, 1216)
	if _, err := rand.Read(readerKey); err != nil {
		t.Fatal(err)
	}
	delegationSeed := sha256.Sum256([]byte("pre-approved " + networkId.String()))
	delegationKey, err := bridge.NewSigningKey(delegationSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	self := &preApprovedTestNet{
		ctx:           ctx,
		networkId:     networkId,
		ownerSession:  session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: "pre-approved"}),
		world:         world,
		tagId:         tagId,
		delegationKey: delegationKey,
		notAfter:      world.Clock().Now().Add(time.Hour).UnixMilli(),
	}
	signedDelegation := world.SignAsOwner(bridge.SignedType_SIGNED_DELEGATION, &protocol.Delegation{
		Header:               world.Header(),
		Pubkey:               self.delegationKey.PublicKey(),
		ReaderXwingPublicKey: readerKey,
		TagIds:               [][]byte{self.tagId.Bytes()},
		MaxAdmits:            maxAdmits,
		NotAfter:             self.notAfter,
	})
	pin, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: signedDelegation}, deviceSession)
	if err != nil {
		t.Fatalf("the Delegation: %v", err)
	}
	world.SetTip(&bridge.AuthPin{Version: pin.N, Chain: pin.Chain})
	if self.delegationId, err = sidecar.DelegationId(signedDelegation); err != nil {
		t.Fatal(err)
	}
	return self
}

// A new key of the owner's, for the Delegation's tag unless args name others.
func (self *preApprovedTestNet) authKey(t testing.TB, args *model.CreateAuthKeyArgs) *model.CreateAuthKeyResult {
	t.Helper()
	args.DurationSeconds, args.MaxUses = 3600, 10
	if args.Tags == nil {
		args.Tags = []string{fmt.Sprintf("%x", self.tagId.Bytes())}
	}
	result, err := model.CreateAuthKey(args, self.ownerSession)
	if err != nil || result.Error != nil {
		t.Fatalf("the auth key: %v %+v", err, result)
	}
	return result
}

// A device the bearer enrolled, its client bound unless unbound.
type preApprovedTestDevice struct {
	session *session.ClientSession
	keys    *sidecarBindTestKeys
}

// A device enrolled with bearer, and with bind its sidecar bound.
func (self *preApprovedTestNet) enroll(t testing.TB, bearer string, bind bool) *preApprovedTestDevice {
	t.Helper()
	clientSeed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(clientSeed); err != nil {
		t.Fatal(err)
	}
	result, err := model.EnrollNetworkClient(self.ctx, &model.NetworkEnrollArgs{
		AuthKey:         bearer,
		ClientPublicKey: ed25519.NewKeyFromSeed(clientSeed).Public().(ed25519.PublicKey),
		DeviceSpec:      "synthetic",
	}, "192.0.2.9:1")
	if err != nil {
		t.Fatalf("the enrollment: %v", err)
	}
	byJwt, err := session.ParseByJwt(self.ctx, result.ByClientJwt)
	if err != nil {
		t.Fatal(err)
	}
	device := &preApprovedTestDevice{session: session.Testing_CreateClientSession(self.ctx, byJwt), keys: newSidecarBindTestKeys(t)}
	if bind {
		if _, err := SidecarBind(&SidecarBindArgs{Binding: device.keys.bindWithClientKey(t, device.session, 1, clientSeed)}, device.session); err != nil {
			t.Fatalf("the binding: %v", err)
		}
	}
	return device
}

// The device's SidecarAdmit under the Delegation, as its bundle's signing seed signs it, changed by alter.
func (self *preApprovedTestNet) admission(t testing.TB, device *preApprovedTestDevice, alter func(admit *protocol.SidecarAdmit)) []byte {
	t.Helper()
	admit := &protocol.SidecarAdmit{
		Header:            self.world.Header(),
		NetworkId:         sidecar.Id(self.networkId).Bytes(),
		SidecarId:         sidecar.Id(device.keys.sidecarId).Bytes(),
		IdentityPublicKey: device.keys.identityPublicKey(t),
		IdentityAlg:       "mldsa65-ed25519",
		TagIds:            [][]byte{self.tagId.Bytes()},
		NotAfter:          self.notAfter,
	}
	if alter != nil {
		alter(admit)
	}
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(admit)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := self.delegationKey.Sign(bridge.SignedPurposeAuthority, bridge.SignedType_SIGNED_SIDECAR_ADMIT, body)
	if err != nil {
		t.Fatal(err)
	}
	keyHash := bridge.SigningKeyHash(self.delegationKey.PublicKey())
	signed, err := proto.Marshal(&bridge.Signed{
		Type:      uint32(bridge.SignedType_SIGNED_SIDECAR_ADMIT),
		SignerId:  self.delegationId[:],
		KeyId:     keyHash[:],
		Body:      body,
		Signature: signature,
		PublicKey: self.delegationKey.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// A device enrolled by a pre-approved key files its own admission, exactly as its key has it and no other, and the same
// one again changes nothing.
func TestAPreApprovedKeysDeviceFilesItsOwnAdmission(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newPreApprovedTestNet(t, 1)
		post := func(device *preApprovedTestDevice, signed []byte) (*NetworkConfigPinResult, error) {
			return NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: signed}, device.session)
		}
		unadmitted := func(name string, device *preApprovedTestDevice, signed []byte) {
			t.Helper()
			pin, err := post(device, signed)
			if status, code := configLogRefusal(err); status != http.StatusForbidden || code != "config_unadmitted" {
				t.Errorf("%s: %v %+v", name, err, pin)
			}
		}
		preApproved := self.authKey(t, &model.CreateAuthKeyArgs{PreApproved: true})
		device, second := self.enroll(t, preApproved.AuthKey, true), self.enroll(t, preApproved.AuthKey, true)

		unadmitted("another sidecar's admission", device, self.admission(t, second, nil))
		unadmitted("another identity key", device, self.admission(t, device, func(admit *protocol.SidecarAdmit) {
			admit.IdentityPublicKey = second.keys.identityPublicKey(t)
		}))
		unadmitted("an ephemeral admission of a key that is not", device, self.admission(t, device, func(admit *protocol.SidecarAdmit) {
			admit.Ephemeral = true
		}))
		unadmitted("another tag beside the key's", device, self.admission(t, device, func(admit *protocol.SidecarAdmit) {
			admit.TagIds = append(admit.TagIds, sidecar.NewId().Bytes())
		}))
		unadmitted("no tag", device, self.admission(t, device, func(admit *protocol.SidecarAdmit) { admit.TagIds = nil }))
		unadmitted("another network", device, self.admission(t, device, func(admit *protocol.SidecarAdmit) {
			admit.NetworkId = sidecar.NewId().Bytes()
		}))
		unbound := self.enroll(t, preApproved.AuthKey, false)
		unadmitted("a client not bound yet", unbound, self.admission(t, unbound, nil))
		plain := self.enroll(t, self.authKey(t, &model.CreateAuthKeyArgs{}).AuthKey, true)
		unadmitted("the device of a key that is not pre-approved", plain, self.admission(t, plain, nil))
		otherTag := self.enroll(t, self.authKey(t, &model.CreateAuthKeyArgs{PreApproved: true, Tags: []string{fmt.Sprintf("%x", sidecar.NewId().Bytes())}}).AuthKey, true)
		unadmitted("the device of a key for another tag", otherTag, self.admission(t, otherTag, nil))
		revoked := self.authKey(t, &model.CreateAuthKeyArgs{PreApproved: true})
		late := self.enroll(t, revoked.AuthKey, true)
		if _, err := model.RevokeAuthKey(&model.RevokeAuthKeyArgs{AuthKeyId: *revoked.AuthKeyId}, self.ownerSession); err != nil {
			t.Fatal(err)
		}
		unadmitted("the device of a key revoked since", late, self.admission(t, late, nil))

		// the twin lands, and its retry finds it
		signed := self.admission(t, device, nil)
		pin, err := post(device, signed)
		if err != nil || pin.N != 4 { // after both bases and the Delegation
			t.Fatalf("the device's own admission: %v %+v", err, pin)
		}
		self.world.SetTip(&bridge.AuthPin{Version: pin.N, Chain: pin.Chain})
		if again, err := post(device, signed); err != nil || again.N != pin.N {
			t.Errorf("the same admission again: %v %+v", err, again)
		}
		// the route lets the second device's through, and the log refuses it: the Delegation admits one
		_, err = post(second, self.admission(t, second, nil))
		if status, code := configLogRefusal(err); status != http.StatusForbidden || code != "config_refused" {
			t.Errorf("an admission past the Delegation's count: %v", err)
		}
	})
}
