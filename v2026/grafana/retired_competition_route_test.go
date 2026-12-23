// The sim-latency competition ended on 2026-12-21. Reconciliation drops its
// old canonical route from the live tree and writes none, keeps every manual
// route, and no longer needs the main integration that route named.
package grafana

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// Contacts as the live Grafana holds them: a team integration, the main
// Slack integration and the competition's historical email contact.
func existingCompetitionReceiverContacts() []grafanaContactPoint {
	return append(teamCoreContacts(),
		grafanaContactPoint{Uid: DefaultAlertContactUid, Name: DefaultAlertContactName, Type: "slack", Settings: map[string]any{"url": syntheticSlackWebhookUrl}},
		grafanaContactPoint{Uid: CompetitionAlertContactUid, Name: CompetitionAlertContactName, Type: "email", Settings: map[string]any{"addresses": CompetitionIncidentContact}},
	)
}

// The exact two-matcher signature reconciliation once wrote; additional
// matchers, routing settings or child routes make a route operator-owned.
func competitionCanonicalRoute(receiver string) map[string]any {
	return map[string]any{"receiver": receiver, "object_matchers": []any{[]any{"service", "=", "sim-latency"}, []any{"severity", "=~", "warn|page"}}}
}

// Before the competition ended, reconciliation appended its canonical route
// on every run. Now both old forms, to the main receiver and to the historical
// email contact, are dropped, every other route keeps its place, contacts are
// not written, and a second run changes nothing.
func TestReconcileAlertRoutingDropsTheRetiredCompetitionRoute(t *testing.T) {
	resembling := competitionCanonicalRoute(CompetitionAlertContactName)
	resembling["group_wait"] = "5s"
	otherReceiver := competitionCanonicalRoute("team-core")
	teamRoute := map[string]any{"receiver": "team-core", "object_matchers": []any{[]any{"team", "=", "core"}}}
	kept := []any{teamRoute, resembling, otherReceiver}
	policy := map[string]any{
		"receiver": DefaultAlertContactName,
		"group_by": []any{"alertname"},
		"routes": []any{
			teamRoute,
			competitionCanonicalRoute(CompetitionAlertContactName),
			resembling,
			competitionCanonicalRoute(DefaultAlertContactName),
			otherReceiver,
		},
	}
	wantRoutes, err := json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	contacts := existingCompetitionReceiverContacts()
	beforeContacts, err := json.Marshal(contacts)
	if err != nil {
		t.Fatal(err)
	}
	fake, server := newFakeAlertingGrafana(t, contacts, policy)
	for pass := 0; pass < 2; pass++ {
		if _, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{}); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		storedContacts, storedPolicy, _ := fake.snapshot()
		routes, err := json.Marshal(storedPolicy["routes"])
		if err != nil {
			t.Fatal(err)
		}
		if string(routes) != string(wantRoutes) {
			t.Fatalf("pass %d routes = %s, want %s", pass, routes, wantRoutes)
		}
		if storedPolicy["receiver"] != DefaultAlertContactName {
			t.Fatalf("pass %d root receiver = %v", pass, storedPolicy["receiver"])
		}
		afterContacts, err := json.Marshal(storedContacts)
		if err != nil {
			t.Fatal(err)
		}
		if string(afterContacts) != string(beforeContacts) {
			t.Fatalf("pass %d changed contacts", pass)
		}
	}
	for _, write := range fake.recordedWrites() {
		if write.method != http.MethodPut || write.path != "/api/v1/provisioning/policies" {
			t.Fatalf("unexpected write: %+v", write)
		}
	}
}

// The competition route was the only reason reconciliation refused a Grafana
// without the main integration. Without a webhook it now leaves the root
// receiver as it is and reports that it reaches no one.
func TestReconcileAlertRoutingWithoutMainIntegrationReportsTheRoot(t *testing.T) {
	fake, server := newFakeAlertingGrafana(t, teamCoreContacts(), unroutedToNobodyPolicy())
	result, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{})
	if err != nil {
		t.Fatal(err)
	}
	want := AlertRoutingResult{PreviousDefaultReceiver: "empty", DefaultReceiver: "empty"}
	if result != want {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	_, storedPolicy, _ := fake.snapshot()
	routes, err := json.Marshal(storedPolicy["routes"])
	if err != nil {
		t.Fatal(err)
	}
	if string(routes) != `[{"object_matchers":[["team","=","core"],["service","!=","sim-latency"]],"receiver":"team-core"}]` {
		t.Fatalf("routes = %s", routes)
	}
	for _, write := range fake.recordedWrites() {
		if write.path != "/api/v1/provisioning/policies" {
			t.Fatalf("unexpected write: %+v", write)
		}
	}
}

// Only the exact signatures reconciliation once wrote are dropped; a shared
// service or contact name does not make a route the competition's.
func TestCompetitionManagedRouteRequiresExactSignature(t *testing.T) {
	for _, receiver := range []string{CompetitionAlertContactName, DefaultAlertContactName} {
		if !managedCompetitionRoute(competitionCanonicalRoute(receiver)) {
			t.Fatal("canonical signature was not recognized")
		}
	}
	for _, c := range []struct {
		Name  string
		Route map[string]any
	}{
		{Name: "custom-receiver", Route: competitionCanonicalRoute("synthetic-manual-receiver")},
		{Name: "unrelated-email-use", Route: map[string]any{"receiver": CompetitionAlertContactName, "object_matchers": []any{[]any{"service", "=", "synthetic-other"}}}},
		{Name: "only-service", Route: map[string]any{"receiver": DefaultAlertContactName, "object_matchers": []any{[]any{"service", "=", "sim-latency"}}}},
		{Name: "extra-setting", Route: map[string]any{"receiver": DefaultAlertContactName, "object_matchers": []any{[]any{"service", "=", "sim-latency"}, []any{"severity", "=~", "warn|page"}}, "continue": false}},
		{Name: "wrong-severity", Route: map[string]any{"receiver": DefaultAlertContactName, "object_matchers": []any{[]any{"service", "=", "sim-latency"}, []any{"severity", "=", "page"}}}},
	} {
		if managedCompetitionRoute(c.Route) {
			t.Errorf("%s was classified as the competition's route", c.Name)
		}
	}
}
