//go:build sidecar_pending

package proxy

// A team's hosted proxy, on Postgres with MG0 and MG6: a plain Member opens it,
// it carries their traffic as their membership, and it ends with that
// membership.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A person of the team whose plain membership opened its proxy.
type proxyTestTeamMember struct {
	networkId server.Id
	userId    server.Id
	memberId  server.Id
}

// Joins the team as a plain Member.
func (self *proxyTestTeamMember) join(ctx context.Context) {
	server.Tx(ctx, func(tx server.PgTx) {
		member, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
			NetworkId: self.networkId,
			UserId:    self.userId,
			Role:      model.NetworkMemberRoleMember,
		})
		server.Raise(err)
		self.memberId = member.MemberId
	})
}

// Makes the network a team whose owner of record is ownerOfRecordUserId, and
// clientId a hosted proxy that the member opened, as the mint writes it.
func (self *proxyTestTeamMember) prepare(ctx context.Context, networkId server.Id, ownerOfRecordUserId server.Id, clientId server.Id) {
	self.networkId, self.userId = networkId, server.NewId()
	model.Testing_CreateNetwork(ctx, server.NewId(), "opener-"+self.userId.String(), self.userId)
	server.Tx(ctx, func(tx server.PgTx) {
		// nobody signs in as it
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_user SET credential_change_time = $2 WHERE user_id = $1`,
			ownerOfRecordUserId,
			time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC),
		))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_owner (client_id, owner_user_id) VALUES ($1, $2)`, clientId, self.userId))
	})
	self.join(ctx)
}

// The team removes the member, as api does.
func (self *proxyTestTeamMember) remove(ctx context.Context) {
	server.Tx(ctx, func(tx server.PgTx) {
		memberId, requestId := self.memberId, server.NewId()
		_, err := model.DenyNetworkMemberInTx(ctx, tx, &model.NetworkMemberDenial{
			NetworkId: self.networkId,
			MemberId:  memberId,
			Time:      server.NowUtc(),
			Event: &model.AdminEvent{
				NetworkId:  self.networkId,
				ActorKind:  model.AdminEventActorSystem,
				Action:     model.AdminEventActionMemberRemove,
				TargetKind: model.AdminEventTargetMember,
				TargetId:   &memberId,
				Result:     model.AdminEventResultOk,
				RequestId:  &requestId,
			},
		})
		server.Raise(err)
	})
}

// One load of the target through the http proxy, without a retry.
func proxyTestHttpGet(t testing.TB, h *proxyTestHarness) error {
	t.Helper()
	proxyUrl, err := url.Parse(fmt.Sprintf("http://%s:x@127.0.0.1:%d", h.signedProxyId, h.httpPort))
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyUrl), TLSClientConfig: h.targetTlsConfig}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second}
	response, err := client.Get(h.targetUrl)
	if err != nil {
		return err
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", response.StatusCode)
	}
	return nil
}

// A plain Member's proxy in a team loads a target. The proxy acts as that
// Member. Their removal closes its open device at once, and it neither opens
// nor loads anything again, not even once the same person has joined again.
func TestATeamMembersProxyCarriesTrafficUntilTheirRemoval(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		member := &proxyTestTeamMember{}
		opts := defaultProxyTestOptions()
		opts.preparePdNetwork = member.prepare
		opts.closeRemovedClients = true
		h := setupProxyTargetTestWithOptions(t, opts)
		defer h.close(t)

		testProxyHttp(t, h)
		testProxyHttps(t, h)

		pd, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId)
		if err != nil {
			t.Fatalf("the member's open proxy: %v", err)
		}
		loaded, err := session.LoadByJwtFromClientId(h.ctx, h.pdClientId)
		if err != nil || loaded.UserId != member.userId || loaded.MemberId == nil || *loaded.MemberId != member.memberId {
			t.Fatalf("the proxy acts as %+v, %v, want the member %s", loaded, err, member.memberId)
		}

		member.remove(h.ctx)
		select {
		case <-pd.Done():
		case <-time.After(30 * time.Second):
			t.Fatal("the removed member's proxy still holds its open device")
		}
		requireEnded := func(when string) {
			t.Helper()
			if _, err := h.proxyDeviceManager.OpenProxyDevice(h.proxyId); !proxyDeviceGone(err) {
				t.Fatalf("the removed member's proxy %s: %v, want it gone", when, err)
			}
			if err := proxyTestHttpGet(t, h); err == nil {
				t.Fatalf("the removed member's proxy loads the target %s", when)
			}
		}
		requireEnded("after the removal")
		member.join(h.ctx)
		requireEnded("once the person joined again")
	})
}
