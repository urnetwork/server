//go:build sidecar_pending

// Drive management consent, the private job, the DNS snapshot and the
// enrolled client's records endpoint through a complete customer handoff.
package model_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// A customer taking a monitoring policy back must still drain the alias.
func TestMailDnsManageMonitoringRoute(t *testing.T) {
	testMailDmarcHandoff(t, "none", nil)
}

// A weaker replacement should remain visible to an admin without a rewrite.
func TestMailDnsManageWeakerRoute(t *testing.T) {
	testMailDmarcHandoff(t, "quarantine", nil)
}

// A confirmed customer alias cannot authorize a step when its managed TXT
// is missing. Recovery permits exactly one step through the normal job.
func TestMailDnsManageTargetRoute(t *testing.T) {
	testMailDmarcHandoff(t, "none", func(t testing.TB, world *model.TestingMailDmarcDomain, read func() *model.MailDomain, target string, start time.Time) {
		at := start.AddDate(0, 0, 31)
		world.Reports(t, at, false)
		// hidden at first, then URnetwork's own to repair, and never the customer's
		for index, elapsed := range []time.Duration{0, time.Hour} {
			world.Observe(t, at.Add(elapsed), "CNAME", target, target, true)
			zone, prompt := read(), []string{"hidden", "ours"}[index]
			if zone.Management != "managed" || zone.Prompt != prompt || zone.Hold != "" || zone.Stage != "none" {
				t.Fatalf("edge failure became customer action %+v", zone)
			}
		}
		world.Observe(t, at.Add(2*time.Hour), "CNAME", target, target, false)
		if zone := read(); zone.Stage != "quarantine" || zone.Hold != "" || !strings.Contains(world.Policy(t, target), "; p=quarantine;") {
			t.Fatalf("management did not resume %+v", zone)
		}
		at = at.AddDate(0, 0, 31)
		world.Reports(t, at, true)
		world.Observe(t, at, "CNAME", target, target, false)
		if zone := read(); zone.Stage != "quarantine" || zone.Hold != "unsigned 10 203.0.113.0/24" || zone.Prompt != "hidden" {
			t.Fatalf("failed source did not hold enforcement %+v", zone)
		}
	})
}

// A foreign CNAME triggers the cache drain only after repeated evidence.
// The job can observe that alias but must never follow it.
func TestMailDnsManageReplacementRoute(t *testing.T) {
	testMailDmarcHandoff(t, "quarantine", func(t testing.TB, world *model.TestingMailDmarcDomain, read func() *model.MailDomain, target string, start time.Time) {
		const foreign = "other.example."
		for _, elapsed := range []time.Duration{0, time.Hour - time.Microsecond, time.Hour} {
			world.Observe(t, start.Add(elapsed), "CNAME", foreign, target, false)
			zone := read()
			if elapsed < time.Hour && zone.Management != "managed" || elapsed == time.Hour && (zone.Management != "leaving" || zone.Hold != "cache") {
				t.Fatalf("unexpected handoff after %v %+v", elapsed, zone)
			}
		}
		start = start.Add(time.Hour)
		for _, elapsed := range []time.Duration{24*time.Hour - time.Microsecond, 24 * time.Hour} {
			world.Observe(t, start.Add(elapsed), "TXT", "", target, false)
			if zone := read(); (elapsed < 24*time.Hour) != (world.Policy(t, target) != "") || elapsed == 24*time.Hour && zone.Management != "" {
				t.Fatalf("foreign cache drain after %v %+v", elapsed, zone)
			}
		}
	})
}

// Each case uses a fresh network, domain, client and authority schedule.
// Without a separate schedule, stop explicitly and replace with monitoring.
func testMailDmarcHandoff(t *testing.T, initial string, schedule func(testing.TB, *model.TestingMailDmarcDomain, func() *model.MailDomain, string, time.Time)) {
	t.Helper()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := model.NewTestingMailDmarcDomain(t)
		defer server.Testing_PushSidecarConfig("sidecar:\n  dns: {enabled: true, writes: true}\n")()
		const manage = "/network/dns/dmarc-manage"
		const records = "/mail/records"
		api := router.NewRouter(t.Context(), []*router.Route{
			router.NewRoute(http.MethodPost, manage, handlers.ManageMailDmarc),
			router.NewRoute(http.MethodGet, records, handlers.GetMailRecords),
		})
		call := func(method, path, bearer string, input, output any) int {
			t.Helper()
			var body bytes.Buffer
			if input != nil {
				if err := json.NewEncoder(&body).Encode(input); err != nil {
					t.Fatal(err)
				}
			}
			req := httptest.NewRequest(method, path, &body)
			req.RemoteAddr = "192.0.2.31:39876"
			req.Header.Set("Authorization", bearer)
			req.Header.Set("Content-Type", "application/json")
			out := httptest.NewRecorder()
			api.ServeHTTP(out, req)
			if out.Code == http.StatusOK && output != nil {
				if err := json.Unmarshal(out.Body.Bytes(), output); err != nil {
					t.Fatal(err)
				}
			}
			return out.Code
		}
		read := func() *model.MailDomain {
			t.Helper()
			var result model.MailRecords
			if status := call(http.MethodGet, records, world.Client, nil, &result); status != http.StatusOK {
				t.Fatalf("records route %d", status)
			}
			for _, zone := range result.Domains {
				if zone.Domain == world.Domain {
					return zone
				}
			}
			t.Fatal("missing verified domain")
			return nil
		}
		const tags = "; rua=mailto:a@shop.example; ruf=mailto:f@shop.example; adkim=s"
		original := "v=DMARC1; p=" + initial + tags
		world.Observe(t, server.NowUtc().Truncate(time.Microsecond), "TXT", original, "", false)
		args := model.MailDnsManageArgs{Domain: world.Domain, Manage: true}
		for _, credential := range []string{world.Member, world.Client} {
			if status := call(http.MethodPost, manage, credential, args, nil); status != http.StatusForbidden {
				t.Fatalf("management gate returned %d", status)
			}
		}
		if zone := read(); zone.Management != "" {
			t.Fatalf("refused consent changed state %+v", zone)
		}
		change := func() *model.MailRecord {
			t.Helper()
			var result model.MailDnsChange
			if status := call(http.MethodPost, manage, world.Owner, args, &result); status != http.StatusOK || len(result.Records) != 1 || result.Domain != world.Domain {
				t.Fatalf("management route status %d records %d", status, len(result.Records))
			}
			return result.Records[0]
		}
		alias := change()
		served := world.Policy(t, alias.Want)
		if alias.Type != "CNAME" || !strings.HasSuffix(alias.Want, "."+world.Root) || !strings.Contains(served, "p="+initial+";") ||
			!strings.Contains(served, "mailto:a@shop.example") || !strings.Contains(served, "@rpt.report.example") || !strings.Contains(served, "ruf=mailto:f@shop.example") {
			t.Fatalf("consent before publication %+v %q", alias, served)
		}
		start := server.NowUtc().Truncate(time.Microsecond).Add(time.Hour)
		world.Observe(t, start, "CNAME", alias.Want, alias.Want, false)
		if schedule != nil {
			schedule(t, world, read, alias.Want, start.Add(time.Hour))
			return
		}
		args.Manage = false
		frozen := change()
		if frozen.Type != "TXT" || frozen.Want != original || change().Want != original {
			t.Fatalf("lost customer tags on exit %+v", frozen)
		}
		const published = "v=DMARC1; p=none" + tags
		start = start.Add(48 * time.Hour)
		world.Observe(t, start, "TXT", "", alias.Want, false)
		if zone := read(); zone.Management != "leaving" || zone.Hold != "" || world.Policy(t, alias.Want) != served {
			t.Fatalf("unconfirmed handoff withdrew the policy %+v", zone)
		}
		start = start.Add(time.Hour)
		day := model.DefaultMailDnsSettings().PolicyObservation
		for _, elapsed := range []time.Duration{0, day - time.Microsecond, day} {
			world.Observe(t, start.Add(elapsed), "TXT", published, alias.Want, false)
			zone := read()
			current := world.Policy(t, alias.Want)
			if elapsed < day && (zone.Management != "leaving" || zone.Hold != "cache" || current != served) ||
				elapsed == day && (zone.Management != "" || current != "") {
				t.Fatalf("drain at %v %+v policy %q", elapsed, zone, current)
			}
			found := false
			for _, record := range zone.Records {
				if record.Owner == "_dmarc."+world.Domain+"." && record.Type == "TXT" {
					found = record.Have == published
					if initial != "none" && record.Reason != "dmarc_weakened" {
						t.Fatalf("missing weakening notice %+v", record)
					}
				}
			}
			if !found {
				t.Fatalf("missing customer handoff at %v", elapsed)
			}
		}
	})
}
