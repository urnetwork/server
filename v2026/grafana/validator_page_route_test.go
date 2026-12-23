// Validator pages (owner, 2026-12-16: "Validator pages @channel + email"): the
// pages of the SN25 validator services reach the settlement page receiver, its
// Slack channel mention and its email, on an hourly repeat. Synthetic fixtures
// against the fake Grafana of alert_routing_test.go; no network.
package grafana

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The validator page route as the reconcile writes it.
const validatorPageRouteJson = `{"group_by":["alertname"],"group_interval":"5m","group_wait":"30s",` +
	`"object_matchers":[["service","=~","sn-validator|sn-validator-api"],["severity","=","page"]],` +
	`"receiver":"urnetwork-settlement-page","repeat_interval":"1h"}`

// Checks that labels reach exactly the settlement page receiver's Slack
// integration, with the channel mention, and its email integration.
func assertReachesThePageReceiver(t *testing.T, fake *fakeAlertingGrafana, labels map[string]string) {
	t.Helper()
	reached := fake.integrationsFor(labels)
	byUid := map[string]grafanaContactPoint{}
	for _, integration := range reached {
		byUid[integration.Uid] = integration
	}
	slack, slackOk := byUid[SettlementPageAlertContactUid]
	email, emailOk := byUid[SettlementPageEmailContactUid]
	if len(reached) != 2 || !slackOk || !emailOk {
		t.Errorf("%v reaches %+v, want the settlement page receiver's Slack and email integrations", labels, reached)
		return
	}
	if slack.Name != SettlementPageAlertContactName || slack.Type != "slack" || slack.Settings["url"] != syntheticSlackWebhookUrl ||
		slack.Settings["mentionChannel"] != "channel" || slack.DisableResolveMessage {
		t.Errorf("%v reaches Slack integration %+v, want the channel mention", labels, slack)
	}
	if email.Name != SettlementPageAlertContactName || email.Type != "email" || email.Settings["addresses"] != syntheticSettlementPageAddresses {
		t.Errorf("%v reaches email integration %+v", labels, email)
	}
}

// On 2026-12-15 SnRuntimeUpgradePending (service sn-validator, severity page)
// fired 95 minutes before runtime 506 was enacted, and again before 507. No
// child route took sn-validator, so it went to the root receiver: one Slack
// post in the shared channel, no mention, no email, and Grafana's 4-hour
// repeat. It reached no one who acts before either enactment. After the
// reconcile every page of sn-validator and sn-validator-api reaches the
// settlement page receiver (Slack @channel + email) on the validator page
// route, which repeats hourly; their warnings and lookalike services stay on
// the default receiver.
func TestAlertRoutingPagesTheValidatorWithAChannelMentionAndEmail(t *testing.T) {
	fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	for i := 0; i < 2; i++ {
		if _, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", settlementPageEmailSettings()); err != nil {
			t.Fatal(err)
		}
	}

	for _, labels := range []map[string]string{
		{"alertname": "SnRuntimeUpgradePending", "service": "sn-validator", "severity": "page", "signal": "multisig", "grafana_folder": "urnetwork alerts"},
		{"alertname": "SnValidatorSteeringStuck", "service": "sn-validator", "severity": "page"},
		{"alertname": "SnValidatorApiLaneOff", "service": "sn-validator-api", "severity": "page"},
	} {
		assertReachesThePageReceiver(t, fake, labels)
	}
	for _, labels := range []map[string]string{
		{"alertname": "SnRuntimeUpgradeWatchStale", "service": "sn-validator", "severity": "warn"},
		{"alertname": "SnValidatorApiLaneDegraded", "service": "sn-validator-api", "severity": "warn"},
		{"alertname": "SnValidatorProgressDown", "service": "sn-validator-extra", "severity": "page"},
		{"alertname": "SnValidatorProgressDown", "service": "sn-validator", "severity": "pages"},
	} {
		if reached := fake.integrationsFor(labels); len(reached) != 1 || reached[0].Uid != DefaultAlertContactUid {
			t.Errorf("%v reaches %+v, want only the Slack default", labels, reached)
		}
	}
	// settlement pages and the Watchdog are routed as before
	for _, labels := range settlementPageLabels() {
		assertReachesThePageReceiver(t, fake, labels)
	}
	if reached := fake.integrationsFor(watchdogAlertLabels()); len(reached) != 1 || reached[0].Uid != WatchdogAlertContactUid {
		t.Fatalf("the Watchdog reaches %+v", reached)
	}

	// one validator page route, right after the settlement page route, with
	// the hourly repeat
	_, storedPolicy, _ := fake.snapshot()
	routes, _ := storedPolicy["routes"].([]any)
	validatorRoutes := 0
	for i, value := range routes {
		encoded, _ := json.Marshal(value)
		if !strings.Contains(string(encoded), "sn-validator") {
			continue
		}
		validatorRoutes++
		if string(encoded) != validatorPageRouteJson {
			t.Errorf("validator route %d = %s, want %s", i, encoded, validatorPageRouteJson)
		}
		if i == 0 {
			t.Errorf("validator route is first, want it after the settlement page route")
			continue
		}
		if previous, _ := json.Marshal(routes[i-1]); string(previous) != settlementPageRouteJson {
			t.Errorf("validator route %d follows %s, want the settlement page route", i, previous)
		}
	}
	if validatorRoutes != 1 {
		t.Fatalf("validator routes = %d in %v", validatorRoutes, routes)
	}
}

// Every page of warp's validator rule files reaches the page receiver after
// the reconcile, and every warning stays on the default receiver. Neither
// module depends on the other, so the rules are read when warp is checked out
// beside server, as at the mono root; without warp there is nothing to read.
func TestValidatorPageRouteTakesEveryValidatorPage(t *testing.T) {
	directory := filepath.Join("..", "..", "warp", "grafana", "alerting")
	names, err := filepath.Glob(filepath.Join(directory, "sn-validator*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	names = append(names, filepath.Join(directory, "sn-runtime-upgrade.yml"))
	sort.Strings(names)

	fake, server := newFakeAlertingGrafana(t, slackRootContacts(), slackRootPolicy())
	if _, err := ReconcileAlertRouting(context.Background(), server.URL, "admin", "secret", settlementPageEmailSettings()); err != nil {
		t.Fatal(err)
	}
	pages, warnings := 0, 0
	for _, name := range names {
		body, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var provisioning struct {
			Groups []struct {
				Rules []struct {
					Uid    string            `yaml:"uid"`
					Title  string            `yaml:"title"`
					Labels map[string]string `yaml:"labels"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		}
		if err := yaml.Unmarshal(body, &provisioning); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, group := range provisioning.Groups {
			for _, rule := range group.Rules {
				labels := map[string]string{"alertname": rule.Title}
				for key, value := range rule.Labels {
					labels[key] = value
				}
				switch labels["severity"] {
				case "page":
					pages++
					assertReachesThePageReceiver(t, fake, labels)
				case "warn":
					warnings++
					if reached := fake.integrationsFor(labels); len(reached) != 1 || reached[0].Uid != DefaultAlertContactUid {
						t.Errorf("warp %s rule %s (a warning) reaches %+v, want only the Slack default", filepath.Base(name), rule.Uid, reached)
					}
				}
			}
		}
	}
	if pages == 0 {
		t.Skip("warp's validator rules are not checked out beside server")
	}
	if warnings == 0 {
		t.Fatalf("no validator warnings read from %v", names)
	}
}
