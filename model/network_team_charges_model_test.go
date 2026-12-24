//go:build sidecar_pending

package model

// A team's switch for what it pays at other networks' sites (owner decision 1145), against the database and Redis: who
// reads and changes it, what turning it off ends and what it leaves alone, and a role that is taken away beside the
// change. A sign-in beside the change is oauth's charge_grant_team_off_test.go.

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func testSetTeamCharges(clientSession *session.ClientSession, allowed bool) (*SetNetworkTeamChargesResult, error) {
	return SetNetworkTeamCharges(&SetNetworkTeamChargesArgs{Allowed: &allowed}, clientSession)
}

func requireTeamChargesRefused(t testing.TB, err error, status int, code string, what string) {
	t.Helper()
	refusal := &NetworkTeamChargesRefusal{}
	if !errors.As(err, &refusal) || refusal.Status != status || refusal.Code != code {
		t.Errorf("%s: answered %v, want %d %s", what, err, status, code)
	}
}

// The team's admin events of the setting, the oldest first.
func testTeamChargesEvents(ctx context.Context, networkId server.Id) []string {
	actions := []string{}
	for _, event := range GetNetworkAdminEvents(ctx, networkId, 0, 100) {
		if event.Action == AdminEventActionTeamChargesOn || event.Action == AdminEventActionTeamChargesOff {
			actions = append(actions, event.Action)
		}
	}
	return actions
}

// Whether the grant still pays, by its row and its mark, which must agree, and whether the site remembers the consent.
func testChargeGrantPays(t testing.TB, ctx context.Context, userId server.Id, grantId server.Id, origin string) (pays bool, remembered bool) {
	t.Helper()
	revoked, marked := false, false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT revoke_time IS NOT NULL FROM network_tls_charge_grant WHERE grant_id = $1`, grantId).Scan(&revoked))
	})
	server.Redis(ctx, func(r server.RedisClient) {
		count, err := r.Exists(ctx, sidecar.TlsChargeRevokedKey(sidecar.Id(grantId))).Result()
		server.Raise(err)
		marked = count == 1
	})
	if revoked != marked {
		t.Errorf("the grant at %s: revoked %t, marked %t", origin, revoked, marked)
	}
	signIn := GetTlsSignIn(ctx, userId, origin)
	return !revoked, signIn != nil && signIn.AcceptCharge
}

// Answers once a statement on the table waits for a row that another transaction holds.
func testWaitForRowLock(t testing.TB, ctx context.Context, table string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		waiting := false
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1
				)`,
				"%"+table+"%",
			).Scan(&waiting))
		})
		if waiting {
			return
		}
	}
	t.Errorf("nothing ever waited for a row of %s", table)
}

// Every member reads it, and an Owner, an Admin and a Billing admin change it. The team here holds no paid plan, so a
// team whose plan has lapsed reads and changes it too.
func TestTeamChargesByRole(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerOfRecordId := newTestSignInTeam(t, ctx, false)
		changing := map[NetworkMemberRole]bool{NetworkMemberRoleOwner: true, NetworkMemberRoleAdmin: true, NetworkMemberRoleBillingAdmin: true}
		wantEvents := []string{}
		var owner *session.ClientSession
		for _, role := range []NetworkMemberRole{
			NetworkMemberRoleOwner, NetworkMemberRoleAdmin, NetworkMemberRoleNetworkAdmin,
			NetworkMemberRoleItAdmin, NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor, NetworkMemberRoleMember,
		} {
			_, memberSession := testTeamSettingsMember(t, ctx, networkId, role)
			if role == NetworkMemberRoleOwner {
				owner = memberSession
			}
			read, err := GetNetworkTeamCharges(memberSession)
			if err != nil || !read.Allowed || read.CanChange != changing[role] {
				t.Errorf("the %s reads %+v, %v", role, read, err)
			}
			if !changing[role] {
				_, err := testSetTeamCharges(memberSession, false)
				requireTeamChargesRefused(t, err, http.StatusForbidden, NetworkTeamChargesRoleCode, string(role))
				continue
			}
			for _, allowed := range []bool{false, false, true, true} {
				set, err := testSetTeamCharges(memberSession, allowed)
				if err != nil || set.Allowed != allowed || set.EndedChargeGrantCount != 0 {
					t.Errorf("the %s sets %t: %+v, %v", role, allowed, set, err)
				}
				read, err := GetNetworkTeamCharges(memberSession)
				if err != nil || read.Allowed != allowed {
					t.Errorf("after the %s set %t it reads %+v, %v", role, allowed, read, err)
				}
			}
			// the same value again writes nothing
			wantEvents = append(wantEvents, AdminEventActionTeamChargesOff, AdminEventActionTeamChargesOn)
		}
		connect.AssertEqual(t, testTeamChargesEvents(ctx, networkId), wantEvents)

		// an empty body turns nothing off
		_, err := SetNetworkTeamCharges(&SetNetworkTeamChargesArgs{}, owner)
		requireTeamChargesRefused(t, err, http.StatusBadRequest, NetworkTeamChargesValueCode, "no value")

		pendingUserId := server.NewId()
		addTestSignInMember(t, ctx, networkId, pendingUserId, NetworkMemberRoleOwner, true)
		personalNetworkId, personalUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, personalNetworkId, "personal-"+personalUserId.String(), personalUserId)
		for what, clientSession := range map[string]*session.ClientSession{
			"a pending Owner":     testTeamSettingsSessionOf(t, ctx, networkId, pendingUserId),
			"the owner of record": testTeamSettingsSessionOf(t, ctx, networkId, ownerOfRecordId),
			"a personal network":  testTeamSettingsSessionOf(t, ctx, personalNetworkId, personalUserId),
		} {
			_, err := GetNetworkTeamCharges(clientSession)
			requireTeamChargesRefused(t, err, http.StatusForbidden, NetworkTeamChargesNoTeamCode, what+" reads")
			_, err = testSetTeamCharges(clientSession, false)
			requireTeamChargesRefused(t, err, http.StatusForbidden, NetworkTeamChargesNoTeamCode, what+" sets")
		}
		read, err := GetNetworkTeamCharges(owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.Allowed, true)
	})
}

// Turning it off ends every member's charges at other networks' sites, and on again brings none back. The team's own
// sites, a member's own network and another team the same person belongs to go on paying.
func TestTeamChargesOffEndsEveryMembersCharges(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, _ := newTestSignInTeam(t, ctx, false)
		otherTeamId, _ := newTestSignInTeam(t, ctx, false)
		_, ownerSession := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleOwner)
		first, _ := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleMember)
		second, _ := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleAuditor)
		addTestSignInMember(t, ctx, otherTeamId, first.UserId, NetworkMemberRoleMember, false)

		type held struct {
			what    string
			userId  server.Id
			grantId server.Id
			origin  string
			ends    bool
		}
		grants := []*held{}
		hold := func(what string, payerId server.Id, userId server.Id, endpointNetworkId server.Id, ends bool) *held {
			grant := &held{what: what, userId: userId, ends: ends}
			grant.grantId, grant.origin = testHoldChargeGrantAt(ctx, payerId, userId, endpointNetworkId)
			grants = append(grants, grant)
			return grant
		}
		hold("the first member's", networkId, first.UserId, server.NewId(), true)
		hold("the first member's at a second site", networkId, first.UserId, server.NewId(), true)
		hold("the second member's", networkId, second.UserId, server.NewId(), true)
		hold("at the team's own site", networkId, first.UserId, networkId, false)
		hold("for the person's other team", otherTeamId, first.UserId, server.NewId(), false)
		hold("at this team's site, paid by the other team", otherTeamId, first.UserId, networkId, false)
		// a consent whose grant has expired: the next sign-in would take a new grant unasked
		expired := hold("a remembered one without a grant", networkId, second.UserId, server.NewId(), true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_tls_charge_grant WHERE grant_id = $1`, expired.grantId))
		})
		grants = grants[:len(grants)-1]

		set, err := testSetTeamCharges(ownerSession, false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.EndedChargeGrantCount, int64(3))
		check := func(when string) {
			t.Helper()
			for _, grant := range grants {
				pays, remembered := testChargeGrantPays(t, ctx, grant.userId, grant.grantId, grant.origin)
				if pays == grant.ends || remembered == grant.ends {
					t.Errorf("%s, %s: pays %t, remembered %t", when, grant.what, pays, remembered)
				}
			}
			if signIn := GetTlsSignIn(ctx, second.UserId, expired.origin); signIn == nil || signIn.AcceptCharge {
				t.Errorf("%s, a consent whose grant had expired is still remembered: %+v", when, signIn)
			}
		}
		check("off")

		payer := func(payerId server.Id, endpointNetworkId server.Id, consentTime time.Time) (found TlsChargePayer) {
			server.Tx(ctx, func(tx server.PgTx) {
				found = HoldTlsChargePayerInTx(ctx, tx, payerId, first.UserId, endpointNetworkId, consentTime)
			}, server.TxReadCommitted)
			return
		}
		before := server.NowUtc()
		later := before.Add(time.Hour)
		connect.AssertEqual(t, payer(networkId, server.NewId(), later), TlsChargePayerOff)
		connect.AssertEqual(t, payer(networkId, networkId, later), TlsChargePayerStands)
		connect.AssertEqual(t, payer(otherTeamId, networkId, later), TlsChargePayerStands)
		connect.AssertEqual(t, NetworkPaysAtSitesOf(ctx, networkId, server.NewId()), false)
		connect.AssertEqual(t, NetworkPaysAtSitesOf(ctx, networkId, networkId), true)
		connect.AssertEqual(t, NetworkPaysAtSitesOf(ctx, otherTeamId, networkId), true)

		set, err = testSetTeamCharges(ownerSession, true)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.EndedChargeGrantCount, int64(0))
		check("on again")
		// a consent from before the turning off stays void, and a new one counts
		connect.AssertEqual(t, payer(networkId, server.NewId(), before.Add(-time.Hour)), TlsChargePayerOff)
		connect.AssertEqual(t, payer(networkId, server.NewId(), later), TlsChargePayerStands)
	})
}

// An Admin whose role is taken away while it turns the setting off. If the role goes first, the change waits for it and
// is refused. If the change is first, the role waits and the change stands.
func TestTeamChargesBesideALostRole(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		networkId, _ := newTestSignInTeam(t, ctx, false)
		testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleOwner)
		admin, adminSession := testTeamSettingsMember(t, ctx, networkId, NetworkMemberRoleAdmin)
		setRole := func(role NetworkMemberRole, beforeCommit func()) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, admin.MemberId, string(role)))
				beforeCommit()
			})
		}
		type answer struct {
			result *SetNetworkTeamChargesResult
			err    error
		}
		answered := make(chan *answer, 1)
		setRole(NetworkMemberRoleMember, func() {
			go func() {
				found := &answer{}
				server.HandleError(func() { found.result, found.err = testSetTeamCharges(adminSession, false) }, func(err error) { found.err = err })
				answered <- found
			}()
			testWaitForRowLock(t, ctx, "network_member")
		})
		found := <-answered
		requireTeamChargesRefused(t, found.err, http.StatusForbidden, NetworkTeamChargesRoleCode, "an Admin that lost its role first")
		connect.AssertEqual(t, NetworkPaysAtSitesOf(ctx, networkId, server.NewId()), true)
		connect.AssertEqual(t, len(testTeamChargesEvents(ctx, networkId)), 0)

		setRole(NetworkMemberRoleAdmin, func() {})
		demoted := make(chan error, 1)
		allowed := false
		set, err := Testing_SetNetworkTeamCharges(&SetNetworkTeamChargesArgs{Allowed: &allowed}, adminSession, func() {
			go func() {
				var err error
				server.HandleError(func() { setRole(NetworkMemberRoleMember, func() {}) }, func(failure error) { err = failure })
				demoted <- err
			}()
			testWaitForRowLock(t, ctx, "network_member")
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, set.Allowed, false)
		connect.AssertEqual(t, <-demoted, nil)
		connect.AssertEqual(t, NetworkPaysAtSitesOf(ctx, networkId, server.NewId()), false)
		connect.AssertEqual(t, testTeamChargesEvents(ctx, networkId), []string{AdminEventActionTeamChargesOff})
		_, err = testSetTeamCharges(adminSession, true)
		requireTeamChargesRefused(t, err, http.StatusForbidden, NetworkTeamChargesRoleCode, "the member it is now")
	})
}
