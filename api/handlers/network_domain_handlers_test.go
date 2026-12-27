//go:build sidecar_pending

// Exercise the domain lifecycle through the network routes with a local resolver.
package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// Only the challenge returned by the add route is published in this resolver.
type testNetworkDomainTxt struct {
	record *model.NetworkDomainState
}

// Return the current challenge only for the exact queried name.
func (self *testNetworkDomainTxt) LookupTxt(ctx context.Context, name string) ([]string, error) {
	if self.record != nil && self.record.TxtName == name {
		return []string{self.record.TxtValue}, nil
	}
	return nil, nil
}

// Personal and team owners reach the same TXT check through the three network routes.
func TestNetworkDomainRoutesEveryPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domains := router.NewRouter(ctx, []*router.Route{
			router.NewRoute(http.MethodGet, "/network/domains", GetNetworkDomains),
			router.NewRoute(http.MethodPost, "/network/domain-add", AddNetworkDomain),
			router.NewRoute(http.MethodPost, "/network/domain-verify", VerifyNetworkDomain),
			router.NewRoute(http.MethodPost, "/network/domain-remove", RemoveNetworkDomain),
		})
		txt := &testNetworkDomainTxt{}
		model.SetNetworkDomainResolver(txt)
		defer model.SetNetworkDomainResolver(nil)
		now := server.NowUtc()
		start, end := now.Add(-time.Hour), now.Add(time.Hour)
		data := model.Pro().Pro.Data
		model.Pro().Pro.Data = 10 * model.Tib
		defer func() { model.Pro().Pro.Data = data }()

		for _, tier := range []model.NetworkTier{model.NetworkTierFree, model.NetworkTierPro, model.NetworkTierTeam} {
			networkId, userId := server.NewId(), server.NewId()
			name := "domain-" + string(tier)
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			owner := session.NewByJwt(networkId, userId, name, false, false)
			server.Tx(ctx, func(tx server.PgTx) {
				switch tier {
				case model.NetworkTierPro:
					server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, 1024, start, end))
				case model.NetworkTierTeam:
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
					member, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
						NetworkId: networkId, UserId: userId, Role: model.NetworkMemberRoleOwner,
					})
					server.Raise(err)
					owner.MemberId = &member.MemberId
					_, err = model.AddTeamGrantInTx(ctx, tx, networkId, start, end, 0)
					server.Raise(err)
				}
			})
			if got := model.NetworkTierOfFresh(ctx, networkId); got != tier {
				t.Fatalf("network has %s, expected %s", got, tier)
			}
			authorization := "Bearer " + owner.Testing_Sign()
			call := func(path string) model.NetworkDomainResult {
				t.Helper()
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"domain":"`+name+`.example"}`))
				r.RemoteAddr = "127.0.0.1:54321"
				r.Header.Set("Authorization", authorization)
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				domains.ServeHTTP(w, r)
				var answer model.NetworkDomainResult
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.Error != nil {
					t.Fatalf("%s on %s answered %d %s", path, tier, w.Code, w.Body)
				}
				return answer
			}
			add := call("/network/domain-add")
			if add.Domain == nil || add.Domain.Verified || add.Domain.TxtValue == "" || add.Domain.TxtName != model.NetworkDomainChallengeName(name+".example") {
				t.Fatalf("challenge on %s: %+v", tier, add.Domain)
			}
			listed := func() model.GetNetworkDomainsResult {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/network/domains", nil)
				r.RemoteAddr = "127.0.0.1:54321"
				r.Header.Set("Authorization", authorization)
				w := httptest.NewRecorder()
				domains.ServeHTTP(w, r)
				var answer model.GetNetworkDomainsResult
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil {
					t.Fatalf("the domains on %s answered %d %s", tier, w.Code, w.Body)
				}
				return answer
			}
			if waiting := listed(); len(waiting.Domains) != 1 || waiting.Domains[0].Verified || waiting.Domains[0].TxtValue != add.Domain.TxtValue {
				t.Fatalf("the waiting domain on %s: %+v", tier, waiting)
			}
			txt.record = add.Domain
			verified := call("/network/domain-verify")
			if verified.Domain == nil || !verified.Domain.Verified {
				t.Fatalf("verification on %s: %+v", tier, verified.Domain)
			}
			if !call("/network/domain-remove").Removed {
				t.Fatalf("%s retained the domain", tier)
			}
			if left := listed(); len(left.Domains) != 0 {
				t.Fatalf("%s lists a removed domain: %+v", tier, left)
			}
		}
	})
}
