//go:build sidecar_pending

// Synthetic store and credential tests for the explicit Owner action.
package controller

import (
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A Team deletion cancels only that Team's subscriptions. A converted
// network's Owner receives a new personal network, and everyone else keeps
// their existing accounts, even when a store initially refuses the request.
func TestNetworkTeamDeleteConfirmedOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		owner := newLastOwnerRoutePerson(t, ctx, "convert-owner")
		converted, err := model.CreateNetworkTeam(&model.CreateNetworkTeamArgs{}, owner.session)
		if err != nil || converted == nil || converted.Error != nil || converted.MemberId == nil {
			t.Fatalf("team conversion: %+v %v", converted, err)
		}
		byJwt, err := session.ParseByJwt(ctx, converted.ByJwt)
		if err != nil || byJwt.MemberId == nil {
			t.Fatalf("Owner membership: %v", err)
		}
		ownerSession := session.Testing_CreateClientSession(ctx, byJwt)
		admin := newLastOwnerRoutePerson(t, ctx, "keep-admin")
		admin.join(t, ctx, owner.networkId, converted.NetworkName, model.NetworkMemberRoleAdmin)
		confirmation := model.DeleteNetworkTeamArgs{NetworkId: owner.networkId, NetworkName: converted.NetworkName, MemberId: *byJwt.MemberId}
		stripe := newNetworkRemoveStripeFake(t)
		now := server.NowUtc()
		addNetworkRemoveStripeRenewal(t, ctx, owner.networkId, "in_synthetic_team", now.Add(-time.Hour), now.Add(time.Hour))
		stripe.add("in_synthetic_team", "sub_synthetic_team", "active", http.StatusServiceUnavailable, http.StatusOK)

		for _, change := range []func(*model.DeleteNetworkTeamArgs){
			func(args *model.DeleteNetworkTeamArgs) { args.NetworkId = admin.networkId },
			func(args *model.DeleteNetworkTeamArgs) { args.NetworkName += "-stale" },
			func(args *model.DeleteNetworkTeamArgs) { args.MemberId = admin.member.MemberId },
			func(args *model.DeleteNetworkTeamArgs) { *args = model.DeleteNetworkTeamArgs{} },
		} {
			stale := confirmation
			change(&stale)
			_, err := DeleteNetworkTeam(&stale, ownerSession)
			requireRefusalAnswer(t, err, http.StatusForbidden, "Could not remove network")
		}
		notOwner := confirmation
		notOwner.MemberId = admin.member.MemberId
		_, err = DeleteNetworkTeam(&notOwner, admin.teamSession)
		requireRefusalAnswer(t, err, http.StatusForbidden, "Could not remove network")
		_, err = DeleteNetworkTeam(&confirmation, session.Testing_CreateClientSession(ctx, byJwt.Client(server.NewId(), server.NewId())))
		requireRefusalAnswer(t, err, http.StatusForbidden, "Could not remove network")
		if get, deleted := stripe.counts("in_synthetic_team", "sub_synthetic_team"); get != 0 || deleted != 0 {
			t.Fatalf("unconfirmed calls reached Stripe %d/%d", get, deleted)
		}
		result, err := DeleteNetworkTeam(&confirmation, ownerSession)
		if err != nil || result == nil || result.Error == nil || result.Error.Message != networkRemoveStripeFailedMessage ||
			model.IsNetworkDeleted(ctx, owner.networkId) || model.GetNetworkTeam(ctx, owner.networkId) == nil {
			t.Fatalf("store refusal: %+v %v", result, err)
		}
		result, err = DeleteNetworkTeam(&confirmation, ownerSession)
		if err != nil || result == nil || result.Error != nil || !model.IsNetworkDeleted(ctx, owner.networkId) ||
			model.GetNetworkTeam(ctx, owner.networkId) != nil || model.GetNetwork(admin.session) == nil {
			t.Fatalf("confirmed removal: %+v %v", result, err)
		}
		if signs := model.GetNetworkSignInsOfUser(ctx, owner.userId, server.NowUtc()); len(signs) != 1 || signs[0].MemberId != nil || signs[0].NetworkId == owner.networkId {
			t.Fatalf("the converted Owner did not receive a fresh personal network: %+v", signs)
		}
		if err := session.ValidateByJwtState(ctx, ownerSession.ByJwt, false); err == nil {
			t.Fatal("deleted Team still accepted its old Owner credential")
		}
		_, err = DeleteNetworkTeam(&confirmation, ownerSession)
		requireRefusalAnswer(t, err, http.StatusForbidden, "Could not remove network")
	})
}

// API keys, delegated clients and unsigned one-command identities never
// become self-account or Team deletion authority.
func TestNetworkTeamDeletionRejectsDelegatedIdentities(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		owner := newLastOwnerRoutePerson(t, ctx, "held-owner")
		id, name := owner.createTeam(t, "held-team")
		memberId := owner.member.MemberId
		confirmation := &model.DeleteNetworkTeamArgs{NetworkId: id, NetworkName: name, MemberId: memberId}
		for _, change := range []func(*session.ClientSession){
			func(s *session.ClientSession) { s.ApiKeyAuthenticated = true },
			func(s *session.ClientSession) { keyId := server.NewId(); s.ByJwt.ApiKeyId = &keyId },
			func(s *session.ClientSession) { s.UnsignedIdentity = true },
			func(s *session.ClientSession) { s.OauthClient = &session.OauthClientUse{} },
			func(s *session.ClientSession) { s.AdminCommand = &session.AdminCommandUse{} },
			func(s *session.ClientSession) { s.ByJwt = s.ByJwt.Client(server.NewId(), server.NewId()) },
		} {
			caller := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: id, UserId: owner.userId, MemberId: &memberId})
			change(caller)
			_, err := DeleteNetworkTeam(confirmation, caller)
			requireRefusalAnswer(t, err, http.StatusForbidden, "Could not remove network")
			_, err = NetworkRemove(caller)
			requireRefusalAnswer(t, err, http.StatusForbidden, "Could not remove network")
			caller.Cancel()
		}
	})
}
