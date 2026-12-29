package api

// Integrity lives in the model, not the key (CODESTYLE.md, "Idempotent API
// requests"): two copies of one request of a group A route sent together,
// under two keys or none, are two operations, and leave every invariant
// intact. Each does what the route says a second operation does
// (routeidempotency/routes.go): a second code request mails the live code
// again, a second change replaces the first, a second lead is a second lead.
// Most tests park the copies where they wait on a lock the test holds,
// directly or behind the other copy, so neither has seen the other's write
// when the lock ends: a check-then-insert that both copies can pass then
// shows its duplicate.
//
// These go through the real router and use only the routes and the existing
// seams (the message sender, the test network), so they also run against the
// server before the change, where the ones whose model a duplicate broke
// fail. The helpers they share are route_idempotency_messages_db_test.go's
// and route_idempotency_db_test.go's.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The keys of two copies sent together: two keys, or none.
func idempotencyMessageTestKeys(keyed bool) []string {
	if keyed {
		return []string{server.NewId().String(), server.NewId().String()}
	}
	return []string{"", ""}
}

// Runs requests together. hold takes, in a transaction of the test's own, the
// lock every request meets on its way to its write. Once every request waits,
// on that lock or behind another waiting request, the transaction ends and
// the requests finish; they are joined before this returns. A wait is bounded
// by the main pool's lock bound (server.PgLockTimeout), so the lock ends as
// soon as the last request waits.
func idempotencyMessageTestRunTogether(t testing.TB, ctx context.Context, hold func(tx server.PgTx), requests []func()) {
	t.Helper()
	idempotencyMessageTestRunTogetherWaitingInProcess(t, ctx, hold, requests, nil)
}

// idempotencyMessageTestRunTogether for requests that may also wait in this
// process, behind a request that holds what they need while it waits on the
// held lock: waitingInProcess counts the requests that wait so (nil counts
// none), and a request counted there is not counted in the database.
func idempotencyMessageTestRunTogetherWaitingInProcess(
	t testing.TB,
	ctx context.Context,
	hold func(tx server.PgTx),
	requests []func(),
	waitingInProcess func() int,
) {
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
		if waitingInProcess != nil {
			parkedCount += waitingInProcess()
		}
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

// Runs requests at once, for a route whose writes no database lock orders (a
// Redis script, a Slack post): its outcome does not depend on the order they
// run in. They are joined before this returns.
func idempotencyMessageTestRunAtOnce(t testing.TB, requests []func()) {
	t.Helper()
	start := make(chan struct{})
	finished := make(chan any, len(requests))
	var workers sync.WaitGroup
	for _, request := range requests {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			finished <- server.HandleError(request)
		}()
	}
	close(start)
	workers.Wait()
	for range requests {
		if recovered := <-finished; recovered != nil {
			t.Fatalf("a request failed: %v", recovered)
		}
	}
}

// Makes every insert into table wait, before it writes, on the advisory lock
// that idempotencyMessageTestHoldInserts holds. Returns its removal.
func idempotencyMessageTestPauseInserts(t testing.TB, ctx context.Context, table string) func() {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			CREATE OR REPLACE FUNCTION synthetic_group_a_pause_insert() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				PERFORM pg_advisory_xact_lock(31, 41);
				RETURN NEW;
			END;
			$$
		`))
		server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
			`CREATE TRIGGER synthetic_group_a_pause_insert BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION synthetic_group_a_pause_insert()`,
			table,
		)))
	})
	return func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`DROP TRIGGER synthetic_group_a_pause_insert ON %s`, table)))
		})
	}
}

func idempotencyMessageTestHoldInserts(ctx context.Context) func(tx server.PgTx) {
	return func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(31, 41)`))
	}
}

// Runs requests together, each paused at its insert into table
// (idempotencyMessageTestRunTogether).
func idempotencyMessageTestRunTogetherAtInsert(t testing.TB, ctx context.Context, table string, requests []func()) {
	t.Helper()
	defer idempotencyMessageTestPauseInserts(t, ctx, table)()
	idempotencyMessageTestRunTogether(t, ctx, idempotencyMessageTestHoldInserts(ctx), requests)
}

// Records count attempts of action under the budget id, now: budget the day
// already spent.
func idempotencyMessageTestSpend(ctx context.Context, budgetId server.Id, action string, count int) {
	server.Tx(ctx, func(tx server.PgTx) {
		for range count {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_user_action_attempt (network_user_action_attempt_id, user_id, action, create_time) VALUES ($1, $2, $3, $4)`,
				server.NewId(),
				budgetId,
				action,
				server.NowUtc(),
			))
		}
	})
}

func idempotencyMessageTestAttempts(ctx context.Context, budgetId server.Id, action string) int {
	return idempotencyTestCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`, budgetId, action)
}

// Two copies of one password reset sent together, under two keys or none, are
// two operations. With room in the address's day for both, each mails the one
// live code: the later sends the earlier's code again (model
// auth_code_resend.go). With room for one, one code is mailed and live, and
// the other copy is refused. Each copy used to read the codes and the budget
// before either wrote, so both minted a code and both codes stayed live, and
// both copies passed a budget with room for one. Before codes were sent again,
// the later voided the earlier, whose message carried a dead code.
func TestPasswordResetsSentTogetherKeepOneLiveCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range []struct {
			keyed bool
			// sends the address's day has room for
			room int
		}{
			{keyed: true, room: 2},
			{keyed: false, room: 2},
			{keyed: true, room: 1},
			{keyed: false, room: 1},
		} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				// as the apps ask for it: a refusal is a coded answer
				body := map[string]any{"user_auth": fixture.userAuth, "result_errors": true}
				// One reset spends from the address's budget, whose id is a
				// digest of the address, and the rest of the spent budget is
				// recorded under that id. Its code is removed: as for an
				// account's first reset, no code waits, and each copy's update
				// of the codes meets no row the other locked.
				func() {
					defer idempotencyMessageTestSendWith(&idempotencyMessageTestSender{})()
					fixture.call(t, http.MethodPost, "/auth/password-reset", "", body, http.StatusOK, nil)
				}()
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `DELETE FROM user_auth_reset WHERE user_id = $1`, fixture.userId))
				})
				var budgetId server.Id
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(
						ctx,
						`SELECT user_id FROM network_user_action_attempt WHERE action = $1 ORDER BY create_time DESC, network_user_action_attempt_id DESC LIMIT 1`,
						model.AccountActionResetCodeSend,
					).Scan(&budgetId))
				})
				idempotencyMessageTestSpend(ctx, budgetId, model.AccountActionResetCodeSend, model.UserAuthCodeSendLimit-c.room-1)

				messages := &idempotencyMessageTestSender{}
				defer idempotencyMessageTestSendWith(messages)()
				answers := make([]*httptest.ResponseRecorder, 2)
				requests := []func(){}
				for i, key := range idempotencyMessageTestKeys(c.keyed) {
					requests = append(requests, func() {
						answers[i] = fixture.serveKeyed(ctx, "/auth/password-reset", "", key, body)
					})
				}
				// each copy's code, as it is written
				idempotencyMessageTestRunTogetherAtInsert(t, ctx, "user_auth_reset", requests)

				refusedCount := 0
				for _, answer := range answers {
					var result struct {
						Error *idempotencyMessageTestSendError `json:"error"`
					}
					idempotencyMessageTestDecode(t, answer, &result)
					switch {
					case answer.Code != http.StatusOK:
						t.Fatalf("keyed %t, room %d: a copy answered %d %s", c.keyed, c.room, answer.Code, answer.Body.String())
					case result.Error == nil:
					case result.Error.Code == model.AuthVerifySendErrorCodeRateLimited:
						refusedCount += 1
					default:
						t.Fatalf("keyed %t, room %d: a copy answered %s", c.keyed, c.room, answer.Body.String())
					}
				}
				sent := messages.sent()
				if len(sent) != c.room || refusedCount != 2-c.room {
					t.Fatalf("keyed %t, room %d: two copies sent together mailed %d codes and %d were refused", c.keyed, c.room, len(sent), refusedCount)
				}
				if spent := idempotencyMessageTestAttempts(ctx, budgetId, model.AccountActionResetCodeSend); spent != model.UserAuthCodeSendLimit-c.room+len(sent) {
					t.Fatalf("keyed %t, room %d: the address spent %d sends of a day's %d", c.keyed, c.room, spent, model.UserAuthCodeSendLimit)
				}
				if live := idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_reset WHERE user_id = $1 AND NOT used`, fixture.userId); live != 1 {
					t.Fatalf("keyed %t, room %d: two copies sent together left %d live codes, want one", c.keyed, c.room, live)
				}
				// every message carries the one live code
				mailedLive := 0
				for _, message := range sent {
					template := message.template.(*controller.AuthPasswordResetTemplate)
					mailedLive += idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_reset WHERE user_id = $1 AND reset_code = $2 AND NOT used`, fixture.userId, template.ResetCode)
				}
				if mailedLive != len(sent) {
					t.Fatalf("keyed %t, room %d: %d of the %d mailed codes are live, want each the live code", c.keyed, c.room, mailedLive, len(sent))
				}
			}()
		}
	})
}

// Two copies of one password sign-in sent together, under two keys or none,
// are two operations. A verified account starts two sessions, each answered
// with its own token, under the network's session cap. An unverified one is
// mailed the one live verification code twice: the later sends the earlier's
// code again (model auth_code_resend.go). Each copy used to void the codes it
// read before either wrote, so both minted a code and both stayed live. Before
// codes were sent again, the later voided the earlier, whose message carried a
// dead code.
func TestLoginWithPasswordsSentTogetherKeepOneLiveCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		// every sign-in starts its own session
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		for _, c := range []struct {
			keyed    bool
			verified bool
		}{
			{keyed: true, verified: true},
			{keyed: false, verified: true},
			{keyed: true, verified: false},
			{keyed: false, verified: false},
		} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				if !c.verified {
					idempotencyMessageTestUnverify(fixture)
				}
				messages := &idempotencyMessageTestSender{}
				defer idempotencyMessageTestSendWith(messages)()
				body := map[string]any{"user_auth": fixture.userAuth, "password": "password"}
				before := idempotencyMessageTestLiveSessions(ctx, fixture.networkId)
				answers := make([]*httptest.ResponseRecorder, 2)
				requests := []func(){}
				for i, key := range idempotencyMessageTestKeys(c.keyed) {
					requests = append(requests, func() {
						answers[i] = fixture.serveKeyed(ctx, "/auth/login-with-password", "", key, body)
					})
				}
				if c.verified {
					// a session is started by one Redis script that checks the
					// cap and adds it
					idempotencyMessageTestRunAtOnce(t, requests)
				} else {
					// each copy's verification code, as it is written
					idempotencyMessageTestRunTogetherAtInsert(t, ctx, "user_auth_verify", requests)
				}

				tokens := map[string]bool{}
				for _, answer := range answers {
					var result idempotencyMessageTestLogin
					idempotencyMessageTestDecode(t, answer, &result)
					switch {
					case answer.Code != http.StatusOK:
						t.Fatalf("keyed %t, verified %t: a copy answered %d %s", c.keyed, c.verified, answer.Code, answer.Body.String())
					case c.verified && (result.Network == nil || result.Network.ByJwt == nil):
						t.Fatalf("keyed %t: a copy started no session: %s", c.keyed, answer.Body.String())
					case c.verified:
						tokens[*result.Network.ByJwt] = true
					case result.VerificationRequired == nil || result.VerificationRequired.SendError != nil:
						t.Fatalf("keyed %t: a copy sent no verification code: %s", c.keyed, answer.Body.String())
					}
				}
				if c.verified {
					if after := idempotencyMessageTestLiveSessions(ctx, fixture.networkId); after != before+2 || len(tokens) != 2 {
						t.Fatalf("keyed %t: two sign-ins sent together started %d sessions with %d tokens, want two of each", c.keyed, after-before, len(tokens))
					}
					return
				}
				sent := messages.sent()
				if len(sent) != 2 {
					t.Fatalf("keyed %t: two sign-ins sent together mailed %d verification codes, want two", c.keyed, len(sent))
				}
				if live := idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_verify WHERE user_id = $1 AND NOT used`, fixture.userId); live != 1 {
					t.Fatalf("keyed %t: two sign-ins sent together left %d live verification codes, want one", c.keyed, live)
				}
				// every message carries the one live code
				mailedLive := 0
				for _, message := range sent {
					template := message.template.(*controller.AuthVerifyTemplate)
					mailedLive += idempotencyTestCount(ctx, `SELECT count(*) FROM user_auth_verify WHERE user_id = $1 AND verify_code = $2 AND NOT used`, fixture.userId, template.VerifyCode)
				}
				if mailedLive != len(sent) {
					t.Fatalf("keyed %t: %d of the %d mailed verification codes are live, want each the live code", c.keyed, mailedLive, len(sent))
				}
			}()
		}
	})
}

// Two copies of one email change sent together, under two keys or none, with
// room in the account's day for one change: one change starts, mails its two
// codes and owes one notice, and the other is refused. The later copy used to
// wait for the earlier's lock on the email sign-in and then count the day's
// changes as they were before the earlier spent one, so both started.
func TestEmailChangesSentTogetherKeepTheDayBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := model.DefaultEmailChangeSettings()
		for _, keyed := range []bool{true, false} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				idempotencyMessageTestSpend(ctx, fixture.userId, model.AccountActionEmailChangeRequest, settings.RequestLimit-1)
				messages := &idempotencyMessageTestSender{}
				defer idempotencyMessageTestSendWith(messages)()
				newEmail := fmt.Sprintf("changed-%s@example.com", server.NewId())
				body := map[string]any{"new_email": newEmail}
				answers := make([]*httptest.ResponseRecorder, 2)
				requests := []func(){}
				for i, key := range idempotencyMessageTestKeys(keyed) {
					requests = append(requests, func() {
						answers[i] = fixture.serveKeyed(ctx, "/auth/email-change", fixture.root(), key, body)
					})
				}
				// each copy's budget spend, as it is written
				idempotencyMessageTestRunTogetherAtInsert(t, ctx, "network_user_action_attempt", requests)

				startedCount := 0
				for _, answer := range answers {
					var result idempotencyMessageTestEmailChange
					idempotencyMessageTestDecode(t, answer, &result)
					switch {
					case answer.Code != http.StatusOK:
						t.Fatalf("keyed %t: a copy answered %d %s", keyed, answer.Code, answer.Body.String())
					case result.Error == nil && result.NewEmail == newEmail:
						startedCount += 1
					case result.Error != nil && result.Error.Code == controller.AuthEmailChangeErrorCodeRateLimited:
					default:
						t.Fatalf("keyed %t: a copy answered %s", keyed, answer.Body.String())
					}
				}
				if startedCount != 1 {
					t.Fatalf("keyed %t: two copies sent together with room for one change started %d", keyed, startedCount)
				}
				if spent := idempotencyMessageTestAttempts(ctx, fixture.userId, model.AccountActionEmailChangeRequest); spent != settings.RequestLimit {
					t.Fatalf("keyed %t: the account spent %d changes of a day's %d", keyed, spent, settings.RequestLimit)
				}
				if sent := len(messages.sent()); sent != 2 {
					t.Fatalf("keyed %t: two copies sent together mailed %d codes, want the one change's two", keyed, sent)
				}
				if notices := idempotencyMessageTestSignInNotices(ctx, fixture.networkId); notices != 1 {
					t.Fatalf("keyed %t: two copies sent together owed %d notices, want the one change's", keyed, notices)
				}
			}()
		}
	})
}

// A message sender whose first send waits for a later send and then fails, as
// a send that timed out does; every later send is kept and succeeds.
type idempotencyMessageTestLateFailure struct {
	idempotencyMessageTestSender
	firstEntered chan struct{}
	laterSent    chan struct{}

	countLock sync.Mutex
	sendCount int
}

func newIdempotencyMessageTestLateFailure() *idempotencyMessageTestLateFailure {
	return &idempotencyMessageTestLateFailure{
		firstEntered: make(chan struct{}),
		laterSent:    make(chan struct{}),
	}
}

func (self *idempotencyMessageTestLateFailure) SendAccountMessageTemplate(userAuth string, template controller.Template, sendOpts ...any) error {
	sendIndex := func() int {
		self.countLock.Lock()
		defer self.countLock.Unlock()
		self.sendCount += 1
		return self.sendCount
	}()
	switch sendIndex {
	case 1:
		close(self.firstEntered)
		select {
		case <-self.laterSent:
		case <-time.After(time.Minute):
		}
		return idempotencyMessageTestTimedOut
	case 2:
		close(self.laterSent)
	}
	return self.idempotencyMessageTestSender.SendAccountMessageTemplate(userAuth, template, sendOpts...)
}

// Of two copies of one email change, under two keys or none, the later starts
// while the earlier is still sending its first code, whose send then times
// out. The earlier is answered send_failed and ends its own change, which the
// later already replaced; the later's change stays, and its codes complete
// it. The earlier used to end whatever change was waiting, the later's, so
// the later was answered with codes that no longer worked.
func TestEmailChangeFailedSendEndsOnlyItsOwnChange(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, keyed := range []bool{true, false} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				messages := newIdempotencyMessageTestLateFailure()
				defer idempotencyMessageTestSendWith(messages)()
				newEmail := fmt.Sprintf("changed-%s@example.com", server.NewId())
				body := map[string]any{"new_email": newEmail}
				keys := idempotencyMessageTestKeys(keyed)

				earlier := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					earlier <- fixture.serveKeyed(ctx, "/auth/email-change", fixture.root(), keys[0], body)
				}()
				select {
				case <-messages.firstEntered:
				case <-time.After(time.Minute):
					t.Fatalf("keyed %t: the earlier copy never sent its first code", keyed)
				}
				later := fixture.serveKeyed(ctx, "/auth/email-change", fixture.root(), keys[1], body)
				earlierAnswer := <-earlier

				var failed idempotencyMessageTestEmailChange
				idempotencyMessageTestDecode(t, earlierAnswer, &failed)
				if earlierAnswer.Code != http.StatusOK || failed.Error == nil || failed.Error.Code != controller.AuthEmailChangeErrorCodeSendFailed {
					t.Fatalf("keyed %t: the earlier copy was answered %d %s", keyed, earlierAnswer.Code, earlierAnswer.Body.String())
				}
				var started idempotencyMessageTestEmailChange
				idempotencyMessageTestDecode(t, later, &started)
				if later.Code != http.StatusOK || started.Error != nil || started.NewEmail != newEmail {
					t.Fatalf("keyed %t: the later copy was answered %d %s", keyed, later.Code, later.Body.String())
				}
				confirm := map[string]any{}
				for _, message := range messages.sent() {
					template := message.template.(*controller.AuthEmailChangeCodeTemplate)
					if template.Current {
						confirm["current_code"] = template.Code
					} else {
						confirm["new_code"] = template.Code
					}
				}
				var confirmed struct {
					Complete bool                             `json:"complete"`
					Error    *idempotencyMessageTestSendError `json:"error"`
				}
				fixture.call(t, http.MethodPost, "/auth/email-change/confirm", fixture.root(), confirm, http.StatusOK, &confirmed)
				if !confirmed.Complete || confirmed.Error != nil {
					t.Fatalf("keyed %t: the codes of the change answered as started did not complete it (error %+v)", keyed, confirmed.Error)
				}
			}()
		}
	})
}

// Two copies of one payout wallet disconnect code sent together, under two
// keys or none, with room in the account's day for one code: one code is
// mailed, and it disconnects the wallet, and the other copy is refused. Each
// copy used to count the day's codes before either recorded one, so both
// were mailed, past the budget, and the earlier was voided.
func TestWalletDisconnectCodesSentTogetherKeepTheDayBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := model.DefaultStWalletDisconnectSettings()
		for _, keyed := range []bool{true, false} {
			func() {
				fixture := newRouteAccessDbFixture(t, ctx)
				idempotencyMessageTestConnectWallet(t, fixture)
				idempotencyMessageTestSpend(ctx, fixture.userId, model.AccountActionWalletDisconnectCodeSend, settings.CodeSendLimit-1)
				messages := &idempotencyMessageTestSender{}
				defer idempotencyMessageTestSendWith(messages)()
				answers := make([]*httptest.ResponseRecorder, 2)
				requests := []func(){}
				for i, key := range idempotencyMessageTestKeys(keyed) {
					requests = append(requests, func() {
						answers[i] = fixture.serveKeyed(ctx, "/sn/wallet/disconnect-code", fixture.root(), key, map[string]any{})
					})
				}
				// each copy's budget spend, as it is written
				idempotencyMessageTestRunTogetherAtInsert(t, ctx, "network_user_action_attempt", requests)

				sentCount := 0
				for _, answer := range answers {
					var result idempotencyMessageTestDisconnectCode
					idempotencyMessageTestDecode(t, answer, &result)
					switch {
					case answer.Code != http.StatusOK:
						t.Fatalf("keyed %t: a copy answered %d %s", keyed, answer.Code, answer.Body.String())
					case result.Error == nil && len(result.SentTo) == 1:
						sentCount += 1
					case result.Error != nil && result.Error.Code == controller.SnWalletDisconnectErrorCodeRateLimited:
					default:
						t.Fatalf("keyed %t: a copy answered %s", keyed, answer.Body.String())
					}
				}
				sent := messages.sent()
				if sentCount != 1 || len(sent) != 1 {
					t.Fatalf("keyed %t: two copies sent together with room for one code were answered sent %d times and mailed %d codes", keyed, sentCount, len(sent))
				}
				if spent := idempotencyMessageTestAttempts(ctx, fixture.userId, model.AccountActionWalletDisconnectCodeSend); spent != settings.CodeSendLimit {
					t.Fatalf("keyed %t: the account spent %d codes of a day's %d", keyed, spent, settings.CodeSendLimit)
				}
				template := sent[0].template.(*controller.WalletDisconnectCodeTemplate)
				var disconnected struct {
					Disconnected bool                             `json:"disconnected"`
					Error        *idempotencyMessageTestSendError `json:"error"`
				}
				fixture.call(t, http.MethodPost, "/sn/wallet/disconnect", fixture.root(), map[string]any{"code": template.Code}, http.StatusOK, &disconnected)
				if !disconnected.Disconnected {
					t.Fatalf("keyed %t: the mailed code did not disconnect the wallet (error %+v)", keyed, disconnected.Error)
				}
			}()
		}
	})
}

// Two copies of one auth code request sent together, under two keys or none,
// by a network one code short of its active codes: one code is minted, and
// the other copy is refused at the limit. Each copy used to count the
// network's active codes before either minted one, so both were minted, past
// the limit.
func TestAuthCodeCreatesSentTogetherKeepTheActiveCodeLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, keyed := range []bool{true, false} {
			fixture := newRouteAccessDbFixture(t, ctx)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO auth_code (auth_code_id, network_id, user_id, auth_code, create_time, end_time, uses, remaining_uses)
						SELECT gen_random_uuid(), $1, $2, $3::text || n::text, now(), now() + interval '1 hour', 1, 1
						FROM generate_series(1, $4::int) AS n
					`,
					fixture.networkId,
					fixture.userId,
					fmt.Sprintf("synthetic-%s-", fixture.networkId),
					model.ActiveAuthCodeLimitPerNetwork-1,
				))
			})
			body := map[string]any{"uses": 1, "duration_minutes": 5}
			answers := make([]*httptest.ResponseRecorder, 2)
			requests := []func(){}
			for i, key := range idempotencyMessageTestKeys(keyed) {
				requests = append(requests, func() {
					answers[i] = fixture.serveKeyed(ctx, "/auth/code-create", fixture.root(), key, body)
				})
			}
			// each copy's code, as it is written
			idempotencyMessageTestRunTogetherAtInsert(t, ctx, "auth_code", requests)

			mintedCount := 0
			for _, answer := range answers {
				var result model.AuthCodeCreateResult
				idempotencyMessageTestDecode(t, answer, &result)
				switch {
				case answer.Code != http.StatusOK:
					t.Fatalf("keyed %t: a copy answered %d %s", keyed, answer.Code, answer.Body.String())
				case result.Error == nil && result.AuthCode != "":
					mintedCount += 1
				case result.Error != nil && result.Error.AuthCodeLimitExceeded:
				default:
					t.Fatalf("keyed %t: a copy answered %s", keyed, answer.Body.String())
				}
			}
			active := idempotencyTestCount(ctx, `SELECT count(*) FROM auth_code WHERE network_id = $1 AND active`, fixture.networkId)
			if mintedCount != 1 || active != model.ActiveAuthCodeLimitPerNetwork {
				t.Fatalf("keyed %t: two copies sent together one code short of the limit minted %d, and the network has %d active codes of %d", keyed, mintedCount, active, model.ActiveAuthCodeLimitPerNetwork)
			}
		}
	})
}

// Two copies of one contact-sales form sent together, under two keys or none,
// are two leads: each is stored, posted, and answered with its own id.
func TestContactSalesSentTogetherStoreTwoLeads(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer idempotencyMessageTestNoSalesWebhook()()
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		for _, keyed := range []bool{true, false} {
			email := fmt.Sprintf("lead-%s@example.com", server.NewId())
			body := map[string]any{
				"name":                           "Synthetic Lead",
				"email":                          email,
				"company":                        "Synthetic Company",
				"monthly_active_users":           5000,
				"monthly_data_budget_byte_count": 10_000_000_000_000,
				"message":                        "A synthetic use case.",
			}
			answers := make([]*httptest.ResponseRecorder, 2)
			requests := []func(){}
			for i, key := range idempotencyMessageTestKeys(keyed) {
				requests = append(requests, func() {
					answers[i] = fixture.serveKeyed(ctx, "/services/contact-sales", "", key, body)
				})
			}
			// each copy's lead, as it is stored
			idempotencyMessageTestRunTogetherAtInsert(t, ctx, "services_lead", requests)

			ids := map[server.Id]bool{}
			for _, answer := range answers {
				var result idempotencyMessageTestFormAnswer
				idempotencyMessageTestDecode(t, answer, &result)
				if answer.Code != http.StatusOK || result.Error != nil || result.RequestId == nil {
					t.Fatalf("keyed %t: a copy answered %d %s", keyed, answer.Code, answer.Body.String())
				}
				ids[*result.RequestId] = true
			}
			if leads := idempotencyTestCount(ctx, `SELECT count(*) FROM services_lead WHERE email = $1`, email); leads != 2 || len(ids) != 2 {
				t.Fatalf("keyed %t: two copies sent together stored %d leads under %d ids, want two of each", keyed, leads, len(ids))
			}
		}
	})
}

// Two copies of one Friends of the Network application sent together, under
// two keys or none, are two applications: each is posted and answered with
// its own id. Nothing of an application is stored, and the rate limit that
// counts them is one Redis script, so they run at once without a lock.
func TestFriendsApplySentTogetherPostTwoApplications(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer idempotencyMessageTestNoSalesWebhook()()
		fixture := newRouteAccessDbFixture(t, t.Context())
		for _, keyed := range []bool{true, false} {
			before := idempotencyMessageTestCounter(t, "urnetwork_friends_apply_total", "result", "accepted")
			body := map[string]any{
				"name":            "Synthetic Volunteer",
				"email":           fmt.Sprintf("volunteer-%s@example.com", server.NewId()),
				"country_code":    "DE",
				"connection_type": "wifi",
				"consent":         true,
			}
			answers := make([]*httptest.ResponseRecorder, 2)
			requests := []func(){}
			for i, key := range idempotencyMessageTestKeys(keyed) {
				requests = append(requests, func() {
					answers[i] = fixture.serveKeyed(fixture.ctx, "/friends/apply", "", key, body)
				})
			}
			idempotencyMessageTestRunAtOnce(t, requests)

			ids := map[server.Id]bool{}
			for _, answer := range answers {
				var result idempotencyMessageTestFormAnswer
				idempotencyMessageTestDecode(t, answer, &result)
				if answer.Code != http.StatusOK || result.Error != nil || result.RequestId == nil {
					t.Fatalf("keyed %t: a copy answered %d %s", keyed, answer.Code, answer.Body.String())
				}
				ids[*result.RequestId] = true
			}
			if after := idempotencyMessageTestCounter(t, "urnetwork_friends_apply_total", "result", "accepted"); after != before+2 || len(ids) != 2 {
				t.Fatalf("keyed %t: two copies sent together posted %v applications under %d ids, want two of each", keyed, after-before, len(ids))
			}
		}
	})
}

// Two copies of one feedback sent together, under two keys or none, are two
// feedbacks, each stored and answered with its own id.
func TestFeedbackSentTogetherStoresTwoFeedbacks(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, keyed := range []bool{true, false} {
			fixture := newRouteAccessDbFixture(t, ctx)
			body := map[string]any{
				"uses":       map[string]any{"personal": true},
				"needs":      map[string]any{"private": true, "other": "synthetic"},
				"star_count": 5,
			}
			answers := make([]*httptest.ResponseRecorder, 2)
			requests := []func(){}
			for i, key := range idempotencyMessageTestKeys(keyed) {
				requests = append(requests, func() {
					answers[i] = fixture.serveKeyed(ctx, "/feedback/send-feedback", fixture.root(), key, body)
				})
			}
			// each copy's feedback, as it is stored
			idempotencyMessageTestRunTogetherAtInsert(t, ctx, "account_feedback", requests)

			ids := map[server.Id]bool{}
			for _, answer := range answers {
				var result struct {
					FeedbackId *server.Id `json:"feedback_id"`
				}
				idempotencyMessageTestDecode(t, answer, &result)
				if answer.Code != http.StatusOK || result.FeedbackId == nil {
					t.Fatalf("keyed %t: a copy answered %d %s", keyed, answer.Code, answer.Body.String())
				}
				ids[*result.FeedbackId] = true
			}
			if stored := idempotencyTestCount(ctx, `SELECT count(*) FROM account_feedback WHERE network_id = $1`, fixture.networkId); stored != 2 || len(ids) != 2 {
				t.Fatalf("keyed %t: two copies sent together stored %d feedbacks under %d ids, want two of each", keyed, stored, len(ids))
			}
		}
	})
}
