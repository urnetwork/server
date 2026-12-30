package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

type oldTokenCell struct {
	condition OldTokenCondition
	kind      AuthCredentialKind
	place     OldTokenPlace
	outcome   OldTokenOutcome
}

func oldTokenCounts() map[oldTokenCell]float64 {
	counts := map[oldTokenCell]float64{}
	for _, condition := range oldTokenConditions {
		for _, kind := range []AuthCredentialKind{AuthCredentialNetwork, AuthCredentialClient} {
			for _, place := range oldTokenPlaces {
				for _, outcome := range oldTokenOutcomes {
					counts[oldTokenCell{condition, kind, place, outcome}] = testutil.ToFloat64(
						oldTokenCounter.WithLabelValues(string(condition), string(kind), string(place), string(outcome)))
				}
			}
		}
	}
	return counts
}

// Requires that present moved each named cell by one and no other cell.
func requireOldTokenCells(t testing.TB, name string, present func(), moved ...oldTokenCell) {
	t.Helper()
	want := oldTokenCounts()
	for _, cell := range moved {
		want[cell] += 1
	}
	present()
	for cell, count := range oldTokenCounts() {
		if count != want[cell] {
			t.Errorf("%s: %+v = %v, want %v", name, cell, count, want[cell])
		}
	}
}

func oldTokenConnectionCounts() [len(oldTokenConditions)]float64 {
	counts := [len(oldTokenConditions)]float64{}
	for i, condition := range oldTokenConditions {
		counts[i] = testutil.ToFloat64(oldTokenConnections.WithLabelValues(string(condition)))
	}
	return counts
}

// A token is counted in each condition it is in, under its own kind, and a
// current one in none. The expiration has the parse's leeway.
func TestCountOldTokenByCondition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		current := func() *ByJwt {
			return NewByJwt(server.NewId(), server.NewId(), "old-token", false, false)
		}
		cell := func(condition OldTokenCondition, kind AuthCredentialKind) oldTokenCell {
			return oldTokenCell{condition, kind, OldTokenPlaceApi, OldTokenAccepted}
		}
		count := func(byJwt *ByJwt) func() {
			return func() { CountOldToken(byJwt, OldTokenPlaceApi, OldTokenAccepted) }
		}

		requireOldTokenCells(t, "current network token", count(current()))
		requireOldTokenCells(t, "current client token", count(current().Client(server.NewId(), server.NewId())))

		expired := current()
		expired.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(-DefaultByJwtSettings().ClockLeeway))
		requireOldTokenCells(t, "at the end of the leeway", count(expired))
		time.Sleep(time.Second)
		requireOldTokenCells(t, "past the leeway", count(expired), cell(OldTokenExpired, AuthCredentialNetwork))

		unbounded := current().Client(server.NewId(), server.NewId())
		unbounded.ExpiresAt = nil
		requireOldTokenCells(t, "no expiration", count(unbounded), cell(OldTokenMissingExpiration, AuthCredentialClient))

		// a token with no registered claim at all
		legacy := &ByJwt{NetworkId: server.NewId(), UserId: server.NewId(), CreateTime: server.CodecTime(server.NowUtc())}
		requireOldTokenCells(t, "no registered claims", count(legacy),
			cell(OldTokenMissingExpiration, AuthCredentialNetwork), cell(OldTokenMissingClaims, AuthCredentialNetwork))
	})
}

// missing_claims counts exactly the tokens reject_missing_expiration refuses
// for a claim besides the expiration: each claim it needs, one at a time.
func TestOldTokenMissingClaimsMatchTheGate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetRejectExpired(false)()
		for _, claim := range []struct {
			name   string
			remove func(byJwt *ByJwt)
		}{
			{"none", func(byJwt *ByJwt) {}},
			{"iss", func(byJwt *ByJwt) { byJwt.Issuer = "" }},
			{"aud", func(byJwt *ByJwt) { byJwt.Audience = nil }},
			{"sub", func(byJwt *ByJwt) { byJwt.Subject = "" }},
			{"iat", func(byJwt *ByJwt) { byJwt.IssuedAt = nil }},
			{"nbf", func(byJwt *ByJwt) { byJwt.NotBefore = nil }},
			{"jti", func(byJwt *ByJwt) { byJwt.ID = "" }},
			{"create_time", func(byJwt *ByJwt) { byJwt.CreateTime = server.CodecTime(time.Time{}) }},
		} {
			byJwt := NewByJwt(server.NewId(), server.NewId(), "old-token", false, false)
			claim.remove(byJwt)
			signed := byJwt.Testing_Sign()

			popOff := Testing_SetRejectMissingExpiration(false)
			parsed, err := ParseByJwt(t.Context(), signed)
			popOff()
			if err != nil {
				t.Fatalf("%s: refused with the gate off: %v", claim.name, err)
			}
			popOn := Testing_SetRejectMissingExpiration(true)
			_, err = ParseByJwt(t.Context(), signed)
			popOn()
			if missing := byJwtMissesClaims(parsed); missing != (err != nil) {
				t.Errorf("without %s: counted %t, refused by the gate %t (%v)", claim.name, missing, err != nil, err)
			}
		}
	})
}

// Only a definitive answer about the client is a refusal.
func TestOldTokenOutcome(t *testing.T) {
	for _, test := range []struct {
		err  error
		want OldTokenOutcome
	}{
		{nil, OldTokenAccepted},
		{ErrByJwtInactive, OldTokenRefused},
		{ErrSessionRevoked, OldTokenRefused},
		{&byJwtRejection{message: "refused"}, OldTokenRefused},
		{ErrAuthUnavailable, OldTokenUnchecked},
		{fmt.Errorf("read: %w", ErrSessionStoreUnavailable), OldTokenUnchecked},
		{context.DeadlineExceeded, OldTokenUnchecked},
		{errors.New("unexpected"), OldTokenUnchecked},
	} {
		if got := oldTokenOutcome(test.err); got != test.want {
			t.Errorf("%v: %s, want %s", test.err, got, test.want)
		}
	}
}

// A request is counted once, by what the check of its client answered, and as
// unchecked when a reply came before that check.
func TestClientSessionCountsOldTokensByOutcome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetRejectExpired(false)()
		ctx := t.Context()
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_user(user_id,user_name,auth_type,verified) VALUES($1,'old-token','password',true)`, userId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network(network_id,network_name,admin_user_id) VALUES($1,$2,$3)`, networkId, "old-token-"+networkId.String(), userId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO device(device_id,network_id,device_name,device_spec) VALUES($1,$2,'old-token','synthetic')`, deviceId, networkId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client(client_id,network_id,device_id,description) VALUES($1,$2,$3,'old-token')`, clientId, networkId, deviceId))
		})
		network := NewByJwt(networkId, userId, "old-token", false, false)
		network.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(-time.Hour))
		client := network.Client(deviceId, clientId)
		client.ExpiresAt = network.ExpiresAt

		present := func(byJwt *ByJwt, answer BeforeStateAnswer, accepted bool) func() {
			return func() {
				request, err := http.NewRequest(http.MethodGet, "https://api.example.test/", nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+byJwt.Testing_Sign())
				clientSession := NewLocalClientSession(ctx, "127.0.0.1:1", nil)
				defer clientSession.Cancel()
				answered, err := clientSession.AuthUnlessAnswered(request, answer)
				if (err == nil && !answered) != accepted {
					t.Fatalf("answered %t, err %v, want accepted %t", answered, err, accepted)
				}
			}
		}
		reply := func(replies bool) BeforeStateAnswer {
			return func(context.Context, server.Id) bool { return replies }
		}
		cell := func(kind AuthCredentialKind, outcome OldTokenOutcome) oldTokenCell {
			return oldTokenCell{OldTokenExpired, kind, OldTokenPlaceApi, outcome}
		}

		requireOldTokenCells(t, "network token", present(network, nil, true), cell(AuthCredentialNetwork, OldTokenAccepted))
		requireOldTokenCells(t, "client token", present(client, nil, true), cell(AuthCredentialClient, OldTokenAccepted))
		requireOldTokenCells(t, "client token, no reply", present(client, reply(false), true), cell(AuthCredentialClient, OldTokenAccepted))
		requireOldTokenCells(t, "client token, reply", present(client, reply(true), false), cell(AuthCredentialClient, OldTokenUnchecked))
		requireOldTokenCells(t, "client token, store gave up", present(client, func(context.Context, server.Id) bool {
			panic(server.DbContextDoneError)
		}, false), cell(AuthCredentialClient, OldTokenUnchecked))

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active=false WHERE client_id=$1`, clientId))
		})
		// by the query, and then from memory on both paths
		requireOldTokenCells(t, "removed client", present(client, reply(false), false), cell(AuthCredentialClient, OldTokenRefused))
		requireOldTokenCells(t, "removed client, remembered", present(client, nil, false), cell(AuthCredentialClient, OldTokenRefused))
		requireOldTokenCells(t, "removed client, remembered before the reply", present(client, reply(true), false), cell(AuthCredentialClient, OldTokenRefused))

		current := NewByJwt(networkId, userId, "old-token", false, false)
		requireOldTokenCells(t, "current network token", present(current, nil, true))
	})
}

// An open connection joins the gauge when its token is old at admission, or at
// the first recheck after the token expired, once, and leaves it however the
// connection ends.
func TestAuthorizationLeaseCountsOldTokenConnections(t *testing.T) {
	defer Testing_SetRejectExpired(false)()
	open := func(t *testing.T, byJwt *ByJwt, check *scriptedLeaseCheck) *AuthorizationLease {
		lease, err := startAuthorizationLeaseWithCheck(context.Background(), byJwt, func(int) {}, nil, check.check)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	require := func(t *testing.T, name string, before [len(oldTokenConditions)]float64, want [len(oldTokenConditions)]float64) {
		t.Helper()
		synctest.Wait()
		for i, count := range oldTokenConnectionCounts() {
			if count-before[i] != want[i] {
				t.Errorf("%s: %s = %v, want %v", name, oldTokenConditions[i], count-before[i], want[i])
			}
		}
	}
	client := func(expiresIn time.Duration) *ByJwt {
		byJwt := NewByJwt(server.NewId(), server.NewId(), "old-token", false, false).Client(server.NewId(), server.NewId())
		byJwt.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(expiresIn))
		return byJwt
	}

	synctest.Test(t, func(t *testing.T) {
		before := oldTokenConnectionCounts()

		// expires, with the leeway, 90 seconds after admission: between the
		// rechecks at 60 and 120 seconds
		lease := open(t, client(90*time.Second-DefaultByJwtSettings().ClockLeeway), &scriptedLeaseCheck{})
		require(t, "admitted", before, [3]float64{})
		time.Sleep(115 * time.Second)
		require(t, "before the recheck", before, [3]float64{})
		time.Sleep(10 * time.Second)
		require(t, "after the recheck", before, [3]float64{1, 0, 0})
		time.Sleep(5 * time.Minute)
		require(t, "after more rechecks", before, [3]float64{1, 0, 0})
		lease.Close()
		require(t, "closed", before, [3]float64{})
		lease.Close()
		require(t, "closed again", before, [3]float64{})

		lease = open(t, client(-time.Hour), &scriptedLeaseCheck{results: []error{nil, ErrByJwtInactive}})
		require(t, "expired at admission", before, [3]float64{1, 0, 0})
		time.Sleep(65 * time.Second)
		require(t, "retired by a recheck", before, [3]float64{})
		lease.Close()
		require(t, "closed after its retirement", before, [3]float64{})

		// the transport's context ends and nobody closes the lease
		ctx, cancel := context.WithCancel(context.Background())
		if _, err := startAuthorizationLeaseWithCheck(ctx, client(-time.Hour), func(int) {}, nil, (&scriptedLeaseCheck{}).check); err != nil {
			t.Fatal(err)
		}
		require(t, "expired, not yet canceled", before, [3]float64{1, 0, 0})
		cancel()
		require(t, "canceled without a close", before, [3]float64{})

		lease = open(t, scriptedLeaseCredential(), &scriptedLeaseCheck{})
		require(t, "no registered claims", before, [3]float64{0, 1, 1})
		lease.Close()
		require(t, "no registered claims, closed", before, [3]float64{})

		if _, err := startAuthorizationLeaseWithCheck(context.Background(), client(-time.Hour), func(int) {}, nil,
			(&scriptedLeaseCheck{results: []error{ErrByJwtInactive}}).check); err == nil {
			t.Fatal("a refused credential was admitted")
		}
		require(t, "refused at admission", before, [3]float64{})
	})
}
