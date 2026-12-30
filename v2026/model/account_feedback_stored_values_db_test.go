package model

// What a feedback stores for its rating and its text, against the database
// (account_feedback_model.go). Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The root cause: star_count was stored as sent, so one client's -1 or
// 2147483647 became part of every mean of the ratings, and a number past the
// column's int4 failed the insert and lost the feedback with its text. Now
// every one of them stores the text, and a rating only when it is 1 to 5
// stars. The bodies are decoded as the router decodes them.
func TestFeedbackSendStoresTheTextWhateverTheRating(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})

		for _, c := range []struct {
			body          string
			wantStarCount int
			wantText      string
		}{
			{`{"needs":{"other":"one star"},"star_count":1}`, 1, "one star"},
			{`{"needs":{"other":"five stars"},"star_count":5}`, 5, "five stars"},
			// no rating, as the apps send it and as a request without one
			{`{"needs":{"other":"no rating"},"star_count":0}`, 0, "no rating"},
			{`{"needs":{"other":"no field"}}`, 0, "no field"},
			{`{"needs":{"other":"null field"},"star_count":null}`, 0, "null field"},
			// older Windows and Linux builds' no rating
			{`{"needs":{"other":"a cleared control"},"star_count":-1}`, 0, "a cleared control"},
			{`{"needs":{"other":"past the scale"},"star_count":6}`, 0, "past the scale"},
			{`{"needs":{"other":"the largest int4"},"star_count":2147483647}`, 0, "the largest int4"},
			// past the column's type: the insert failed
			{`{"needs":{"other":"past int4"},"star_count":2147483648}`, 0, "past int4"},
			{`{"needs":{"other":"below int4"},"star_count":-2147483649}`, 0, "below int4"},
			// a character a PostgreSQL text cannot hold: the insert failed
			{`{"needs":{"other":"it\u0000 stops"},"star_count":2}`, 2, "it stops"},
		} {
			var args FeedbackSendArgs
			if err := json.Unmarshal([]byte(c.body), &args); err != nil {
				t.Fatalf("decode %s: %v", c.body, err)
			}
			result, err := FeedbackSend(args, userSession)
			if err != nil {
				t.Fatalf("send %s: %v", c.body, err)
			}
			var starCount int
			var text string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT star_count, COALESCE(needs_other, '') FROM account_feedback WHERE feedback_id = $1`,
					result.FeedbackId,
				).Scan(&starCount, &text))
			})
			if starCount != c.wantStarCount {
				t.Errorf("%s stored star_count %d, want %d", c.body, starCount, c.wantStarCount)
			}
			if text != c.wantText {
				t.Errorf("%s stored the text %q, want %q", c.body, text, c.wantText)
			}
		}
	})
}
