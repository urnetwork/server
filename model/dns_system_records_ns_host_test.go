//go:build sidecar_pending

package model

import (
	"context"
	"testing"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// §12.6's runbook for a lost NS (owner decisions 808, 810): naming another edge's address as an NS's glue in
// dns.yml rewrites that NS's A in one journal write at ns_host's TTL, and nothing else, the NS names and the NS
// set staying as they were.
func TestDnsGlueChangeIsOneJournalWrite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		settings := testDnsRootSettings(t, "")
		settings.Roots = []string{root}
		settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {
			Glue: map[string][]string{"ns1": {"192.0.2.53"}, "ns2": {"198.51.100.53"}},
		}}
		if err := DnsReconcileRootRecords(ctx, settings); err != nil {
			t.Fatal(err)
		}
		requireDnsSerial(t, ctx, root, 1)
		// ns2's edge is lost for good: another edge's address takes its place
		settings.RootRecords[root].Glue["ns2"] = []string{"203.0.113.53"}
		if err := DnsReconcileRootRecords(ctx, settings); err != nil {
			t.Fatal(err)
		}
		requireDnsSerial(t, ctx, root, 2)
		rows := testDnsJournal(t, ctx, root, 1)
		if len(rows) != 1 || len(rows[0].Upserts) != 1 || len(rows[0].Deletes) != 0 {
			t.Fatalf("the change's rows %+v", rows)
		}
		upsert := rows[0].Upserts[0]
		if upsert.Owner != "ns2."+root || upsert.Type != dns.TypeA || upsert.Ttl != 3600 || len(upsert.Rdata) != 1 || upsert.Rdata[0] != "203.0.113.53" {
			t.Fatalf("the change wrote %+v", upsert)
		}
		served := testDnsSnapshotRows(t, ctx, root)
		if ns := served[dnsservice.DnsRecordKey{Owner: root, Type: dns.TypeNS}]; ns.Ttl != 86400 || len(ns.Rdata) != 2 {
			t.Errorf("the NS set %+v", ns)
		}
	})
}
