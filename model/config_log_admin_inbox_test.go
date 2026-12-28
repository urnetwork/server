package model

// A Team's admin mail inbox, the repo that admin@ and the names that go with it lead to (sidecar DESIGN.md §8.8,
// §15.8): api takes its creation from an Owner's or Admin's device alone.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// A plain member's device signs the admin inbox's RepoCreate itself, as a changed program would: 403 at the tip's
// position, and nothing is sequenced. The same device creates an ordinary group's inbox, and the owner the admin inbox.
//
// It is all of a claim to admin@ that a server is shown. The mailcfg record that names the mailbox is sealed for the
// network's devices, path and all, and a mail's From line goes past smtpedge inside TLS, so the devices refuse a forged
// record (sidecar's TestMailConfigAMembersForgedAdminRecordIsHonoredByNobody).
func TestConfigLogRefusesAMembersAdminInbox(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cluster := testConfigLogFakeCluster(t)
		world := sidecartest.NewConfigLogSuiteWorld(ctx, cluster)
		settings := DefaultConfigLogSettings()
		settings.Clock = world.Clock()
		sequencer := NewConfigLogSequencer(cluster, settings, nil)
		networkId := server.Id(world.NetworkId())
		signedHeader, rows, genesis, configPushes := world.BaseOne()
		tip, err := sequencer.AppendBase(ctx, networkId, &ConfigLogBase{SignedHeader: signedHeader, Rows: rows, Genesis: genesis, ConfigPushes: configPushes})
		if err != nil {
			t.Fatal(err)
		}
		world.SetTip(tip)
		post := func(name string, signed []byte) {
			t.Helper()
			pin, err := sequencer.AppendStatement(ctx, networkId, signed)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if pin.GetVersion() != tip.GetVersion()+1 {
				t.Fatalf("%s landed at %d, the tip %d", name, pin.GetVersion(), tip.GetVersion())
			}
			tip = pin
			world.SetTip(pin)
		}

		memberId, deviceId := sidecar.Id(server.NewId()), sidecar.Id(server.NewId())
		privateKey := bridge.TestSigningKey(deviceId.String())
		post("a MemberAdmit", world.SignAsOwner(bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
			Header: world.Header(), MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
		}))
		post("the device's SidecarAdmit", world.SignAsOwner(bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			Header: world.Header(), NetworkId: world.NetworkId().Bytes(), SidecarId: deviceId.Bytes(), IdentityPublicKey: privateKey.PublicKey(),
			IdentityAlg: "mldsa65-ed25519", MemberId: memberId.Bytes(),
		}))
		inbox := func(role protocol.RepoInbox) *protocol.RepoCreate {
			return &protocol.RepoCreate{
				Header: world.Header(), RepoId: sidecar.Id(server.NewId()).Bytes(), Kind: protocol.RepoKind_REPO_KIND_GENERAL, Inbox: role,
			}
		}
		asMember := func(create *protocol.RepoCreate) []byte {
			t.Helper()
			body, err := proto.MarshalOptions{Deterministic: true}.Marshal(create)
			if err != nil {
				t.Fatal(err)
			}
			signedType := bridge.SignedType_SIGNED_REPO_CREATE
			signed, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
				Body: body, SignerId: deviceId.Bytes(), Type: uint32(signedType),
				Signature: privateKey.Sign(bridge.SignedPurposeAcl, signedType, body),
			})
			if err != nil {
				t.Fatal(err)
			}
			return signed
		}

		_, err = sequencer.AppendStatement(ctx, networkId, asMember(inbox(protocol.RepoInbox_REPO_INBOX_ADMIN)))
		configLogError := &ConfigLogError{}
		if !errors.As(err, &configLogError) || configLogError.Status != http.StatusForbidden || configLogError.Tip.GetVersion() != tip.GetVersion() ||
			!errors.Is(err, sidecar.ErrConfigAuthority) {
			t.Fatalf("a member's admin inbox: %v, want a 403 of %v at %d", err, sidecar.ErrConfigAuthority, tip.GetVersion())
		}
		// what it was refused for is the role alone: each lands at the next position
		post("the member's group inbox", asMember(inbox(protocol.RepoInbox_REPO_INBOX_GROUP)))
		post("the owner's admin inbox", world.SignAsOwner(bridge.SignedType_SIGNED_REPO_CREATE, inbox(protocol.RepoInbox_REPO_INBOX_ADMIN)))
	})
}
