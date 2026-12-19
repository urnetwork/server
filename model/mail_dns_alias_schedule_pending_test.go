//go:build sidecar_pending

// Keep successive serving views of one network through alias certification and a mail toggle.
package model

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// Read the alias and its Team scope with a lagging authority and resolver, then
// compare the recovered check to a reader that always received the latest view.
func TestMailDnsScheduleAlias(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		world, name := newTestDnsAliasWorld(t, ctx, sidecar.AbuseStandingStandard, true)
		if _, err := world.claimAlias(ctx, name); err != nil {
			t.Fatal(err)
		}
		grants := testDnsEdgeZoneGrants([]string{"eng"}, "web.eng")
		if _, err := SyncDnsEdgeZones(ctx, world.networkId, world.root, grants); err != nil {
			t.Fatal(err)
		}
		ttl := *dnsZoneTtl()
		ttl.Mx = 3600
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := DnsSetMailRecordsInTx(ctx, tx, world.networkId, world.root, true, &ttl)
			server.Raise(err)
		}, server.TxReadCommitted)
		before, healthy := testDnsEdgeView(t, ctx, world.root)
		claim, err := DnsAliasCertified(ctx, world.root, world.networkId, name, server.NowUtc())
		if err != nil || claim == nil || claim.Serial != before.Serial()+1 {
			t.Fatalf("certification at %d gave %+v, %v", before.Serial(), claim, err)
		}
		on, _ := testDnsEdgeView(t, ctx, world.root)
		// Disabling mail writes the label and the one stored scope in the same transaction.
		change, err := DnsSetMailRecords(ctx, world.networkId, world.root, false)
		if err != nil || change == nil || change.Serial != claim.Serial+2 {
			t.Fatalf("mail off at %d gave %+v, %v", claim.Serial, change, err)
		}
		off, _ := testDnsEdgeView(t, ctx, world.root)
		if on.Serial() != claim.Serial || off.Serial() != change.Serial {
			t.Fatalf("served serials %d and %d, committed %d and %d", on.Serial(), off.Serial(), claim.Serial, change.Serial)
		}
		for _, view := range []*dnsservice.ZoneView{before, on, off} {
			query := new(dns.Msg).SetQuestion(world.root, dns.TypeSOA)
			reply := dnsservice.Answer(&dnsservice.DnsQuery{Message: query}, view, healthy)
			if !reply.Authoritative || reply.Truncated || len(reply.Answer) != 1 {
				t.Fatalf("missing SOA at %d", view.Serial())
			}
			soa, ok := reply.Answer[0].(*dns.SOA)
			if !ok || soa.Serial != uint32(view.Serial()) {
				t.Fatalf("SOA at %d gave %v", view.Serial(), reply.Answer)
			}
		}

		alias := name + "." + world.root
		for _, owner := range []string{alias, "eng." + alias} {
			mx := "10 mx." + owner
			checkMailDnsAliasChange(t, healthy, owner, before, on, "", mx, time.Minute)
			checkMailDnsAliasChange(t, healthy, owner, on, off, mx, "0 .", time.Hour)
		}
		requireDnsSerial(t, ctx, world.root, off.Serial())
	})
}

// The original negative SOA or replaced MX controls grace. A prompt requires
// two failures an hour apart after expiry. Recovery clears the retry history.
func checkMailDnsAliasChange(t testing.TB, healthy *dnsservice.HealthySet, owner string, previous, current *dnsservice.ZoneView, old, want string, ttl time.Duration) {
	t.Helper()
	question := MailDnsQuestion{Domain: strings.TrimSuffix(owner, "."), Kind: "alias", Owner: owner, Type: "MX", Want: want, Private: true}
	initial := readMailDnsAlias(t, healthy, question, previous, previous)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	limits := DefaultMailDnsSettings()
	row := mailDnsCheck{domain: question.Domain, kind: question.Kind, MailRecord: MailRecord{Owner: owner, Type: question.Type, Want: want}}
	row.grace(limits, now, initial.Authorities[0])
	if row.graceUntil == nil || !row.graceUntil.Equal(now.Add(ttl)) {
		t.Fatalf("grace from %s at %s ended %v", old, owner, row.graceUntil)
	}
	twin := row
	state := "wrong"
	if old == "" {
		state = "missing"
	}
	for _, step := range []struct {
		after         time.Duration
		state, prompt string
	}{
		{after: ttl - time.Millisecond, state: "propagating", prompt: "hidden"},
		{after: ttl, state: state, prompt: "hidden"},
		{after: ttl + time.Hour - time.Millisecond, state: state, prompt: "hidden"},
		{after: ttl + time.Hour, state: state, prompt: "ours"},
		{after: ttl + 2*time.Hour, state: "ok", prompt: "hidden"},
	} {
		at := now.Add(step.after)
		second := previous
		if step.state == "ok" {
			second = current
		}
		answers := readMailDnsAlias(t, healthy, question, current, second)
		fresh := readMailDnsAlias(t, healthy, question, current, current)
		// Only ns2 (both families) and the outside validator can retain the old answer.
		for i, seen := range slices.Concat(answers.Authorities, answers.Validators[:]) {
			if second == previous && (i == 2 || i == 3 || i == 5) {
				if seen.State != state || seen.Have != old {
					t.Fatalf("stale answer %d for %s gave %+v", i, owner, seen)
				}
			} else if seen.State != "ok" || seen.Have != want {
				t.Fatalf("current answer %d for %s gave %+v", i, owner, seen)
			}
		}
		for _, seen := range slices.Concat(fresh.Authorities, fresh.Validators[:]) {
			if seen.State != "ok" || seen.Have != want {
				t.Fatalf("clean answer for %s gave %+v", owner, seen)
			}
		}
		row.observe(limits, at, row.finding(at, answers))
		twin.observe(limits, at, twin.finding(at, fresh))
		if row.State != step.state || row.prompt(limits, true) != step.prompt || twin.State != "ok" {
			t.Fatalf("%s after %v got %s, %s and clean state %s", owner, step.after, row.State, row.prompt(limits, true), twin.State)
		}
	}
	if !reflect.DeepEqual(row, twin) {
		t.Fatalf("recovered check for %s differs from clean history", owner)
	}
}

// Route the second authority and outside validator to the selected lagging view.
// Force TCP after recording the served datagram and require identical response bytes.
func readMailDnsAlias(t testing.TB, healthy *dnsservice.HealthySet, q MailDnsQuestion, first, second *dnsservice.ZoneView) MailDnsEvidence {
	t.Helper()
	reader := &mailDnsReader{
		authorities: []string{"192.0.2.1:53", "[2001:db8::1]:53", "192.0.2.2:53", "[2001:db8::2]:53"},
		validators:  [2]string{"127.0.0.1:5301", "[::1]:5302"},
	}
	var calls, expected []string
	for _, site := range reader.authorities {
		expected = append(expected, site+"/udp", site+"/tcp")
	}
	for _, site := range reader.validators {
		expected = append(expected, site+"/udp")
	}
	var packet []byte
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		calls = append(calls, endpoint+"/"+transport)
		recursive := slices.Contains(reader.validators[:], endpoint)
		if query.RecursionDesired != recursive || (query.IsEdns0() != nil) != recursive || len(query.Question) != 1 ||
			query.Question[0].Name != q.Owner || query.Question[0].Qtype != dns.TypeMX {
			t.Fatalf("unexpected question at %s", endpoint)
		}
		view := first
		if endpoint == reader.validators[1] || slices.Contains(reader.authorities[2:], endpoint) {
			view = second
		}
		reply := dnsservice.Answer(&dnsservice.DnsQuery{Message: query, Tcp: transport == "tcp"}, view, healthy)
		if !reply.Authoritative || reply.Truncated {
			t.Fatalf("incomplete answer for %s at %s", q.Owner, endpoint)
		}
		if recursive {
			reply.Authoritative = false
			return reply, nil
		}
		wire, err := reply.Pack()
		if err != nil || len(wire) > 512 {
			t.Fatalf("response length %d, %v", len(wire), err)
		}
		if transport == "udp" {
			packet = wire
			reply.Truncated = true
			reply.Answer, reply.Ns = nil, nil
		} else if !bytes.Equal(wire, packet) {
			t.Fatalf("TCP differs from UDP at %s", endpoint)
		}
		return reply, nil
	}
	evidence := reader.ReadMailRecord(t.Context(), q)
	if !slices.Equal(calls, expected) || len(evidence.Authorities) != 4 {
		t.Fatalf("%s queries %v", q.Owner, calls)
	}
	return evidence
}
