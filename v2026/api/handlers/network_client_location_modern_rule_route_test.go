package handlers

// find-providers2 over http, through the handlers the api serves, answers
// only modern providers, whatever the request sent (owner, 2026-12-09:
// "apply the modern provider gates so that all providers support pq tls to
// the operator"; model.FindProviders2ForLookup).

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The client ids of the answer to body, as a set.
func modernRuleRouteFind(t testing.TB, handler http.HandlerFunc, body string, authorization string) map[server.Id]bool {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler(recorder, findProviders2RouteRequest(body, authorization))
	if recorder.Code != http.StatusOK {
		t.Fatalf("find-providers2 answered %d: %q", recorder.Code, recorder.Body.String())
	}
	var result struct {
		Providers []struct {
			ClientId server.Id `json:"client_id"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatalf("the answer is not the json result: %s (%q)", err, recorder.Body.String())
	}
	clientIds := map[server.Id]bool{}
	for _, provider := range result.Providers {
		clientIds[provider.ClientId] = true
	}
	return clientIds
}

// The client ids, as a set.
func modernRuleRouteSet(clientIds ...server.Id) map[server.Id]bool {
	set := map[server.Id]bool{}
	for _, clientId := range clientIds {
		set[clientId] = true
	}
	return set
}

// A request that does not ask for modern providers, as an app with
// post-quantum off sends it, is answered with the modern native and the
// modern Online member and with neither provider that is not modern: in every
// rank mode, force_minimum and selector mode, with or without a credential,
// and with require_modern_provider sent false. A provider named by client id
// is answered only when modern. Before the rule each of these answered the
// providers that are not modern too.
func TestFindProviders2RouteAnswersOnlyModernProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := model.Testing_PublishModernRuleFixture(ctx)
		modern := modernRuleRouteSet(fixture.ModernClientIds()...)
		free := qualityPoolRouteCredential(t, ctx, false, false)
		pro := qualityPoolRouteCredential(t, ctx, true, false)
		namedModern := model.Testing_CreateNamedProvider(ctx, server.NewId(), true)
		namedClassical := model.Testing_CreateNamedProvider(ctx, server.NewId(), false)
		location := fixture.LocationId.String()

		for _, handler := range findProviders2RouteHandlers() {
			for _, c := range []struct {
				name          string
				body          string
				authorization string
			}{
				{name: "default rank mode", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10}`, location)},
				{name: "quality, free", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10, "rank_mode": "quality"}`, location), authorization: free},
				{name: "quality, pro", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10, "rank_mode": "quality"}`, location), authorization: pro},
				{name: "speed", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10, "rank_mode": "speed"}`, location)},
				{name: "online", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10, "rank_mode": "online"}`, location)},
				{name: "force minimum", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10, "rank_mode": "speed", "force_minimum": true}`, location)},
				{name: "require_modern_provider false", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10, "rank_mode": "speed", "require_modern_provider": false}`, location)},
				{name: "selector mode", body: fmt.Sprintf(`{"specs": [{"location_id": %q}], "count": 10, "rank_mode": "speed", "select": {"ip": "ipv4", "protocol": "dualproto"}}`, location)},
			} {
				answered := modernRuleRouteFind(t, handler, c.body, c.authorization)
				// force_minimum and online draw no tier order: every modern
				// member, never another
				if !maps.Equal(answered, modern) {
					t.Fatalf("%s: answered %v, want the modern providers %v (not modern: %v)", c.name, answered, fixture.ModernClientIds(), fixture.NonModernClientIds())
				}
			}

			named := modernRuleRouteFind(t, handler, fmt.Sprintf(`{"specs": [{"client_id": %q}, {"client_id": %q}], "count": 2, "rank_mode": "speed"}`, namedModern, namedClassical), "")
			if !maps.Equal(named, modernRuleRouteSet(namedModern)) {
				t.Fatalf("named providers: answered %v, want only the modern %s (classical %s)", named, namedModern, namedClassical)
			}
		}
	})
}
