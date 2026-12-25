package model

// The email answer a feedback carries, against the database
// (account_feedback_model.go): a request with an email's reason id stores it
// with the row; free text, an unknown id and no reason at all store NULL.
// Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The root cause: the request had no email reason and the row no column for
// it, so the why= of the link that opened the form reached only the events,
// never account_feedback. The bodies are decoded as the router decodes them.
func TestFeedbackSendStoresTheEmailReason(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})

		// sends the body and reads back the row's email reason (nil = NULL)
		send := func(body string) *string {
			var args FeedbackSendArgs
			if err := json.Unmarshal([]byte(body), &args); err != nil {
				t.Fatalf("decode %s: %v", body, err)
			}
			result, err := FeedbackSend(args, userSession)
			if err != nil {
				t.Fatalf("send %s: %v", body, err)
			}
			var emailReason *string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT email_reason FROM account_feedback WHERE feedback_id = $1`,
					result.FeedbackId,
				).Scan(&emailReason))
			})
			return emailReason
		}

		for _, c := range []struct {
			body string
			want string
		}{
			{`{"needs":{"other":"it stops after an hour"},"star_count":2,"email_reason":"slow"}`, "slow"},
			{`{"needs":{"other":""},"star_count":1,"email_reason":"not_working"}`, "not_working"},
			// an older onboarding link's reason
			{`{"star_count":1,"email_reason":"3"}`, "trust"},
		} {
			if got := send(c.body); got == nil || *got != c.want {
				t.Fatalf("%s stored email reason %v, want %q", c.body, got, c.want)
			}
		}

		for _, body := range []string{
			// free text is never stored as a reason
			`{"needs":{"other":"x"},"star_count":3,"email_reason":"I could not connect from my office"}`,
			`{"needs":{"other":"x"},"star_count":3,"email_reason":"price"}`,
			// no email answer led to the feedback
			`{"needs":{"other":"x"},"star_count":4}`,
		} {
			if got := send(body); got != nil {
				t.Fatalf("%s stored email reason %q, want NULL", body, *got)
			}
		}
	})
}
