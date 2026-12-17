package api

// The analytics and reporting POSTs (group D of the idempotency rollout). A
// POST whose answer is lost is sent again: connect's transport resends it on
// another route, the sdk's event queue sends a batch again (after a restart
// too, and joined by new events), Brevo posts a webhook event again, and an
// app retries a log upload from its other process. Every copy ran, and each
// added what the first had added. These go through the real router and use
// only the routes and the database, so they also build against the server
// before the change, where they fail.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
)

func groupDTestCount(ctx context.Context, sql string, args ...any) int {
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return count
}

// The network's events of name.
func groupDTestEventCount(ctx context.Context, networkId server.Id, name string) int {
	return groupDTestCount(ctx, `SELECT count(*) FROM network_onboarding_event WHERE network_id = $1 AND name = $2`, networkId, name)
}

// A client event the server's schema takes, named eventId.
func groupDTestClientEvent(eventId server.Id, kind string) map[string]any {
	return map[string]any{
		"event_id": eventId,
		"name":     model.EventWidgetAdded,
		"platform": "android",
		"props":    map[string]any{"kind": kind},
	}
}

// The root cause for the event queue: a batch whose answer was lost is sent
// again, and then again with a new event in it, as the sdk's queue does at its
// next flush. Each event is stored once, under the id it carries, and each
// send is answered as accepting all of its events.
func TestClientEventsResentStoresEachEventOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		_, clientToken := fixture.mintClient(t, fixture.root(), nil)
		client := "Bearer " + clientToken
		first := groupDTestClientEvent(server.NewId(), "small")
		second := groupDTestClientEvent(server.NewId(), "medium")
		third := groupDTestClientEvent(server.NewId(), "large")

		for _, send := range []struct {
			name   string
			events []any
		}{
			{name: "the first send, whose answer is lost", events: []any{first, second}},
			{name: "the transport's resend", events: []any{first, second}},
			{name: "the next flush, with a new event", events: []any{first, second, third}},
		} {
			var result controller.ClientEventsSendResult
			fixture.call(t, http.MethodPost, "/client/events", client, map[string]any{"events": send.events}, http.StatusOK, &result)
			if result.Accepted != len(send.events) || len(result.Rejected) != 0 {
				t.Fatalf("%s: accepted %d rejected %v, want all %d accepted", send.name, result.Accepted, result.Rejected, len(send.events))
			}
		}

		if count := groupDTestEventCount(ctx, fixture.networkId, model.EventWidgetAdded); count != 3 {
			t.Fatalf("three events sent seven times stored %d events, want 3", count)
		}
	})
}

// A welcome-back answer is applied once: the "stopped" answer puts the network
// on the fix list, and once the fix follow-up has been sent, the resend of the
// batch that carried the answer does not put it there again. Before event ids
// it did, and the follow-up was due to be mailed a second time.
func TestClientEventsResentAnswerDoesNotRearmTheFixEmail(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		_, clientToken := fixture.mintClient(t, fixture.root(), nil)
		client := "Bearer " + clientToken
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_reengagement (network_id, stream, started_at) VALUES ($1, $2, $3)`,
				fixture.networkId,
				reengagement.StreamLapsed,
				server.NowUtc().Add(-24*time.Hour),
			))
		})
		batch := map[string]any{"events": []any{map[string]any{
			"event_id": server.NewId(),
			"name":     model.EventReengageReasonSubmitted,
			"platform": "android",
			"props":    map[string]any{"reason": reengagement.ReasonStopped, "surface": "welcome_back"},
		}}}
		fixSentAt := func() *time.Time {
			var at *time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT fix_sent_at FROM network_reengagement WHERE network_id = $1`, fixture.networkId).Scan(&at))
			})
			return at
		}

		fixture.call(t, http.MethodPost, "/client/events", client, batch, http.StatusOK, nil)
		if count := groupDTestCount(ctx, `SELECT count(*) FROM network_reengagement WHERE network_id = $1 AND fix_reason = $2`, fixture.networkId, reengagement.ReasonStopped); count != 1 {
			t.Fatalf("the answer did not put the network on the fix list (%d rows)", count)
		}
		// the fix follow-up goes out
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_reengagement SET fix_sent_at = $2 WHERE network_id = $1`, fixture.networkId, server.NowUtc()))
		})
		// the batch is sent again: its first answer was lost
		fixture.call(t, http.MethodPost, "/client/events", client, batch, http.StatusOK, nil)

		if fixSentAt() == nil {
			t.Fatal("the resent answer put the network on the fix list again: its sent follow-up is due again")
		}
		if count := groupDTestEventCount(ctx, fixture.networkId, model.EventReengageReasonSubmitted); count != 1 {
			t.Fatalf("one answer sent twice stored %d events, want 1", count)
		}
	})
}

// The root cause for the landing click: the click's resend, after its answer
// was lost, writes the click's events once. An onboarding email's click writes
// landing.clicked; a re-engagement keep page's click writes its landing click
// and the keep. Each resend is answered as the click was.
func TestOnboardingClickResentWritesItsEventsOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		now := server.NowUtc()
		for _, c := range []struct {
			step     string
			flowStep string
			names    []string
		}{
			{
				step:     onboarding.TemplateE1Connect,
				flowStep: onboarding.StepE1,
				names:    []string{model.EventLandingClicked},
			},
			{
				step:     onboarding.SlugKeep,
				flowStep: reengagement.StepR3,
				names:    []string{model.EventReengageLandingClicked, model.EventReengageKeep},
			},
		} {
			token, err := onboarding.NewToken(&onboarding.TokenClaims{
				NetworkId: fixture.networkId,
				Step:      c.step,
				FlowStep:  c.flowStep,
				ExpiresAt: now.Add(24 * time.Hour).Unix(),
			})
			if err != nil {
				t.Fatal(err)
			}
			click := map[string]any{"token": token, "click_id": server.NewId()}
			lost := fixture.serve(http.MethodPost, "/onboarding/click", "", click)
			resent := fixture.serve(http.MethodPost, "/onboarding/click", "", click)
			if lost.Code != http.StatusOK || resent.Code != http.StatusOK || resent.Body.String() != lost.Body.String() {
				t.Fatalf("%s: the click answered %d %q, its resend %d %q", c.step, lost.Code, lost.Body.String(), resent.Code, resent.Body.String())
			}
			for _, name := range c.names {
				if count := groupDTestEventCount(ctx, fixture.networkId, name); count != 1 {
					t.Fatalf("%s: a click sent twice wrote %d %s events, want 1", c.step, count, name)
				}
			}
		}
	})
}

// A Brevo delivery event for a campaign send, as Brevo posts it.
func groupDTestBrevoEvent(messageId string, event string, tsEvent int64) string {
	return fmt.Sprintf(`{
  "id": 25290,
  "email": "synthetic@example.com",
  "message-id": %q,
  "date": "2026-11-09 08:03:29",
  "tags": ["onboarding", "e1_connect", "default"],
  "event": %q,
  "ts": %d,
  "ts_event": %d,
  "ts_epoch": %d,
  "link": ""
}`, messageId, event, tsEvent, tsEvent, tsEvent*1000)
}

// The root cause for the Brevo webhook: Brevo posts a delivery event again
// when its post went unanswered, and the redelivery stored the event again.
// The campaign counts the opens of a network's emails. A redelivered open is
// stored once; another open of the same email is a second event.
func TestBrevoWebhookRedeliveryStoresTheEventOnce(t *testing.T) {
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
		post := func(body string) {
			r := httptest.NewRequest(http.MethodPost, "/updates/brevo", strings.NewReader(body)).WithContext(ctx)
			r.RemoteAddr = "198.51.100.43:4000"
			r.Header.Set("Content-Type", "application/json")
			// the transactional webhook's `auth` bearer
			r.Header.Set("Authorization", "Bearer synthetic-brevo-user")
			w := httptest.NewRecorder()
			fixture.router.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("the webhook answered %d: %s", w.Code, w.Body.String())
			}
		}
		openedAt := server.NowUtc().Unix()

		post(groupDTestBrevoEvent(messageId, "opened", openedAt))
		// redelivered: Brevo got no answer to the first post
		post(groupDTestBrevoEvent(messageId, "opened", openedAt))
		if count := model.CountOnboardingEvents(ctx, fixture.networkId, model.EventEmailOpened); count != 1 {
			t.Fatalf("one open posted twice counted %d opens, want 1", count)
		}
		// the reader opens the email again
		post(groupDTestBrevoEvent(messageId, "opened", openedAt+60))
		if count := model.CountOnboardingEvents(ctx, fixture.networkId, model.EventEmailOpened); count != 2 {
			t.Fatalf("two opens counted %d, want 2", count)
		}
	})
}

// A feedback to upload logs for, and a log upload request for it.
func groupDTestLogUpload(t testing.TB, fixture *routeAccessDbFixture) (feedbackId server.Id, upload func(body io.Reader) *httptest.ResponseRecorder) {
	t.Helper()
	var feedback model.FeedbackSendResult
	fixture.call(t, http.MethodPost, "/feedback/send-feedback", fixture.root(), map[string]any{"uses": map[string]any{}, "needs": map[string]any{}, "star_count": 5}, http.StatusOK, &feedback)
	upload = func(body io.Reader) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/log/"+feedback.FeedbackId.String()+"/upload", body).WithContext(fixture.ctx)
		r.RemoteAddr = "198.51.100.42:4000"
		r.Header.Set("Content-Type", "application/zip")
		r.Header.Set("Authorization", fixture.root())
		w := httptest.NewRecorder()
		fixture.router.ServeHTTP(w, r)
		return w
	}
	return feedback.FeedbackId, upload
}

// The root cause for the log upload: an app uploads a feedback's logs again
// when the answer was lost (its device process ended, and the app uploads from
// its own). The retry is answered as the upload was. Before the upload was
// keyed by its feedback, the retry met the rate bucket the upload itself had
// spent and was answered rate limited, as if the logs never arrived.
func TestLogUploadRetriedAfterLostAnswerIsAnsweredAsUploaded(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		feedbackId, upload := groupDTestLogUpload(t, fixture)
		zip := bytes.Repeat([]byte("synthetic log zip "), 64)

		lost := upload(bytes.NewReader(zip))
		retried := upload(bytes.NewReader(zip))

		if lost.Code != http.StatusOK || strings.TrimSpace(lost.Body.String()) != "{}" {
			t.Fatalf("the upload answered %d %q", lost.Code, lost.Body.String())
		}
		if retried.Code != http.StatusOK || retried.Body.String() != lost.Body.String() {
			t.Fatalf("the retry was answered %d %q, not as the upload was (%q)", retried.Code, retried.Body.String(), lost.Body.String())
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM feedback_log_upload WHERE network_id = $1 AND feedback_id = $2`, fixture.networkId, feedbackId); count != 1 {
			t.Fatalf("one feedback's upload sent twice wrote %d upload rows, want 1", count)
		}
	})
}

// A body that is cut off after its first part.
type groupDTestCutOffBody struct {
	part []byte
}

func (self *groupDTestCutOffBody) Read(p []byte) (int, error) {
	if len(self.part) == 0 {
		return 0, errors.New("synthetic connection reset")
	}
	n := copy(p, self.part)
	self.part = self.part[n:]
	return n, nil
}

// An upload cut off on the way does not spend its feedback's rate bucket: the
// app's retry uploads. Before, the cut-off upload held the network's bucket
// and the retry was answered rate limited for the rest of it.
func TestLogUploadCutOffIsRetriedInItsBucket(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		feedbackId, upload := groupDTestLogUpload(t, fixture)
		zip := bytes.Repeat([]byte("synthetic log zip "), 64)

		cutOff := upload(&groupDTestCutOffBody{part: zip[:100]})
		if cutOff.Code == http.StatusOK && strings.TrimSpace(cutOff.Body.String()) == "{}" {
			t.Fatalf("a cut-off upload was answered as uploaded")
		}
		retried := upload(bytes.NewReader(zip))

		if retried.Code != http.StatusOK || strings.TrimSpace(retried.Body.String()) != "{}" {
			t.Fatalf("the retry of a cut-off upload was answered %d %q, want it uploaded", retried.Code, retried.Body.String())
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM feedback_log_upload WHERE network_id = $1 AND feedback_id = $2 AND complete`, fixture.networkId, feedbackId); count != 1 {
			t.Fatalf("the feedback has %d finished uploads, want 1", count)
		}
	})
}

// The root cause for a rename (the budget is two a day, for a claim and for a
// change each): the resend of a rename whose answer was lost is answered as
// the rename was and spends no attempt, so the day's second rename is still
// allowed. Before, the resend spent the second attempt, and the user's next
// rename was refused.
func TestNetworkRenameResentSpendsOneAttempt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[20:]
		for _, path := range []string{"/account/claim-name", "/account/change-name"} {
			rename := func(name string) *controller.ChangeNetworkNameResult {
				result := &controller.ChangeNetworkNameResult{}
				fixture.call(t, http.MethodPost, path, fixture.root(), map[string]any{"network_name": name}, http.StatusOK, result)
				return result
			}
			first := strings.TrimPrefix(path, "/account/") + "a" + suffix
			second := strings.TrimPrefix(path, "/account/") + "b" + suffix

			lost := rename(first)
			resent := rename(first)
			next := rename(second)

			if lost.Error != nil || lost.NetworkName != first {
				t.Fatalf("%s: the rename answered %+v", path, lost)
			}
			if resent.Error != nil || resent.NetworkName != first {
				t.Fatalf("%s: its resend answered %+v, not as the rename was", path, resent)
			}
			if next.Error != nil || next.NetworkName != second {
				t.Fatalf("%s: the day's second rename was refused after a resend: %+v", path, next.Error)
			}
		}
	})
}

// The header the URnetwork clients send an idempotency key in
// (router.UrIdempotencyKeyHeader), named here so the test builds against the
// server without keys.
const groupDTestKeyHeader = "X-UR-Idempotency-Key"

// The root cause for the bulk removal: a resend of a removal whose answer was
// lost reserved its clients' count of the deployment's hourly bulk removal
// budget again, though its clients were removed already. With its key, the
// resend is answered as the removal was, and reserves nothing.
func TestRemoveClientsResentWithKeyReservesTheBudgetOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		firstClientId, _ := fixture.mintClient(t, fixture.root(), nil)
		secondClientId, _ := fixture.mintClient(t, fixture.root(), nil)
		key := server.NewId().String()
		remove := func() *httptest.ResponseRecorder {
			body, err := json.Marshal(map[string]any{"client_ids": []server.Id{firstClientId, secondClientId}})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/network/remove-clients", bytes.NewReader(body)).WithContext(ctx)
			r.RemoteAddr = "198.51.100.42:4000"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", fixture.root())
			r.Header.Set(groupDTestKeyHeader, key)
			w := httptest.NewRecorder()
			fixture.router.ServeHTTP(w, r)
			return w
		}

		lost := remove()
		resent := remove()

		if lost.Code != http.StatusOK || resent.Code != http.StatusOK || resent.Body.String() != lost.Body.String() {
			t.Fatalf("the removal answered %d %q, its resend %d %q", lost.Code, lost.Body.String(), resent.Code, resent.Body.String())
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM bulk_client_removal_quota WHERE network_id = $1`, fixture.networkId); count != 1 {
			t.Fatalf("a removal sent twice reserved the bulk budget %d times, want once", count)
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM network_client WHERE client_id = ANY($1) AND active`, []server.Id{firstClientId, secondClientId}); count != 0 {
			t.Fatalf("%d of the removed clients are active", count)
		}
	})
}

// A keyed bulk removal of clientIds through the real router.
func groupDTestRemoveClients(ctx context.Context, fixture *routeAccessDbFixture, key string, clientIds ...server.Id) *httptest.ResponseRecorder {
	body, err := json.Marshal(map[string]any{"client_ids": clientIds})
	server.Raise(err)
	r := httptest.NewRequest(http.MethodPost, "/network/remove-clients", bytes.NewReader(body)).WithContext(ctx)
	r.RemoteAddr = "198.51.100.42:4000"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", fixture.root())
	r.Header.Set(groupDTestKeyHeader, key)
	w := httptest.NewRecorder()
	fixture.router.ServeHTTP(w, r)
	return w
}

// A copy of a keyed removal that arrives while the first copy still runs
// waits for it, and is answered with its answer: the hourly budget is
// reserved once. Before the key, the copy ran the removal again and reserved
// again. The first copy waits at its reservation's insert, its key held, until
// the copy finds the key held (idempotencyTestHold), or, on a server without
// the key's record, until the copy waits there too.
func TestRemoveClientsCopyInFlightWithItsKeyReservesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		firstClientId, _ := fixture.mintClient(t, fixture.root(), nil)
		secondClientId, _ := fixture.mintClient(t, fixture.root(), nil)
		key := server.NewId().String()
		answers := make([]*httptest.ResponseRecorder, 2)

		unpause := groupDTestPauseInserts(t, ctx, "bulk_client_removal_quota")
		groupDTestRunCopyInFlight(
			t,
			ctx,
			groupDTestHoldInserts(ctx),
			func() {
				answers[0] = groupDTestRemoveClients(ctx, fixture, key, firstClientId, secondClientId)
			},
			func(onPending func()) {
				answers[1] = groupDTestRemoveClients(idempotencyTestHold(ctx, onPending), fixture, key, firstClientId, secondClientId)
			},
		)
		unpause()

		if answers[0].Code != http.StatusOK || answers[1].Code != http.StatusOK || answers[1].Body.String() != answers[0].Body.String() {
			t.Fatalf("the removal answered %d %q, its copy in flight %d %q", answers[0].Code, answers[0].Body.String(), answers[1].Code, answers[1].Body.String())
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM bulk_client_removal_quota WHERE network_id = $1`, fixture.networkId); count != 1 {
			t.Fatalf("a removal and its copy in flight reserved the bulk budget %d times, want once", count)
		}
	})
}

// A key sent again with another removal (other clients) is refused, 422
// idempotency_key_reused, and runs nothing: the other client stays active and
// nothing more is reserved. A key names one removal. Before the key, the
// second removal ran.
func TestRemoveClientsKeyReusedForOtherClientsRemovesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		firstClientId, _ := fixture.mintClient(t, fixture.root(), nil)
		otherClientId, _ := fixture.mintClient(t, fixture.root(), nil)
		key := server.NewId().String()

		first := groupDTestRemoveClients(ctx, fixture, key, firstClientId)
		other := groupDTestRemoveClients(ctx, fixture, key, otherClientId)

		if first.Code != http.StatusOK {
			t.Fatalf("the removal answered %d %q", first.Code, first.Body.String())
		}
		var refusal struct {
			Code string `json:"code"`
		}
		if other.Code != http.StatusUnprocessableEntity || json.Unmarshal(other.Body.Bytes(), &refusal) != nil || refusal.Code != "idempotency_key_reused" {
			t.Fatalf("the key sent again with other clients was answered %d %q", other.Code, other.Body.String())
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM network_client WHERE client_id = $1 AND active`, otherClientId); count != 1 {
			t.Fatal("the refused removal removed its client")
		}
		if count := groupDTestCount(ctx, `SELECT count(*) FROM bulk_client_removal_quota WHERE network_id = $1`, fixture.networkId); count != 1 {
			t.Fatalf("a removal and a refused one reserved the bulk budget %d times, want once", count)
		}
	})
}
