//go:build sidecar_pending

package controller

import (
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A person who changes their email in their own network signs its other sessions out. Once that network is a Team its
// sessions are its every member's, so the first Owner's change ends none of them and must not say that it did (QD-1716).
func TestAuthEmailChangeSaysWhatBecameOfOtherSessions(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer session.Testing_SetSessionCreationEnabled(true)()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		owner := newLastOwnerRoutePerson(t, ctx, "email-owner")
		signIn := func() *session.ClientSession {
			t.Helper()
			signed, _, err := model.MintNetworkSignIn(ctx, owner.userId, owner.networkId, "password", false)
			if err != nil {
				t.Fatal(err)
			}
			byJwt, err := session.ParseByJwt(ctx, signed)
			if err != nil || byJwt.SessionId == nil {
				t.Fatalf("the sign-in has no session: %+v, %v", byJwt, err)
			}
			return session.Testing_CreateClientSession(ctx, byJwt)
		}
		for _, team := range []bool{false, true} {
			if team {
				converted, err := model.CreateNetworkTeam(&model.CreateNetworkTeamArgs{}, owner.session)
				if err != nil || converted.Error != nil {
					t.Fatalf("team conversion: %+v %v", converted, err)
				}
			}
			current, other := signIn(), signIn()
			if (current.ByJwt.MemberId != nil) != team {
				t.Fatalf("team=%t: the sign-in's membership is %v", team, current.ByJwt.MemberId)
			}
			said := authEmailChangeSessionSignOut(current, &model.EmailChangeConfirm{RequestId: server.NewId(), Complete: true})
			ended := session.ValidateByJwtState(ctx, other.ByJwt, false) != nil
			if said != !team || ended != said {
				t.Errorf("team=%t: the change says that the other session was signed out: %t, and it was: %t", team, said, ended)
			}
			if err := session.ValidateByJwtState(ctx, current.ByJwt, false); err != nil {
				t.Errorf("team=%t: the change ended the session it was made in: %v", team, err)
			}
		}
	})
}
