package api

// Integrity lives in the model, not the key: two identical requests sent
// together, under different keys or none, leave every invariant intact. Each
// test parks the copies where they wait on a lock the test holds, directly or
// behind another copy, so neither has seen the other's write when the lock
// ends: a check-then-insert that both copies can pass then shows its
// duplicate. These go through the real router and build against the server
// before the change, where the ones whose model a duplicate broke fail.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

// Runs requests together. hold takes, in a transaction of the test's own, the
// lock every request meets on its way to its write. Once every request waits,
// on that lock or behind another waiting request, the transaction ends and
// the requests finish; they are joined before this returns.
func groupDTestRunTogether(t testing.TB, ctx context.Context, hold func(tx pgx.Tx), requests []func()) {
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
		parkedCount := groupDTestParkedCount(waitCtx, holdTx, holderPid)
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

// How many backends wait on a lock the holder (holderPid) holds, directly or
// behind another waiting backend.
func groupDTestParkedCount(ctx context.Context, holdTx pgx.Tx, holderPid int32) int {
	var parkedCount int
	server.Raise(holdTx.QueryRow(ctx, `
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
	return parkedCount
}

// Runs first until it waits on the lock hold takes, holding its idempotency
// key, and then repeat, a copy of first under the same key. The hold ends
// once repeat finds the key held by first (its onPending), or, on a server
// without the key's record, once repeat waits on the lock too. Both are
// joined before this returns.
func groupDTestRunCopyInFlight(t testing.TB, ctx context.Context, hold func(tx pgx.Tx), first func(), repeat func(onPending func())) {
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

	finished := make(chan any, 2)
	run := func(request func()) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			finished <- server.HandleError(request)
		}()
	}
	// until count requests wait on the held lock, or done closes
	waitParked := func(count int, done <-chan struct{}) {
		for groupDTestParkedCount(waitCtx, holdTx, holderPid) != count {
			select {
			case <-done:
				return
			case recovered := <-finished:
				t.Fatalf("a request finished before the hold ended: %v", recovered)
			case <-waitCtx.Done():
				t.Fatalf("fewer than %d requests waited on the held lock: %v", count, waitCtx.Err())
			case <-time.After(time.Millisecond):
			}
		}
	}
	run(first)
	waitParked(1, nil)
	pending := make(chan struct{})
	run(func() {
		repeat(sync.OnceFunc(func() { close(pending) }))
	})
	waitParked(2, pending)
	server.Raise(holdTx.Rollback(waitCtx))
	workers.Wait()
	for range 2 {
		if recovered := <-finished; recovered != nil {
			t.Fatalf("a request failed: %v", recovered)
		}
	}
}

// Makes every insert into table wait, before it writes, on the advisory lock
// that groupDTestHoldInserts holds. Returns its removal.
func groupDTestPauseInserts(t testing.TB, ctx context.Context, table string) func() {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			CREATE OR REPLACE FUNCTION synthetic_group_d_pause_insert() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				PERFORM pg_advisory_xact_lock(1, 2);
				RETURN NEW;
			END;
			$$
		`))
		server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(
			`CREATE TRIGGER synthetic_group_d_pause_insert BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION synthetic_group_d_pause_insert()`,
			table,
		)))
	})
	return func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`DROP TRIGGER synthetic_group_d_pause_insert ON %s`, table)))
		})
	}
}

func groupDTestHoldInserts(ctx context.Context) func(tx pgx.Tx) {
	return func(tx pgx.Tx) {
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1, 2)`))
	}
}

// Two batches of connect.first and a widget event sent at once: the resend of
// one batch (the same ids), two installs of one network (two ids each), and
// an older app's (no ids). The network has one connect.first every time: the
// check that it had none ran before the batch's insert, so both copies passed
// it and both stored one. The widget event is one event under one id, and two
// events otherwise, the second effect of a second event.
func TestClientEventsSentTogetherStoreConnectFirstOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, c := range []struct {
			ids         string
			widgetCount int
		}{
			{ids: "the same ids", widgetCount: 1},
			{ids: "other ids", widgetCount: 2},
			{ids: "no ids", widgetCount: 2},
		} {
			fixture := newRouteAccessDbFixture(t, ctx)
			_, clientToken := fixture.mintClient(t, fixture.root(), nil)
			batch := func() map[string]any {
				first := map[string]any{"name": model.EventConnectFirst, "platform": "android"}
				widget := groupDTestClientEvent(server.NewId(), "small")
				if c.ids == "no ids" {
					delete(widget, "event_id")
				} else {
					first["event_id"] = server.NewId()
				}
				return map[string]any{"events": []any{first, widget}}
			}
			batches := []map[string]any{batch(), batch()}
			if c.ids == "the same ids" {
				batches[1] = batches[0]
			}
			answers := make([]*httptest.ResponseRecorder, len(batches))
			requests := []func(){}
			for i, body := range batches {
				requests = append(requests, func() {
					answers[i] = fixture.serve(http.MethodPost, "/client/events", "Bearer "+clientToken, body)
				})
			}
			unpause := groupDTestPauseInserts(t, ctx, "network_onboarding_event")
			groupDTestRunTogether(t, ctx, groupDTestHoldInserts(ctx), requests)
			unpause()

			for _, answer := range answers {
				var result controller.ClientEventsSendResult
				if answer.Code != http.StatusOK || json.Unmarshal(answer.Body.Bytes(), &result) != nil || result.Accepted != 2 || len(result.Rejected) != 0 {
					t.Fatalf("%s: a copy answered %d %s, want both events accepted", c.ids, answer.Code, answer.Body.String())
				}
			}
			if count := groupDTestEventCount(ctx, fixture.networkId, model.EventConnectFirst); count != 1 {
				t.Fatalf("%s: two batches of connect.first sent together stored %d, want 1", c.ids, count)
			}
			if count := groupDTestEventCount(ctx, fixture.networkId, model.EventWidgetAdded); count != c.widgetCount {
				t.Fatalf("%s: two batches of a widget event sent together stored %d, want %d", c.ids, count, c.widgetCount)
			}
		}
	})
}

// A Brevo delivery event posted twice at once (Brevo's redelivery overtook
// its first post) is stored once.
func TestBrevoWebhookDeliveriesSentTogetherStoreOneEvent(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(server.Vault.PushSimpleResource("brevo.yml", []byte("brevo:\n  webhook_bearers:\n    - synthetic-brevo-user\n")))
		fixture := newRouteAccessDbFixture(t, ctx)
		messageId := "<synthetic-" + server.NewId().String() + "@example.com>"
		server.Tx(ctx, func(tx server.PgTx) {
			model.AddNetworkOnboardingEmailInTx(tx, ctx, &model.NetworkOnboardingEmail{
				MessageId: messageId,
				NetworkId: fixture.networkId,
				Step:      onboarding.StepE1,
				Template:  onboarding.TemplateE1Connect,
				Variant:   onboarding.VariantDefault,
				Locale:    "en",
				SentAt:    server.NowUtc(),
			})
		})
		body := groupDTestBrevoEvent(messageId, "opened", server.NowUtc().Unix())
		codes := make([]int, 2)
		requests := []func(){}
		for i := range codes {
			requests = append(requests, func() {
				r := httptest.NewRequest(http.MethodPost, "/updates/brevo", strings.NewReader(body)).WithContext(ctx)
				r.RemoteAddr = "198.51.100.43:4000"
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", "Bearer synthetic-brevo-user")
				w := httptest.NewRecorder()
				fixture.router.ServeHTTP(w, r)
				codes[i] = w.Code
			})
		}
		unpause := groupDTestPauseInserts(t, ctx, "network_onboarding_event")
		groupDTestRunTogether(t, ctx, groupDTestHoldInserts(ctx), requests)
		unpause()

		if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
			t.Fatalf("the webhook answered %v", codes)
		}
		if count := model.CountOnboardingEvents(ctx, fixture.networkId, model.EventEmailOpened); count != 1 {
			t.Fatalf("one open posted twice at once counted %d opens, want 1", count)
		}
	})
}

// Two copies of one log upload at once (the app's retry overtook its device
// process's upload): both are answered as uploaded, under the network's one
// row for the bucket. The second copy used to meet the first's bucket and be
// answered rate limited.
func TestLogUploadsSentTogetherAreAnsweredAsUploaded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		feedbackId, upload := groupDTestLogUpload(t, fixture)
		zip := strings.Repeat("synthetic log zip ", 64)
		answers := make([]*httptest.ResponseRecorder, 2)
		requests := []func(){}
		for i := range answers {
			requests = append(requests, func() {
				answers[i] = upload(strings.NewReader(zip))
			})
		}
		unpause := groupDTestPauseInserts(t, ctx, "feedback_log_upload")
		groupDTestRunTogether(t, ctx, groupDTestHoldInserts(ctx), requests)
		unpause()

		for _, answer := range answers {
			if answer.Code != http.StatusOK || strings.TrimSpace(answer.Body.String()) != "{}" {
				t.Fatalf("a copy of the upload was answered %d %q, want it uploaded", answer.Code, answer.Body.String())
			}
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM feedback_log_upload WHERE network_id = $1`, fixture.networkId); count != 1 {
			t.Fatalf("two copies of one upload wrote %d rows, want the bucket's one", count)
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM feedback_log_upload WHERE feedback_id = $1 AND complete`, feedbackId); count != 1 {
			t.Fatalf("the feedback has %d finished uploads, want 1", count)
		}
	})
}

// Two copies of one rename at once spend one attempt of the day's budget: the
// later finds the name set. Each copy used to spend one before either wrote.
func TestNetworkRenamesSentTogetherSpendOneAttempt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		name := "change-together-" + strings.ReplaceAll(server.NewId().String(), "-", "")[20:]
		answers := make([]*httptest.ResponseRecorder, 2)
		requests := []func(){}
		for i := range answers {
			requests = append(requests, func() {
				answers[i] = fixture.serve(http.MethodPost, "/account/change-name", fixture.root(), map[string]any{"network_name": name})
			})
		}
		// the network's row, as a rename's write meets it
		groupDTestRunTogether(t, ctx, func(tx pgx.Tx) {
			server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network WHERE network_id = $1 FOR UPDATE`, fixture.networkId))
		}, requests)

		for _, answer := range answers {
			if answer.Code != http.StatusOK || !strings.Contains(answer.Body.String(), name) || strings.Contains(answer.Body.String(), `"error"`) {
				t.Fatalf("a copy of the rename was answered %d %s", answer.Code, answer.Body.String())
			}
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`, fixture.userId, model.AccountActionChangeNetworkName); count != 1 {
			t.Fatalf("two copies of one rename spent %d attempts, want 1", count)
		}
	})
}

// Three renames to three names at once, a second operation each (no key
// makes them one), keep the day's budget of two: two are set and spend an
// attempt each, and the third is refused. Each used to count the attempts
// before any recorded one, so all three passed the budget.
func TestNetworkRenamesToOtherNamesSentTogetherKeepTheDayBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[20:]
		names := []string{"budget-a-" + suffix, "budget-b-" + suffix, "budget-c-" + suffix}
		answers := make([]*controller.ChangeNetworkNameResult, len(names))
		requests := []func(){}
		for i, name := range names {
			requests = append(requests, func() {
				answer := fixture.serve(http.MethodPost, "/account/change-name", fixture.root(), map[string]any{"network_name": name})
				answers[i] = &controller.ChangeNetworkNameResult{}
				if answer.Code != http.StatusOK || json.Unmarshal(answer.Body.Bytes(), answers[i]) != nil {
					panic(fmt.Errorf("the rename to %s was answered %d %s", name, answer.Code, answer.Body.String()))
				}
			})
		}
		// every attempt's record, as each rename spends one
		unpause := groupDTestPauseInserts(t, ctx, "network_user_action_attempt")
		groupDTestRunTogether(t, ctx, groupDTestHoldInserts(ctx), requests)
		unpause()

		set := []string{}
		for i, answer := range answers {
			if answer.Error == nil {
				set = append(set, names[i])
			}
		}
		if len(set) != model.AccountActionChangeNetworkNameDailyLimit {
			t.Fatalf("three renames sent together set %q, want %d of them", set, model.AccountActionChangeNetworkNameDailyLimit)
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`, fixture.userId, model.AccountActionChangeNetworkName); count != model.AccountActionChangeNetworkNameDailyLimit {
			t.Fatalf("three renames sent together spent %d attempts of a budget of %d", count, model.AccountActionChangeNetworkNameDailyLimit)
		}
		var networkName string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT network_name FROM network WHERE network_id = $1`, fixture.networkId).Scan(&networkName))
		})
		if !slices.Contains(set, networkName) {
			t.Fatalf("the network is named %s, none of the renames answered as set %q", networkName, set)
		}
	})
}

// Clicks of one offer email's button sent at once by an App Store reader: two
// copies of one click (its id), two clicks (two ids) and an older page's
// (no ids). The copies write the click once, and each click is written; every
// answer opens the network's one App Store code, which only one of them drew
// (model.AssignOnboardingOfferAppleCode holds the network's lock).
func TestOnboardingClicksSentTogetherDrawOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		// one code for each network; an id's last digits differ between ids
		// made in one millisecond, its first ones do not
		codes := []*model.AppleOfferCode{}
		for range 3 {
			codes = append(codes, &model.AppleOfferCode{
				Code:      strings.ToUpper(strings.ReplaceAll(server.NewId().String(), "-", ""))[14:],
				ExpiresAt: now.Add(7 * 24 * time.Hour),
			})
		}
		if added, err := model.LoadAppleOfferCodePool(ctx, codes); err != nil || added != len(codes) {
			t.Fatal("the code pool was not loaded", added, err)
		}
		for _, c := range []struct {
			ids          string
			clickedCount int
		}{
			{ids: "one id", clickedCount: 1},
			{ids: "two ids", clickedCount: 2},
			{ids: "no ids", clickedCount: 2},
		} {
			fixture := newRouteAccessDbFixture(t, ctx)
			sendAt := now.Add(time.Hour)
			if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
				NetworkId:  fixture.networkId,
				CreatedAt:  now.Add(-7 * 24 * time.Hour),
				Email:      true,
				TimeZone:   "UTC",
				Platform:   "ios",
				Path:       onboarding.PathB,
				NextStep:   onboarding.StepE5,
				NextSendAt: &sendAt,
			}) {
				t.Fatalf("%s: the onboarding row was not created", c.ids)
			}
			if _, _, err := model.IssueOnboardingOffer(ctx, &model.IssueOnboardingOfferArgs{
				NetworkId:  fixture.networkId,
				IssuedBy:   model.OnboardingOfferIssuedByEmail,
				Surface:    model.OnboardingOfferSurfaceEmailLink,
				Tier:       "standard",
				PercentOff: 25,
				MonthsFree: 3,
				Validity:   5 * 24 * time.Hour,
			}); err != nil {
				t.Fatal(err)
			}
			token, err := onboarding.NewToken(&onboarding.TokenClaims{
				NetworkId: fixture.networkId,
				Step:      onboarding.TemplateE4bOffer,
				FlowStep:  onboarding.StepE4,
				ExpiresAt: now.Add(30 * 24 * time.Hour).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			click := func() map[string]any {
				return map[string]any{"token": token, "click_id": server.NewId()}
			}
			clicks := []map[string]any{click(), click()}
			switch c.ids {
			case "one id":
				clicks[1] = clicks[0]
			case "no ids":
				for _, body := range clicks {
					delete(body, "click_id")
				}
			}
			answers := make([]*httptest.ResponseRecorder, len(clicks))
			requests := []func(){}
			for i, body := range clicks {
				requests = append(requests, func() {
					answers[i] = fixture.serve(http.MethodPost, "/onboarding/click", "", body)
				})
			}
			unpause := groupDTestPauseInserts(t, ctx, "network_onboarding_event")
			groupDTestRunTogether(t, ctx, groupDTestHoldInserts(ctx), requests)
			unpause()

			openUrls := []string{}
			for _, answer := range answers {
				var result controller.OnboardingClickResult
				if answer.Code != http.StatusOK || json.Unmarshal(answer.Body.Bytes(), &result) != nil || !result.Ok {
					t.Fatalf("%s: a click was answered %d %s", c.ids, answer.Code, answer.Body.String())
				}
				openUrls = append(openUrls, result.OpenUrl)
			}
			if openUrls[0] == "" || openUrls[1] != openUrls[0] {
				t.Fatalf("%s: the clicks opened %q, want the network's one code twice", c.ids, openUrls)
			}
			if count := groupDTestCount(ctx, `SELECT count(*) FROM network_onboarding_apple_offer_code WHERE network_id = $1`, fixture.networkId); count != 1 {
				t.Fatalf("%s: clicks sent together drew %d codes, want 1", c.ids, count)
			}
			if count := groupDTestEventCount(ctx, fixture.networkId, model.EventLandingClicked); count != c.clickedCount {
				t.Fatalf("%s: clicks sent together wrote %d landing clicks, want %d", c.ids, count, c.clickedCount)
			}
		}
	})
}

// Two copies of one bulk removal at once, under two keys or none, keep the
// deployment's hourly budget: the buckets' reservations never pass it. Both
// used to read the room left in the hour and both take it.
func TestRemoveClientsSentTogetherKeepTheHourlyBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, keyed := range []bool{true, false} {
			fixture := newRouteAccessDbFixture(t, ctx)
			firstClientId, _ := fixture.mintClient(t, fixture.root(), nil)
			secondClientId, _ := fixture.mintClient(t, fixture.root(), nil)
			// the hour has room for one copy's two clients, and no more
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM bulk_client_removal_quota`))
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO bulk_client_removal_quota (bulk_client_removal_quota_id, network_id, client_count, bucket_start, create_time)
						VALUES ($1, $2, $3, $4, $5)
					`,
					server.NewId(),
					server.NewId(),
					model.MaxBulkClientRemovalsPerBucket-2,
					server.NowUtc().Truncate(model.BulkClientRemovalBucketDuration),
					server.NowUtc(),
				))
			})
			answers := make([]*httptest.ResponseRecorder, 2)
			requests := []func(){}
			for i := range answers {
				requests = append(requests, func() {
					r := httptest.NewRequest(http.MethodPost, "/network/remove-clients", strings.NewReader(
						fmt.Sprintf(`{"client_ids":[%q,%q]}`, firstClientId, secondClientId),
					)).WithContext(ctx)
					r.RemoteAddr = "198.51.100.42:4000"
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("Authorization", fixture.root())
					if keyed {
						r.Header.Set(groupDTestKeyHeader, server.NewId().String())
					}
					w := httptest.NewRecorder()
					fixture.router.ServeHTTP(w, r)
					answers[i] = w
				})
			}
			unpause := groupDTestPauseInserts(t, ctx, "bulk_client_removal_quota")
			groupDTestRunTogether(t, ctx, groupDTestHoldInserts(ctx), requests)
			unpause()

			for _, answer := range answers {
				if answer.Code != http.StatusOK {
					t.Fatalf("keyed %t: a copy answered %d %s", keyed, answer.Code, answer.Body.String())
				}
			}
			if used := groupDTestCount(ctx, `SELECT COALESCE(MAX(used), 0) FROM (SELECT SUM(client_count) AS used FROM bulk_client_removal_quota GROUP BY bucket_start) buckets`); model.MaxBulkClientRemovalsPerBucket < used {
				t.Fatalf("keyed %t: two copies of one removal reserved %d of an hour's budget of %d", keyed, used, model.MaxBulkClientRemovalsPerBucket)
			}
		}
	})
}
