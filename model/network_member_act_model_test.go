//go:build sidecar_pending

package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// A team whose log api holds is asked itself: the Owner's device that stands in it is taken, once, and one that enrolled
// long ago and that nobody let in is not. A team that no device started, or whose log doesn't read, takes none.
func TestASignedActIsJudgedByTheTeamsLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newCreatorRoleTeam(t)
		var logErr error
		started := true
		t.Cleanup(Testing_SetNetworkMemberActLog(func(ctx context.Context, networkId server.Id) (*sidecar.ConfigState, bool, error) {
			if logErr != nil || !started {
				return nil, false, logErr
			}
			state, err := team.sequencer.CaughtUpState(ctx, networkId)
			return state, false, err
		}))
		// what the api's own rows say of the two is the same: an active identity, a month old
		enrolled := bridge.TestSigningKey("a device nobody let in")
		enrolledId, standingId := server.NewId(), server.Id(team.world.OwnerSidecarId())
		for sidecarId, publicKey := range map[server.Id][]byte{enrolledId: enrolled.PublicKey(), standingId: team.world.OwnerIdentityPublicKey()} {
			server.Tx(team.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					team.ctx,
					`
						INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
						VALUES ($1, $2, $3, $4, $5, $6)
						ON CONFLICT (sidecar_id) DO NOTHING
					`,
					sidecarId, team.networkId, publicKey, "mldsa65-ed25519", SidecarIdentityStatusActive, server.NowUtc().Add(-30*24*time.Hour),
				))
			})
		}
		now := team.world.Clock().Now()
		subject := &sidecar.MemberActSubject{Kind: protocol.MemberActKind_MEMBER_ACT_KIND_SUSPEND, MemberId: sidecar.Id(team.creator.MemberId)}
		act := func(sidecarId server.Id) *protocol.MemberAct {
			return &protocol.MemberAct{
				NetworkId: team.networkId.Bytes(), SidecarId: sidecarId.Bytes(), Kind: subject.Kind, MemberId: team.creator.MemberId.Bytes(),
				Nonce: server.NewId().Bytes(), NotAfterMs: now.Add(5 * time.Minute).UnixMilli(),
			}
		}
		// the answer of a call with statement: its refusal's code, and whether this use was the first
		answer := func(statement []byte) (code string, first bool) {
			checked := CheckNetworkMemberAct(team.ctx, team.owner, subject, statement, now)
			server.Tx(team.ctx, func(tx server.PgTx) {
				replayed := ""
				var refusal *NetworkMemberActRefusal
				var err error
				first, refusal, err = checked.ClaimInTx(team.ctx, tx, team.owner, now, &replayed)
				server.Raise(err)
				switch {
				case refusal != nil:
					code = refusal.Code
				case first:
					server.Raise(checked.StoreAnswerInTx(team.ctx, tx, "done"))
				case replayed != "done":
					t.Errorf("the second use answered %q", replayed)
				}
			})
			return
		}

		body, err := proto.Marshal(act(enrolledId))
		if err != nil {
			t.Fatal(err)
		}
		letInByNobody, err := proto.Marshal(&bridge.Signed{
			Type: uint32(bridge.SignedType_SIGNED_MEMBER_ACT), Body: body, SignerId: enrolledId.Bytes(),
			Signature: enrolled.Sign(sidecar.MemberActPurpose, bridge.SignedType_SIGNED_MEMBER_ACT, body),
		})
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := answer(letInByNobody); code != NetworkMemberActCodeDevice {
			t.Errorf("a device that nobody let in: %q", code)
		}
		statement := team.world.SignMemberActAsOwner(act(standingId))
		started = false
		if code, _ := answer(statement); code != NetworkMemberActCodeDevice {
			t.Errorf("a team that no device started: %q", code)
		}
		started, logErr = true, errors.New("synthetic")
		if code, _ := answer(statement); code != NetworkMemberActCodeLogUnread {
			t.Errorf("a log that didn't read: %q", code)
		}
		logErr = nil
		if code, first := answer(statement); code != "" || !first {
			t.Errorf("the Owner's device: %q, first %t", code, first)
		}
		if code, first := answer(statement); code != "" || first {
			t.Errorf("the same statement again: %q, first %t", code, first)
		}
		if code, _ := answer(team.world.SignMemberActAsOwner(act(enrolledId))); code != NetworkMemberActCodeInvalid {
			t.Errorf("a statement that names another device: %q", code)
		}
	})
}
