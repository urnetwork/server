package model

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Fails unless exactly these networks wait, in this order.
func requireEarlyAccessLine(t testing.TB, name string, networkIds ...server.Id) {
	t.Helper()
	for i, networkId := range networkIds {
		access := getNetworkEarlyAccess(t.Context(), networkId, EarlyAccessProgramSidecar)
		if access == nil || access.State != EarlyAccessStateWaitlisted || access.RequestTime == nil || access.Position != int64(i+1) || access.Waiting != int64(len(networkIds)) {
			t.Fatalf("%s: network %d stands at %+v, want %d of %d", name, i, access, i+1, len(networkIds))
		}
	}
}

// Lets a network in as the change that will do it leaves its row.
func admitEarlyAccessForTest(t testing.TB, networkId server.Id, now time.Time) {
	t.Helper()
	server.Tx(t.Context(), func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			t.Context(),
			`
				UPDATE network_early_access
				SET state = 'admitted', admit_time = $3, admit_path = 'daily_fifo', admit_run_date = $3::timestamp::date
				WHERE network_id = $1 AND program = $2
			`,
			networkId,
			EarlyAccessProgramSidecar,
			now,
		))
	})
}

// Asking again keeps the place, and leaving and asking again joins at the end.
// The hosts' clocks don't matter: one that stands still or runs behind puts
// nobody ahead of somebody who waits.
func TestEarlyAccessPlaceInLineOnlyGoesDown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		a, b, c := server.NewId(), server.NewId(), server.NewId()
		join := func(networkId server.Id, at time.Time) {
			joinEarlyAccess(ctx, networkId, EarlyAccessProgramSidecar, at)
		}
		for _, networkId := range []server.Id{a, b, c} {
			join(networkId, now)
		}
		requireEarlyAccessLine(t, "joined at one instant", a, b, c)
		first := getNetworkEarlyAccess(ctx, b, EarlyAccessProgramSidecar)
		join(b, now.Add(time.Hour))
		requireEarlyAccessLine(t, "asked again", a, b, c)
		if again := getNetworkEarlyAccess(ctx, b, EarlyAccessProgramSidecar); !again.RequestTime.Equal(*first.RequestTime) {
			t.Fatalf("asking again moved the time from %s to %s", first.RequestTime, again.RequestTime)
		}

		if !leaveEarlyAccessWaitlist(ctx, b, EarlyAccessProgramSidecar) || getNetworkEarlyAccess(ctx, b, EarlyAccessProgramSidecar) != nil {
			t.Fatal("a network that left still stands somewhere")
		}
		requireEarlyAccessLine(t, "one ahead left", a, c)
		join(b, now.Add(-time.Hour))
		requireEarlyAccessLine(t, "came back by a clock an hour behind", a, c, b)

		// another program's line is its own
		joinEarlyAccess(ctx, a, "other", now)
		if other := getNetworkEarlyAccess(ctx, a, "other"); other.Position != 1 || other.Waiting != 1 {
			t.Fatalf("the other program's line = %+v", other)
		}
		requireEarlyAccessLine(t, "beside another program", a, c, b)

		admitEarlyAccessForTest(t, c, now)
		requireEarlyAccessLine(t, "one was drawn", a, b)
		if in := getNetworkEarlyAccess(ctx, c, EarlyAccessProgramSidecar); in.State != EarlyAccessStateAdmitted || in.Position != 0 || in.Waiting != 0 {
			t.Fatalf("a network that is in stands at %+v", in)
		}
	})
}

// Networks that ask at one moment, each of them twice, get one row each and a
// time of their own. Two with one time would stand by their ids, so that one who
// asks later could be put ahead of one who waits.
func TestEarlyAccessRequestsTakeTurns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		networkIds := make([]server.Id, 12)
		var group sync.WaitGroup
		for i := range networkIds {
			networkIds[i] = server.NewId()
			for range 2 {
				group.Go(func() {
					joinEarlyAccess(ctx, networkIds[i], EarlyAccessProgramSidecar, now)
				})
			}
		}
		group.Wait()
		requestTimes := map[time.Time]bool{}
		for _, networkId := range networkIds {
			access := getNetworkEarlyAccess(ctx, networkId, EarlyAccessProgramSidecar)
			if access.Waiting != int64(len(networkIds)) || requestTimes[*access.RequestTime] {
				t.Fatalf("a time that another has, or a wrong count: %+v", access)
			}
			requestTimes[*access.RequestTime] = true
		}
	})
}

// Both calls act on the signed-in network and answer each refusal by its code.
func TestEarlyAccessCallsRefuseByCode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		args := &EarlyAccessArgs{Program: EarlyAccessProgramSidecar}
		caller := func(networkId server.Id, userId server.Id) *session.ClientSession {
			return session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
		}
		check := func(name string, call func(*EarlyAccessArgs, *session.ClientSession, *EarlyAccessActionSettings) (*EarlyAccessResult, error), clientSession *session.ClientSession, settings *EarlyAccessActionSettings, want string) {
			t.Helper()
			result, err := call(args, clientSession, settings)
			if err != nil {
				t.Fatalf("%s: %s", name, err)
			}
			if got := result.Error; (got == nil) != (want == "") || got != nil && (got.Code != want || got.Message == "") {
				t.Fatalf("%s: answered %+v, want %q", name, got, want)
			}
		}
		settings := DefaultEarlyAccessActionSettings()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "early", userId)
		member := caller(networkId, userId)

		restore := Testing_OpenEarlyAccess()
		check("asked a closed program", requestEarlyAccess, member, settings, EarlyAccessErrorClosed)
		check("left a closed program", leaveEarlyAccess, member, settings, EarlyAccessErrorClosed)
		restore()
		t.Cleanup(Testing_OpenEarlyAccess(EarlyAccessProgramSidecar))

		// an API key and a device's own token are no person's sign-in
		apiKey := caller(networkId, userId)
		apiKey.ApiKeyAuthenticated = true
		check("asked with an API key", requestEarlyAccess, apiKey, settings, EarlyAccessErrorNotSignInToken)
		device := caller(networkId, userId)
		clientId := server.NewId()
		device.ByJwt.ClientId = &clientId
		check("asked with a device's token", requestEarlyAccess, device, settings, EarlyAccessErrorNotSignInToken)
		check("left with a device's token", leaveEarlyAccess, device, settings, EarlyAccessErrorNotSignInToken)

		// a renewed guest token no longer says guest: the account does
		guestNetworkId, guestUserId := server.NewId(), server.NewId()
		Testing_CreateLegacyGuestNetwork(ctx, guestNetworkId, guestUserId)
		guest := caller(guestNetworkId, guestUserId)
		check("asked as a guest", requestEarlyAccess, guest, settings, EarlyAccessErrorGuest)
		if result, err := GetEarlyAccess(args, guest); err != nil || *result != (EarlyAccessResult{State: EarlyAccessStateGuest}) {
			t.Fatalf("a guest stands at %+v, %v", result, err)
		}

		check("left without having asked", leaveEarlyAccess, member, settings, "")
		check("asked", requestEarlyAccess, member, settings, "")
		requireEarlyAccessLine(t, "asked", networkId)

		// the two budgets are apart: whoever asked too often can still leave
		spent := &EarlyAccessActionSettings{AttemptLimit: 1, Window: time.Hour}
		check("asked too often", requestEarlyAccess, member, spent, EarlyAccessErrorRateLimited)
		check("left", leaveEarlyAccess, member, settings, "")
		if getNetworkEarlyAccess(ctx, networkId, EarlyAccessProgramSidecar) != nil {
			t.Fatal("a network that left still has a row")
		}

		// one that is in has devices, mail and files by then, and stays in
		check("asked again", requestEarlyAccess, member, settings, "")
		admitEarlyAccessForTest(t, networkId, server.NowUtc())
		check("left the beta itself", leaveEarlyAccess, member, settings, EarlyAccessErrorAdmitted)
		check("asked while in", requestEarlyAccess, member, settings, "")
		if in := getNetworkEarlyAccess(ctx, networkId, EarlyAccessProgramSidecar); in == nil || in.State != EarlyAccessStateAdmitted {
			t.Fatalf("a network that was in stands at %+v", in)
		}
	})
}

// The list reads no address of the caller anywhere.
func TestEarlyAccessReadsNoAddress(t *testing.T) {
	for _, path := range []string{"early_access_model.go", "early_access_config.go", "../api/handlers/early_access_handlers.go"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ClientAddress", "ClientIp", "RemoteAddr", "Forwarded", "IpAddress"} {
			if strings.Contains(string(data), name) {
				t.Errorf("%s reads %s", path, name)
			}
		}
	}
}
