// The settlement page email in reconcile-alerting's output: how many
// addresses and whether Grafana can send email, never an address or the
// webhook; with the address unset, a line that says the email was skipped.
package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/grafana"
)

// A synthetic recipient on a domain reserved for documentation.
const grafanaTestSettlementPageEmail = "pages@example.com"

func TestGrafanaReconcileAlertingReportsTheSettlementPageEmail(t *testing.T) {
	webhookUrl := "https://hooks.slack.example/services/T0/B0/" + grafanaTestWebhookSecret

	grafanaUrl := newGrafanaAlertingFake(t).URL
	var emailed bytes.Buffer
	if err := grafanaReconcileAlerting(context.Background(), &emailed, grafanaUrl, "secret", grafana.AlertRoutingSettings{
		SlackWebhookUrl:     webhookUrl,
		SettlementPageEmail: grafanaTestSettlementPageEmail,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emailed.String(), "Slack with a channel mention") ||
		!strings.Contains(emailed.String(), "also email the 1 address(es) of vault monitor.yml alerts.settlement_page_email") ||
		!strings.Contains(emailed.String(), "WARNING: Grafana's email transport ([smtp]) is disabled") {
		t.Fatalf("output with the address = %q", emailed.String())
	}

	// the address unset: the email is skipped, said so, and Slack still pages
	var skipped bytes.Buffer
	if err := grafanaReconcileAlerting(context.Background(), &skipped, newGrafanaAlertingFake(t).URL, "secret", grafana.AlertRoutingSettings{
		SlackWebhookUrl: webhookUrl,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(skipped.String(), "Slack with a channel mention") ||
		!strings.Contains(skipped.String(), "Settlement page email skipped: vault monitor.yml alerts.settlement_page_email is empty") ||
		strings.Contains(skipped.String(), "[smtp]") {
		t.Fatalf("output without the address = %q", skipped.String())
	}

	// the webhook unset: no settlement page is written, the email included
	var unwritten bytes.Buffer
	if err := grafanaReconcileAlerting(context.Background(), &unwritten, grafanaUrl, "secret", grafana.AlertRoutingSettings{
		SettlementPageEmail: grafanaTestSettlementPageEmail,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unwritten.String(), "Settlement page email not written") {
		t.Fatalf("output without the webhook = %q", unwritten.String())
	}

	for _, output := range []string{emailed.String(), skipped.String(), unwritten.String()} {
		if strings.Contains(output, grafanaTestSettlementPageEmail) || strings.Contains(output, "example.com") ||
			strings.Contains(output, grafanaTestWebhookSecret) || strings.Contains(output, "hooks.slack.example") {
			t.Fatalf("output quotes the address or the webhook: %q", output)
		}
	}
}

// The address comes from vault monitor.yml alerts.settlement_page_email; an
// absent document or key leaves it empty.
func TestGrafanaAlertRoutingSettingsReadTheSettlementPageEmail(t *testing.T) {
	t.Setenv("WARP_ENV", "local")
	t.Setenv("WARP_VAULT_HOME", t.TempDir())
	if settings := grafanaAlertRoutingSettings(); settings.SettlementPageEmail != "" {
		t.Fatalf("absent monitor.yml settings = %+v", settings)
	}
	popWithout := server.Vault.PushSimpleResource("monitor.yml", []byte("alerts:\n  slack_webhook_url: https://hooks.slack.example/services/T0/B0/"+grafanaTestWebhookSecret+"\n"))
	if settings := grafanaAlertRoutingSettings(); settings.SettlementPageEmail != "" || settings.SlackWebhookUrl == "" {
		t.Fatal("monitor.yml without the key gave a settlement page email, or no webhook")
	}
	popWithout()
	pop := server.Vault.PushSimpleResource("monitor.yml", []byte("alerts:\n  slack_webhook_url: https://hooks.slack.example/services/T0/B0/"+grafanaTestWebhookSecret+"\n  settlement_page_email: \" "+grafanaTestSettlementPageEmail+" \"\n"))
	defer pop()
	if settings := grafanaAlertRoutingSettings(); settings.SettlementPageEmail != grafanaTestSettlementPageEmail {
		t.Fatal("monitor.yml alerts.settlement_page_email was not read")
	}
}
