//go:build sidecar_pending

package model

import (
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// MAILDNS-7. The edges answer a mail host's addresses from the routers alone, so where no router has an IPv6 address
// the mail host has no AAAA record: the check lists none, warns no one and asks nothing of anybody. Once a router has
// one, or where the inventory names no router, an edge that answers nothing is at fault as with any other record.
func TestMailDnsMailHostTakesTheRoutersFamilies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, apex := testDnsNetwork(t, ctx, root)
		if _, err := EnableMail(ctx, networkId, root); err != nil {
			t.Fatal(err)
		}
		ipv4, ipv6 := netip.MustParseAddr("192.0.2.80"), netip.MustParseAddr("2001:db8::80")
		// past the time a new record's absence may still be a cache's
		now := server.NowUtc().Add(25 * time.Hour)
		for index, test := range []struct {
			what       string
			interfaces []server.ServicesMailInterface
			// the states of the mail host's A and AAAA, "" for a record not listed
			a      string
			aaaa   string
			alarms int
		}{
			{what: "no inventory", a: "ok", aaaa: "missing", alarms: 1},
			{what: "an IPv4 router beside an IPv6 interface that routes no mail",
				interfaces: []server.ServicesMailInterface{{Ipv4: ipv4, Router: true}, {Ipv6: ipv6}}, a: "ok"},
			{what: "a router of both families",
				interfaces: []server.ServicesMailInterface{{Ipv4: ipv4, Ipv6: ipv6, Router: true}}, a: "ok", aaaa: "missing", alarms: 1},
			{what: "an inventory with no router", interfaces: []server.ServicesMailInterface{{Ipv4: ipv4}}, a: "ok", aaaa: "missing", alarms: 1},
		} {
			at := now.Add(time.Duration(index) * time.Hour)
			job := NewMailDnsJob(&fakeMailDnsHost{values: map[string]string{"mx." + apex + " AAAA": ""}})
			if test.interfaces != nil {
				job.Interfaces = func(int) []server.ServicesMailInterface { return test.interfaces }
			}
			alarms := []string{}
			job.Alarm = func(reason string, page bool) { alarms = append(alarms, reason) }
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: at}, at); err != nil {
				t.Fatalf("%s: %v", test.what, err)
			}
			states := map[string]string{}
			server.Tx(ctx, func(tx server.PgTx) {
				for _, row := range mailDnsRows(ctx, tx, networkId) {
					if row.Owner == "mx."+apex {
						states[row.Type] = row.State
					}
				}
			})
			if states["A"] != test.a || states["AAAA"] != test.aaaa || len(alarms) != test.alarms {
				t.Errorf("%s: the mail host's addresses read %v with the alarms %v", test.what, states, alarms)
			}
		}
	})
}
