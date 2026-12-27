//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-7: what the platform writes again of a zone by itself, and when it writes nothing and pages instead.

package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/monitor"
)

const (
	// The networks whose records one fault takes at once, past the breaker's 50.
	maildns7Networks = 60
	maildns7Record   = "_smtp._tls.TXT"
	// What the database answers while it refuses one network's writes.
	maildns7Refusal = "synthetic write refusal"
)

// MAILDNS-7 (INTEGRATION.md section 7.14). URnetwork writes again what Sam's zone lost, in one write, and leaves a
// record alone that only an edge fails to serve. A fault that takes one record from sixty networks at once is repaired
// for none of them: it pages the rota with the record and the count, and once the rota has found the fault and released
// that record, the next pass repairs all sixty. A repair that keeps failing warns the rota and tells Sam that the
// problem is URnetwork's.
func TestE2eUserMaildns7(t *testing.T) {
	run := newUserVariantRun(t, "MAILDNS-7", "hosted", "store")
	closing := newCaseClose(t, "MAILDNS-7", nil)
	requireUserSdkFixture(t)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything of their own: every record the case breaks and repairs is public"
	closing.leaveOut("the case counts each zone's writes and events in the step that makes them", sidecartest.CaseCheckOnce)
	closing.leaveOut("a repair moves no money", sidecartest.CaseCheckMoney)
	closing.leaveOut("the platform repairs its own records, which no device signs", sidecartest.CaseCheckRecord)
	for _, expected := range []struct {
		reason  string
		pattern string
		count   int
	}{
		// step 3's two blocked passes
		{reason: "the breaker's page", pattern: `\[maildns\] repair_breaker ` + strings.ReplaceAll(maildns7Record, ".", `\.`) + ` 60`, count: 2},
		// the Also's two passes, each with two refused writes
		{reason: "the write the database refuses", pattern: maildns7Refusal, count: 4},
	} {
		if err := closing.Surprises().Expect(expected.reason, sidecartest.CaseSurpriseError, expected.pattern, expected.count, expected.count); err != nil {
			t.Fatal(err)
		}
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		fix := newMaildnsFix(t, run, closing, nil, WorldBlockMxedge)
		world := fix.world
		defer world.Close()
		defer fix.space.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		sam := fix.open(ctx, t, "sam", false, nil)
		phone := sam.openPhone(ctx, t, nil)
		defer phone.close(t)
		others := maildns7Others(ctx, t, sam.zone.Root)
		dana, fleet := others[0], others[1:]
		last := fleet[len(fleet)-1]
		fix.awaitServed(ctx, t, "_smtp._tls."+last.domain, last.report)
		samId := sam.network.NetworkId
		fix.begin(ctx, t, samId, dana.networkId)
		if err := maildnsFixAllSet(fix.screen(ctx, t, "phone", phone.app)); err != nil {
			t.Fatalf("Sam's records before any fault: %v", err)
		}

		// 1. The row of every burner name's TXT is gone. The next check writes it again, in one write of his zone alone.
		wildcard := "*." + sam.domain
		danaVersion := maildns7Version(ctx, t, sam.zone.Root, dana.networkId)
		had := sam.fault(ctx, t, wildcard, dns.TypeTXT)
		fix.awaitServed(ctx, t, wildcard, "")
		version := sam.version(ctx, t)
		repaired := time.Now()
		if alarms := fix.checkAfter(ctx, t, maildnsFixRetry, samId, dana.networkId); len(alarms) != 0 {
			t.Errorf("the repair of one record raised %+v", alarms)
		}
		if got := sam.version(ctx, t); got != version+1 {
			t.Errorf("the repair took %d writes of Sam's zone", got-version)
		}
		if got := maildns7Version(ctx, t, sam.zone.Root, dana.networkId); got != danaVersion {
			t.Errorf("Sam's repair wrote Dana's zone, from version %d to %d", danaVersion, got)
		}
		if values, _ := maildnsFixRow(ctx, t, samId, wildcard, dns.TypeTXT); !slices.Equal(values, had) {
			t.Errorf("the repaired record is %q, and was %q", values, had)
		}
		fix.awaitServed(ctx, t, wildcard, maildnsFixText(had))
		maildns7CheckEvents(ctx, t, samId, 1, repaired)
		maildns7CheckEvents(ctx, t, dana.networkId, 0, repaired)
		records := fix.screen(ctx, t, "phone", phone.app)
		section := maildnsFixDomain(t, records, sam.domain)
		repairs := maildnsFixRepairs(section, wildcard, "TXT")
		// the check that found the record gone, and its repair, are all that has happened to his records
		happened := []string{}
		for index := range section.History.Len() {
			change := section.History.Get(index)
			happened = append(happened, change.Action+" "+change.Type+" "+change.Owner)
		}
		slices.Sort(happened)
		if records.ShowPrompt || section.Prompt != "hidden" || len(repairs) != 1 ||
			!slices.Equal(happened, []string{"check.missing TXT " + dns.Fqdn(wildcard), "repair TXT " + dns.Fqdn(wildcard)}) {
			t.Errorf("after the repair Sam's phone shows prompt %q and the changes %q", section.Prompt, happened)
		} else if at := time.UnixMilli(repairs[0].Time); at.Before(repaired.Add(-time.Second)) || at.After(time.Now()) {
			t.Errorf("the repair is dated %v, not between %v and now", at, repaired)
		}
		// what stood there before, nothing, and what the repair wrote
		if row := maildnsFixRecord(section, wildcard, "TXT"); row == nil || row.FixedBy != "server" || row.Have != "" || row.Want != maildnsFixText(had) || row.State != "propagating" {
			t.Errorf("the repaired record reads %+v", row)
		}
		if alarms := fix.checkAfter(ctx, t, maildnsFixRetry, samId); len(alarms) != 0 {
			t.Errorf("the check after the repair raised %+v", alarms)
		}
		records = fix.screen(ctx, t, "phone", phone.app)
		if err := maildnsFixAllSet(records); err != nil {
			t.Errorf("Sam's records after the repair: %v", err)
		}
		if got := len(maildnsFixRepairs(maildnsFixDomain(t, records, sam.domain), wildcard, "TXT")); got != 1 {
			t.Errorf("the history holds the repair %d times", got)
		}

		// 2. One name server drops the bounce domain's TXT, whose row stands. The check reads it unserved there, warns of
		// the edges and writes nothing.
		bounce := "b." + sam.domain
		drop := fix.hosts.Internet().Relay("ns1").AddFault(sidecartest.FakeDnsFault{
			Kind: sidecartest.FakeDnsFaultDropRecords, Name: dns.Fqdn(bounce), Type: dns.TypeTXT,
		})
		if served := fix.served(ctx, t, bounce); len(served["ns1"]) != 0 || len(served["ns2"]) != 1 {
			t.Fatalf("with one edge faulted the name servers serve %q", served)
		}
		version = sam.version(ctx, t)
		alarms := fix.checkAfter(ctx, t, maildnsFixRetry, samId)
		if len(alarms) != 1 || alarms[0].Reason != "edge_disagreement" || alarms[0].Page {
			t.Errorf("a record one edge does not serve raised %+v", alarms)
		}
		if got := sam.version(ctx, t); got != version {
			t.Errorf("a record its row holds was written %d times", got-version)
		}
		maildns7CheckEvents(ctx, t, samId, 1, repaired)
		records = fix.screen(ctx, t, "phone", phone.app)
		section = maildnsFixDomain(t, records, sam.domain)
		if row := maildnsFixRecord(section, bounce, "TXT"); row == nil || row.State != "missing" || row.Have != "" || row.Want == "" || row.FixedBy != "" {
			t.Errorf("the record one edge drops reads %+v", row)
		}
		if section.Prompt != "hidden" {
			t.Errorf("after one check an edge's fault prompts Sam with %q", section.Prompt)
		}
		notices, err := fix.hosts.RunMonitor(ctx, fix.lastCheck)
		if err != nil {
			t.Fatal(err)
		}
		classes := []string{}
		for _, alert := range notices {
			classes = append(classes, alert.Class)
		}
		if !slices.Contains(classes, "mail-dns-edge-unserved") || len(fix.hosts.Pager().Notifications()) != 0 {
			t.Errorf("the edges' fault reached the rota as %q, with %d pages", classes, len(fix.hosts.Pager().Notifications()))
		}
		drop.Remove()
		fix.awaitServed(ctx, t, bounce, maildns7TextOf(ctx, t, samId, bounce))

		if run.Chaos {
			// the edges restart, and serve every zone from their snapshot before the next pass asks them
			if err := world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
			fix.awaitServed(ctx, t, "_smtp._tls."+last.domain, last.report)
		}

		// 3. One fault takes the TLS report record from all sixty networks. The pass repairs it for none of them and pages
		// the rota with the record and the count, once however often a pass meets it.
		fleetIds := []server.Id{}
		for _, other := range fleet {
			maildnsFixFault(ctx, t, sam.zone.Root, other.networkId, "_smtp._tls."+other.domain, dns.TypeTXT)
			fleetIds = append(fleetIds, other.networkId)
		}
		fix.awaitServed(ctx, t, "_smtp._tls."+last.domain, "")
		versions := maildns7Versions(ctx, t, sam.zone.Root)
		if len(versions) != maildns7Networks+2 {
			t.Fatalf("the world holds %d zones", len(versions))
		}
		breaker := fmt.Sprintf("repair_breaker %s %d", maildns7Record, maildns7Networks)
		for pass := range 2 {
			alarms := fix.checkAfter(ctx, t, maildnsFixRetry, fleetIds...)
			if len(alarms) != 1 || alarms[0].Reason != breaker || !alarms[0].Page {
				t.Fatalf("pass %d over the shared fault raised %+v", pass+1, alarms)
			}
			notices, err := fix.hosts.RunMonitor(ctx, fix.lastCheck)
			if err != nil {
				t.Fatal(err)
			}
			named := false
			for _, alert := range notices {
				named = named || alert.Class == "mail-dns-repair-breaker" && alert.Frame == maildns7Record && strings.Contains(alert.Evidence, breaker)
			}
			if !named {
				t.Errorf("no alert names the record and the count: %+v", notices)
			}
			if pages := fix.hosts.Pager().Notifications(); len(pages) != 1 || pages[0].Page.Class != "mail-dns-repair-breaker" {
				t.Errorf("after pass %d the rota has the pages %+v", pass+1, pages)
			}
			// the first person takes the page, so nobody calls the second, and the next pass pages nobody again
			for _, key := range fix.hosts.Pager().OpenKeys() {
				fix.hosts.Pager().Acknowledge(key)
			}
		}
		if got := maildns7Versions(ctx, t, sam.zone.Root); !maildns7SameVersions(got, versions, 0) {
			t.Errorf("the blocked pass wrote zones: %v, and before %v", got, versions)
		}
		for _, other := range fleet {
			if values, _ := maildnsFixRow(ctx, t, other.networkId, "_smtp._tls."+other.domain, dns.TypeTXT); values != nil {
				t.Fatalf("the blocked pass repaired %s", other.domain)
			}
			maildns7CheckEvents(ctx, t, other.networkId, 0, repaired)
		}

		// 4. The rota finds the fault and releases that record for the networks it counted, never for fewer. The next pass
		// repairs the sixty zones, each from its own state, and the page closes.
		settings := model.DefaultMailDnsSettings()
		released := fix.lastCheck.Add(time.Minute)
		if count, err := model.ReleaseMailDnsRepairs(ctx, sam.zone.Root, maildns7Record, maildns7Networks-1, released, settings); err == nil {
			t.Fatalf("a release for fewer networks than wait let %d go", count)
		}
		if count, err := model.ReleaseMailDnsRepairs(ctx, sam.zone.Root, maildns7Record, maildns7Networks, released, settings); err != nil || count != maildns7Networks {
			t.Fatalf("the rota's release let %d networks go: %v", count, err)
		}
		repaired = time.Now()
		if alarms := fix.checkAfter(ctx, t, maildnsFixRetry, fleetIds...); len(alarms) != 0 {
			t.Errorf("the released pass raised %+v", alarms)
		}
		if got := maildns7Versions(ctx, t, sam.zone.Root); !maildns7SameVersions(got, versions, 1, fleetIds...) {
			t.Errorf("the released pass did not write each of the sixty zones once and no other: %v, and before %v", got, versions)
		}
		for _, other := range fleet {
			if text := maildns7TextOf(ctx, t, other.networkId, "_smtp._tls."+other.domain); text != other.report {
				t.Errorf("%s was repaired to %q, and had %q", other.domain, text, other.report)
			}
			maildns7CheckEvents(ctx, t, other.networkId, 1, repaired)
		}
		fix.awaitServed(ctx, t, "_smtp._tls."+last.domain, last.report)
		for range 2 {
			if _, err := fix.hosts.RunMonitor(ctx, fix.lastCheck); err != nil {
				t.Fatal(err)
			}
		}
		if open := fix.hosts.Pager().OpenKeys(); len(open) != 0 {
			t.Errorf("after the repairs the rota's pages %q are open", open)
		}

		// Also: the database refuses the repair of Sam's zone. The pass tries it again and warns the rota at the second
		// refusal, and once two checks have met the fault his phone says that URnetwork is on it, with nothing for him.
		dmarc := "_dmarc." + sam.domain
		had = sam.fault(ctx, t, dmarc, dns.TypeTXT)
		restore := maildns7RefuseWrites(ctx, t, samId)
		for index, want := range []string{"hidden", "ours"} {
			alarms := fix.failRepair(ctx, t, fix.lastCheck.Add(maildnsFixRetry), samId)
			if len(alarms) != 1 || alarms[0].Reason != "network_repair_failed" || alarms[0].Page {
				t.Errorf("two refused writes in check %d raised %+v", index+1, alarms)
			}
			records = fix.screen(ctx, t, "phone", phone.app)
			section = maildnsFixDomain(t, records, sam.domain)
			if section.Prompt != want || maildnsFixActions(section) != 0 || section.Device != "" || records.CanApply || records.Fixes.Len() != 0 {
				t.Errorf("after check %d Sam's phone prompts %q with %d fixes", index+1, section.Prompt, records.Fixes.Len())
			}
		}
		notices, err = fix.hosts.RunMonitor(ctx, fix.lastCheck)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(notices, func(alert monitor.Alert) bool { return alert.Class == "mail-dns-repair-failing" }) ||
			len(fix.hosts.Pager().Notifications()) != 1 {
			t.Errorf("a repair that failed twice gave the rota %+v and %d pages", notices, len(fix.hosts.Pager().Notifications()))
		}
		restore()
		if alarms := fix.checkAfter(ctx, t, maildnsFixRetry, samId); len(alarms) != 0 {
			t.Errorf("the repair that went through raised %+v", alarms)
		}
		if values, _ := maildnsFixRow(ctx, t, samId, dmarc, dns.TypeTXT); !slices.Equal(values, had) {
			t.Errorf("the policy was written again as %q, and was %q", values, had)
		}
		fix.awaitServed(ctx, t, dmarc, maildnsFixText(had))
		records = fix.screen(ctx, t, "phone", phone.app)
		if records.ShowPrompt || len(maildnsFixRepairs(maildnsFixDomain(t, records, sam.domain), dmarc, "TXT")) != 1 {
			t.Errorf("after the repair Sam's phone shows prompt %t", records.ShowPrompt)
		}
		closing.Screens().Says("phone", "Burner settings' mail records", wildcard, bounce, dmarc, "repair", "ours")
		run.Complete()
		closing.finish(ctx, t)
	})
}

// One network that only has mail on.
type maildns7Network struct {
	networkId server.Id
	domain    string
	// its TLS report record's text, with the network's own report address
	report string
}

// Dana's network and the sixty of the platform's own tests, each with a label and its mail on.
func maildns7Others(ctx context.Context, t testing.TB, root string) []*maildns7Network {
	t.Helper()
	others := []*maildns7Network{}
	for index := range maildns7Networks + 1 {
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("maildns7-%d", index), server.NewId())
		label, err := model.EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatalf("a label for network %d: %v", index, err)
		}
		if _, err := model.EnableMail(ctx, networkId, root); err != nil {
			t.Fatalf("mail for network %d: %v", index, err)
		}
		other := &maildns7Network{networkId: networkId, domain: label + "." + strings.TrimSuffix(root, ".")}
		other.report = maildns7TextOf(ctx, t, networkId, "_smtp._tls."+other.domain)
		if !strings.HasPrefix(other.report, "v=TLSRPTv1") {
			t.Fatalf("network %d's TLS report record is %q", index, other.report)
		}
		if slices.ContainsFunc(others, func(earlier *maildns7Network) bool { return earlier.report == other.report }) {
			t.Fatalf("network %d shares its report address: %q", index, other.report)
		}
		others = append(others, other)
	}
	return others
}

// The text of networkId's TXT row at owner, "" for no row.
func maildns7TextOf(ctx context.Context, t testing.TB, networkId server.Id, owner string) string {
	t.Helper()
	values, _ := maildnsFixRow(ctx, t, networkId, owner, dns.TypeTXT)
	return maildnsFixText(values)
}

// The version that a network's zone stands at in the database.
func maildns7Version(ctx context.Context, t testing.TB, root string, networkId server.Id) uint64 {
	t.Helper()
	version, err := model.GetDnsZoneVersion(ctx, root, networkId)
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// Every network's zone version.
func maildns7Versions(ctx context.Context, t testing.TB, root string) map[server.Id]uint64 {
	t.Helper()
	versions := map[server.Id]uint64{}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT network_id, version FROM network_dns_zone WHERE root = $1`, dns.Fqdn(root))
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					var version int64
					server.Raise(result.Scan(&networkId, &version))
					versions[networkId] = uint64(version)
				}
			})
		})
	}, func(err error) {
		t.Fatalf("read the zones' versions: %v", err)
	})
	return versions
}

// Whether each zone of written was written writes times since before, and no other zone of the root was. A zone's version
// is the root's serial at its last write (dns_root.serial), which every write in the root moves by one: so the zones
// written end above the serial that before ends at, the last of them by as many as there were writes, and no two alike.
func maildns7SameVersions(got map[server.Id]uint64, before map[server.Id]uint64, writes uint64, written ...server.Id) bool {
	if len(got) != len(before) {
		return false
	}
	last := func(versions map[server.Id]uint64) uint64 { return slices.Max(slices.Collect(maps.Values(versions))) }
	serial := last(before)
	seen := map[uint64]bool{}
	for networkId, version := range got {
		if !slices.Contains(written, networkId) {
			if version != before[networkId] {
				return false
			}
			continue
		}
		if version <= serial || seen[version] {
			return false
		}
		seen[version] = true
	}
	return len(seen) == len(written) && last(got) == serial+writes*uint64(len(written))
}

// networkId has count repairs in its admin log, all since began, each by the platform and for one record, which the event
// names by a digest alone.
func maildns7CheckEvents(ctx context.Context, t testing.TB, networkId server.Id, count int, began time.Time) {
	t.Helper()
	repairs := 0
	for _, event := range model.GetNetworkAdminEvents(ctx, networkId, 0, 1000) {
		if event.Action != "mail.records.repair" {
			continue
		}
		repairs++
		if event.ActorKind != model.AdminEventActorSystem || event.TargetKind != model.AdminEventTargetDomain || event.TargetId == nil ||
			event.Result != model.AdminEventResultOk || event.EventTime.Before(began.Add(-time.Second)) || event.EventTime.After(time.Now().Add(time.Second)) {
			t.Errorf("a repair's admin event is %+v", event)
		}
	}
	if repairs != count {
		t.Errorf("network %s has %d repairs in its admin log, not %d", networkId, repairs, count)
	}
}

// Has the database refuse every new record of networkId's zone until the answer is called.
func maildns7RefuseWrites(ctx context.Context, t testing.TB, networkId server.Id) (restore func()) {
	t.Helper()
	maildnsFixSql(ctx, t, fmt.Sprintf(`
		CREATE FUNCTION maildns7_refuse() RETURNS trigger LANGUAGE plpgsql AS
		$refuse$ BEGIN IF NEW.network_id = '%s' THEN RAISE EXCEPTION '%s'; END IF; RETURN NEW; END $refuse$
	`, networkId, maildns7Refusal))
	maildnsFixSql(ctx, t, `CREATE TRIGGER maildns7_refuse BEFORE INSERT ON network_dns_record FOR EACH ROW EXECUTE FUNCTION maildns7_refuse()`)
	return func() {
		t.Helper()
		maildnsFixSql(ctx, t, `DROP TRIGGER maildns7_refuse ON network_dns_record`)
		maildnsFixSql(ctx, t, `DROP FUNCTION maildns7_refuse()`)
	}
}
