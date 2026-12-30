package controller

// Where a sign-up came from (model/network_acquisition_model.go,
// controller/network_acquisition.go): a network create that carries an
// `acquisition` keeps its allowlisted, normalized fields in one row of
// network_acquisition, whichever path created the network; everything outside
// the allowlist is dropped; a create without the field, or with a malformed
// one, still signs up. The requests are built from JSON, as the api decodes
// them, and the rows are read with SQL. Every value is synthetic.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The args the api decodes from a sign-up's JSON body.
func networkAcquisitionTestArgs(t testing.TB, body string) model.NetworkCreateArgs {
	t.Helper()
	var networkCreate model.NetworkCreateArgs
	if err := json.Unmarshal([]byte(body), &networkCreate); err != nil {
		t.Fatalf("sign-up body %s: %v", body, err)
	}
	return networkCreate
}

// The network's acquisition row as stored, by column; nil when it has none.
func networkAcquisitionTestRow(t testing.TB, ctx context.Context, networkId server.Id) map[string]string {
	t.Helper()
	var row map[string]string
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					channel,
					utm_source,
					utm_medium,
					utm_campaign,
					utm_content,
					utm_term,
					referrer_host,
					landing_path
				FROM network_acquisition
				WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				values := make([]string, 8)
				server.Raise(result.Scan(&values[0], &values[1], &values[2], &values[3], &values[4], &values[5], &values[6], &values[7]))
				row = map[string]string{
					"channel":       values[0],
					"utm_source":    values[1],
					"utm_medium":    values[2],
					"utm_campaign":  values[3],
					"utm_content":   values[4],
					"utm_term":      values[5],
					"referrer_host": values[6],
					"landing_path":  values[7],
				}
			}
		})
	})
	return row
}

// A seed-phrase sign-up through the endpoint from the client address, which
// must create its network.
func networkAcquisitionTestSignup(t testing.TB, ctx context.Context, clientAddress string, body string) *model.NetworkCreateResult {
	t.Helper()
	clientSession := session.NewLocalClientSession(ctx, clientAddress, nil)
	defer clientSession.Cancel()
	result, err := NetworkCreate(networkAcquisitionTestArgs(t, body), clientSession)
	if err != nil || result == nil || result.Error != nil || result.Network == nil || result.Network.NetworkId == (server.Id{}) {
		t.Fatalf("sign-up %s = %+v, %v", body, result, err)
	}
	return result
}

// The row of every allowlisted field, empty unless named.
func networkAcquisitionTestWant(values map[string]string) map[string]string {
	want := map[string]string{
		"channel":       "",
		"utm_source":    "",
		"utm_medium":    "",
		"utm_campaign":  "",
		"utm_content":   "",
		"utm_term":      "",
		"referrer_host": "",
		"landing_path":  "",
	}
	maps.Copy(want, values)
	return want
}

// A seed-phrase sign-up from ur.io keeps where it came from, normalized:
// lowercase, words joined by "_", the referrer's host without "www.", the
// landing path without its query. Before 2026-11-30 the field was dropped and
// no sign-up recorded a source.
func TestNetworkCreateKeepsTheSignupAcquisition(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		result := networkAcquisitionTestSignup(t, ctx, "198.51.100.8:40001", `{
			"terms": true,
			"acquisition": {
				"channel": "web",
				"utm_source": "Newsletter",
				"utm_medium": "email",
				"utm_campaign": "Spring Sale",
				"utm_content": "hero-button",
				"utm_term": "private vpn",
				"referrer_host": "WWW.Forum.Example",
				"landing_path": "/Blog/Some-Post?utm_source=newsletter#top"
			}
		}`)
		row := networkAcquisitionTestRow(t, ctx, result.Network.NetworkId)
		want := networkAcquisitionTestWant(map[string]string{
			"channel":       "web",
			"utm_source":    "newsletter",
			"utm_medium":    "email",
			"utm_campaign":  "spring_sale",
			"utm_content":   "hero-button",
			"utm_term":      "private_vpn",
			"referrer_host": "forum.example",
			"landing_path":  "/blog/some-post",
		})
		if !maps.Equal(row, want) {
			t.Fatalf("acquisition row %v, want %v", row, want)
		}
	})
}

// An email sign-up keeps its acquisition while it waits for its
// verification: the network exists from the create on.
func TestNetworkCreateKeepsTheAcquisitionOfAnEmailSignupAwaitingVerification(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		messages := newOutboxTestSender()
		previousSender := GetAWSMessageSender()
		SetMessageSender(messages)
		defer SetMessageSender(previousSender)

		suffix := strings.ToLower(server.NewId().String()[24:])
		clientSession := session.NewLocalClientSession(ctx, "198.51.100.16:40001", nil)
		defer clientSession.Cancel()
		result, err := NetworkCreate(networkAcquisitionTestArgs(t, fmt.Sprintf(`{
			"user_auth": "acquisition-%s@example.com",
			"password": "synthetic-Password-123",
			"network_name": "acquisition-%s",
			"terms": true,
			"acquisition": {"channel": "web", "utm_source": "reddit", "landing_path": "/"}
		}`, suffix, suffix)), clientSession)
		if err != nil || result == nil || result.Error != nil || result.Network == nil || result.VerificationRequired == nil {
			t.Fatalf("email sign-up = %+v, %v", result, err)
		}
		row := networkAcquisitionTestRow(t, ctx, result.Network.NetworkId)
		want := networkAcquisitionTestWant(map[string]string{"channel": "web", "utm_source": "reddit", "landing_path": "/"})
		if !maps.Equal(row, want) {
			t.Fatalf("acquisition row %v, want %v", row, want)
		}
	})
}

// Nothing outside the allowlist is stored: unknown keys (click ids, an
// address, an email, a user agent, a visitor id) are dropped, and so is an
// allowlisted value that is not a short token of [a-z0-9._-] (markup, an
// email, a value past 64 characters, a long id-like token), a referrer that
// is a URL or names a private host, and a landing path's query and fragment.
// An acquisition with nothing left stores no row at all.
func TestNetworkCreateStoresOnlyTheAcquisitionAllowlist(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		identifiers := []string{"synthetic-gclid-1", "synthetic-fbclid-1", "synthetic-msclkid-1", "visitor@example.com", "192.0.2.7", "Synthetic/1.0", "synthetic-visitor-1", "synthetic-device-1"}
		result := networkAcquisitionTestSignup(t, ctx, "198.51.100.24:40001", fmt.Sprintf(`{
			"terms": true,
			"acquisition": {
				"channel": "web",
				"utm_source": "partner.example",
				"utm_medium": "<script>",
				"utm_campaign": "%s",
				"utm_content": "a1b2c3d4e5f6a7b8c9d0",
				"utm_term": "visitor@example.com",
				"referrer_host": "https://www.forum.example/thread/42?ref=abc",
				"landing_path": "/pricing?gclid=synthetic-gclid-1#plans",
				"gclid": "synthetic-gclid-1",
				"fbclid": "synthetic-fbclid-1",
				"msclkid": "synthetic-msclkid-1",
				"email": "visitor@example.com",
				"ip": "192.0.2.7",
				"user_agent": "Synthetic/1.0",
				"visitor_id": "synthetic-visitor-1",
				"device_id": "synthetic-device-1"
			}
		}`, strings.Repeat("c", 65)))
		row := networkAcquisitionTestRow(t, ctx, result.Network.NetworkId)
		want := networkAcquisitionTestWant(map[string]string{
			"channel":      "web",
			"utm_source":   "partner.example",
			"landing_path": "/pricing",
		})
		if !maps.Equal(row, want) {
			t.Fatalf("acquisition row %v, want %v", row, want)
		}
		for column, value := range row {
			for _, identifier := range identifiers {
				if strings.Contains(value, identifier) {
					t.Errorf("%s keeps %q", column, identifier)
				}
			}
		}

		for i, referrerHost := range []string{"192.0.2.10", "[2001:db8::10]", "printer.local", "wiki.corp", "localhost", "files.internal"} {
			result := networkAcquisitionTestSignup(t, ctx, fmt.Sprintf("198.51.100.%d:40001", 32+8*i), fmt.Sprintf(`{
				"terms": true,
				"acquisition": {"channel": "web", "referrer_host": %q}
			}`, referrerHost))
			row := networkAcquisitionTestRow(t, ctx, result.Network.NetworkId)
			if want := networkAcquisitionTestWant(map[string]string{"channel": "web"}); !maps.Equal(row, want) {
				t.Errorf("referrer %s: acquisition row %v, want %v", referrerHost, row, want)
			}
		}

		nothing := networkAcquisitionTestSignup(t, ctx, "203.0.113.8:40001", `{
			"terms": true,
			"acquisition": {"channel": "carrier-pigeon", "utm_source": "@@@", "gclid": "synthetic-gclid-2"}
		}`)
		if row := networkAcquisitionTestRow(t, ctx, nothing.Network.NetworkId); row != nil {
			t.Fatalf("an acquisition with nothing allowlisted stored %v", row)
		}
	})
}

// A client that predates the field signs up as it always did, and no row is
// written for it.
func TestNetworkCreateWithoutAcquisitionStillSignsUp(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		result := networkAcquisitionTestSignup(t, ctx, "198.51.100.88:40001", `{"terms": true}`)
		if result.Seedphrase == nil || *result.Seedphrase == "" {
			t.Fatalf("seed-phrase sign-up without an acquisition = %+v", result)
		}
		if row := networkAcquisitionTestRow(t, ctx, result.Network.NetworkId); row != nil {
			t.Fatalf("a sign-up without an acquisition stored %v", row)
		}
	})
}

// A malformed acquisition never refuses a sign-up: a value that is not an
// object stores nothing, and a field that is not a string is dropped alone.
func TestNetworkCreateWithMalformedAcquisitionStillSignsUp(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for i, acquisition := range []string{`"web"`, `7`, `[]`, `true`, `{"channel": ["web"], "utm_source": {"a": 1}}`} {
			result := networkAcquisitionTestSignup(t, ctx, fmt.Sprintf("203.0.113.%d:40001", 16+8*i), fmt.Sprintf(`{"terms": true, "acquisition": %s}`, acquisition))
			if row := networkAcquisitionTestRow(t, ctx, result.Network.NetworkId); row != nil {
				t.Errorf("acquisition %s stored %v", acquisition, row)
			}
		}
		result := networkAcquisitionTestSignup(t, ctx, "203.0.113.64:40001", `{"terms": true, "acquisition": {"channel": "web", "utm_source": 5, "utm_medium": null}}`)
		row := networkAcquisitionTestRow(t, ctx, result.Network.NetworkId)
		if want := networkAcquisitionTestWant(map[string]string{"channel": "web"}); !maps.Equal(row, want) {
			t.Fatalf("acquisition row %v, want %v", row, want)
		}
	})
}
