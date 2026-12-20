//go:build sidecar_pending

// Check the authenticated mail setup route against a synthetic DNS host after migration.
package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// MAILDNS-12/13 through the actual authenticated router and private database.
// The resolver callback and the dedicated signing key exist only in this test.
func TestMailDnsProviderConsentRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := "m" + strings.ReplaceAll(server.NewId().String()[24:], "-", "") + ".example."
		if err := model.EnsureDnsRoot(ctx, root); err != nil {
			t.Fatal(err)
		}
		defer model.Testing_SetDnsUserRoot(root)()
		defer server.Testing_PushSidecarConfig("sidecar:\n  dns: {enabled: true, writes: true}\n")()
		network, user := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, network, "connect-"+network.String(), user)
		label, err := model.EnsureNetworkLabel(ctx, network, root)
		if err != nil {
			t.Fatal(err)
		}
		domain := "mail-" + network.String()[:8] + ".example"
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
                INSERT INTO network_domain(network_id,domain,challenge,verify_time,acme_token)
                VALUES ($1,$2,'synthetic',$3,'test-acme')
            `, network, domain, now))
			server.RaisePgResult(tx.Exec(ctx, `
                INSERT INTO mail_dns_check(network_id,domain,owner,rrtype,kind,state,reason,want,have,last_check_time,fail_count)
                VALUES ($1,$2,$3,'NS','custom','missing','waiting_for_dns',$4,'',$5,0),
                       ($1,$2,$6,'MX','custom','missing','waiting_for_dns',$7,'',$5,0)
            `, network, domain, "ur._domainkey."+domain+".", "ns1."+root+"\nns2."+root, now, domain+".", "10 mx."+label+"."+root))
		})
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		discoveries := 0
		host := &model.MailDnsConnectHost{
			SigningKey: nil,
			Discover: func(_ context.Context, name string) (*model.MailDnsProvider, error) {
				discoveries++
				if name != "_domainconnect."+domain {
					t.Fatal("lookup of unauthorized name")
				}
				return &model.MailDnsProvider{Id: "dns.example", Name: "Example DNS", Groups: []string{"delegate", "mx"}, ApplyBase: "https://consent.example", SupportsNs: true}, nil
			},
		}
		route := func(w http.ResponseWriter, r *http.Request) {
			connectMailDns(w, r, func() *model.MailDnsConnectHost { return host })
		}
		api := router.NewRouter(ctx, []*router.Route{router.NewRoute("POST", "/network/dns/connect", route)})
		post := func(bearer, requested string) (int, model.MailDnsChange) {
			t.Helper()
			request := httptest.NewRequest("POST", "/network/dns/connect", strings.NewReader(`{"domain":"`+requested+`","groups":["mx","delegate"]}`))
			request.RemoteAddr = "127.0.0.1:54321"
			request.Header.Set("Content-Type", "application/json")
			if bearer != "" {
				request.Header.Set("Authorization", bearer)
			}
			out := httptest.NewRecorder()
			api.ServeHTTP(out, request)
			var result model.MailDnsChange
			if out.Code == http.StatusOK && json.Unmarshal(out.Body.Bytes(), &result) != nil {
				t.Fatal("bad domain response")
			}
			return out.Code, result
		}
		personal := "Bearer " + session.NewByJwt(network, user, "personal", false, false).Testing_Sign()
		if code, _ := post("", domain); code == http.StatusOK {
			t.Fatal("unsigned request admitted")
		}
		if code, _ := post(personal, "other.example"); code == http.StatusOK || discoveries != 0 {
			t.Fatal("unverified name reached discovery")
		}
		code, manual := post(personal, domain)
		// The initial copy retains both observations and includes every
		// delegation target the current zone requires before its first poll.
		apex := label + "." + root
		targets := map[string]string{
			domain + ". MX":                                 "10 mx." + apex,
			"ur._domainkey." + domain + ". NS":              "ns1." + root + "\nns2." + root,
			"mta-sts." + domain + ". CNAME":                 "mta-sts." + apex,
			"_mta-sts." + domain + ". CNAME":                "_mta-sts." + apex,
			"_smtp._tls." + domain + ". CNAME":              "_smtp._tls." + apex,
			"_acme-challenge.mta-sts." + domain + ". CNAME": "test-acme.acme." + root,
		}
		if code != http.StatusOK || len(manual.Records) != len(targets) || manual.ApplyUrl != "" ||
			manual.Domain != domain || manual.Provider != "Example DNS" || discoveries != 1 {
			t.Fatalf("manual fallback status %d rows %d", code, len(manual.Records))
		}
		for _, record := range manual.Records {
			if record == nil {
				t.Fatal("empty manual record")
			}
			name := record.Owner + " " + record.Type
			want, found := targets[name]
			if !found || record.Want != want {
				t.Fatalf("unexpected or repeated manual target %s", name)
			}
			delete(targets, name)
			state := "propagating"
			if record.Type == "MX" || record.Type == "NS" {
				state = "missing"
			}
			if record.State != state || record.Reason != "waiting_for_dns" || record.Have != "" {
				t.Fatalf("manual observation for %s was %q (%q), want %q", name, record.State, record.Reason, state)
			}
		}
		host.SigningKey = key
		code, approved := post(personal, domain)
		if code != http.StatusOK || discoveries != 2 || approved.Provider != "Example DNS" || len(approved.Records) != 0 {
			t.Fatalf("signed response status %d discoveries %d", code, discoveries)
		}
		apply, err := url.Parse(approved.ApplyUrl)
		if err != nil || apply.Host != "consent.example" || apply.Query().Get("groupId") != "delegate,mx" || apply.Query().Get("domain") != domain || apply.Query().Get("sig") == "" {
			t.Fatal("missing consent for the exact authorized groups")
		}
		var polls bool
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(tx.QueryRow(ctx, "SELECT mail_poll_until>$3 FROM network_domain WHERE network_id=$1 AND domain=$2", network, domain, now).Scan(&polls))
			server.RaisePgResult(tx.Exec(ctx, "INSERT INTO network_team(network_id) VALUES ($1)", network))
		})
		if !polls {
			t.Fatal("authoritative checks were not scheduled")
		}
		if code, _ := post(personal, domain); code == http.StatusOK || discoveries != 2 {
			t.Fatal("personal credential survived Team conversion")
		}
	})
}
