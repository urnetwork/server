package model

import (
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The verify count of old tokens, by its kind and outcome; every other place's
// count is left out.
func verifyOldTokenCounts(t testing.TB) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "urnetwork_auth_old_tokens_total" {
			continue
		}
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["place"] == string(session.OldTokenPlaceVerify) && metric.GetCounter().GetValue() != 0 {
				counts[labels["condition"]+" "+labels["kind"]+" "+labels["outcome"]] = metric.GetCounter().GetValue()
			}
		}
	}
	return counts
}

// A try at a code counts the old token its caller carries once; a signed-out
// caller, a current token and a token that does not verify count nothing.
func TestAuthVerifyTryCountsAnOldTokenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer session.Testing_SetRejectExpired(false)()
		current := session.NewByJwt(server.NewId(), server.NewId(), "old-token", false, false)
		expired := session.NewByJwt(server.NewId(), server.NewId(), "old-token", false, false)
		expired.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(-time.Hour))
		for _, test := range []struct {
			name          string
			authorization string
			want          float64
		}{
			{"signed out", "", 0},
			{"current token", "Bearer " + current.Testing_Sign(), 0},
			{"not a token", "Bearer not.a.token", 0},
			{"expired token", "Bearer " + expired.Testing_Sign(), 1},
		} {
			clientSession := session.Testing_CreateClientSession(t.Context(), nil)
			clientSession.ClientAddress = "192.0.2.10:1"
			if test.authorization != "" {
				clientSession.Header = map[string][]string{"Authorization": {test.authorization}}
			}
			before := verifyOldTokenCounts(t)
			newVerifyCodeTryLimits(clientSession, "nobody@example.com")
			after := verifyOldTokenCounts(t)
			const cell = "expired network unchecked"
			if got := after[cell] - before[cell]; got != test.want {
				t.Errorf("%s: counted %v, want %v", test.name, got, test.want)
			}
			delete(after, cell)
			delete(before, cell)
			if len(after) != len(before) {
				t.Errorf("%s: also counted %v", test.name, after)
			}
		}
	})
}
