//go:build sidecar_pending

// Exercise report identity, ownership changes and paging in an isolated database.
package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Withdraw the DNS claim after lookup and verify that the stale insert
// cannot reserve the report id. Reclaiming after arrival cannot revive it.
func TestMailDnsGuidedOwnership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, owner := newTestDomainTeam(t, ctx)
		network := sidecar.Id(networkId)
		domains := newTestDomains()
		store := NewSmtpEdgeStore(nil)
		args := &NetworkDomainArgs{Domain: "claim-" + server.NewId().String()[24:] + ".example"}
		names := []string{args.Domain}
		claim := func() {
			t.Helper()
			added, err := domains.add(args, owner)
			if err != nil || added.Error != nil || added.Domain == nil {
				t.Fatalf("add %v", err)
			}
			if got, err := store.VerifiedDmarcDomains(ctx, network); err != nil || len(got) != 0 {
				t.Fatalf("pending claim returned %v %v", got, err)
			}
			domains.resolver.set(NetworkDomainChallengeName(args.Domain), added.Domain.TxtValue)
			if verified, err := domains.verify(args, owner); err != nil || verified.Error != nil || !verified.Domain.Verified {
				t.Fatalf("verify %v", err)
			}
			if got, err := store.VerifiedDmarcDomains(ctx, network); err != nil || !slices.Equal(got, names) {
				t.Fatalf("verified claim returned %v %v", got, err)
			}
		}
		claim()
		if got, err := store.VerifiedDmarcDomains(ctx, sidecar.NewId()); err != nil || len(got) != 0 {
			t.Fatalf("unrelated token saw %v %v", got, err)
		}
		report := smtpTestAggregate("reporter.example", smtpTestReportId(), network, 0)
		report.Counts[0].Domain = args.Domain
		report.ArrivalTime = domains.advance(time.Hour)
		report.Day = smtpUtcDay(report.ArrivalTime)
		refuse := func() {
			t.Helper()
			if inserted, err := store.InsertGuidedAggregate(ctx, report, network, names, nil); inserted || !errors.Is(err, ErrSmtpRowRefused) {
				t.Fatalf("stale claim inserted %v %v", inserted, err)
			}
		}
		removed, err := domains.remove(args, owner)
		if err != nil || !removed.Removed {
			t.Fatalf("remove %v", err)
		}
		refuse()
		domains.advance(time.Hour)
		claim()
		refuse()
		report.ArrivalTime = domains.advance(time.Hour)
		if inserted, err := store.InsertGuidedAggregate(ctx, report, network, names, nil); err != nil || !inserted {
			t.Fatalf("fresh claim inserted %v %v", inserted, err)
		}
	})
}

// A managed domain retains its own source evidence in a mixed report.
// A pending change of mode removes the name from the guided path.
func TestMailDnsGuidedMixed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := NewTestingMailDmarcDomain(t)
		store := NewSmtpEdgeStore(nil)
		network := sidecar.Id(world.networkId)
		now := server.NowUtc().Truncate(time.Microsecond)
		world.Observe(t, now, "TXT", "v=DMARC1; p=none; adkim=s", "", false)
		first, err := store.VerifiedDmarcDomains(ctx, network)
		if err != nil || !slices.Equal(first, []string{world.Domain}) {
			t.Fatalf("initial domains %v %v", first, err)
		}
		if _, err = ManageMailDmarc(&MailDnsManageArgs{Domain: world.Domain, Manage: true}, world.owner, world.Root); err != nil {
			t.Fatal(err)
		}
		report := smtpTestAggregate("reporter.example", smtpTestReportId(), network, 0)
		report.Day, report.ArrivalTime = smtpUtcDay(now), now
		report.Counts[0].Domain = world.Domain
		if inserted, err := store.InsertGuidedAggregate(ctx, report, network, first, nil); inserted || !errors.Is(err, ErrSmtpRowRefused) {
			t.Fatalf("newly managed name inserted %v %v", inserted, err)
		}
		domains := newTestDomains()
		args := &NetworkDomainArgs{Domain: "external-" + server.NewId().String()[24:] + ".example"}
		added, err := domains.add(args, world.owner)
		if err != nil || added.Error != nil || added.Domain == nil {
			t.Fatalf("add %v", err)
		}
		domains.resolver.set(NetworkDomainChallengeName(args.Domain), added.Domain.TxtValue)
		if verified, err := domains.verify(args, world.owner); err != nil || verified.Error != nil || !verified.Domain.Verified {
			t.Fatalf("verify %v", err)
		}
		guided, err := store.VerifiedDmarcDomains(ctx, network)
		if err != nil || !slices.Equal(guided, []string{args.Domain}) {
			t.Fatalf("guided domains %v %v", guided, err)
		}
		const platform = "sender.root.example"
		report.Counts = append(report.Counts,
			&smtpedgeservice.SmtpAggregateCount{NetworkId: network, Domain: args.Domain},
			&smtpedgeservice.SmtpAggregateCount{NetworkId: network, Domain: platform, MessageCount: 8, DkimPassCount: 8},
		)
		source := smtpedgeservice.SmtpDmarcSource{Domain: world.Domain, Prefix: netip.MustParsePrefix("203.0.113.0/24"), DkimPass: true, MessageCount: 12}
		if inserted, err := store.InsertGuidedAggregate(ctx, report, network, guided, []smtpedgeservice.SmtpDmarcSource{source}); err != nil || !inserted {
			t.Fatalf("mixed report inserted %v %v", inserted, err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			var rows, messages int
			server.Raise(conn.QueryRow(ctx, `
				SELECT count(*),coalesce(sum(message_count),0)::bigint
				FROM smtp_dmarc_daily WHERE network_id=$1 AND report_id=$2 AND header_from=$3
			`, world.networkId, report.ReportId, platform).Scan(&rows, &messages))
			if rows != 1 || messages != 8 {
				t.Fatalf("platform rows %d messages %d", rows, messages)
			}
			server.Raise(conn.QueryRow(ctx, `
				SELECT count(*),coalesce(sum(message_count),0)::bigint
				FROM smtp_dmarc_source WHERE network_id=$1 AND domain=$2
			`, world.networkId, world.Domain).Scan(&rows, &messages))
			if rows != 1 || messages != 12 {
				t.Fatalf("managed sources %d messages %d", rows, messages)
			}
			server.Raise(conn.QueryRow(ctx, "SELECT count(*) FROM smtp_dmarc_source WHERE network_id=$1 AND domain=$2", world.networkId, args.Domain).Scan(&rows))
			if rows != 0 {
				t.Fatal("retained a guided source")
			}
		})
	})
}

// Complaint homes and aggregate identities page in independent orders.
// Neither an identical retry nor a replay against another network can count again.
func TestMailDnsGuidedReportPages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domain := "page-" + server.NewId().String()[24:] + ".example"
		networkId, _, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
		network := sidecar.Id(networkId)
		other := sidecar.NewId()
		store := NewSmtpEdgeStore(nil)
		since := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
		var reports []*smtpedgeservice.SmtpAggregateReport
		var homes []*smtpedgeservice.SmtpComplaint
		for i := range 2 {
			report := smtpTestAggregate("reporter.example", smtpTestReportId(), network, 0)
			report.Day = since.AddDate(0, 0, i)
			report.ArrivalTime = since.AddDate(0, 0, 4-i)
			report.Counts[0].Domain = domain
			for _, first := range []bool{true, false} {
				if inserted, err := store.InsertGuidedAggregate(ctx, report, network, []string{domain}, nil); err != nil || inserted != first {
					t.Fatalf("report %d inserted %v %v", i, inserted, err)
				}
			}
			replay := smtpTestAggregate(report.Reporter, report.ReportId, other, 99)
			if inserted, err := store.InsertAggregate(ctx, replay); err != nil || inserted {
				t.Fatalf("cross-network replay inserted %v %v", inserted, err)
			}
			home := &smtpedgeservice.SmtpComplaint{
				NetworkId: network, ComplaintId: sidecar.NewId(), Domain: domain,
				ArrivalTime: report.ArrivalTime, Reporter: report.Reporter, Type: smtpedgeservice.SmtpComplaintTypeRua,
				SealedReport: []byte{0x73, byte(i)},
			}
			if err := store.InsertComplaint(ctx, home); err != nil {
				t.Fatal(err)
			}
			reports = append(reports, report)
			homes = append(homes, home)
		}
		settings := DefaultSmtpApiSettings()
		settings.ReportsPageCount, settings.ReportsPageAggregateRowCount = 1, 1
		cursor := ""
		for i, report := range reports {
			page, err := GetSmtpReportsPage(ctx, networkId, since, cursor, settings)
			if err != nil || len(page.Complaints) != 1 || len(page.Aggregates) != 1 || (page.Cursor == "") != (i == 1) {
				t.Fatalf("page %d failed %v", i, err)
			}
			cursor = page.Cursor
			identity := page.Aggregates[0]
			if identity.Reporter != report.Reporter || identity.ReportId != report.ReportId || identity.Kind != "dmarc" || identity.Domain != domain ||
				identity.Day != report.Day.UnixMilli() || identity.ArrivalTime != report.ArrivalTime.UnixMilli() ||
				identity.MessageCount != 0 || identity.DkimPassCount != 0 || identity.SpfPassCount != 0 || identity.QuarantineCount != 0 || identity.RejectCount != 0 {
				t.Fatalf("wrong report identity on page %d", i)
			}
			home := homes[1-i]
			seen := page.Complaints[0]
			if seen.ComplaintId != server.Id(home.ComplaintId) || seen.Type != "rua" || seen.Reporter != home.Reporter ||
				seen.Domain != domain || seen.ArrivalTime != home.ArrivalTime.UnixMilli() || !bytes.Equal(seen.SealedReport, home.SealedReport) {
				t.Fatalf("wrong home on page %d", i)
			}
		}
		if page, err := GetSmtpReportsPage(ctx, server.Id(other), since, "", settings); err != nil || len(page.Complaints) != 0 || len(page.Aggregates) != 0 {
			t.Fatal("report crossed a token boundary")
		}
	})
}

// An enrolled admin can bind a guided review to this verification only.
// Crossing a removal, re-verification or mode change invalidates that view.
func TestMailDnsGuidedVerification(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world := NewTestingMailDmarcDomain(t)
		now := server.NowUtc().Truncate(time.Microsecond)
		const record = "v=DMARC1; p=none; adkim=s"
		world.Observe(t, now, "TXT", record, "", false)
		read := func(who *session.ClientSession, want int64) {
			t.Helper()
			result, err := GetMailRecords(who, false, false, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, zone := range result.Domains {
				if zone.Domain != world.Domain {
					continue
				}
				data, err := json.Marshal(zone)
				if err != nil {
					t.Fatal(err)
				}
				var wire struct {
					VerifiedSince *int64 `json:"verified_since"`
				}
				if err := json.Unmarshal(data, &wire); err != nil {
					t.Fatal(err)
				}
				if want == 0 && wire.VerifiedSince != nil || want > 0 && (wire.VerifiedSince == nil || *wire.VerifiedSince != want) {
					t.Fatalf("verification time %d, expected %d", zone.VerifiedSince, want)
				}
				return
			}
			if want != 0 {
				t.Fatal("missing current domain")
			}
		}
		initial := GetNetworkDomain(ctx, world.networkId, world.Domain)
		if initial == nil || initial.VerifyTime == nil {
			t.Fatal("missing first claim")
		}
		read(world.owner, initial.VerifyTime.UnixMilli())
		read(world.member, 0)
		// Even a matching name cannot expose a claim through a departed
		// row, another kind of zone, or a check before the current claim.
		for _, zone := range []*MailDomain{
			{Domain: world.Domain, Kind: "custom", Departed: now.UnixMilli(), Checked: now.UnixMilli()},
			{Domain: world.Domain, Kind: "label", Checked: now.UnixMilli()},
			{Domain: world.Domain, Kind: "custom", Checked: initial.VerifyTime.UnixMilli() - 1},
			{Domain: "unknown.example", Kind: "custom", Checked: now.UnixMilli()},
		} {
			answer := &MailRecords{Domains: []*MailDomain{zone}}
			server.Tx(ctx, func(tx server.PgTx) { answer.managedDetails(ctx, tx, world.networkId) })
			if zone.VerifiedSince != 0 {
				t.Fatalf("exposed an unrelated epoch %+v", zone)
			}
		}
		domains := newTestDomains()
		args := &NetworkDomainArgs{Domain: world.Domain}
		if removed, err := domains.remove(args, world.owner); err != nil || !removed.Removed {
			t.Fatalf("remove %v", err)
		}
		read(world.owner, 0)
		reclaimed := domains.advance(24 * time.Hour)
		added, err := domains.add(args, world.owner)
		if err != nil || added.Error != nil || added.Domain == nil {
			t.Fatalf("re-add %v", err)
		}
		domains.resolver.set(NetworkDomainChallengeName(world.Domain), added.Domain.TxtValue)
		if verified, err := domains.verify(args, world.owner); err != nil || verified.Error != nil || !verified.Domain.Verified {
			t.Fatalf("reverify %v", err)
		}
		read(world.owner, 0)
		world.Observe(t, server.NowUtc().Truncate(time.Microsecond), "TXT", record, "", false)
		read(world.owner, reclaimed.UnixMilli())
		read(world.member, 0)
		for _, manage := range []bool{true, false} {
			if _, err := ManageMailDmarc(&MailDnsManageArgs{Domain: world.Domain, Manage: manage}, world.owner, world.Root); err != nil {
				t.Fatal(err)
			}
			read(world.owner, 0)
		}
	})
}

// The wire has coarser precision than the stored verification. A claim
// just after midnight cannot supply evidence for the full day it began.
func TestMailDnsGuidedVerificationPrecision(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		domain := "precision-" + server.NewId().String()[24:] + ".example"
		networkId, _, _ := newTestVerifiedDomain(t, ctx, newTestDomains(), domain)
		midnight := time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC)
		start := midnight.UnixMilli()
		for _, point := range []struct {
			after   time.Duration
			checked int64
			want    int64
		}{
			{checked: start - 1},
			{checked: start, want: start},
			{after: time.Microsecond, checked: start},
			{after: time.Microsecond, checked: start + 1, want: start + 1},
			{after: time.Millisecond - time.Microsecond, checked: start + 1, want: start + 1},
			{after: time.Millisecond, checked: start + 1, want: start + 1},
		} {
			zone := &MailDomain{Kind: "custom", Domain: domain, Checked: point.checked}
			answer := &MailRecords{Domains: []*MailDomain{zone}}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_domain SET verify_time=$3 WHERE network_id=$1 AND domain=$2
				`, networkId, domain, midnight.Add(point.after)))
				answer.managedDetails(ctx, tx, networkId)
			})
			if zone.VerifiedSince != point.want {
				t.Fatalf("midnight plus %v checked %d yielded %d, want %d", point.after, point.checked, zone.VerifiedSince, point.want)
			}
		}
	})
}
