package api

// Integrity lives in the model, not the key (CODESTYLE.md, "Idempotent API
// requests"): two identical requests of a group B route sent together, under
// two different idempotency keys or none, leave every invariant intact, and
// the second has the effect its route declares (routeidempotency/routes.go).
// Where the model decides under a database lock, each test parks the copies
// where they wait on a lock the test holds, directly or behind the other copy,
// so neither has seen the other's write when the lock ends: a check-then-act
// both copies pass shows its duplicate. Where a limit is decided in Redis, or
// behind a process lock, the copies start at once. These go through the real
// router and use only the routes and the existing seams, so they also run
// against the server before the change.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The keys two copies of a request carry: two different keys, or none.
var groupBTestKeyCases = []struct {
	name string
	keys func() [2]string
}{
	{name: "different keys", keys: func() [2]string { return [2]string{server.NewId().String(), server.NewId().String()} }},
	{name: "no key", keys: func() [2]string { return [2]string{} }},
}

// The requests of two copies, each keeping its answer.
func groupBTestCopies(answers *[2]*httptest.ResponseRecorder, serve func(i int) *httptest.ResponseRecorder) []func() {
	return []func(){
		func() { answers[0] = serve(0) },
		func() { answers[1] = serve(1) },
	}
}

// Runs the requests together. hold takes, in a transaction of the test's own,
// the lock every request meets on its way to the write that decides it. Once
// every request waits, on that lock or behind another waiting request, the
// transaction ends and the requests finish; they are joined before this
// returns. A request's lock wait ends at server.PgLockTimeout, so the hold
// ends as soon as every request waits.
func groupBTestRunTogether(t testing.TB, ctx context.Context, hold func(tx server.PgTx), requests ...func()) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := server.AcquireMaintenanceDbConn(waitCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	holdTx, err := conn.Begin(waitCtx)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	defer func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelCleanup()
		_ = holdTx.Rollback(cleanupCtx)
		workers.Wait()
	}()
	hold(holdTx)
	var holderPid int32
	server.Raise(holdTx.QueryRow(waitCtx, `SELECT pg_backend_pid()`).Scan(&holderPid))

	finished := make(chan any, len(requests))
	for _, request := range requests {
		workers.Add(1)
		go func() {
			defer workers.Done()
			finished <- server.HandleError(request)
		}()
	}
	for {
		var parkedCount int
		server.Raise(holdTx.QueryRow(waitCtx, `
			WITH RECURSIVE parked(pid) AS (
				SELECT pid
				FROM pg_locks
				WHERE NOT granted AND $1::int = ANY(pg_blocking_pids(pid))
				UNION
				SELECT waiting.pid
				FROM pg_locks waiting
				JOIN parked ON parked.pid = ANY(pg_blocking_pids(waiting.pid))
				WHERE NOT waiting.granted
			)
			SELECT count(*) FROM parked
		`, holderPid).Scan(&parkedCount))
		if parkedCount == len(requests) {
			break
		}
		select {
		case recovered := <-finished:
			t.Fatalf("a request finished before it met the held lock: %v", recovered)
		case <-waitCtx.Done():
			t.Fatalf("only %d of %d requests waited on the held lock: %v", parkedCount, len(requests), waitCtx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	server.Raise(holdTx.Rollback(waitCtx))
	workers.Wait()
	for range requests {
		if recovered := <-finished; recovered != nil {
			t.Fatalf("a request failed: %v", recovered)
		}
	}
}

// Starts the requests at once and joins them, for a route whose copies meet
// in Redis or behind a process lock, where no database lock parks them.
func groupBTestRunAtOnce(t testing.TB, requests ...func()) {
	t.Helper()
	start := make(chan struct{})
	finished := make(chan any, len(requests))
	for _, request := range requests {
		go func() {
			<-start
			finished <- server.HandleError(request)
		}()
	}
	close(start)
	for range requests {
		if recovered := <-finished; recovered != nil {
			t.Fatalf("a request failed: %v", recovered)
		}
	}
}

// A clock a minute later on every read, from now, so copies that each read it
// once fall in different minutes of a per-minute limit and meet in the model.
func groupBTestMinuteClock() func() time.Time {
	now := server.NowUtc()
	var reads atomic.Int64
	return func() time.Time {
		return now.Add(time.Duration(reads.Add(1)) * time.Minute)
	}
}

func groupBTestAttempts(ctx context.Context, id server.Id, action string) int {
	return idempotencyTestCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`, id, action)
}

// Holds the network's session lifecycle lock exclusively, which every mint
// takes shared (session.LockSessionLifecycle).
func groupBTestHoldSessionLifecycle(ctx context.Context, networkId server.Id) func(tx server.PgTx) {
	return func(tx server.PgTx) {
		hash := sha256.Sum256(append([]byte("urnetwork:session-lifecycle:v1:"), networkId[:]...))
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(binary.BigEndian.Uint64(hash[:8]))))
	}
}

// Two API key requests sent together mint two keys, each answered with its
// own, and every answered key is live: its digest is stored. The second effect
// of a second key.
func TestApiKeysSentTogetherMintTwoLiveKeys(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			keys := c.keys()
			before := idempotencyTestCount(ctx, `SELECT count(*) FROM account_api_key WHERE network_id = $1`, fixture.networkId)
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE account_api_key IN SHARE MODE`))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/account/api-key", fixture.root(), keys[i], map[string]any{"name": "together"})
			})...)

			minted := map[string]bool{}
			for _, answer := range answers {
				created := decodeIdempotencyTestAnswer[model.CreateApiKeyResult](t, "/account/api-key", answer)
				if answer.Code != http.StatusOK || created.Error != nil || !strings.HasPrefix(created.ApiKey, "urn_") {
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
				digest := sha256.Sum256([]byte(created.ApiKey))
				if live := idempotencyTestCount(ctx, `SELECT count(*) FROM account_api_key WHERE network_id = $1 AND api_key = $2`, fixture.networkId, hex.EncodeToString(digest[:])); live != 1 {
					t.Fatalf("%s: an answered key is not live", c.name)
				}
				minted[created.ApiKey] = true
			}
			if after := idempotencyTestCount(ctx, `SELECT count(*) FROM account_api_key WHERE network_id = $1`, fixture.networkId); len(minted) != 2 || after != before+2 {
				t.Fatalf("%s: two requests sent together answered %d keys and stored %d, want two each", c.name, len(minted), after-before)
			}
		}
	})
}

// Two first-seedphrase requests sent together make one seedphrase: one is
// answered with it, and the phrase signs in; the other is answered that a
// seedphrase exists, and spends no attempt.
func TestGenerateSeedphrasesSentTogetherMakeOne(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			// the in-transaction check reads past the table lock, which stops
			// both copies at their insert
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE network_user_auth_seedphrase IN SHARE MODE`))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/auth/generate-seedphrase", fixture.root(), keys[i], map[string]any{})
			})...)

			phrases := []string{}
			refusals := 0
			for _, answer := range answers {
				generated := decodeIdempotencyTestAnswer[controller.GenerateSeedphraseResult](t, "/auth/generate-seedphrase", answer)
				switch {
				case generated.Error == nil && generated.Seedphrase != "":
					phrases = append(phrases, generated.Seedphrase)
				case generated.Error != nil && strings.Contains(generated.Error.Message, "already exists"):
					refusals += 1
				default:
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
			}
			if len(phrases) != 1 || refusals != 1 {
				t.Fatalf("%s: two requests sent together answered %d seedphrases, want one and one refusal", c.name, len(phrases))
			}
			if fixture.seedphraseLogin(t, phrases[0]) == nil {
				t.Fatalf("%s: the answered seedphrase does not sign in", c.name)
			}
			if attempts := groupBTestAttempts(ctx, fixture.userId, model.AccountActionGenerateSeedphrase); attempts != 1 {
				t.Fatalf("%s: two requests sent together spent %d attempts, want one", c.name, attempts)
			}
		}
	})
}

// The root cause of a regeneration's limit: two new-seedphrase requests sent
// together, with one regeneration left of the day's five, replace the phrase
// once. One is answered with the new phrase, which signs in, and spends the
// last attempt; the other is refused by the limit. Before, the limit was
// checked before the replacement's transaction and the attempt recorded after
// it, so both copies passed the check, both replaced the phrase and both
// recorded: six regenerations in the day, and the phrase in one answer no
// longer signed in.
func TestRegenerateSeedphrasesSentTogetherSpendTheLimitOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			var generated controller.GenerateSeedphraseResult
			fixture.call(t, http.MethodPost, "/auth/generate-seedphrase", fixture.root(), map[string]any{}, http.StatusOK, &generated)
			if generated.Error != nil || generated.Seedphrase == "" {
				t.Fatalf("no seedphrase to replace: %+v", generated.Error)
			}
			for range model.AccountActionRegenerateSeedphraseDailyLimit - 1 {
				model.RecordAccountActionAttempt(ctx, fixture.userId, model.AccountActionRegenerateSeedphrase)
			}
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network_user_auth_seedphrase WHERE user_id = $1 FOR UPDATE`, fixture.userId))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/auth/regenerate-seedphrase", fixture.root(), keys[i], map[string]any{})
			})...)

			phrases := []string{}
			refusals := 0
			for _, answer := range answers {
				regenerated := decodeIdempotencyTestAnswer[controller.RegenerateSeedphraseResult](t, "/auth/regenerate-seedphrase", answer)
				switch {
				case regenerated.Error == nil && regenerated.Seedphrase != "":
					phrases = append(phrases, regenerated.Seedphrase)
				case regenerated.Error != nil && strings.Contains(regenerated.Error.Message, "maximum number of attempts"):
					refusals += 1
				default:
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
			}
			if attempts := groupBTestAttempts(ctx, fixture.userId, model.AccountActionRegenerateSeedphrase); attempts != model.AccountActionRegenerateSeedphraseDailyLimit {
				t.Errorf("%s: two regenerations sent together left %d attempts in the day, want the limit %d", c.name, attempts, model.AccountActionRegenerateSeedphraseDailyLimit)
			}
			if len(phrases) != 1 || refusals != 1 {
				t.Fatalf("%s: two regenerations sent together with one left answered %d seedphrases, want one and one refusal", c.name, len(phrases))
			}
			if fixture.seedphraseLogin(t, phrases[0]) == nil {
				t.Fatalf("%s: the answered seedphrase does not sign in", c.name)
			}
		}
	})
}

// Two WireGuard config requests sent together, past the minute's limit, leave
// the proxy one current config: each copy is answered with a config, the
// first's is demoted to the previous config, which keeps working, and the
// second's is current. The second effect of a second config.
func TestProxyWgConfigsSentTogetherLeaveOneCurrent(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		installIdempotencyTestWgHost(t, ctx)
		defer model.Testing_SetProxyWgConfigNow(groupBTestMinuteClock())()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			proxyClientId, proxyId := fixture.wgProxy(t)
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM proxy_client WHERE proxy_id = $1 FOR UPDATE`, proxyId))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/network/proxy/wg-config", fixture.root(), keys[i], map[string]any{"client_id": proxyClientId})
			})...)

			answeredKeys := []string{}
			for _, answer := range answers {
				config := decodeIdempotencyTestAnswer[model.ProxyWgConfigResult](t, "/network/proxy/wg-config", answer)
				if answer.Code != http.StatusOK || config.Error != nil || config.WgConfig == nil {
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
				answeredKeys = append(answeredKeys, config.WgConfig.ClientPublicKey)
			}
			if current := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_wg_peer WHERE proxy_id = $1 AND expire_time IS NULL`, proxyId); current != 1 {
				t.Fatalf("%s: two configs sent together left %d current configs, want one", c.name, current)
			}
			// every answered config works: one is current, the other previous
			if working := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_wg_peer WHERE proxy_id = $1 AND client_public_key = ANY($2) AND (expire_time IS NULL OR $3 < expire_time)`, proxyId, answeredKeys, server.NowUtc()); working != 2 {
				t.Fatalf("%s: %d of the two answered configs work, want both", c.name, working)
			}
		}
	})
}

// The live assignment of a unique exit, which a rotation holds while it moves
// it.
func groupBTestHoldLiveExit(ctx context.Context, clientId server.Id) func(tx server.PgTx) {
	return func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`SELECT 1 FROM proxy_exit_assignment WHERE proxy_client_id = $1 AND state IN ('pending', 'active', 'replacing') FOR UPDATE`,
			clientId,
		))
	}
}

// Rotations of one exit sent together move it once: past the minute's limit,
// both read the exit before either moved it, and the model moves it only from
// the exit it read, so the copy that waited does not move it again. The exit
// stays the network's only holder of its egress.
func groupBTestRequireOneRotation(t testing.TB, ctx context.Context, name string, clientId server.Id, answers [2]*httptest.ResponseRecorder) {
	t.Helper()
	for _, answer := range answers {
		if answer.Code != http.StatusOK {
			t.Fatalf("%s: a copy answered %d %s", name, answer.Code, answer.Body.String())
		}
	}
	if rotations := idempotencyTestRotations(ctx, clientId); rotations != 1 {
		t.Fatalf("%s: two rotations sent together moved the exit %d times, want once", name, rotations)
	}
	if live := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_exit_assignment WHERE proxy_client_id = $1 AND state IN ('pending', 'active', 'replacing')`, clientId); live != 1 {
		t.Fatalf("%s: the exit has %d live assignments, want one", name, live)
	}
}

// Two rotations of a proxy's exit sent together move it once.
func TestProxyExitRotationsSentTogetherMoveOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			installIdempotencyTestUniqueExits(t, ctx, fixture.networkId, "192.0.2.190", "192.0.2.191", "192.0.2.192")
			var proxy model.AuthNetworkClientResult
			fixture.call(t, http.MethodPost, "/network/auth-client", fixture.root(), &model.AuthNetworkClientArgs{
				Description: "unique exit",
				DeviceSpec:  "unique exit",
				ProxyConfig: &model.ProxyConfig{
					UniqueExit: true,
					InitialDeviceState: &model.ExtendedProxyDeviceState{
						ProxyDeviceState: model.ProxyDeviceState{
							Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}},
						},
					},
				},
			}, http.StatusOK, &proxy)
			if proxy.Error != nil || proxy.ClientId == nil {
				t.Fatalf("no unique-exit proxy: %+v", proxy.Error)
			}
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			// a minute apart, so both copies pass the minute's limit
			restoreClock := model.Testing_SetUniqueExitRotateNow(groupBTestMinuteClock())
			groupBTestRunTogether(t, ctx, groupBTestHoldLiveExit(ctx, *proxy.ClientId), groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/network/proxy/rotate-exit", fixture.root(), keys[i], map[string]any{"client_id": *proxy.ClientId})
			})...)
			restoreClock()

			groupBTestRequireOneRotation(t, ctx, c.name, *proxy.ClientId, answers)
		}
	})
}

// Two rotations of a device's unique exit sent together move it once.
func TestClientExitRotationsSentTogetherMoveOnce(t *testing.T) {
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			installIdempotencyTestUniqueExits(t, ctx, fixture.networkId, "192.0.2.200", "192.0.2.201", "192.0.2.202")
			clientId, clientJwt := fixture.mintClient(t, fixture.root(), nil)
			var set model.ClientExitResult
			fixture.call(t, http.MethodPost, "/network/client-exit", "Bearer "+clientJwt, map[string]any{}, http.StatusOK, &set)
			if set.Error != nil || set.Exit == nil {
				t.Fatalf("the device has no unique exit: %+v", set.Error)
			}
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			// a minute apart, so both copies pass the minute's limit
			restoreClock := model.Testing_SetUniqueExitRotateNow(groupBTestMinuteClock())
			groupBTestRunTogether(t, ctx, groupBTestHoldLiveExit(ctx, clientId), groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/network/client-exit/rotate", "Bearer "+clientJwt, keys[i], map[string]any{})
			})...)
			restoreClock()

			groupBTestRequireOneRotation(t, ctx, c.name, clientId, answers)
		}
	})
}

// Two share code requests sent together mint two codes, each answered with
// its own and both live. The second effect of a second code.
func TestShareCodesSentTogetherMintTwo(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			clientId, _ := fixture.mintClient(t, fixture.root(), nil)
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE device_association_code IN SHARE MODE`))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/device/create-share-code", fixture.root(), keys[i], map[string]any{"client_id": clientId, "device_name": "shared"})
			})...)

			codes := map[string]bool{}
			for _, answer := range answers {
				created := decodeIdempotencyTestAnswer[model.DeviceCreateShareCodeResult](t, "/device/create-share-code", answer)
				if answer.Code != http.StatusOK || created.Error != nil || created.ShareCode == "" {
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
				codes[created.ShareCode] = true
			}
			if shares := idempotencyTestCount(ctx, `SELECT count(*) FROM device_share WHERE client_id = $1`, clientId); len(codes) != 2 || shares != 2 {
				t.Fatalf("%s: two requests sent together answered %d codes and stored %d, want two each", c.name, len(codes), shares)
			}
		}
	})
}

// Two adopt code requests sent together mint two codes, each with its own
// secret. The second effect of a second code.
func TestAdoptCodesSentTogetherMintTwo(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		for _, c := range groupBTestKeyCases {
			deviceName := "adopted-" + server.NewId().String()
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE device_association_code IN SHARE MODE`))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/device/create-adopt-code", "", keys[i], map[string]any{"device_name": deviceName, "device_spec": "adopted"})
			})...)

			codes := map[string]bool{}
			secrets := map[string]bool{}
			for _, answer := range answers {
				created := decodeIdempotencyTestAnswer[model.DeviceCreateAdoptCodeResult](t, "/device/create-adopt-code", answer)
				if answer.Code != http.StatusOK || created.Error != nil || created.AdoptCode == "" || created.AdoptSecret == "" {
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
				codes[created.AdoptCode] = true
				secrets[created.AdoptSecret] = true
			}
			if adopts := idempotencyTestCount(ctx, `SELECT count(*) FROM device_adopt WHERE device_name = $1`, deviceName); len(codes) != 2 || len(secrets) != 2 || adopts != 2 {
				t.Fatalf("%s: two requests sent together answered %d codes and %d secrets and stored %d, want two each", c.name, len(codes), len(secrets), adopts)
			}
		}
	})
}

// Two confirmations of one adoption sent together mint the device's client
// once: one is answered with its token, the other "Invalid code.".
func TestConfirmAdoptsSentTogetherMintOneClient(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			var adopt model.DeviceCreateAdoptCodeResult
			fixture.call(t, http.MethodPost, "/device/create-adopt-code", "", map[string]any{"device_name": "adopted", "device_spec": "adopted"}, http.StatusOK, &adopt)
			var added model.DeviceAddResult
			fixture.call(t, http.MethodPost, "/device/add", fixture.root(), map[string]any{"code": adopt.AdoptCode}, http.StatusOK, &added)
			if added.Error != nil {
				t.Fatalf("the network did not add the adopt code: %+v", added.Error)
			}
			before := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId)
			keys := c.keys()
			body := map[string]any{
				"adopt_code":              adopt.AdoptCode,
				"adopt_secret":            adopt.AdoptSecret,
				"associated_network_name": fixture.networkName,
			}
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, groupBTestHoldSessionLifecycle(ctx, fixture.networkId), groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/device/confirm-adopt", "", keys[i], body)
			})...)

			minted := 0
			refused := 0
			for _, answer := range answers {
				confirmed := decodeIdempotencyTestAnswer[model.DeviceConfirmAdoptResult](t, "/device/confirm-adopt", answer)
				switch {
				case confirmed.Error == nil && confirmed.ByClientJwt != "":
					minted += 1
				case confirmed.Error != nil && confirmed.Error.Message == "Invalid code.":
					refused += 1
				default:
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
			}
			if after := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId); minted != 1 || refused != 1 || after != before+1 {
				t.Fatalf("%s: two confirmations sent together answered %d tokens and minted %d clients, want one each", c.name, minted, after-before)
			}
		}
	})
}

// Lag settings whose named limits let one request through in a window no test
// straddles.
func groupBTestLagLimits(change func(settings *controller.LagSettings)) *controller.LagSettings {
	settings := controller.DefaultLagSettings()
	enabled := true
	settings.Drift.Enabled = &enabled
	change(settings)
	return settings
}

// The client addresses of the copies of each case: one /24 a case, so one
// case's limits never refuse another's.
var groupBTestCaseAddresses = []string{"198.51.100.61:4000", "203.0.113.61:4000"}

// The lag error code of an answer, "" for none.
func groupBTestLagErrorCode(t testing.TB, route string, answer *httptest.ResponseRecorder) string {
	t.Helper()
	result := decodeIdempotencyTestAnswer[struct {
		Error *controller.LagError `json:"error"`
	}](t, route, answer)
	if result.Error == nil {
		return ""
	}
	return result.Error.Code
}

// Two lag.dev session requests sent together from one /24 with one guest left
// in its window make one guest: the other is refused by the limit.
func TestLagSessionsSentTogetherKeepTheGuestLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer controller.Testing_SetLagSettings(groupBTestLagLimits(func(settings *controller.LagSettings) {
			settings.GuestLimit = 1
			settings.GuestLimitWindow = 365 * 24 * time.Hour
		}))()
		fixture := newRouteAccessDbFixture(t, ctx)
		for i, c := range groupBTestKeyCases {
			before := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE description = 'lag.dev'`)
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunAtOnce(t, groupBTestCopies(&answers, func(j int) *httptest.ResponseRecorder {
				return fixture.serveKeyedFrom(ctx, "/lag/session", "", keys[j], map[string]any{}, groupBTestCaseAddresses[i], "example.com")
			})...)

			guests := 0
			limited := 0
			for _, answer := range answers {
				guest := decodeIdempotencyTestAnswer[controller.LagSessionResult](t, "/lag/session", answer)
				switch {
				case guest.Error == nil && guest.ByClientJwt != "":
					guests += 1
				case guest.Error != nil && guest.Error.Code == "limit":
					limited += 1
				default:
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
			}
			if after := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE description = 'lag.dev'`); guests != 1 || limited != 1 || after != before+1 {
				t.Fatalf("%s: two requests sent together with one guest left answered %d guests and made %d, want one each", c.name, guests, after-before)
			}
		}
	})
}

// Two track requests of one guest sent together with one track left in its
// window spend the limit once: the other is refused by it. (The test env has
// no extender network, so the one admitted is answered unavailable, past the
// limit.)
func TestLagTracksSentTogetherKeepTheTrackLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer controller.Testing_SetLagSettings(groupBTestLagLimits(func(settings *controller.LagSettings) {
			settings.TrackClientLimit = 1
			settings.TrackLimitWindow = 365 * 24 * time.Hour
		}))()
		fixture := newRouteAccessDbFixture(t, ctx)
		for i, c := range groupBTestKeyCases {
			var guest controller.LagSessionResult
			fixture.call(t, http.MethodPost, "/lag/session", "", map[string]any{}, http.StatusOK, &guest)
			if guest.Error != nil || guest.ByClientJwt == "" {
				t.Fatalf("no lag.dev guest: %+v", guest.Error)
			}
			keys := c.keys()
			body := map[string]any{"extenders": []map[string]any{{"extender_id": server.NewId()}}}
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunAtOnce(t, groupBTestCopies(&answers, func(j int) *httptest.ResponseRecorder {
				return fixture.serveKeyedFrom(ctx, "/lag/track", "Bearer "+guest.ByClientJwt, keys[j], body, groupBTestCaseAddresses[i], "example.com")
			})...)

			limited := 0
			for _, answer := range answers {
				if answer.Code != http.StatusOK {
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
				if groupBTestLagErrorCode(t, "/lag/track", answer) == "limit" {
					limited += 1
				}
			}
			if limited != 1 {
				t.Fatalf("%s: two tracks sent together with one left were refused %d times by the limit, want once", c.name, limited)
			}
		}
	})
}

// Two drift test allocations sent together with one allocation left in the
// network's window allocate one test.
func TestLagDriftTestsSentTogetherKeepTheAllocateLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer controller.Testing_SetLagSettings(groupBTestLagLimits(func(settings *controller.LagSettings) {
			settings.Drift.AllocateLimit = 1
			settings.Drift.AllocateLimitWindow = 365 * 24 * time.Hour
		}))()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			fixture.enableEmbed(t)
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunAtOnce(t, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/lag/drift-test", fixture.root(), keys[i], map[string]any{"client_ip": "198.51.100.7"})
			})...)

			allocated := 0
			for _, answer := range answers {
				if answer.Code == http.StatusOK && decodeIdempotencyTestAnswer[controller.LagDriftTestResult](t, "/lag/drift-test", answer).Token != "" {
					allocated += 1
				}
			}
			if count := idempotencyTestCount(ctx, `SELECT count(*) FROM lag_drift_test WHERE network_id = $1`, fixture.networkId); allocated != 1 || count != 1 {
				t.Fatalf("%s: two allocations sent together with one left answered %d tests and stored %d, want one each", c.name, allocated, count)
			}
		}
	})
}

// Two starts of one drift test sent together from one /24 with one start left
// in its window spend the limit once: the other is refused by it. (The test
// env has no extender network, so the one admitted is answered unavailable,
// past the limit.)
func TestLagDriftStartsSentTogetherKeepTheStartLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer controller.Testing_SetLagSettings(groupBTestLagLimits(func(settings *controller.LagSettings) {
			settings.Drift.StartLimit = 1
			settings.Drift.StartLimitWindow = 365 * 24 * time.Hour
		}))()
		fixture := newRouteAccessDbFixture(t, ctx)
		fixture.enableEmbed(t)
		for i, c := range groupBTestKeyCases {
			var allocated controller.LagDriftTestResult
			fixture.call(t, http.MethodPost, "/lag/drift-test", fixture.root(), map[string]any{"client_ip": "198.51.100.7"}, http.StatusOK, &allocated)
			if allocated.Token == "" {
				t.Fatal("no drift test to start")
			}
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunAtOnce(t, groupBTestCopies(&answers, func(j int) *httptest.ResponseRecorder {
				return fixture.serveKeyedFrom(ctx, "/lag/drift-test/start", "", keys[j], map[string]any{"token": allocated.Token}, groupBTestCaseAddresses[i], "example.com")
			})...)

			limited := 0
			for _, answer := range answers {
				if answer.Code != http.StatusOK {
					t.Fatalf("%s: a copy answered %d %s", c.name, answer.Code, answer.Body.String())
				}
				if groupBTestLagErrorCode(t, "/lag/drift-test/start", answer) == "limit" {
					limited += 1
				}
			}
			if limited != 1 {
				t.Fatalf("%s: two starts sent together with one left were refused %d times by the limit, want once", c.name, limited)
			}
		}
	})
}

// Two seedphrase sign-ins sent together with one session left under the
// network's enforced cap mint one session: the other is refused by the cap.
// The second effect of a second session within the cap. A sign-in that Redis
// does not answer in time gets a token without a session, whatever the cap
// (session/session_mint_untagged.go), so such a token is counted apart.
func TestSignInsSentTogetherKeepTheSessionCap(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer session.Testing_SetSessionCreationEnabled(true)()
		const liveCap = 4
		defer session.Testing_SetSessionCapPolicy(session.SessionCapPolicy{Live: liveCap, Retained: session.NetworkSessionRetainedLimit, Enforce: true})()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			var generated controller.GenerateSeedphraseResult
			fixture.call(t, http.MethodPost, "/auth/generate-seedphrase", fixture.root(), map[string]any{}, http.StatusOK, &generated)
			if generated.Error != nil || generated.Seedphrase == "" {
				t.Fatalf("no seedphrase to sign in with: %+v", generated.Error)
			}
			liveSessions := func() int64 {
				var count int64
				server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
					var err error
					count, err = r.ZCard(ctx, session.SessionKey(fixture.networkId, "z")).Result()
					return err
				}))
				return count
			}
			// one session left under the cap
			members := []redis.Z{}
			for range liveCap - 1 - liveSessions() {
				members = append(members, redis.Z{Score: float64(server.NowUtc().Add(time.Hour).UnixMilli()), Member: server.NewId().String()})
			}
			if 0 < len(members) {
				server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
					return r.ZAdd(ctx, session.SessionKey(fixture.networkId, "z"), members...).Err()
				}))
			}
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, groupBTestHoldSessionLifecycle(ctx, fixture.networkId), groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyed(ctx, "/auth/login", "", keys[i], map[string]any{"seedphrase": generated.Seedphrase})
			})...)

			minted, untagged := 0, 0
			for _, answer := range answers {
				login := decodeIdempotencyTestAnswer[model.AuthLoginResult](t, "/auth/login", answer)
				if login.Network == nil || login.Network.ByJwt == "" {
					continue
				}
				byJwt, err := session.ParseByJwtUnverified(ctx, login.Network.ByJwt)
				if err != nil {
					t.Fatal(err)
				}
				if byJwt.SessionId != nil {
					minted += 1
				} else {
					untagged += 1
				}
			}
			live := liveSessions()
			kept := minted == 1 && live == liveCap
			if 0 < untagged {
				// Redis may still have registered the session of such a token
				kept = minted <= 1 && int64(liveCap-1+minted) <= live && live <= liveCap
				t.Logf("%s: Redis did not answer %d of the sign-ins in time", c.name, untagged)
			}
			if !kept {
				t.Fatalf("%s: two sign-ins sent together with one session left minted %d sessions and %d tokens without one, and %d are live, want one session and the cap %d", c.name, minted, untagged, live, liveCap)
			}
		}
	})
}

// Two activations of one extender sent together with one attempt left of the
// client's budget spend it once: one probes, the other is refused by the
// budget. The second effect of a second activation: another probe, which
// spends each budget once more.
func TestExtenderActivationsSentTogetherSpendTheBudgetOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		closedPort := installIdempotencyTestExtenderConfig(t)
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			clientId, clientJwt, body := fixture.extenderActivation(t, closedPort)
			budget := controller.DefaultExtenderActivateSettings().ClientRateLimit
			for range budget - 1 {
				model.RecordAccountActionAttempt(ctx, clientId, model.AccountActionExtenderActivateV4)
			}
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunAtOnce(t, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return fixture.serveKeyedFrom(ctx, "/network/extender-activate", "Bearer "+clientJwt, keys[i], body, "127.0.0.1:54321", "api-v4.example")
			})...)

			refusedByBudget := 0
			for _, answer := range answers {
				activation := decodeIdempotencyTestAnswer[controller.ExtenderActivateResult](t, "/network/extender-activate", answer)
				if activation.Activated {
					t.Fatalf("%s: the probe of a closed port activated: %s", c.name, answer.Body.String())
				}
				if strings.Contains(activation.Error, "maximum number of attempts") {
					refusedByBudget += 1
				}
			}
			if attempts := groupBTestAttempts(ctx, clientId, model.AccountActionExtenderActivateV4); refusedByBudget != 1 || attempts != budget {
				t.Fatalf("%s: two activations sent together with one attempt left were refused %d times by the budget and left %d attempts, want once and the budget %d", c.name, refusedByBudget, attempts, budget)
			}
		}
	})
}

// Two redemptions of a single-use auth code sent together, under two request
// ids or none, mint one session: the other is refused, the code used.
func TestCodeLoginsSentTogetherSpendTheCodeOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer session.Testing_SetSessionCreationEnabled(true)()
		for _, c := range groupBTestKeyCases {
			fixture := newRouteAccessDbFixture(t, ctx)
			claims := session.NewByJwt(fixture.networkId, fixture.userId, fixture.networkName, false, false)
			if _, err := session.MintNetworkSession(ctx, claims, "password"); err != nil {
				t.Fatal(err)
			}
			creator := session.NewLocalClientSession(ctx, "192.0.2.1:1", claims)
			created, err := model.AuthCodeCreate(&model.AuthCodeCreateArgs{Uses: 1}, creator)
			creator.Cancel()
			if err != nil || created == nil || created.Error != nil || created.AuthCode == "" {
				t.Fatalf("no auth code: %+v %v", created, err)
			}
			// the request id is the code redemption's own key
			keys := c.keys()
			answers := [2]*httptest.ResponseRecorder{}
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM auth_code WHERE auth_code = $1 FOR UPDATE`, created.AuthCode))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				body := map[string]any{"auth_code": created.AuthCode}
				if keys[i] != "" {
					body["request_id"] = keys[i]
				}
				return fixture.serveKeyed(ctx, "/auth/code-login", "", "", body)
			})...)

			signedIn := 0
			for _, answer := range answers {
				login := decodeIdempotencyTestAnswer[model.AuthCodeLoginResult](t, "/auth/code-login", answer)
				if answer.Code == http.StatusOK && login.Error == nil && login.ByJwt != "" {
					signedIn += 1
				}
			}
			if left := idempotencyTestCount(ctx, `SELECT count(*) FROM auth_code WHERE auth_code = $1`, created.AuthCode); signedIn != 1 || left != 0 {
				t.Fatalf("%s: two redemptions of a single-use code sent together minted %d sessions and left %d codes, want one and none", c.name, signedIn, left)
			}
		}
	})
}
