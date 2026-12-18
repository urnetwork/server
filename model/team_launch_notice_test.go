// SPDX-License-Identifier: MPL-2.0

package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Keep the account, its independent updates preference and its request
// observable even when no preferences row exists.
func readTeamLaunchPreference(ctx context.Context, networkId server.Id) (found, updates bool, requested *time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT product_updates, team_launch_notice_time
			FROM account_preferences WHERE network_id = $1
		`, networkId)
		server.WithPgResult(rows, err, func() {
			if found = rows.Next(); found {
				server.Raise(rows.Scan(&updates, &requested))
			}
		})
	})
	return
}

// A synthetic signed-in account with no prior preferences.
func teamLaunchAccount(t testing.TB) *session.ClientSession {
	t.Helper()
	ctx := t.Context()
	id, user := server.NewId(), server.NewId()
	name := "notice" + id.String()[24:]
	Testing_CreateNetwork(ctx, id, name, user)
	client := session.Testing_CreateClientSession(ctx, session.NewByJwt(id, user, name, false, false))
	t.Cleanup(client.Cancel)
	return client
}

// Neither a repeated yes nor a withdrawal spends an extra place. Another
// account has a separate budget. Attempts keep the existing 48-hour horizon.
func TestTeamLaunchNoticeAccountBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		client := teamLaunchAccount(t)
		id := client.ByJwt.NetworkId
		change := func(client *session.ClientSession, notify bool, code string) {
			t.Helper()
			result, err := SetTeamLaunchNotice(&TeamLaunchNoticeArgs{Notify: notify}, client)
			if err != nil {
				t.Fatal(err)
			}
			if code != "" {
				if result.Error == nil || result.Error.Code != code || result.Notify != nil {
					t.Fatalf("expected %s, got %+v", code, result.Error)
				}
			} else if result.Error != nil || result.Notify == nil || *result.Notify != notify {
				t.Fatalf("unexpected response for %t: %+v", notify, result.Error)
			}
		}
		defer Testing_SetReengagementConfig(&ReengagementConfig{
			Outbound: ReengagementOutboundConfig{TeamLaunchNotice: "open"},
		})()
		change(client, false, "")
		if found, _, _ := readTeamLaunchPreference(ctx, id); found {
			t.Fatal("withdrawal created a preferences row")
		}
		before := server.NowUtc().Truncate(time.Microsecond)
		change(client, true, "")
		found, updates, first := readTeamLaunchPreference(ctx, id)
		if !found || updates || first == nil || first.Before(before) || first.After(server.NowUtc()) {
			t.Fatalf("initial preferences %t %t %v", found, updates, first)
		}
		AccountPreferencesSetForNetwork(ctx, id, true)
		limit := DefaultTeamLaunchNoticeSettings().Limit
		for i := 0; i <= limit; i++ {
			change(client, true, "")
		}
		if _, updates, again := readTeamLaunchPreference(ctx, id); !updates || again == nil || !again.Equal(*first) {
			t.Fatal("retry replaced the first consent time or affected updates")
		}
		for i := 1; i < limit; i++ {
			change(client, false, "")
			change(client, true, "")
		}
		change(client, false, "")
		change(client, true, "limit")
		if _, updates, requested := readTeamLaunchPreference(ctx, id); !updates || requested != nil {
			t.Fatal("withdrawal failed or altered updates")
		}
		for key, expected := range map[server.Id]int{id: limit, client.ByJwt.UserId: 0} {
			if got := CountAccountActionAttempts(ctx, key, AccountActionTeamLaunchNotice, before, limit+1); got != expected {
				t.Fatalf("attempts %d, expected %d", got, expected)
			}
		}
		change(teamLaunchAccount(t), true, "")
		if AccountActionAttemptRetention != 48*time.Hour {
			t.Fatalf("action history kept for %s", AccountActionAttemptRetention)
		}
		RemoveExpiredAccountActionAttempts(ctx, server.NowUtc().Add(time.Second))
		if CountAccountActionAttempts(ctx, id, AccountActionTeamLaunchNotice, before, limit+1) != 0 {
			t.Fatal("expired attempts survived")
		}
	})
}

// Account checks and revocation apply inside the write, including for
// credentials that already passed the router when the account changed.
func TestTeamLaunchNoticeRefusesStaleAuthority(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetReengagementConfig(&ReengagementConfig{
			Outbound: ReengagementOutboundConfig{TeamLaunchNotice: "open"},
		})()
		client := teamLaunchAccount(t)
		other := teamLaunchAccount(t)
		id := client.ByJwt.NetworkId
		refused := func() {
			t.Helper()
			result, err := SetTeamLaunchNotice(&TeamLaunchNoticeArgs{Notify: true}, client)
			if err != nil || result.Error == nil || result.Error.Code != "unauthorized" {
				t.Fatalf("expected a refusal, got %+v %v", result, err)
			}
		}
		client.ByJwt.NetworkId = other.ByJwt.NetworkId
		refused()
		client.ByJwt.NetworkId = id
		memberId := server.NewId()
		client.ByJwt.MemberId = &memberId
		refused()
		client.ByJwt.MemberId = nil
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), "UPDATE network_user SET credential_change_time = $2 WHERE user_id = $1", client.ByJwt.UserId, server.NowUtc().Add(time.Minute)))
		})
		refused()
		for _, key := range []server.Id{id, other.ByJwt.NetworkId} {
			if found, _, _ := readTeamLaunchPreference(t.Context(), key); found {
				t.Fatal("a stale credential changed preferences")
			}
		}
	})
}

// Unknown configuration holds requests, launch and cancellation erase them
// even across batches, and neither action changes unrelated preferences.
func TestTeamLaunchNoticeClosureAndWithdrawal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		batch := retentionBatchSize
		defer func() { retentionBatchSize = batch }()
		retentionBatchSize = 1
		client, other := teamLaunchAccount(t), teamLaunchAccount(t)
		id := client.ByJwt.NetworkId
		AccountPreferencesSetForNetwork(ctx, id, true)
		for _, terminal := range []string{"launched", "cancelled"} {
			setMode := func(mode string) func() {
				return Testing_SetReengagementConfig(&ReengagementConfig{
					Outbound: ReengagementOutboundConfig{TeamLaunchNotice: mode},
				})
			}
			enroll := func(client *session.ClientSession) {
				t.Helper()
				result, err := SetTeamLaunchNotice(&TeamLaunchNoticeArgs{Notify: true}, client)
				if err != nil || result.Notify == nil || !*result.Notify {
					t.Fatalf("enrollment %+v %v", result, err)
				}
			}
			closeEnrollment := setMode("open")
			enroll(client)
			enroll(other)
			reopen := setMode("unrecognized")
			if ClearEndedTeamLaunchNotices(ctx) != 0 {
				t.Fatal("temporary hold cleared requests")
			}
			if _, _, requested := readTeamLaunchPreference(ctx, id); requested == nil {
				t.Fatal("temporary hold lost a request")
			}
			result, err := SetTeamLaunchNotice(&TeamLaunchNoticeArgs{}, client)
			if err != nil || result.Notify == nil || *result.Notify {
				t.Fatalf("withdrawal failed during a hold %+v %v", result, err)
			}
			if _, updates, requested := readTeamLaunchPreference(ctx, id); !updates || requested != nil {
				t.Fatal("held withdrawal lost updates or kept a request")
			}
			reopen()
			enroll(client)
			closeEnrollment()
			restore := setMode(terminal)
			result, err = SetTeamLaunchNotice(&TeamLaunchNoticeArgs{Notify: true}, client)
			if err != nil || result.Error == nil || result.Error.Code != "off" {
				t.Fatalf("%s still accepts requests", terminal)
			}
			if ClearEndedTeamLaunchNotices(ctx) != 2 || ClearEndedTeamLaunchNotices(ctx) != 0 {
				t.Fatalf("incomplete or repeated cleanup after %s", terminal)
			}
			if _, updates, requested := readTeamLaunchPreference(ctx, id); !updates || requested != nil {
				t.Fatalf("%s lost updates or kept a request", terminal)
			}
			restore()
		}
	})
}

// The ordinary deleted-network cleanup already owns account_preferences.
// Give it a real non-null request, then verify that the row is gone.
func TestTeamLaunchNoticeAccountDeletion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "notice-delete-"+server.NewId().String()[24:])
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE account_preferences SET team_launch_notice_time = $2 WHERE network_id = $1", fixture.NetworkId, server.NowUtc()))
		})
		if _, _, requested := readTeamLaunchPreference(ctx, fixture.NetworkId); requested == nil {
			t.Fatal("no request in deletion fixture")
		}
		deleted := removeDeletedNetworkFixture(t, fixture)
		RemoveDeletedNetworkData(ctx, deleted, server.NowUtc(), DefaultDeletedNetworkCleanupSettings())
		if found, _, _ := readTeamLaunchPreference(ctx, fixture.NetworkId); found {
			t.Fatal("the deleted account retained its request")
		}
	})
}

// Both deliveries of a request can pass the router together. The transaction
// must still charge the account once and give both callers the same choice.
func TestTeamLaunchNoticeConcurrentRetries(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		client := teamLaunchAccount(t)
		defer Testing_SetReengagementConfig(&ReengagementConfig{
			Outbound: ReengagementOutboundConfig{TeamLaunchNotice: "open"},
		})()
		duplicate := *client.ByJwt
		other := session.Testing_CreateClientSession(ctx, &duplicate)
		defer other.Cancel()
		start := make(chan struct{})
		success := make(chan bool, 2)
		for _, caller := range []*session.ClientSession{client, other} {
			go func() {
				<-start
				result, err := SetTeamLaunchNotice(&TeamLaunchNoticeArgs{Notify: true}, caller)
				success <- err == nil && result.Error == nil && result.Notify != nil && *result.Notify
			}()
		}
		close(start)
		first, second := <-success, <-success
		if !first || !second {
			t.Fatalf("concurrent replies %t %t", first, second)
		}
		if got := CountAccountActionAttempts(ctx, client.ByJwt.NetworkId, AccountActionTeamLaunchNotice, time.Time{}, 2); got != 1 {
			t.Fatalf("one request spent %d actions", got)
		}
	})
}
