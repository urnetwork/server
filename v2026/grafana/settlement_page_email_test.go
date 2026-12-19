// The settlement page email (owner, 2026-12-14: "Slack @channel + email me"):
// settlement pages reach an email integration beside the Slack one, whose
// addresses come only from vault monitor.yml. Synthetic fixtures against the
// fake Grafana of alert_routing_test.go; no network.
package grafana

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Synthetic recipients on domains reserved for documentation, as the vault
// could write them: padded, with Grafana's separators, one repeated. The real
// address lives only in vault monitor.yml.
const syntheticSettlementPageEmail = " pages@example.com; oncall@example.net ,pages@example.com\n"

// The same recipients as the reconcile writes them.
const syntheticSettlementPageAddresses = "pages@example.com;oncall@example.net"

func settlementPageEmailSettings() AlertRoutingSettings {
	return AlertRoutingSettings{
		SlackWebhookUrl:      syntheticSlackWebhookUrl,
		WatchdogHeartbeatUrl: syntheticWatchdogHeartbeatUrl,
		SettlementPageEmail:  syntheticSettlementPageEmail,
	}
}

// Pages of each settlement service, as warp's rules label them.
func settlementPageLabels() []map[string]string {
	return []map[string]string{
		{"alertname": "StLedgerV2CommitWindowAtRisk", "service": "sn-settlement-v2", "severity": "page", "grafana_folder": "urnetwork alerts"},
		{"alertname": "SnEpochStepMissed", "service": "sn-settlement", "severity": "page", "epoch": "10", "step": "deposit"},
		{"alertname": "SettlementV2WatcherNoRun", "service": "sn-settlement-v2-watcher", "severity": "page"},
	}
}

// Warnings of the settlement services and every other alert: never the
// settlement page receiver.
func notSettlementPageLabels() []map[string]string {
	return []map[string]string{
		{"alertname": "SnEpochStepLate", "service": "sn-settlement", "severity": "warn", "epoch": "10", "step": "deposit"},
		{"alertname": "StLedgerV2UsagePrecomputeBehind", "service": "sn-settlement-v2", "severity": "warn"},
		{"alertname": "SettlementV2WatcherLagging", "service": "sn-settlement-v2-watcher", "severity": "warn"},
		{"alertname": "DbArchiveRunOver168h", "service": "db-archive", "severity": "page"},
		{"alertname": "SimLatencyStale", "service": "sim-latency", "severity": "page"},
	}
}

// The routes the reconcile leaves on slackRootPolicy with the heartbeat: the
// settlement and validator page routes to both integrations, with their
// hourly repeat.
const settlementPageRoutesJson = `[{"group_by":["alertname"],"group_interval":"1m","group_wait":"30s","object_matchers":[["alertname","=","Watchdog"],["service","=","watchdog"]],"receiver":"urnetwork-watchdog","repeat_interval":"5m"},` +
	settlementPageRouteJson + `,` + validatorPageRouteJson + `,` +
	`{"object_matchers":[["team","=","core"],["service","!=","sim-latency"]],"receiver":"team-core"},` +
	`{"object_matchers":[["service","=","sim-latency"],["severity","=~","warn|page"]],"receiver":"urnetwork-default"}]`

// With the vault address, every settlement page reaches two integrations of
// the one settlement page receiver: Slack with the channel mention, and email
// to exactly the vault's addresses, both on the route's hourly repeat.
// Warnings, other services' pages, competition alerts and the Watchdog are
// routed as before, and none reaches the email. Reconciling again rewrites
// the email integration in place, before the policy that names its receiver,
// and reports Grafana's email transport.
func TestAlertRoutingPagesSettlementBySlackAndEmail(t *testing.T) {
	fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	fake.serveAdminSettings(`{"smtp":{"enabled":"false","password":"*********"},"security":{"admin_user":"admin"}}`)

	for i := 0; i < 2; i++ {
		result, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", settlementPageEmailSettings())
		if err != nil {
			t.Fatal(err)
		}
		want := AlertRoutingResult{
			PreviousDefaultReceiver:        DefaultAlertContactName,
			DefaultReceiver:                DefaultAlertContactName,
			DefaultReceiverHasIntegrations: true,
			SlackConfigured:                true,
			WatchdogConfigured:             true,
			SettlementPageConfigured:       true,
			SettlementPageEmailConfigured:  true,
			SettlementPageEmailAddresses:   2,
			EmailTransport:                 EmailTransportDisabled,
		}
		if result != want {
			t.Fatalf("pass %d: result = %+v, want %+v", i, result, want)
		}
	}

	for _, labels := range settlementPageLabels() {
		reached := fake.integrationsFor(labels)
		if len(reached) != 2 {
			t.Fatalf("%v reaches %+v, want the settlement page's Slack and email integrations", labels, reached)
		}
		byUid := map[string]grafanaContactPoint{}
		for _, integration := range reached {
			byUid[integration.Uid] = integration
		}
		slack, email := byUid[SettlementPageAlertContactUid], byUid[SettlementPageEmailContactUid]
		if slack.Name != SettlementPageAlertContactName || slack.Type != "slack" || slack.Settings["url"] != syntheticSlackWebhookUrl ||
			slack.Settings["mentionChannel"] != "channel" || len(slack.Settings) != 2 || slack.DisableResolveMessage {
			t.Fatalf("%v reaches Slack integration %+v", labels, slack)
		}
		if email.Name != SettlementPageAlertContactName || email.Type != "email" || email.Settings["addresses"] != syntheticSettlementPageAddresses ||
			len(email.Settings) != 1 || email.DisableResolveMessage {
			t.Fatalf("%v reaches email integration %+v", labels, email)
		}
	}
	for _, labels := range notSettlementPageLabels() {
		if reached := fake.integrationsFor(labels); len(reached) != 1 || reached[0].Uid != DefaultAlertContactUid {
			t.Errorf("%v reaches %+v, want only the Slack default", labels, reached)
		}
	}
	if reached := fake.integrationsFor(watchdogAlertLabels()); len(reached) != 1 || reached[0].Uid != WatchdogAlertContactUid {
		t.Fatalf("the Watchdog reaches %+v", reached)
	}

	_, storedPolicy, _ := fake.snapshot()
	if routes, _ := json.Marshal(storedPolicy["routes"]); string(routes) != settlementPageRoutesJson {
		t.Fatalf("routes = %s", routes)
	}

	// created once, then rewritten in place, each time before the policy; the
	// transport is only read
	creates, rewrites := 0, 0
	lastContact, lastPolicy := -1, -1
	for i, write := range fake.recordedWrites() {
		switch {
		case write.method == http.MethodPost && strings.Contains(write.body, `"uid":"`+SettlementPageEmailContactUid+`"`):
			creates++
			lastContact = i
		case write.method == http.MethodPut && write.path == "/api/v1/provisioning/contact-points/"+SettlementPageEmailContactUid:
			rewrites++
			lastContact = i
		case write.path == "/api/v1/provisioning/policies":
			lastPolicy = i
		case strings.HasPrefix(write.path, "/api/admin/"):
			t.Fatalf("the transport check wrote %+v", write)
		}
	}
	if creates != 1 || rewrites != 1 || lastPolicy < lastContact {
		t.Fatalf("settlement page email creates = %d, rewrites = %d, writes = %+v", creates, rewrites, fake.recordedWrites())
	}
}

// Without the vault address the reconcile writes no email integration and
// has no default address: settlement pages reach the Slack one only, and the
// transport is not read. An email integration an earlier reconcile wrote is
// left as it is, as the heartbeat is without its url.
func TestAlertRoutingWithoutSettlementPageEmailPagesSlackOnly(t *testing.T) {
	fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	fake.serveAdminSettings(`{"smtp":{"enabled":"true"}}`)
	for _, email := range []string{"", " \n "} {
		result, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{
			SlackWebhookUrl:     syntheticSlackWebhookUrl,
			SettlementPageEmail: email,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !result.SettlementPageConfigured || result.SettlementPageEmailConfigured || result.SettlementPageEmailAddresses != 0 || result.EmailTransport != "" {
			t.Fatalf("email %q: result = %+v", email, result)
		}
	}
	for _, labels := range settlementPageLabels() {
		if reached := fake.integrationsFor(labels); len(reached) != 1 || reached[0].Uid != SettlementPageAlertContactUid {
			t.Fatalf("%v reaches %+v, want only the settlement page Slack integration", labels, reached)
		}
	}
	for _, write := range fake.recordedWrites() {
		if strings.Contains(write.body, `"email"`) || strings.Contains(write.body, SettlementPageEmailContactUid) || strings.Contains(write.path, SettlementPageEmailContactUid) {
			t.Fatalf("an email integration was written without the vault address: %+v", write)
		}
	}

	if _, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", settlementPageEmailSettings()); err != nil {
		t.Fatal(err)
	}
	_, before, _ := fake.snapshot()
	beforeRoutes, _ := json.Marshal(before["routes"])
	writes := len(fake.recordedWrites())
	result, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{
		SlackWebhookUrl:      syntheticSlackWebhookUrl,
		WatchdogHeartbeatUrl: syntheticWatchdogHeartbeatUrl,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.SettlementPageConfigured || result.SettlementPageEmailConfigured {
		t.Fatalf("result = %+v", result)
	}
	for _, write := range fake.recordedWrites()[writes:] {
		if strings.Contains(write.path, SettlementPageEmailContactUid) || strings.Contains(write.body, SettlementPageEmailContactUid) {
			t.Fatalf("the earlier email integration was written without the vault address: %+v", write)
		}
	}
	_, after, _ := fake.snapshot()
	if afterRoutes, _ := json.Marshal(after["routes"]); string(afterRoutes) != string(beforeRoutes) {
		t.Fatalf("routes = %s, want %s", afterRoutes, beforeRoutes)
	}
	for _, labels := range settlementPageLabels() {
		reached := fake.integrationsFor(labels)
		if len(reached) != 2 {
			t.Fatalf("%v reaches %+v, want the Slack integration and the earlier email one", labels, reached)
		}
		for _, integration := range reached {
			if integration.Uid == SettlementPageEmailContactUid && integration.Settings["addresses"] != syntheticSettlementPageAddresses {
				t.Fatalf("the earlier email integration changed: %+v", integration)
			}
		}
	}
}

// The email goes beside the settlement page's Slack integration: without the
// webhook nothing of the settlement page is written, the email included.
func TestAlertRoutingWritesNoSettlementPageEmailWithoutSlack(t *testing.T) {
	fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	result, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{SettlementPageEmail: syntheticSettlementPageEmail})
	if err != nil {
		t.Fatal(err)
	}
	if result.SettlementPageConfigured || result.SettlementPageEmailConfigured || result.EmailTransport != "" {
		t.Fatalf("result = %+v", result)
	}
	for _, write := range fake.recordedWrites() {
		if write.path != "/api/v1/provisioning/policies" {
			t.Fatalf("write without the webhook: %+v", write)
		}
	}
}

// A malformed address is refused before any request, without quoting it, so
// a typo in the vault is not taken for a working email.
func TestAlertRoutingRefusesAMalformedSettlementPageEmail(t *testing.T) {
	fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	for _, email := range []string{
		"pages-at-example.com",
		"Pages <pages@example.com>",
		"<pages@example.com>",
		"pages@example.com; pages at example.net",
		";",
		" , ;\n",
	} {
		_, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{
			SlackWebhookUrl:     syntheticSlackWebhookUrl,
			SettlementPageEmail: email,
		})
		if err == nil || !strings.Contains(err.Error(), "alerts.settlement_page_email") || strings.Contains(err.Error(), "example") || strings.Contains(err.Error(), "@") {
			t.Errorf("email %q: error = %v", email, err)
		}
	}
	if _, _, requestCount := fake.snapshot(); requestCount != 0 {
		t.Fatalf("malformed addresses reached Grafana %d times", requestCount)
	}
}

// A Grafana error that quotes the addresses names none of them, and the policy
// that would name the receiver is not written.
func TestAlertRoutingKeepsTheSettlementPageAddressesOutOfErrors(t *testing.T) {
	fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	fake.failContactWrites(SettlementPageEmailContactUid, http.StatusBadRequest, `{"message":"invalid addresses \"pages@example.com;oncall@example.net\": oncall@example.net refused"}`)
	_, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", settlementPageEmailSettings())
	if err == nil || !strings.Contains(err.Error(), "settlement page email") || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(err.Error(), "example.com") || strings.Contains(err.Error(), "example.net") {
		t.Fatalf("error quotes an address: %v", err)
	}
	for _, write := range fake.recordedWrites() {
		if write.path == "/api/v1/provisioning/policies" {
			t.Fatalf("policy written after the email write failed: %+v", write)
		}
	}

	// an address that ends another is not left in part
	fake, server = newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	fake.failContactWrites(SettlementPageEmailContactUid, http.StatusBadRequest, `{"message":"refused zq-pages@example.com"}`)
	_, err = ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{
		SlackWebhookUrl:     syntheticSlackWebhookUrl,
		SettlementPageEmail: "pages@example.com;zq-pages@example.com",
	})
	if err == nil || !strings.Contains(err.Error(), "refused [redacted]") || strings.Contains(err.Error(), "zq-") || strings.Contains(err.Error(), "example.com") {
		t.Fatalf("error = %v", err)
	}
}

// Grafana sends no email without its [smtp] transport, and accepts an email
// integration either way, so the reconcile reports the transport as Grafana's
// settings give it; an answer it cannot read is unknown, not an error.
func TestAlertRoutingReportsGrafanaEmailTransport(t *testing.T) {
	for _, c := range []struct {
		settings string
		want     string
	}{
		{settings: `{"smtp":{"enabled":"true","host":"smtp.example:587","password":"*********"}}`, want: EmailTransportEnabled},
		{settings: `{"smtp":{"enabled":"false","host":"localhost:25"}}`, want: EmailTransportDisabled},
		{settings: `{"smtp":{"enabled":"sometimes"}}`, want: EmailTransportUnknown},
		{settings: `{"smtp":{"enabled":true}}`, want: EmailTransportUnknown},
		{settings: `{"security":{"admin_user":"admin"}}`, want: EmailTransportUnknown},
		{settings: `not json`, want: EmailTransportUnknown},
		// 404
		{settings: "", want: EmailTransportUnknown},
	} {
		fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
		fake.serveAdminSettings(c.settings)
		result, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", AlertRoutingSettings{
			SlackWebhookUrl:     syntheticSlackWebhookUrl,
			SettlementPageEmail: "pages@example.com",
		})
		if err != nil {
			t.Fatalf("settings %q: %v", c.settings, err)
		}
		if !result.SettlementPageEmailConfigured || result.SettlementPageEmailAddresses != 1 || result.EmailTransport != c.want {
			t.Errorf("settings %q: result = %+v, want transport %q", c.settings, result, c.want)
		}
	}
}

// The address is read from vault monitor.yml alerts.settlement_page_email and
// from nowhere else.
func TestAlertRoutingSettingsReadTheSettlementPageEmailFromMonitorVault(t *testing.T) {
	settings, err := AlertRoutingSettingsFromMonitorVault([]byte("alerts:\n  slack_webhook_url: " + syntheticSlackWebhookUrl + "\n  settlement_page_email: \" pages@example.com \"\n"))
	if err != nil || settings.SettlementPageEmail != "pages@example.com" || settings.SlackWebhookUrl != syntheticSlackWebhookUrl {
		t.Fatalf("settings = %+v, err = %v", settings, err)
	}
	for _, document := range []string{
		"",
		"alerts:\n  slack_webhook_url: " + syntheticSlackWebhookUrl + "\n",
		"settlement_page_email: pages@example.com\n",
		"alerts:\n  settlement_page_email: \"\"\n",
	} {
		settings, err := AlertRoutingSettingsFromMonitorVault([]byte(document))
		if err != nil || settings.SettlementPageEmail != "" {
			t.Errorf("document %q: settings = %+v, err = %v", document, settings, err)
		}
	}
}

// The repo is public and the address private: the routing code names no
// address beyond the public competition contact. A fixed address in code
// would also bypass the vault.
func TestAlertRoutingNamesNoPrivateAddress(t *testing.T) {
	addressPattern := regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	for _, path := range []string{"alert_routing.go", "competition_routing_validation.go", "../bringyourctl/grafana.go"} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, address := range addressPattern.FindAllString(string(body), -1) {
			if address != CompetitionIncidentContact {
				t.Errorf("%s names the address %q; settlement page addresses belong in vault monitor.yml", path, address)
			}
		}
	}
}
