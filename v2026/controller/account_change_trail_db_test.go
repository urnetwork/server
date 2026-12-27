package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The account change trail (model/account_change_trail.go) of the billing
// changes the server makes at Stripe: the cancel and the resume each make one
// record naming the client that asked, and a cancel that changes nothing makes
// none.
func TestBillingChangesRecordTheClientThatAsked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId, clientId := server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "billingtrail", userId)
		req := httptest.NewRequest(http.MethodPost, "https://api.example/subscription/cancel", nil)
		req.RemoteAddr = "203.0.113.9:40001"
		clientSession, err := session.NewClientSessionFromRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(clientSession.Cancel)
		clientSession.ByJwt = session.NewByJwt(networkId, userId, "billingtrail", false, false).Client(server.NewId(), clientId)

		env := newStripeSubscriptionTestEnv(t)
		env.addSubscription("cus_billingtrail", "sub_billingtrail", "active", false, server.NowUtc().Add(25*24*time.Hour).Truncate(time.Second), "month")
		if err := model.CreateStripeCustomer("cus_billingtrail", clientSession); err != nil {
			t.Fatal(err)
		}
		for _, change := range []func(*SubscriptionCancelArgs, *session.ClientSession) (*SubscriptionCancelResult, error){SubscriptionCancel, SubscriptionCancel, SubscriptionResume} {
			if result, err := change(&SubscriptionCancelArgs{Store: "stripe"}, clientSession); err != nil || result.Error != nil {
				t.Fatalf("the change = %+v %v", result, err)
			}
		}

		changes := []string{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT event_details::jsonb ->> 'change', event_details::jsonb ->> 'subject_id', event_details::jsonb -> 'actor' ->> 'client_id'
					FROM audit_network_event
					WHERE network_id = $1 AND event_type = 'account_changed'
					ORDER BY event_time, event_id
				`,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var change, subjectId, actorClientId string
					server.Raise(result.Scan(&change, &subjectId, &actorClientId))
					changes = append(changes, change+" "+subjectId+" "+actorClientId)
				}
			})
		})
		want := []string{
			"subscription_canceled sub_billingtrail " + clientId.String(),
			"subscription_resumed sub_billingtrail " + clientId.String(),
		}
		if strings.Join(changes, "\n") != strings.Join(want, "\n") {
			t.Fatalf("the records are\n%s\nwant\n%s", strings.Join(changes, "\n"), strings.Join(want, "\n"))
		}
	})
}
