//go:build sidecar_pending

package handlers

// POST /mail/enable, POST /mail/disable and GET /mail/status over the router
// (mail_handlers.go; MAIL-M7-22, QD-478; owner decision 1166) on a private
// database and Redis: a client's bearer turns
// mail on once and reads its status; a closed mxedge gate and a process with
// no dns root answer 503 with nothing written; a bearer with no client is
// refused. The status names the network's strict custom domains (QD-1129),
// never null, the set the gate's facts carry.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// One call of the mail routes with authorization, its status and decoded body, a refusal's where it has one.
func testMailCall(t testing.TB, ctx context.Context, method string, path string, authorization string) (int, map[string]any) {
	t.Helper()
	return testMailCallBody(t, ctx, method, path, authorization, "")
}

// The same with a body.
func testMailCallBody(t testing.TB, ctx context.Context, method string, path string, authorization string, requestBody string) (int, map[string]any) {
	t.Helper()
	apiRouter := router.NewRouter(ctx, []*router.Route{
		router.NewRoute("POST", "/mail/enable", MailEnable),
		router.NewRoute("POST", "/mail/disable", MailDisable),
		router.NewRoute("POST", "/mail/enable-again", MailEnableAgain),
		router.NewRoute("GET", "/mail/status", GetMailStatus),
		router.NewRoute("POST", "/mail/burned", MailBurned),
	})
	request := httptest.NewRequest(method, path, strings.NewReader(requestBody))
	request.RemoteAddr = "127.0.0.1:54321"
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	apiRouter.ServeHTTP(w, request)
	body := map[string]any{}
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s answered no json: %q", method, path, w.Body.String())
		}
	} else if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s refused with no json: %q", method, path, w.Body.String())
		}
	}
	return w.Code, body
}

func TestMailEnableAndStatusRoutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := fmt.Sprintf("m%s.example.", strings.ReplaceAll(server.NewId().String()[24:], "-", ""))
		if err := model.EnsureDnsRoot(ctx, root); err != nil {
			t.Fatal(err)
		}
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "mail-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "receiver", "mail")
		byJwt := session.NewByJwt(networkId, userId, "mail", false, false)
		clientBearer := "Bearer " + byJwt.Client(deviceId, clientId).Testing_Sign()

		// no dns root in this process: dark, before the caller is looked at
		restoreRoot := model.Testing_SetDnsUserRoot("")
		if status, _ := testMailCall(t, ctx, "POST", "/mail/enable", clientBearer); status != http.StatusServiceUnavailable {
			t.Errorf("enable with no root answered %d", status)
		}
		if status, _ := testMailCall(t, ctx, "GET", "/mail/status", ""); status != http.StatusServiceUnavailable {
			t.Errorf("status with no root answered %d", status)
		}
		restoreRoot()
		defer model.Testing_SetDnsUserRoot(root)()

		// the mxedge gate is closed by default: no enable, and a status all the same
		if status, _ := testMailCall(t, ctx, "POST", "/mail/enable", clientBearer); status != http.StatusServiceUnavailable {
			t.Errorf("enable behind a closed gate answered %d", status)
		}
		if model.GetMailNetwork(ctx, networkId) != nil {
			t.Fatal("a closed gate turned mail on")
		}
		status, body := testMailCall(t, ctx, "GET", "/mail/status", clientBearer)
		if status != http.StatusOK || body["enabled"] != false || body["storage_full"] != false || body["spent"] != false || body["direct_mx"] != false {
			t.Fatalf("status before the enable: %d %v", status, body)
		}
		if strictDomains, ok := body["strict_domains"].([]any); !ok || len(strictDomains) != 0 {
			t.Fatalf("strict domains before any: %v", body)
		}

		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  mxedge: {enabled: true, networks: [%q]}\n", networkId))()
		if status, _ := testMailCall(t, ctx, "POST", "/mail/enable", ""); status != http.StatusUnauthorized {
			t.Errorf("enable with no bearer answered %d", status)
		}
		if status, _ := testMailCall(t, ctx, "POST", "/mail/enable", "Bearer "+byJwt.Testing_Sign()); status == http.StatusOK {
			t.Errorf("enable with a bearer that names no client answered %d", status)
		}
		if model.GetMailNetwork(ctx, networkId) != nil {
			t.Fatal("a refused caller turned mail on")
		}

		status, body = testMailCall(t, ctx, "POST", "/mail/enable", clientBearer)
		enabledTime, _ := body["enabled_time"].(float64)
		mailNetwork := model.GetMailNetwork(ctx, networkId)
		if status != http.StatusOK || mailNetwork == nil || int64(enabledTime) != mailNetwork.CreateTime.UnixMilli() {
			t.Fatalf("enable: %d %v, row %+v", status, body, mailNetwork)
		}
		label := model.GetNetworkLabel(ctx, networkId, root)
		if route, err := model.GetMailRoute(ctx, label); err != nil || route == nil || route.NetworkId != networkId {
			t.Fatalf("no route after the enable: %+v %v", route, err)
		}
		status, again := testMailCall(t, ctx, "POST", "/mail/enable", clientBearer)
		if status != http.StatusOK || again["enabled_time"] != body["enabled_time"] {
			t.Fatalf("enable again: %d %v, first %v", status, again, body)
		}
		status, body = testMailCall(t, ctx, "GET", "/mail/status", clientBearer)
		if status != http.StatusOK || body["enabled"] != true || body["direct_mx"] != false {
			t.Fatalf("status after the enable: %d %v", status, body)
		}

		// a verified domain whose strict-mode MX host the network maps (§12.8 step 4): the status names it, as the
		// gate's facts do, whether or not mail.strict is signed, which api never reads
		domain := "brand" + strings.ReplaceAll(networkId.String()[24:], "-", "") + ".example"
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_domain (network_id, domain, challenge, verify_time, check_time) VALUES ($1, $2, $3, $4, $4)`,
				networkId, domain, "challenge", server.NowUtc(),
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_dns_custom_host (host, root, network_id, owner, state, caa_mode, effective_caa_chain_ok, create_time)
					VALUES ($1, $2, $3, $4, $5, $6, false, $7)
				`,
				"mx1."+domain, root, networkId, "mx."+label+"."+root, sidecar.DnsCustomHostStateActive, sidecar.DnsCustomHostModeStrong, server.NowUtc(),
			))
		})
		status, body = testMailCall(t, ctx, "GET", "/mail/status", clientBearer)
		strictDomains, _ := body["strict_domains"].([]any)
		verifiedDomains, _ := body["verified_domains"].([]any)
		if status != http.StatusOK || !slices.Equal(strictDomains, []any{domain}) || !slices.Equal(verifiedDomains, []any{domain}) {
			t.Fatalf("status with a strict domain: %d %v", status, body)
		}
		facts, err := model.GetSmtpGateFacts(ctx, networkId, root)
		if err != nil || !slices.Equal(facts.StrictDomains, []string{domain}) {
			t.Fatalf("the gate's facts %+v, %v", facts, err)
		}

		// a spent network at its storage limit says so, which a receiver turns into 452 4.2.2
		if err := model.MarkNetworkSpent(ctx, networkId, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		status, body = testMailCall(t, ctx, "GET", "/mail/status", clientBearer)
		if status != http.StatusOK || body["spent"] != true || body["enabled"] != true {
			t.Fatalf("status of a spent network: %d %v", status, body)
		}

		// off again, by the owner's own sign-in alone; the status and the route follow, and off twice is off
		if status, _ := testMailCall(t, ctx, "POST", "/mail/disable", ""); status != http.StatusUnauthorized {
			t.Errorf("disable with no bearer answered %d", status)
		}
		stranger := session.NewByJwt(networkId, server.NewId(), "mail", false, false).Client(deviceId, clientId)
		if status, _ := testMailCall(t, ctx, "POST", "/mail/disable", "Bearer "+stranger.Testing_Sign()); status == http.StatusOK || model.GetMailNetwork(ctx, networkId) == nil {
			t.Errorf("disable by another user's client answered %d", status)
		}
		for range 2 {
			status, body = testMailCall(t, ctx, "POST", "/mail/disable", "Bearer "+byJwt.Testing_Sign())
			if status != http.StatusOK || model.GetMailNetwork(ctx, networkId) != nil {
				t.Fatalf("disable: %d %v", status, body)
			}
		}
		if status, body = testMailCall(t, ctx, "GET", "/mail/status", clientBearer); status != http.StatusOK || body["enabled"] != false {
			t.Fatalf("status after the disable: %d %v", status, body)
		}
		if route, err := model.GetMailRoute(ctx, label); err != nil || route != nil {
			t.Fatalf("a route after the disable: %+v %v", route, err)
		}
	})
}

// POST /mail/disable takes the owner's own sign-in alone, whatever the mxedge gate says: a device's token, which may
// turn mail on, may not turn it off, and turning it off twice answers that nothing changed. From then on a device's
// enable is refused with the code mail_turned_off, and POST /mail/enable-again takes the owner's own sign-in too.
func TestMailDisableRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := fmt.Sprintf("m%s.example.", strings.ReplaceAll(server.NewId().String()[24:], "-", ""))
		if err := model.EnsureDnsRoot(ctx, root); err != nil {
			t.Fatal(err)
		}
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "off-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "receiver", "mail")
		byJwt := session.NewByJwt(networkId, userId, "off", false, false)
		clientBearer := "Bearer " + byJwt.Client(deviceId, clientId).Testing_Sign()
		ownerBearer := "Bearer " + byJwt.Testing_Sign()
		strangerBearer := "Bearer " + session.NewByJwt(networkId, server.NewId(), "off", false, false).Testing_Sign()

		restoreRoot := model.Testing_SetDnsUserRoot("")
		if status, _ := testMailCall(t, ctx, "POST", "/mail/disable", ownerBearer); status != http.StatusServiceUnavailable {
			t.Errorf("disable with no root answered %d", status)
		}
		restoreRoot()
		defer model.Testing_SetDnsUserRoot(root)()
		if _, err := model.EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}

		// the mxedge gate is closed by default, and asked nothing here
		for name, refused := range map[string]struct {
			bearer string
			status int
		}{
			"no bearer":        {bearer: "", status: http.StatusUnauthorized},
			"a device's token": {bearer: clientBearer, status: http.StatusForbidden},
		} {
			if status, _ := testMailCall(t, ctx, "POST", "/mail/disable", refused.bearer); status != refused.status {
				t.Errorf("%s answered %d, want %d", name, status, refused.status)
			}
		}
		if status, _ := testMailCall(t, ctx, "POST", "/mail/disable", strangerBearer); status == http.StatusOK {
			t.Error("a token of a person who doesn't own the network turned mail off")
		}
		if model.GetMailNetwork(ctx, networkId) == nil {
			t.Fatal("a refused caller turned mail off")
		}
		for _, want := range []bool{true, false} {
			if status, body := testMailCall(t, ctx, "POST", "/mail/disable", ownerBearer); status != http.StatusOK || body["disabled"] != want {
				t.Fatalf("the owner's disable: %d %v, want %t", status, body, want)
			}
		}
		if status, body := testMailCall(t, ctx, "GET", "/mail/status", clientBearer); status != http.StatusOK || body["enabled"] != false || body["turned_off_time"] == nil {
			t.Fatalf("the status a receiver reads: %d %v", status, body)
		}

		// on again: behind the mxedge gate as any enable, and the same person's act as off
		if status, _ := testMailCall(t, ctx, "POST", "/mail/enable-again", ownerBearer); status != http.StatusServiceUnavailable {
			t.Errorf("on again behind a closed gate answered %d", status)
		}
		defer server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  mxedge: {enabled: true, networks: [%q]}\n", networkId))()
		if status, body := testMailCall(t, ctx, "POST", "/mail/enable", clientBearer); status != http.StatusForbidden || body["code"] != model.MailTurnedOffCode {
			t.Errorf("a device's enable after the owner's off: %d %v", status, body)
		}
		for name, refused := range map[string]struct {
			bearer string
			status int
		}{
			"no bearer":        {bearer: "", status: http.StatusUnauthorized},
			"a device's token": {bearer: clientBearer, status: http.StatusForbidden},
		} {
			if status, _ := testMailCall(t, ctx, "POST", "/mail/enable-again", refused.bearer); status != refused.status {
				t.Errorf("on again by %s answered %d, want %d", name, status, refused.status)
			}
		}
		if status, _ := testMailCall(t, ctx, "POST", "/mail/enable-again", strangerBearer); status == http.StatusOK {
			t.Error("a token of a person who doesn't own the network turned mail on again")
		}
		if model.GetMailNetwork(ctx, networkId) != nil {
			t.Fatal("a refused caller turned mail on again")
		}
		status, body := testMailCall(t, ctx, "POST", "/mail/enable-again", ownerBearer)
		mailNetwork := model.GetMailNetwork(ctx, networkId)
		if enabledTime, _ := body["enabled_time"].(float64); status != http.StatusOK || mailNetwork == nil || int64(enabledTime) != mailNetwork.CreateTime.UnixMilli() {
			t.Fatalf("the owner's on again: %d %v, row %+v", status, body, mailNetwork)
		}
		if status, again := testMailCall(t, ctx, "POST", "/mail/enable", clientBearer); status != http.StatusOK || again["enabled_time"] != body["enabled_time"] {
			t.Errorf("a device's enable once mail is on again: %d %v, first %v", status, again, body)
		}
		if status, body := testMailCall(t, ctx, "GET", "/mail/status", clientBearer); status != http.StatusOK || body["enabled"] != true || body["turned_off_time"] != nil {
			t.Fatalf("the status a receiver reads once mail is on again: %d %v", status, body)
		}
	})
}

// POST /mail/burned's callers: dark with no dns root, then for a sidecar's own client alone, so neither a sign-in nor a
// client that is no sidecar writes a record.
func TestMailBurnedRouteIsASidecars(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := fmt.Sprintf("m%s.example.", strings.ReplaceAll(server.NewId().String()[24:], "-", ""))
		if err := model.EnsureDnsRoot(ctx, root); err != nil {
			t.Fatal(err)
		}
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "mail-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), userId)
		model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "phone", "mail")
		byJwt := session.NewByJwt(networkId, userId, "mail", false, false)
		clientBearer := "Bearer " + byJwt.Client(deviceId, clientId).Testing_Sign()
		body := `{"statement":"AAAA"}`

		restoreRoot := model.Testing_SetDnsUserRoot("")
		if status, _ := testMailCallBody(t, ctx, "POST", "/mail/burned", clientBearer, body); status != http.StatusServiceUnavailable {
			t.Errorf("with no root it answered %d", status)
		}
		restoreRoot()
		defer model.Testing_SetDnsUserRoot(root)()
		if status, _ := testMailCallBody(t, ctx, "POST", "/mail/burned", "", body); status != http.StatusUnauthorized {
			t.Errorf("no bearer answered %d", status)
		}
		for name, bearer := range map[string]string{"a sign-in": "Bearer " + byJwt.Testing_Sign(), "a client that is no sidecar": clientBearer} {
			if status, _ := testMailCallBody(t, ctx, "POST", "/mail/burned", bearer, body); status == http.StatusOK || http.StatusInternalServerError <= status {
				t.Errorf("%s answered %d", name, status)
			}
		}
	})
}
