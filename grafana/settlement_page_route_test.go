// The settlement page route (alert_routing.go) takes the pages of the services
// warp's settlement rules name. Neither module depends on the other, so the
// rules are compared when warp is checked out beside server, as at the mono
// root; without warp there is nothing to compare.
package grafana

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every page of warp's settlement rule files matches the route's services, so
// no settlement page falls through to the default receiver unmentioned, as
// StLedgerV2CommitWindowAtRisk did on 2026-12-11.
func TestSettlementPageRouteTakesEverySettlementPage(t *testing.T) {
	services := regexp.MustCompile("^(?:" + SettlementPageAlertServices + ")$")
	pages := 0
	for _, name := range []string{"sn-epoch-steps.yml", "st-ledger-v2.yml", "settlement-v2-watcher.yml"} {
		body, err := os.ReadFile(filepath.Join("..", "..", "warp", "grafana", "alerting", name))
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
					Labels map[string]string `yaml:"labels"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		}
		if err := yaml.Unmarshal(body, &provisioning); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, group := range provisioning.Groups {
			for _, rule := range group.Rules {
				if rule.Labels["severity"] != "page" {
					continue
				}
				pages += 1
				if !services.MatchString(rule.Labels["service"]) {
					t.Errorf("warp %s rule %s pages as service %q, which the settlement page route (%s) does not take", name, rule.Uid, rule.Labels["service"], SettlementPageAlertServices)
				}
			}
		}
	}
	if pages == 0 {
		t.Skip("warp's settlement rules are not checked out beside server")
	}
}
