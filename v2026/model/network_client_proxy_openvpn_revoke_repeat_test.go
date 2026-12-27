package model

// A revoke of OpenVPN profiles sent again after its answer was lost, against
// the database (owner 2026-12-15: a repeated revoke answers as the first did).
// The route takes no idempotency key, so the repeat runs: it must find what
// the first revoked, name it again and write nothing, while an id that was
// never the proxy's is still refused.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Gives the proxy a new profile two minutes on, past the minute's limit, and
// returns its id. The profile before it stays as the replaced one.
func newTestOpenVpnProfile(
	t testing.TB,
	userSession *session.ClientSession,
	clientId server.Id,
	advance func(time.Duration),
) server.Id {
	t.Helper()
	advance(2 * time.Minute)
	made, err := CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: clientId}, userSession, DefaultProxyOpenVpnSettings())
	if err != nil || made.Error != nil || made.OpenVpnProfile == nil {
		t.Fatalf("new: %v %+v", err, made)
	}
	return made.OpenVpnProfile.ProfileId
}

// The revoke record of a profile: its proxy, the change row its revoke wrote
// and when.
func testOpenVpnProfileRevoke(ctx context.Context, profileId server.Id) (proxyId server.Id, changeId int64, revokeTime time.Time, found bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT proxy_id, change_id, revoke_time FROM proxy_client_openvpn_profile_revoke WHERE profile_id = $1`,
			profileId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&proxyId, &changeId, &revokeTime))
				found = true
			}
		})
	})
	return
}

// A revoke of one profile, sent again: the repeat answers as the revoke did,
// naming the profile, and writes nothing. The proxy's other profile stays, its
// hosts get no new change, and the revoke's record keeps the change row and
// time of the revoke. Before the fix the repeat found no row and answered "Not
// an OpenVPN profile of this proxy.", a refusal of a revoke that worked.
func TestRevokeProxyOpenVpnProfileAgainAnswersAsTheFirstRevoke(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		// whole seconds, which the record's timestamp keeps exactly
		now := time.Now().UTC().Truncate(time.Second)
		defer Testing_SetProxyOpenVpnNow(func() time.Time { return now })()
		advance := func(d time.Duration) { now = now.Add(d) }

		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		proxyId := created.ProxyConfigResult.ProxyId
		replaced := created.ProxyConfigResult.OpenVpnProfile.ProfileId
		current := newTestOpenVpnProfile(t, userSession, *created.ClientId, advance)

		args := &ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &replaced}
		revokeTime := now
		revoked, err := RevokeProxyOpenVpnProfiles(args, userSession)
		if err != nil || revoked.Error != nil {
			t.Fatalf("revoke: %v %+v", err, revoked.Error)
		}
		connect.AssertEqual(t, revoked.RevokedProfileIds, []server.Id{replaced})
		changeId := testLatestProxyClientChangeId(ctx, proxyId)

		// the answer was lost, and the same request is sent again
		advance(time.Minute)
		again, err := RevokeProxyOpenVpnProfiles(args, userSession)
		if err != nil || again.Error != nil {
			t.Fatalf("the repeat was refused: %v %+v", err, again.Error)
		}
		connect.AssertEqual(t, again.RevokedProfileIds, revoked.RevokedProfileIds)

		// and changed nothing
		if rows := testOpenVpnRows(ctx, proxyId); len(rows) != 1 || rows[0].profileId != current {
			t.Fatalf("rows = %+v", rows)
		}
		connect.AssertEqual(t, testLatestProxyClientChangeId(ctx, proxyId), changeId)
		recordProxyId, recordChangeId, recordRevokeTime, found := testOpenVpnProfileRevoke(ctx, replaced)
		if !found || recordProxyId != proxyId || recordChangeId != changeId || !recordRevokeTime.Equal(revokeTime) {
			t.Fatalf("the revoke record = %t %s %d %s, want %s %d %s", found, recordProxyId, recordChangeId, recordRevokeTime, proxyId, changeId, revokeTime)
		}
	})
}

// A revoke of every profile, sent again: the repeat answers as the revoke did,
// naming the profiles that revoke revoked, not those of a revoke before it,
// and writes nothing. Before the fix the repeat named none.
func TestRevokeAllProxyOpenVpnProfilesAgainAnswersAsTheFirstRevoke(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		now := time.Now().UTC()
		defer Testing_SetProxyOpenVpnNow(func() time.Time { return now })()
		advance := func(d time.Duration) { now = now.Add(d) }

		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		proxyId := created.ProxyConfigResult.ProxyId
		args := &ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId}
		inIdOrder := func(profileIds []server.Id) []server.Id {
			return slices.SortedFunc(slices.Values(profileIds), func(a server.Id, b server.Id) int {
				return a.Cmp(b)
			})
		}
		revokeAll := func(want []server.Id) {
			t.Helper()
			revoked, err := RevokeProxyOpenVpnProfiles(args, userSession)
			if err != nil || revoked.Error != nil {
				t.Fatalf("revoke all: %v %+v", err, revoked.Error)
			}
			connect.AssertEqual(t, inIdOrder(revoked.RevokedProfileIds), want)
			changeId := testLatestProxyClientChangeId(ctx, proxyId)

			// the answer was lost, and the same request is sent again
			advance(time.Minute)
			again, err := RevokeProxyOpenVpnProfiles(args, userSession)
			if err != nil || again.Error != nil {
				t.Fatalf("the repeat was refused: %v %+v", err, again.Error)
			}
			connect.AssertEqual(t, again.RevokedProfileIds, revoked.RevokedProfileIds)
			connect.AssertEqual(t, testLatestProxyClientChangeId(ctx, proxyId), changeId)
			if rows := testOpenVpnRows(ctx, proxyId); len(rows) != 0 {
				t.Fatalf("rows = %+v", rows)
			}
			// both in the order the profiles were made
			connect.AssertEqual(t, revoked.RevokedProfileIds, want)
		}

		// two profiles together
		first := created.ProxyConfigResult.OpenVpnProfile.ProfileId
		second := newTestOpenVpnProfile(t, userSession, *created.ClientId, advance)
		revokeAll([]server.Id{first, second})

		// the proxy gets OpenVPN again, and one of its profiles is revoked
		// alone before the rest: the repeat names the last revoke's
		third := newTestOpenVpnProfile(t, userSession, *created.ClientId, advance)
		fourth := newTestOpenVpnProfile(t, userSession, *created.ClientId, advance)
		revoked, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &third}, userSession)
		if err != nil || revoked.Error != nil {
			t.Fatalf("revoke one: %v %+v", err, revoked.Error)
		}
		revokeAll([]server.Id{fourth})
	})
}

// A profile id of another proxy is refused, whether that profile is live or
// revoked, and whether the proxy is the caller's or another network's; the
// refusal changes nothing.
func TestRevokeProxyOpenVpnProfileOfAnotherProxyIsRefused(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		_, otherSession := authClientTestNetwork(ctx, "other")

		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		proxyId := created.ProxyConfigResult.ProxyId
		profileId := created.ProxyConfigResult.OpenVpnProfile.ProfileId
		sibling := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		siblingProfileId := sibling.ProxyConfigResult.OpenVpnProfile.ProfileId
		other := createTestOpenVpnProxy(t, otherSession, &ProxyConfig{EnableOpenVpn: true})
		otherProfileId := other.ProxyConfigResult.OpenVpnProfile.ProfileId

		refuse := func(what string, clientId server.Id, namedProfileId server.Id, clientSession *session.ClientSession) {
			t.Helper()
			changeId := testLatestProxyClientChangeId(ctx, proxyId)
			refused, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: clientId, ProfileId: &namedProfileId}, clientSession)
			if err != nil || refused.Error == nil || refused.Error.Message != "Not an OpenVPN profile of this proxy." || len(refused.RevokedProfileIds) != 0 {
				t.Fatalf("%s: %v %+v", what, err, refused)
			}
			connect.AssertEqual(t, testLatestProxyClientChangeId(ctx, proxyId), changeId)
		}
		live := func() {
			t.Helper()
			for _, p := range []*AuthNetworkClientResult{created, sibling, other} {
				if rows := testOpenVpnRows(ctx, p.ProxyConfigResult.ProxyId); len(rows) != 1 || rows[0].profileId != p.ProxyConfigResult.OpenVpnProfile.ProfileId {
					t.Fatalf("a refusal changed a proxy: %+v", rows)
				}
			}
		}

		refuse("a live profile of a sibling proxy", *created.ClientId, siblingProfileId, userSession)
		refuse("a live profile of another network's proxy", *created.ClientId, otherProfileId, userSession)
		refuse("this proxy's profile through another network's proxy", *other.ClientId, profileId, otherSession)
		live()

		// revoked by their own proxies, the other profiles are still not this
		// proxy's
		for _, revoke := range []struct {
			clientId      server.Id
			profileId     server.Id
			clientSession *session.ClientSession
		}{
			{clientId: *sibling.ClientId, profileId: siblingProfileId, clientSession: userSession},
			{clientId: *other.ClientId, profileId: otherProfileId, clientSession: otherSession},
		} {
			revoked, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: revoke.clientId, ProfileId: &revoke.profileId}, revoke.clientSession)
			if err != nil || revoked.Error != nil {
				t.Fatalf("revoke: %v %+v", err, revoked.Error)
			}
			connect.AssertEqual(t, revoked.RevokedProfileIds, []server.Id{revoke.profileId})
		}
		refuse("a revoked profile of a sibling proxy", *created.ClientId, siblingProfileId, userSession)
		refuse("a revoked profile of another network's proxy", *created.ClientId, otherProfileId, userSession)
		if rows := testOpenVpnRows(ctx, proxyId); len(rows) != 1 || rows[0].profileId != profileId {
			t.Fatalf("a refusal changed the proxy: %+v", rows)
		}

		// and this proxy's revoked profile, through another network
		revoked, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &profileId}, userSession)
		if err != nil || revoked.Error != nil {
			t.Fatalf("revoke: %v %+v", err, revoked.Error)
		}
		refuse("this proxy's revoked profile through another network's proxy", *other.ClientId, profileId, otherSession)
		refused, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &profileId}, otherSession)
		if err != nil || refused.Error == nil || refused.Error.Message != proxyNotFoundMessage || len(refused.RevokedProfileIds) != 0 {
			t.Fatalf("this proxy's revoked profile from another network: %v %+v", err, refused)
		}
	})
}

// A profile id that never existed is refused, before and after the proxy has
// revoked a profile, and the refusal changes nothing.
func TestRevokeProxyOpenVpnProfileThatNeverExistedIsRefused(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		now := time.Now().UTC()
		defer Testing_SetProxyOpenVpnNow(func() time.Time { return now })()
		advance := func(d time.Duration) { now = now.Add(d) }

		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		proxyId := created.ProxyConfigResult.ProxyId
		replaced := created.ProxyConfigResult.OpenVpnProfile.ProfileId
		current := newTestOpenVpnProfile(t, userSession, *created.ClientId, advance)

		refuse := func(what string) {
			t.Helper()
			changeId := testLatestProxyClientChangeId(ctx, proxyId)
			unknown := server.NewId()
			refused, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &unknown}, userSession)
			if err != nil || refused.Error == nil || refused.Error.Message != "Not an OpenVPN profile of this proxy." || len(refused.RevokedProfileIds) != 0 {
				t.Fatalf("%s: %v %+v", what, err, refused)
			}
			connect.AssertEqual(t, testLatestProxyClientChangeId(ctx, proxyId), changeId)
		}

		refuse("with two live profiles")
		if rows := testOpenVpnRows(ctx, proxyId); len(rows) != 2 {
			t.Fatalf("rows = %+v", rows)
		}
		revoked, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &replaced}, userSession)
		if err != nil || revoked.Error != nil {
			t.Fatalf("revoke: %v %+v", err, revoked.Error)
		}
		refuse("after a revoke")
		if rows := testOpenVpnRows(ctx, proxyId); len(rows) != 1 || rows[0].profileId != current {
			t.Fatalf("rows = %+v", rows)
		}
	})
}
