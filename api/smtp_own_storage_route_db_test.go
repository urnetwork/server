//go:build sidecar_pending

package api

// §14.14's routes and POST /mail/burned for a network that keeps its own log (owner decision 816), through the router
// the API serves and §8's checks over api's own gate cache and its store (model.SmtpApiGateOf over
// sidecarhost.WatchAclGate, as controller.installApiProjection makes them), which holds no log of it: never a source a
// test puts in its place. The network's sidecar publishes its DKIM key and burns an address, and reads the reports
// without their sealed copies; a Team scope's domain, which nothing here can prove, and another network's are refused.
// The same network with its log at api answers 503 until that log is read.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

func TestSmtpRoutesOfANetworkThatKeepsItsOwnLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		self := newRouteAccessDbFixture(tb, ctx)
		defer server.Testing_PushSidecarConfig(fmt.Sprintf(
			"sidecar:\n  preview_networks: [%q]\n  smtpedge: {enabled: true, networks: [%q]}\n",
			self.networkId,
			self.networkId,
		))()
		root := fmt.Sprintf("o%s.example.", strings.ReplaceAll(self.networkId.String(), "-", "")[20:])
		if err := model.EnsureDnsRoot(ctx, root); err != nil {
			tb.Fatal(err)
		}
		defer model.Testing_SetDnsUserRoot(root)()
		if _, err := model.EnableMail(ctx, self.networkId, root); err != nil {
			tb.Fatal(err)
		}
		domain := model.GetNetworkLabel(ctx, self.networkId, root) + "." + strings.TrimSuffix(root, ".")

		// api's own cache over its own store
		host := sidecartest.NewFakeHost(ctx, nil, nil, nil, nil).ServiceHost()
		cache, closeCache, err := sidecarhost.WatchAclGate(ctx, host, nil, nil)
		if err != nil {
			tb.Fatal(err)
		}
		defer closeCache()
		defer model.SetSmtpApiGate(model.SmtpApiGateOf(cache))()

		client := newSidecarRouteClient(t, self, nil, nil)
		if status, code, _ := client.bind(client.binding(1)); status != http.StatusOK {
			tb.Fatalf("bind: %d %s", status, code)
		}
		arrival := server.NowUtc().Add(-time.Hour).Truncate(time.Millisecond)
		complaint := &smtpedgeservice.SmtpComplaint{
			ComplaintId:  sidecar.NewId(),
			NetworkId:    sidecar.Id(self.networkId),
			Reporter:     "loop.example",
			Type:         smtpedgeservice.SmtpComplaintTypeAbuse,
			ArrivalTime:  arrival,
			Domain:       domain,
			JoinResult:   "high",
			SealedReport: []byte("sealed while the network was hosted"),
		}
		if err := model.InsertSmtpComplaint(ctx, complaint); err != nil {
			tb.Fatal(err)
		}
		publish := func(domain string) (int, []byte, string) {
			args, selector := testSmtpGateRoutePublishArgs(tb, domain)
			w := self.serve(http.MethodPost, "/smtp/dkim-keys", client.authorization(), args)
			return w.Code, w.Body.Bytes(), selector
		}
		reports := func() (int, []byte) {
			w := self.serve(http.MethodGet, fmt.Sprintf("/smtp/reports?since=%d", arrival.Add(-time.Minute).UnixMilli()), client.authorization(), nil)
			return w.Code, w.Body.Bytes()
		}
		burn := func(label string) (int, []byte) {
			statement, err := sidecar.SignMailBurned(sidecar.Id(self.networkId), sidecar.Id(client.sidecarId), []string{label}, false, func(purpose string, signedType bridge.SignedType, body []byte) (*bridge.Signed, error) {
				return &bridge.Signed{
					Body:      body,
					SignerId:  client.sidecarId.Bytes(),
					Signature: client.identityKey.Sign(purpose, signedType, body),
					Type:      uint32(signedType),
				}, nil
			})
			if err != nil {
				tb.Fatal(err)
			}
			w := self.serve(http.MethodPost, "/mail/burned", client.authorization(), map[string]any{"statement": statement})
			return w.Code, w.Body.Bytes()
		}

		status, body, selector := publish(domain)
		if status != http.StatusOK {
			tb.Fatalf("a DKIM key of a network that keeps its own log: %d %s", status, body)
		}
		if key, err := model.FindSmtpDkimKey(ctx, selector, domain); err != nil || key == nil || key.SidecarId != sidecar.Id(client.sidecarId) {
			tb.Fatalf("the published row %+v, %v", key, err)
		}
		for _, refused := range []string{"sales." + domain, "other." + strings.TrimSuffix(root, ".")} {
			status, body, selector := publish(refused)
			if status != http.StatusBadRequest || testSmtpGateRouteCode(body) != model.SmtpApiCodeDomain {
				tb.Errorf("a DKIM key at %s: %d %s", refused, status, body)
			}
			if key, _ := model.FindSmtpDkimKey(ctx, selector, refused); key != nil {
				tb.Errorf("a refused publish wrote its selector at %s", refused)
			}
		}
		if status, body := burn("otter-4821"); status != http.StatusOK || !strings.Contains(string(body), "otter-4821") {
			tb.Errorf("a burned address: %d %s", status, body)
		}
		status, body = reports()
		page := &model.SmtpReportsResult{}
		if status != http.StatusOK || json.Unmarshal(body, page) != nil || len(page.Complaints) != 1 ||
			page.Complaints[0].ComplaintId != server.Id(complaint.ComplaintId) || page.Complaints[0].Reporter != complaint.Reporter {
			tb.Fatalf("the reports: %d %s", status, body)
		}
		if len(page.Complaints[0].SealedReport) != 0 {
			tb.Error("a sealed copy went to a sidecar that no rows name")
		}

		// the same network, its log at api and not read there yet
		testNetworkLogHosted(ctx, self.networkId)
		if status, body, _ := publish(domain); status != http.StatusServiceUnavailable {
			tb.Errorf("a DKIM key before the hosted log is read: %d %s", status, body)
		}
		if status, body := burn("maple-1234"); status != http.StatusServiceUnavailable {
			tb.Errorf("a burned address before the hosted log is read: %d %s", status, body)
		}
		if status, body := reports(); status != http.StatusServiceUnavailable {
			tb.Errorf("the reports before the hosted log is read: %d %s", status, body)
		}
	})
}
