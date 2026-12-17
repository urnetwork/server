package main

// Grafana commands act on <env>-grafana.<domain> (or --grafana_url) as the
// grafana admin from vault grafana.yml. Alert routing also reads the optional
// Slack webhook from vault monitor.yml alerts.slack_webhook_url, the webhook
// the monitor's notifier posts to, and the optional Watchdog heartbeat,
// alerts.watchdog_heartbeat_url. Both are credentials: no command prints them.
// The optional alerts.settlement_page_email, the addresses settlement and
// validator pages also email, is private: no command prints it either.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/grafana"
)

// load the default dashboards into the grafana service, then reconcile the
// alert routing. --dashboards_only leaves the alert routing, and the vault
// webhook it reads, untouched.
func grafanaLoadDefaults(opts docopt.Opts) {
	grafanaUrl, adminPassword := grafanaAdminTarget(opts)
	dashboardsOnly, _ := opts.Bool("--dashboards_only")
	var routing grafana.AlertRoutingSettings
	if !dashboardsOnly {
		routing = grafanaAlertRoutingSettings()
	}
	if err := grafanaLoadDefaultsTo(context.Background(), os.Stdout, grafanaUrl, adminPassword, !dashboardsOnly, routing); err != nil {
		panic(err)
	}
}

// Upserts the default dashboards, then reconciles the alert routing only when
// reconcileAlerting is set.
func grafanaLoadDefaultsTo(ctx context.Context, out io.Writer, grafanaUrl string, adminPassword string, reconcileAlerting bool, routing grafana.AlertRoutingSettings) error {
	fmt.Fprintf(out, "Loading default dashboards into %s (folder %s)\n", grafanaUrl, grafana.FolderTitle)

	titles, public, err := grafana.LoadDefaults(ctx, grafanaUrl, "admin", adminPassword)
	if err != nil {
		return err
	}
	if reconcileAlerting {
		if err := grafanaReconcileAlerting(ctx, out, grafanaUrl, adminPassword, routing); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "Alert routing left unchanged (--dashboards_only)\n")
	}
	for _, title := range titles {
		fmt.Fprintf(out, "- %s\n", title)
	}
	// every published dashboard with its view link. the unlisted ones are in
	// no directory, so this is where the operator gets their links
	listed := []grafana.PublicDashboard{}
	unlisted := []grafana.PublicDashboard{}
	for _, pd := range public {
		if pd.Unlisted {
			unlisted = append(unlisted, pd)
		} else {
			listed = append(listed, pd)
		}
	}
	if 0 < len(listed) {
		fmt.Fprintf(out, "\nPublic dashboards (read-only, no login):\n")
		for _, pd := range listed {
			fmt.Fprintf(out, "- %s\n    %s/public-dashboards/%s\n", pd.Title, grafanaUrl, pd.AccessToken)
		}
		fmt.Fprintf(out, "\nPublic directory: %s/stats\n", grafanaUrl)
	}
	if 0 < len(unlisted) {
		fmt.Fprintf(out, "\nUnlisted public dashboards (read-only, no login; not in %s/stats or /stats.json, so give each link only to its viewers):\n", grafanaUrl)
		for _, pd := range unlisted {
			fmt.Fprintf(out, "- %s (unlisted)\n    %s/public-dashboards/%s\n", pd.Title, grafanaUrl, pd.AccessToken)
		}
	}
	return nil
}

// reconcile only the alert routing: the competition route and the Slack
// default contact point
func grafanaReconcileAlertingCommand(opts docopt.Opts) {
	grafanaUrl, adminPassword := grafanaAdminTarget(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := grafanaReconcileAlerting(ctx, os.Stdout, grafanaUrl, adminPassword, grafanaAlertRoutingSettings()); err != nil {
		panic(err)
	}
}

// send one test notification through the default contact point
func grafanaTestAlertCommand(opts docopt.Opts) {
	grafanaUrl, adminPassword := grafanaAdminTarget(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := grafanaTestAlert(ctx, os.Stdout, grafanaUrl, adminPassword, grafanaAlertRoutingSettings()); err != nil {
		panic(err)
	}
}

func grafanaAdminTarget(opts docopt.Opts) (string, string) {
	grafanaUrl, err := opts.String("--grafana_url")
	if err != nil || grafanaUrl == "" {
		env, envErr := server.Env()
		domain, domainErr := server.Domain()
		if envErr != nil || domainErr != nil {
			panic(errors.New("WARP_ENV and WARP_DOMAIN are not set. Use --grafana_url=<grafana_url>."))
		}
		grafanaUrl = fmt.Sprintf("https://%s-grafana.%s", env, domain)
	}
	adminPassword := server.Vault.RequireSimpleResource("grafana.yml").RequireString("grafana", "admin_password")
	return grafanaUrl, adminPassword
}

// The webhook is optional: an absent monitor.yml or an empty value leaves the
// default receiver as it is. A present but unreadable or malformed document
// stops the command rather than silently dropping the Slack route.
func grafanaAlertRoutingSettings() grafana.AlertRoutingSettings {
	resource, err := server.Vault.SimpleResource("monitor.yml")
	if err != nil {
		return grafana.AlertRoutingSettings{}
	}
	data, err := resource.BytesE()
	if err != nil {
		panic(errors.New("vault monitor.yml could not be read"))
	}
	settings, err := grafana.AlertRoutingSettingsFromMonitorVault(data)
	if err != nil {
		panic(err)
	}
	return settings
}

func grafanaReconcileAlerting(ctx context.Context, out io.Writer, grafanaUrl string, adminPassword string, settings grafana.AlertRoutingSettings) error {
	result, err := grafana.ReconcileAlertRouting(ctx, grafanaUrl, "admin", adminPassword, settings)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Competition warn/page alerts use existing main receiver %s; incident owner %s.\n", grafana.DefaultAlertContactName, grafana.CompetitionIncidentContact)
	if result.WatchdogConfigured {
		fmt.Fprintf(out, "The %s alert goes only to %s, the external heartbeat, about every 5 minutes; no other alert does.\n", grafana.WatchdogAlertName, grafana.WatchdogAlertContactName)
	} else {
		fmt.Fprintf(out, "Watchdog heartbeat left as it is: vault monitor.yml alerts.watchdog_heartbeat_url is empty.\n")
	}
	if result.SettlementPageConfigured {
		fmt.Fprintf(out, "Pages of %s and of %s go to %s, Slack with a channel mention, repeated every hour while they fire.\n", grafana.SettlementPageAlertServices, grafana.ValidatorPageAlertServices, grafana.SettlementPageAlertContactName)
		if result.SettlementPageEmailConfigured {
			fmt.Fprintf(out, "They also email the %d address(es) of vault monitor.yml alerts.settlement_page_email, through the same contact point and hourly repeat.\n", result.SettlementPageEmailAddresses)
			switch result.EmailTransport {
			case grafana.EmailTransportEnabled:
				fmt.Fprintf(out, "Grafana's email transport ([smtp]) is enabled.\n")
			case grafana.EmailTransportDisabled:
				fmt.Fprintf(out, "WARNING: Grafana's email transport ([smtp]) is disabled, so Grafana cannot send the settlement page email until the grafana service enables [smtp]. Slack still pages.\n")
			default:
				fmt.Fprintf(out, "WARNING: Grafana's email transport ([smtp]) could not be read. Without it Grafana cannot send the settlement page email. Slack still pages.\n")
			}
		} else {
			fmt.Fprintf(out, "Settlement page email skipped: vault monitor.yml alerts.settlement_page_email is empty, so settlement pages reach Slack only (an email integration written earlier is left as it is).\n")
		}
	} else if strings.TrimSpace(settings.SettlementPageEmail) != "" {
		fmt.Fprintf(out, "Settlement page email not written: it goes beside the settlement page Slack integration, which needs vault monitor.yml alerts.slack_webhook_url.\n")
	}
	if result.SlackConfigured {
		fmt.Fprintf(out, "Unrouted alerts go to Slack: default receiver %s (was %s)\n", result.DefaultReceiver, result.PreviousDefaultReceiver)
		fmt.Fprintf(out, "Send a test notification with: bringyourctl grafana test-alert\n")
		return nil
	}
	fmt.Fprintf(out, "Slack default contact point skipped: vault monitor.yml alerts.slack_webhook_url is empty. The default receiver stays %s.\n", result.DefaultReceiver)
	if !result.DefaultReceiverHasIntegrations {
		fmt.Fprintf(out, "WARNING: the default receiver %s has no integrations, so alerts that match no child route reach no one.\n", result.DefaultReceiver)
	}
	return nil
}

func grafanaTestAlert(ctx context.Context, out io.Writer, grafanaUrl string, adminPassword string, settings grafana.AlertRoutingSettings) error {
	result, err := grafana.SendDefaultAlertTest(ctx, grafanaUrl, "admin", adminPassword, settings)
	if err != nil {
		return err
	}
	if result.Status != "success" {
		return fmt.Errorf("Grafana could not deliver the test notification through %s after %s: %s", grafana.DefaultAlertContactName, result.Duration, result.Error)
	}
	fmt.Fprintf(out, "Grafana delivered a test notification through %s (Slack) in %s. Confirm it in the Slack channel.\n", grafana.DefaultAlertContactName, result.Duration)
	return nil
}
