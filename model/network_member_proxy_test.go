//go:build sidecar_pending

package model

// A team member's hosted proxies (mintNetworkClient): they work as the
// membership of whoever opened them and end with it, on Postgres with MG0 and
// MG6.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Opens the session's member's hosted proxy.
func openTestMemberProxy(t testing.TB, clientSession *session.ClientSession) server.Id {
	t.Helper()
	result := testAuthProxyClient(t, clientSession)
	if result.Error != nil || result.ClientId == nil || result.ProxyConfigResult == nil {
		t.Fatalf("the proxy did not open: %+v", result.Error)
	}
	return *result.ClientId
}

// The credential the proxy's host opens it with, once it stands.
func testProxyHostOpens(ctx context.Context, clientId server.Id) (*session.ByJwt, error) {
	loaded, err := session.LoadByJwtFromClientId(ctx, clientId)
	if err != nil {
		return nil, err
	}
	signed, err := session.MintHostedSession(ctx, loaded)
	if err != nil {
		return nil, err
	}
	byJwt, err := session.ParseByJwt(ctx, signed)
	if err != nil {
		return nil, err
	}
	return byJwt, session.ValidateByJwtState(ctx, byJwt, true)
}

// A plain Member's proxy opens as the Member's, whose role it has and no more.
// Their suspension stops it without ending it. Their removal ends it at once
// and leaves another member's; it stays ended when the same person joins
// again, whose new proxy opens.
func TestARemovedMembersProxiesEndWithIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetEnforceFeatures(false)()
		defer Testing_LiftProxyClientLimits()()
		self := newTeamEnrollFixture(t, NetworkMemberRoleMember)
		payTestTeam(t, self.ctx, self.networkId)
		otherUserId := server.NewId()
		Testing_CreateNetwork(self.ctx, server.NewId(), "other-"+otherUserId.String(), otherUserId)
		_, otherSession := joinTestTeamMember(t, self.ctx, self.networkId, otherUserId, NetworkMemberRoleOwner)
		proxy, otherProxy := openTestMemberProxy(t, self.creatorSession), openTestMemberProxy(t, otherSession)

		byJwt, err := testProxyHostOpens(self.ctx, proxy)
		if err != nil || byJwt.UserId != self.creatorUserId || byJwt.MemberId == nil || *byJwt.MemberId != self.creator.MemberId {
			t.Fatalf("a Member's proxy: %+v, %v", byJwt, err)
		}
		access, ok := MemberRole(self.ctx, self.networkId, *byJwt.MemberId)
		if !ok || access.Role != NetworkMemberRoleMember || access.Permits(RolePermissionRead) || access.Permits(RolePermissionPeople) {
			t.Fatalf("a Member's proxy acts as %+v", access)
		}
		// what a suspension closes the open contracts of
		server.Db(self.ctx, func(conn server.PgConn) {
			if owned := networkMemberClientIdsWithQuery(self.ctx, conn, self.networkId, self.creator.MemberId, false); !slices.Equal(owned, []server.Id{proxy}) {
				t.Fatalf("the Member's clients are %v, want the proxy %s", owned, proxy)
			}
		})

		suspendTestMember(t, self.ctx, self.networkId, self.creator.MemberId, false)
		if _, err := testProxyHostOpens(self.ctx, proxy); err == nil || errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("a suspended member's proxy: %v, want a refusal for now", err)
		}
		if !readTeamEnrollClientActive(t, self.ctx, proxy) {
			t.Fatal("a suspension ended the member's proxy for good")
		}
		if !restoreTestMember(t, self.ctx, self.networkId, self.creator.MemberId, false) {
			t.Fatal("the member is not back")
		}
		if _, err := testProxyHostOpens(self.ctx, proxy); err != nil {
			t.Fatalf("the proxy of a member brought back: %v", err)
		}

		denied := denyTestMember(t, self.ctx, self.networkId, self.creator.MemberId, newTestMemberRemovalEvent(self.networkId, self.creator.MemberId))
		if denied.DeactivatedClientCount != 1 || readTeamEnrollClientActive(t, self.ctx, proxy) {
			t.Fatalf("the removal ended %d clients, want the proxy", denied.DeactivatedClientCount)
		}
		if _, err := testProxyHostOpens(self.ctx, proxy); !errors.Is(err, session.ErrClientInactive) {
			t.Fatalf("a removed member's proxy: %v, want %v", err, session.ErrClientInactive)
		}
		if err := session.ValidateByJwtState(self.ctx, byJwt, true); !errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("a removed member's open proxy: %v, want %v", err, session.ErrByJwtInactive)
		}
		if _, err := testProxyHostOpens(self.ctx, otherProxy); err != nil {
			t.Fatalf("another member's proxy after the removal: %v", err)
		}

		_, joinedSession := joinTestTeamMember(t, self.ctx, self.networkId, self.creatorUserId, NetworkMemberRoleMember)
		if _, err := testProxyHostOpens(self.ctx, proxy); !errors.Is(err, session.ErrClientInactive) {
			t.Fatalf("the ended proxy once the person joined again: %v, want %v", err, session.ErrClientInactive)
		}
		if _, err := testProxyHostOpens(self.ctx, openTestMemberProxy(t, joinedSession)); err != nil {
			t.Fatalf("a new proxy of the person who joined again: %v", err)
		}
	})
}

// A MemberRevoke that an admin device signed, with no denial at the server
// before it, ends the member's proxies as a denial does.
func TestAMemberRevokeWithNoDenialEndsTheMembersProxies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetEnforceFeatures(false)()
		defer Testing_LiftProxyClientLimits()()
		self := newCreatorRoleTeam(t)
		proxy := openTestMemberProxy(t, self.creatorSession)
		if _, err := testProxyHostOpens(self.ctx, proxy); err != nil {
			t.Fatalf("the member's proxy: %v", err)
		}
		// out of the AdminSet, so an admin's MemberRevoke removes it alone
		self.setCreatorAdmin(t, false)
		self.land(t, bridge.SignedType_SIGNED_MEMBER_REVOKE, &bridge.MemberRevoke{
			Header:   self.world.Header(),
			MemberId: sidecar.Id(self.creator.MemberId).Bytes(),
		})
		if readTeamEnrollClientActive(t, self.ctx, proxy) {
			t.Fatal("the removed member's proxy is still active")
		}
		_, _ = joinTestTeamMember(t, self.ctx, self.networkId, self.creatorUserId, NetworkMemberRoleMember)
		if _, err := testProxyHostOpens(self.ctx, proxy); !errors.Is(err, session.ErrClientInactive) {
			t.Fatalf("the ended proxy once the person joined again: %v, want %v", err, session.ErrClientInactive)
		}
	})
}

// The proxies a network's owner opened before it became a team go on as the
// first Owner's, hold no seat, and end with that membership.
func TestTeamConvertKeepsTheOwnersProxies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer Testing_SetEnforceFeatures(false)()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-proxy")
		proxy := openTestMemberProxy(t, network.ownerSession(ctx))
		if byJwt, err := testProxyHostOpens(ctx, proxy); err != nil || byJwt.UserId != network.userId || byJwt.MemberId != nil {
			t.Fatalf("a personal network's proxy: %+v, %v", byJwt, err)
		}

		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		if byJwt, err := testProxyHostOpens(ctx, proxy); err != nil || byJwt.UserId != network.userId || byJwt.MemberId == nil || *byJwt.MemberId != network.userId {
			t.Fatalf("the proxy once its network is a team: %+v, %v", byJwt, err)
		}
		if memberId, tagged := testConvertClientMember(ctx, proxy); tagged || memberId != nil {
			t.Fatalf("the proxy's owner row names member %v", memberId)
		}

		denyTestMember(t, ctx, network.networkId, network.userId, newTestMemberRemovalEvent(network.networkId, network.userId))
		if _, err := testProxyHostOpens(ctx, proxy); !errors.Is(err, session.ErrClientInactive) || readTeamEnrollClientActive(t, ctx, proxy) {
			t.Fatalf("the first Owner's proxy after their removal: %v, want %v", err, session.ErrClientInactive)
		}
	})
}
