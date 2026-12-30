package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The idle time is provable only while the rows it is read from are kept: a client
// signed out right after its last use must still be there to be read at its end.
func TestUnreachableGuestIdleTimeIsProvable(t *testing.T) {
	if NetworkClientReapAfterDeactivate < UnreachableGuestIdleTime {
		t.Fatalf("a client's row is kept %s after it is signed out, less than the idle time %s", NetworkClientReapAfterDeactivate, UnreachableGuestIdleTime)
	}
}

// A guest made and last used 40 days before now, whose one device is signed out.
// Nobody can reach it.
func testingCreateUnreachableGuest(ctx context.Context, now time.Time) (networkId server.Id, userId server.Id, clientId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	clientId = server.NewId()
	Testing_CreateLegacyGuestNetwork(ctx, networkId, userId)
	Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "test", "test")
	lastUse := now.Add(-40 * 24 * time.Hour)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET create_time = $2 WHERE network_id = $1`, networkId, lastUse))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_client
				SET create_time = $2, auth_time = $2, active = false, deactivate_time = $3
				WHERE client_id = $1
			`,
			clientId,
			lastUse,
			lastUse.Add(TopLevelClientIdleExpiration),
		))
	})
	return
}

func testingAuthorizationCode(ctx context.Context, networkId server.Id, userId server.Id, expireTime time.Time, redeemTime *time.Time) {
	codeHash := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO oauth_authorization_code (
					code_hash, client_id, user_id, network_id, redirect_uri, code_challenge,
					code_challenge_method, resource, scope, auth_time, expire_time, redeem_time
				)
				VALUES ($1, 'test', $2, $3, 'test', 'test', 'S256', 'test', 'test', $4, $4, $5)
			`,
			codeHash[:], userId, networkId, expireTime, redeemTime,
		))
	})
}

func testingGuestReach(t testing.TB, ctx context.Context, networkId server.Id, now time.Time) (reach GuestReach) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		var err error
		reach, err = LockUnreachableGuestInTx(ctx, tx, networkId, now)
		connect.AssertEqual(t, err, nil)
	}, server.TxReadCommitted, server.OptNoRetry())
	return
}

// Each way into a guest account, and each sign of recent use, keeps it reachable by
// itself. Only a guest with none of them is unreachable.
func TestUnreachableGuestHasNoWayIn(t *testing.T) {
	t.Cleanup(session.Testing_SetSessionCreationEnabled(true))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}

		networkId, _, _ := testingCreateUnreachableGuest(ctx, now)
		connect.AssertEqual(t, testingGuestReach(t, ctx, networkId, now), GuestReach{})

		type guest struct {
			networkId server.Id
			userId    server.Id
			clientId  server.Id
		}
		for _, reachable := range []struct {
			reach string
			open  func(guest guest)
		}{
			{"it is not a guest account", func(guest guest) {
				exec(`UPDATE network_user SET auth_type = 'password' WHERE user_id = $1`, guest.userId)
			}},
			// an account from before each sign-in had a table of its own
			{"it is not a guest account", func(guest guest) {
				exec(`UPDATE network_user SET user_auth = $2 WHERE user_id = $1`, guest.userId, guest.userId.String()+"@example.com")
			}},
			{"it is not a guest account", func(guest guest) {
				exec(`UPDATE network_user SET wallet_address = $2 WHERE user_id = $1`, guest.userId, "wallet-"+guest.userId.String())
			}},
			{"it is new", func(guest guest) {
				exec(`UPDATE network SET create_time = $2 WHERE network_id = $1`, guest.networkId, now.Add(-29*24*time.Hour))
			}},
			// an address that is not confirmed: its owner may still confirm it
			{"it has a sign-in", func(guest guest) {
				userAuth := guest.userId.String() + "@example.com"
				connect.AssertEqual(t, addUserAuth(&AddUserAuthArgs{
					UserId:       guest.userId,
					UserAuth:     &userAuth,
					PasswordHash: []byte("hash"),
					PasswordSalt: []byte("salt"),
				}, ctx), nil)
			}},
			{"it has a sign-in", func(guest guest) {
				connect.AssertEqual(t, addSsoAuth(&AddSsoAuthArgs{
					ParsedAuthJwt: AuthJwt{AuthType: AuthTypeGoogle, UserAuth: guest.userId.String() + "@example.com"},
					AuthJwtType:   AuthTypeGoogle,
					UserId:        guest.userId,
				}, ctx), nil)
			}},
			{"it has a sign-in", func(guest guest) {
				exec(`INSERT INTO network_user_auth_wallet (user_id, wallet_address, blockchain) VALUES ($1, $2, 'SOL')`, guest.userId, "wallet-"+guest.userId.String())
			}},
			{"it has a sign-in", func(guest guest) {
				_, err := GenerateSeedphrase(ctx, guest.userId)
				connect.AssertEqual(t, err, nil)
			}},
			{"its user has another account", func(guest guest) {
				otherNetworkId := server.NewId()
				exec(`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`, otherNetworkId, "g"+otherNetworkId.String(), guest.userId)
			}},
			{"it has an API key", func(guest guest) {
				exec(`INSERT INTO account_api_key (network_id, api_key) VALUES ($1, $2)`, guest.networkId, "key-"+guest.networkId.String())
			}},
			{"an application is signed in to it", func(guest guest) {
				exec(
					`
						INSERT INTO oauth_refresh_token (token_hash, family_id, client_id, user_id, network_id, resource, scope, auth_time, expire_time)
						VALUES ($1, $2, 'test', $3, $4, 'test', 'test', $5, $6)
					`,
					guest.userId[:], server.NewId(), guest.userId, guest.networkId, now.Add(-40*24*time.Hour), now.Add(24*time.Hour),
				)
			}},
			{"it has a sign-in code", func(guest guest) {
				exec(
					`
						INSERT INTO auth_code (auth_code_id, network_id, user_id, auth_code, create_time, end_time, uses, remaining_uses)
						VALUES ($1, $2, $3, $4, $5, $6, 1, 1)
					`,
					server.NewId(), guest.networkId, guest.userId, "code-"+guest.networkId.String(), now.Add(-time.Minute), now.Add(time.Minute),
				)
			}},
			// an application whose code is not exchanged yet
			{"an application is signing in to it", func(guest guest) {
				testingAuthorizationCode(ctx, guest.networkId, guest.userId, now.Add(time.Minute), nil)
			}},
			// a device the idle cleanup has not signed out, however long unused
			{"a device is signed in to it", func(guest guest) {
				exec(`UPDATE network_client SET active = true, deactivate_time = NULL WHERE client_id = $1`, guest.clientId)
			}},
			// a device its owner signed out 29 days after they last used it
			{"it was used lately", func(guest guest) {
				exec(`UPDATE network_client SET auth_time = $2, deactivate_time = $3 WHERE client_id = $1`, guest.clientId, now.Add(-29*24*time.Hour), now)
			}},
			{"a device is connected", func(guest guest) {
				exec(`UPDATE network_client SET active = true WHERE client_id = $1`, guest.clientId)
				_, _, _, _, err := ConnectNetworkClient(ctx, guest.clientId, "192.0.2.1:1234", server.NewId())
				connect.AssertEqual(t, err, nil)
				exec(`UPDATE network_client SET active = false, auth_time = $2 WHERE client_id = $1`, guest.clientId, now.Add(-40*24*time.Hour))
			}},
			// ur.io signs in with no client of its own
			{"it has a live session", func(guest guest) {
				_, err := session.MintNetworkSession(ctx, session.NewByJwt(guest.networkId, guest.userId, "guest", true, false), "guest")
				connect.AssertEqual(t, err, nil)
			}},
		} {
			networkId, userId, clientId := testingCreateUnreachableGuest(ctx, now)
			reachable.open(guest{networkId: networkId, userId: userId, clientId: clientId})
			connect.AssertEqual(t, testingGuestReach(t, ctx, networkId, now).Reason, reachable.reach)
		}

		// what has ended is no way in
		networkId, userId, _ := testingCreateUnreachableGuest(ctx, now)
		var apiKeyId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(tx.QueryRow(
				ctx,
				`INSERT INTO account_api_key (network_id, api_key) VALUES ($1, $2) RETURNING api_key_id`,
				networkId, "key-"+networkId.String(),
			).Scan(&apiKeyId))
		})
		exec(
			`INSERT INTO account_api_key_policy (api_key_id, network_id, revoke_time, update_time) VALUES ($1, $2, $3, $3)`,
			apiKeyId, networkId, now.Add(-time.Hour),
		)
		exec(
			`
				INSERT INTO auth_code (auth_code_id, network_id, user_id, auth_code, create_time, end_time, uses, remaining_uses)
				VALUES ($1, $2, $3, $4, $5, $5, 1, 1)
			`,
			server.NewId(), networkId, userId, "code-"+networkId.String(), now.Add(-time.Hour),
		)
		redeemTime := now.Add(-time.Minute)
		testingAuthorizationCode(ctx, networkId, userId, now.Add(time.Minute), &redeemTime)
		testingAuthorizationCode(ctx, networkId, userId, now.Add(-time.Minute), nil)
		connect.AssertEqual(t, testingGuestReach(t, ctx, networkId, now), GuestReach{})

		server.Tx(ctx, func(tx server.PgTx) {
			_, err := LockUnreachableGuestInTx(ctx, tx, server.NewId(), now)
			connect.AssertEqual(t, errors.Is(err, ErrPaymentNetworkNotFound), true)
		}, server.TxReadCommitted, server.OptNoRetry())
	})
}

// The phone is lost: it stays signed in for ever, and so does its session, but nobody
// uses the account. From the 30th day without a use on record a restore may take the
// plan, and until then the answer names the day. With no day on record, a phone that is
// still signed in keeps the plan.
func TestUnreachableGuestLostPhone(t *testing.T) {
	t.Cleanup(session.Testing_SetSessionCreationEnabled(true))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		today := now.Truncate(24 * time.Hour)
		setUseDay := func(networkId server.Id, daysAgo int) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO guest_use_day (network_id, use_day) VALUES ($1, $2::date)
						ON CONFLICT (network_id) DO UPDATE SET use_day = EXCLUDED.use_day
					`,
					networkId, today.AddDate(0, 0, -daysAgo),
				))
			})
		}
		// the first midnight at UTC+14 that comes 30 days after the used day's end
		freeDay := func(daysAgo int) *time.Time {
			day := today.AddDate(0, 0, -daysAgo+32)
			return &day
		}
		check := func(name string, networkId server.Id, reason string, freeDay *time.Time) {
			t.Helper()
			reach := testingGuestReach(t, ctx, networkId, now)
			if reach.Reason != reason || (reach.FreeDay == nil) != (freeDay == nil) || (freeDay != nil && !reach.FreeDay.Equal(*freeDay)) {
				t.Errorf("%s: reach=%q free day=%v, want %q %v", name, reach.Reason, reach.FreeDay, reason, freeDay)
			}
		}

		signedIn := map[string]func(networkId server.Id, userId server.Id, clientId server.Id){
			"a device is signed in to it": func(networkId server.Id, userId server.Id, clientId server.Id) {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = true, deactivate_time = NULL WHERE client_id = $1`, clientId))
				})
			},
			"it has a live session": func(networkId server.Id, userId server.Id, clientId server.Id) {
				_, err := session.MintNetworkSession(ctx, session.NewByJwt(networkId, userId, "guest", true, false), "guest")
				connect.AssertEqual(t, err, nil)
			},
		}
		for reason, signIn := range signedIn {
			networkId, userId, clientId := testingCreateUnreachableGuest(ctx, now)
			signIn(networkId, userId, clientId)

			check("no day on record", networkId, reason, nil)
			setUseDay(networkId, 0)
			check("used today", networkId, "it was used lately", freeDay(0))
			setUseDay(networkId, 30)
			check("used 30 days ago", networkId, "it was used lately", freeDay(30))
			setUseDay(networkId, 31)
			check("used 31 days ago", networkId, "", nil)

			// another way in is no matter of time
			_, err := GenerateSeedphrase(ctx, userId)
			connect.AssertEqual(t, err, nil)
			setUseDay(networkId, 3)
			check("with a sign-in", networkId, "it has a sign-in", nil)
		}

		// a use that left no other trace keeps an account whose devices are all gone
		networkId, _, _ := testingCreateUnreachableGuest(ctx, now)
		setUseDay(networkId, 5)
		check("used with nothing signed in", networkId, "it was used lately", freeDay(5))
	})
}

// The day in the answer is one that has begun nowhere before the restore works: a
// person at UTC+14 who tries in its first minute is not refused again.
func TestGuestFreeDayHasBegunNowhereTooEarly(t *testing.T) {
	day := func(month time.Month, day int) time.Time {
		return time.Date(2027, month, day, 0, 0, 0, 0, time.UTC)
	}
	for _, free := range []struct {
		freeTime time.Time
		freeDay  time.Time
	}{
		{day(1, 22).Add(-14 * time.Hour), day(1, 22)},
		{day(1, 22).Add(-14*time.Hour + time.Nanosecond), day(1, 23)},
		{day(1, 22), day(1, 23)},
		{day(1, 31).Add(12 * time.Hour), day(2, 2)},
	} {
		freeDay := firstDayEverywhere(free.freeTime)
		connect.AssertEqual(t, freeDay, free.freeDay)
		begins := freeDay.Add(-14 * time.Hour)
		connect.AssertEqual(t, begins.Before(free.freeTime), false)
		connect.AssertEqual(t, begins.Add(-24*time.Hour).Before(free.freeTime), true)
	}
}

// A guest gains no way in between the decision and its commit: each writer of one
// waits for the decision's transaction. A sign-in added first makes the decision wait
// for it. Without the lock on the user's row, an added sign-in committed in between,
// and the plan was taken from an account its owner had just made reachable.
//
// Either side runs inside the other's transaction, with a short lock bound: it ends
// with the lock refused, and never by which of two goroutines came first.
func TestUnreachableGuestAndANewSignInTakeTurns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		lockTimeout := server.TxLockTimeout(100 * time.Millisecond)
		refused := func(run func()) (lockRefused bool) {
			defer func() {
				if r := recover(); r != nil {
					err, ok := r.(error)
					if !ok || !server.IsLockTimeout(err) {
						panic(r)
					}
					lockRefused = true
				}
			}()
			run()
			return false
		}

		for _, signIn := range []struct {
			name string
			add  func(tx server.PgTx, networkId server.Id, userId server.Id) error
		}{
			{"password", func(tx server.PgTx, networkId server.Id, userId server.Id) error {
				userAuth := userId.String() + "@example.com"
				return addUserAuthInTx(tx, &AddUserAuthArgs{
					UserId:       userId,
					UserAuth:     &userAuth,
					PasswordHash: []byte("hash"),
					PasswordSalt: []byte("salt"),
				}, ctx)
			}},
			{"sso", func(tx server.PgTx, networkId server.Id, userId server.Id) error {
				return addSsoAuthInTx(tx, ctx, &AddSsoAuthArgs{
					ParsedAuthJwt: AuthJwt{AuthType: AuthTypeGoogle, UserAuth: userId.String() + "@example.com"},
					AuthJwtType:   AuthTypeGoogle,
					UserId:        userId,
				})
			}},
			{"wallet", func(tx server.PgTx, networkId server.Id, userId server.Id) error {
				return addWalletAuthInTx(tx, &AddWalletAuthArgs{
					WalletAuth: &WalletAuthArgs{PublicKey: "wallet-" + userId.String(), Blockchain: SOL.String()},
					UserId:     userId,
				}, ctx)
			}},
			{"seedphrase", func(tx server.PgTx, networkId server.Id, userId server.Id) error {
				return CreateSeedphraseAuthInTx(tx, ctx, userId, "seed "+userId.String())
			}},
			{"session", func(tx server.PgTx, networkId server.Id, userId server.Id) error {
				return session.LockSessionLifecycle(ctx, tx, networkId, false)
			}},
		} {
			networkId, userId, _ := testingCreateUnreachableGuest(ctx, now)
			add := func(tx server.PgTx) {
				server.Raise(signIn.add(tx, networkId, userId))
			}

			server.Tx(ctx, func(tx server.PgTx) {
				reach, err := LockUnreachableGuestInTx(ctx, tx, networkId, now)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, reach, GuestReach{})
				if !refused(func() {
					server.Tx(ctx, add, server.TxReadCommitted, server.OptNoRetry(), lockTimeout)
				}) {
					t.Errorf("%s: added while the account was judged unreachable", signIn.name)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
			connect.AssertEqual(t, HasAnyAuthMethod(ctx, userId), false)

			server.Tx(ctx, func(tx server.PgTx) {
				add(tx)
				if !refused(func() {
					server.Tx(ctx, func(tx server.PgTx) {
						LockUnreachableGuestInTx(ctx, tx, networkId, now)
					}, server.TxReadCommitted, server.OptNoRetry(), lockTimeout)
				}) {
					t.Errorf("%s: the account was judged while a sign-in was added", signIn.name)
				}
			}, server.TxReadCommitted, server.OptNoRetry())
		}
	})
}
