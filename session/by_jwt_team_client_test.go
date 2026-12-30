//go:build sidecar_pending

package session

// A team's hosted proxy presents no credential of its own: its host loads one
// (LoadByJwtFromClientId) and mints its session (MintHostedSession). It is the
// credential of whoever opened the proxy, as the membership they have now,
// never the owner of record's. On Postgres with MG0 and MG6.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A team whose owner of record is as a real team's: it never signs in, and its
// credential_change_time is in the year 9999.
func newTestProxyTeam(t testing.TB, ctx context.Context) *testMemberTeam {
	t.Helper()
	team := newTestMemberTeam(t, ctx)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_user SET credential_change_time = $2 WHERE user_id = $1`,
			team.ownerUserId,
			time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC),
		))
	})
	return team
}

// An active client of the network on the device, with no owner row.
func newTestProxyClient(t testing.TB, ctx context.Context, networkId server.Id, deviceId server.Id) server.Id {
	t.Helper()
	clientId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client(client_id,network_id,device_id,description,create_time,auth_time,active) VALUES($1,$2,$3,'proxy',$4,$4,true)`,
			clientId, networkId, deviceId, server.NowUtc(),
		))
	})
	return clientId
}

// A hosted proxy of the team's, its owner row naming userId and memberId.
func (self *testMemberTeam) proxy(t testing.TB, ctx context.Context, userId *server.Id, memberId *server.Id, tagged bool) server.Id {
	t.Helper()
	clientId := newTestProxyClient(t, ctx, self.networkId, self.deviceId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client_owner(client_id,owner_user_id,member_id,tagged) VALUES($1,$2,$3,$4)`,
			clientId, userId, memberId, tagged,
		))
	})
	return clientId
}

// Opens the proxy as its host does and answers the credential it opened with.
func openTestProxy(ctx context.Context, clientId server.Id) (*ByJwt, error) {
	loaded, err := LoadByJwtFromClientId(ctx, clientId)
	if err != nil {
		return nil, err
	}
	signed, err := MintHostedSession(ctx, loaded)
	if err != nil {
		return nil, err
	}
	byJwt, err := ParseByJwtForAudience(ctx, signed, ByJwtAudienceApi)
	if err != nil {
		return nil, err
	}
	return byJwt, ValidateByJwtState(ctx, byJwt, true)
}

// The proxy opens as its opener's membership, on one session from one open to
// the next; the opener's password change ends the credential from before it
// and the next open works; while the opener is not admitted or is past their
// reauth_deadline it does not open, and is not said to be gone; and once the
// membership and with it the client have ended it is gone, whoever joins again.
func TestATeamsProxyIsItsOpeners(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		team := newTestProxyTeam(t, ctx)
		userId, _ := newTestMemberUser(t, ctx)
		memberId := team.join(t, ctx, userId, false, nil)
		clientId := team.proxy(t, ctx, &userId, nil, false)

		first, err := openTestProxy(ctx, clientId)
		if err != nil {
			t.Fatalf("a member's proxy did not open: %v", err)
		}
		if first.NetworkId != team.networkId || first.UserId != userId || first.MemberId == nil || *first.MemberId != memberId ||
			first.ClientId == nil || *first.ClientId != clientId || first.SessionId == nil {
			t.Fatalf("the proxy's credential is %+v", first)
		}
		if first.Subject != userId.String() {
			t.Fatalf("the proxy's credential names %s as its subject, want its opener %s", first.Subject, userId)
		}
		// dated by the opener, not by the owner of record's year 9999
		if server.NowUtc().Add(time.Minute).Before(first.CreateTime) {
			t.Fatalf("the proxy's credential is dated %s", first.CreateTime)
		}

		// the opener's password change
		changeTime := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET credential_change_time = $2 WHERE user_id = $1`, userId, changeTime))
		})
		if err := ValidateByJwtState(ctx, first, true); !errors.Is(err, ErrByJwtInactive) {
			t.Fatalf("the credential from before the opener's password change: %v", err)
		}
		second, err := openTestProxy(ctx, clientId)
		if err != nil {
			t.Fatalf("the proxy did not open after its opener's password change: %v", err)
		}
		if second.CreateTime.Before(changeTime) || second.SessionId == nil || *second.SessionId != *first.SessionId {
			t.Fatalf("the proxy's credential after the password change is dated %s on session %v, want from %s on %s", second.CreateTime, second.SessionId, changeTime, first.SessionId)
		}

		setMember := func(pending bool, reauthDeadline *time.Time) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET pending = $2, reauth_deadline = $3 WHERE member_id = $1`, memberId, pending, reauthDeadline))
			})
		}
		past, future := server.NowUtc().Add(-time.Second), server.NowUtc().Add(time.Hour)
		for _, refused := range []struct {
			name           string
			pending        bool
			reauthDeadline *time.Time
		}{{"not admitted", true, nil}, {"past the reauth_deadline", false, &past}} {
			setMember(refused.pending, refused.reauthDeadline)
			if _, err := openTestProxy(ctx, clientId); !errors.Is(err, errTeamClientOpenerNotAdmitted) || errors.Is(err, ErrByJwtInactive) {
				t.Errorf("the proxy of a member %s: %v, want a refusal for now", refused.name, err)
			}
			if err := ValidateByJwtState(ctx, second, true); err == nil {
				t.Errorf("the open proxy's credential of a member %s still passes", refused.name)
			}
		}
		setMember(false, &future)
		if _, err := openTestProxy(ctx, clientId); err != nil {
			t.Fatalf("the proxy of a member brought back: %v", err)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE member_id = $1`, memberId))
		})
		// the row names no membership and the client is still active, so nothing says that it is gone
		if _, err := openTestProxy(ctx, clientId); !errors.Is(err, ErrByJwtInactive) || errors.Is(err, ErrClientInactive) {
			t.Fatalf("the active proxy of a member who is out of the team: %v, want %v", err, ErrByJwtInactive)
		}
		// as the removal does with it, in its own transaction
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, clientId))
		})
		if _, err := openTestProxy(ctx, clientId); !errors.Is(err, ErrClientInactive) {
			t.Fatalf("the ended proxy of a member who is out of the team: %v, want %v", err, ErrClientInactive)
		}
		// waiting for an admission, and then in the team again: the proxy stays gone
		for _, pending := range []bool{true, false} {
			memberId = team.join(t, ctx, userId, pending, nil)
			if _, err := openTestProxy(ctx, clientId); !errors.Is(err, ErrClientInactive) {
				t.Fatalf("the ended proxy of a person who joined again, pending %t: %v, want %v", pending, err, ErrClientInactive)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE member_id = $1`, memberId))
			})
		}
	})
}

// A team's client is loaded for nobody where its owner row names nobody who
// opened it, there is none, or it is a tagged client, which is the team's; one
// of a membership that ended is not the person's next one's. Nothing falls
// back to the owner of record.
func TestATeamsClientOfNobodyIsNotLoaded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		team := newTestProxyTeam(t, ctx)
		userId, _ := newTestMemberUser(t, ctx)
		memberId, endedMemberId := team.join(t, ctx, userId, false, nil), server.NewId()
		for name, client := range map[string]struct {
			clientId server.Id
			want     error
		}{
			"no owner row":              {newTestProxyClient(t, ctx, team.networkId, team.deviceId), errTeamClientNamesNobody},
			"a row naming nobody":       {team.proxy(t, ctx, nil, nil, false), errTeamClientNamesNobody},
			"a tagged client":           {team.proxy(t, ctx, &userId, &memberId, true), errTeamClientNamesNobody},
			"the owner of record's":     {team.proxy(t, ctx, &team.ownerUserId, nil, false), ErrByJwtInactive},
			"an ended membership's own": {team.proxy(t, ctx, &userId, &endedMemberId, false), ErrClientInactive},
		} {
			if byJwt, err := LoadByJwtFromClientId(ctx, client.clientId); byJwt != nil || !errors.Is(err, client.want) {
				t.Errorf("%s: %+v, %v, want %v", name, byJwt, err, client.want)
			}
		}
	})
}

// A personal network's proxy is its owner's, naming no member, whatever teams
// the owner is in, and its credential follows the owner's password change.
func TestAPersonalNetworksProxyIsItsOwners(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		userId, networkId := newTestMemberUser(t, ctx)
		newTestProxyTeam(t, ctx).join(t, ctx, userId, false, nil)
		deviceId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO device(device_id,network_id,device_name,device_spec) VALUES($1,$2,'synthetic','synthetic')`, deviceId, networkId))
		})
		clientId := newTestProxyClient(t, ctx, networkId, deviceId)

		first, err := openTestProxy(ctx, clientId)
		if err != nil || first.NetworkId != networkId || first.UserId != userId || first.MemberId != nil {
			t.Fatalf("a personal network's proxy: %+v, %v", first, err)
		}
		changeTime := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET credential_change_time = $2 WHERE user_id = $1`, userId, changeTime))
		})
		if err := ValidateByJwtState(ctx, first, true); !errors.Is(err, ErrByJwtInactive) {
			t.Fatalf("the credential from before the password change: %v", err)
		}
		if second, err := openTestProxy(ctx, clientId); err != nil || second.CreateTime.Before(changeTime) {
			t.Fatalf("the proxy after the password change: %+v, %v", second, err)
		}
	})
}
