//go:build sidecar_pending

// Exercise the mail records reader against the actual serving view of a replying burner.
package model

import (
	"bytes"
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// The copy must answer as the wildcard does on either side of removal. Only the selector
// disappears from the mail answers when the sending sidecar leaves.
func TestMailDnsScheduleBurner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		// Keep the complete RSA selector answer within the 512-byte non-EDNS limit.
		id := server.NewId().String()
		root := "b" + id[len(id)-3:] + ".test."
		if err := EnsureDnsRoot(ctx, root); err != nil {
			t.Fatal(err)
		}
		networkId, apex := testDnsNetwork(t, ctx, root)
		if _, err := DnsSyncEdgeRecords(ctx, networkId, root, true, false); err != nil {
			t.Fatal(err)
		}
		if _, err := DnsSetMailRecords(ctx, networkId, root, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(Testing_SetDnsUserRoot(root))
		key, value := smtpTestDkimPublicKey(t)
		sender := &smtpApiWorld{
			root: root, networkId: networkId, apex: apex, domain: strings.TrimSuffix(apex, "."), publicKey: key,
			caller: &SmtpDkimKeysCaller{NetworkId: networkId, ClientId: server.NewId(), SidecarId: server.NewId()},
		}
		owner := "maple-1234." + apex
		selector := smtpTestSelector()
		keyOwner := selector + "._domainkey." + owner
		result, err := sender.call(ctx, []string{selector}, strings.TrimSuffix(owner, "."), nil)
		if err != nil || result == nil || !slices.Equal(result.Published, []string{selector}) {
			t.Fatalf("publish %+v, %v", result, err)
		}

		zone := &testDnsRecordsWorld{root: root, networkId: networkId, apex: apex}
		for _, published := range []bool{true, false} {
			if !published {
				remove := &Removal{
					Subjects: []*RemovalSubject{{NetworkId: networkId, Kind: sidecar.RevocationKindSidecar, SubjectId: sender.caller.SidecarId}},
					Reason:   sidecar.RevocationReasonRemoved, Time: server.NowUtc(),
				}
				server.Tx(ctx, func(tx server.PgTx) {
					if err := ApplyRemovalEffectsInTx(ctx, tx, remove); err != nil {
						t.Fatal(err)
					}
				}, server.TxReadCommitted)
			}
			rows := testDnsSnapshotRows(t, ctx, root)
			for _, name := range []string{owner, "_domainkey." + owner, keyOwner} {
				row, found := rows[dnsservice.DnsRecordKey{Owner: name, Type: dnsservice.DnsCopyType}]
				if found != published || found && row.Kind != dnsservice.DnsRecordKindCopy {
					t.Fatalf("published %v, unexpected copy at %s", published, name)
				}
			}
			_, served := rows[dnsservice.DnsRecordKey{Owner: keyOwner, Type: dns.TypeTXT}]
			if served != published {
				t.Fatalf("published %v, key present %v", published, served)
			}
			view, _ := zone.view(t, ctx)
			checkMailDnsBurnerView(t, view, owner, apex, keyOwner, value, published)
		}
	})
}

// A replying burner is burned while the device that signs for it is off, so its selector stays published. The check
// expects at the label what the zone serves there now, its null MX in place of the wildcard's MX, and reads no fault.
func TestMailDnsBurnedBurnerExpectsItsNullMx(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		sender := newSmtpApiWorld(t, ctx)
		owner, selector := "maple-1234."+sender.apex, smtpTestSelector()
		if result, err := sender.call(ctx, []string{selector}, strings.TrimSuffix(owner, "."), nil); err != nil || !slices.Equal(result.Published, []string{selector}) {
			t.Fatalf("publish %+v, %v", result, err)
		}
		zone := &testDnsRecordsWorld{root: sender.root, networkId: sender.networkId, apex: sender.apex}
		edge := dnsservice.DnsLbInterface{Name: "lb", Ipv4: netip.MustParseAddr("192.0.2.8"), Ipv6: netip.MustParseAddr("2001:db8::8"), Router: true}
		healthy := dnsservice.NewHealthySet([]dnsservice.DnsLbInterface{edge}, []dnsservice.DnsLbInterface{edge})
		check := func(when string, wantMx string) {
			t.Helper()
			var snapshot *mailDnsSnapshot
			server.Tx(ctx, func(tx server.PgTx) {
				var err error
				if snapshot, err = mailDnsSnapshotInTx(ctx, tx, sender.networkId, sender.root); err != nil || snapshot == nil {
					t.Fatalf("%s the network has no snapshot: %v", when, err)
				}
			}, server.TxReadCommitted)
			view, _ := zone.view(t, ctx)
			reader := &mailDnsReader{authorities: []string{"192.0.2.1:53", "192.0.2.2:53"}, validators: [2]string{"127.0.0.1:5301", "[::1]:5302"}}
			reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
				reply := dnsservice.Answer(&dnsservice.DnsQuery{Message: query, Tcp: transport == "tcp"}, view, healthy)
				reply.Authoritative = !slices.Contains(reader.validators[:], endpoint)
				return reply, nil
			}
			read := map[string]string{}
			for _, target := range snapshot.targets {
				if target.Owner != owner {
					continue
				}
				read[target.Type] = target.Want
				if target.Type == "A" || target.Type == "AAAA" {
					// the edges' own addresses, which the job fills in from the platform's list
					continue
				}
				evidence := reader.ReadMailRecord(ctx, target.MailDnsQuestion)
				for _, answer := range slices.Concat(evidence.Authorities, evidence.Validators[:]) {
					if answer.State != "ok" {
						t.Errorf("%s the check reads %s at the burner as %s, %q where it expects %q", when, target.Type, answer.State, answer.Have, target.Want)
					}
				}
			}
			if len(read) != 4 || read["MX"] != wantMx || read["TXT"] != "v=spf1 -all" {
				t.Errorf("%s the check expects %v at the burner, not the MX %q and the wildcard's other records", when, read, wantMx)
			}
		}
		check("before the burn", "10 mx."+sender.apex)
		device := newTestDnsReceiver(t, ctx, sender.networkId)
		if _, err := PublishMailBurned(ctx, &MailBurnedCaller{NetworkId: sender.networkId, SidecarId: device.sidecarId},
			device.burned(t, sender.networkId, "maple-1234"), &testMailBurnedGate{}, sender.root, server.NowUtc(), DefaultMailBurnedSettings()); err != nil {
			t.Fatal(err)
		}
		check("after the burn", dnsNullMx)
	})
}

// Compare actual UDP bytes to the TCP retry at each authority. Only the two simulated
// recursive resolvers receive EDNS. Every query stays within this private view.
func checkMailDnsBurnerView(t testing.TB, view *dnsservice.ZoneView, owner, apex, keyOwner, value string, published bool) {
	t.Helper()
	edge := dnsservice.DnsLbInterface{Name: "lb", Ipv4: netip.MustParseAddr("192.0.2.8"), Ipv6: netip.MustParseAddr("2001:db8::8"), Router: true}
	healthy := dnsservice.NewHealthySet([]dnsservice.DnsLbInterface{edge}, []dnsservice.DnsLbInterface{edge})
	reader := &mailDnsReader{
		authorities: []string{"192.0.2.1:53", "[2001:db8::1]:53", "192.0.2.2:53", "[2001:db8::2]:53"},
		validators:  [2]string{"127.0.0.1:5301", "[::1]:5302"},
	}
	limits := reader.limits.effective()
	for _, row := range []struct{ name, kind, want string }{
		{name: owner, kind: "MX", want: "10 mx." + apex},
		{name: owner, kind: "TXT", want: "v=spf1 -all"},
		{name: owner, kind: "A", want: edge.Ipv4.String()},
		{name: owner, kind: "AAAA", want: edge.Ipv6.String()},
		{name: keyOwner, kind: "TXT", want: value},
	} {
		// The published key fits in a plain datagram. The OPT record takes only
		// the validator's copy above the reader's UDP limit, forcing a TCP retry.
		large := published && row.name == keyOwner
		var calls, expected []string
		for _, endpoint := range reader.authorities {
			expected = append(expected, endpoint+"/udp", endpoint+"/tcp")
		}
		for _, endpoint := range reader.validators {
			expected = append(expected, endpoint+"/udp")
			if large {
				expected = append(expected, endpoint+"/tcp")
			}
		}
		var udp []byte
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			calls = append(calls, endpoint+"/"+transport)
			recursive := slices.Contains(reader.validators[:], endpoint)
			if query.RecursionDesired != recursive || (query.IsEdns0() != nil) != recursive || len(query.Question) != 1 ||
				query.Question[0].Name != row.name || query.Question[0].Qtype != dns.StringToType[row.kind] {
				t.Fatalf("unexpected query at %s", endpoint)
			}
			reply := dnsservice.Answer(&dnsservice.DnsQuery{Message: query, Tcp: transport == "tcp"}, view, healthy)
			absent := !published && row.name == keyOwner && reply.Rcode == dns.RcodeNameError
			if !reply.Authoritative || reply.Truncated || reply.Rcode != dns.RcodeSuccess && !absent {
				t.Fatalf("unexpected %s %s response at %s", row.name, row.kind, endpoint)
			}
			limit := limits.DnsUdpMaxBytes
			if recursive {
				requestOpt, replyOpt := query.IsEdns0(), reply.IsEdns0()
				if requestOpt.UDPSize() != limits.DnsEdnsMaxBytes || replyOpt == nil {
					t.Fatalf("unexpected EDNS negotiation at %s", endpoint)
				}
				limit = int(min(requestOpt.UDPSize(), replyOpt.UDPSize()))
				reply.Authoritative = false
			}
			wire, err := reply.Pack()
			if err != nil || len(wire) > limit || (len(wire) > limits.DnsUdpMaxBytes) != (recursive && large) {
				t.Fatalf("%s %s at %s response length %d, limit %d, %v", row.name, row.kind, endpoint, len(wire), limit, err)
			}
			if transport == "udp" {
				udp = wire
				if !recursive {
					// Deliver a truncated authority datagram after capturing the served answer.
					reply.Truncated = true
					reply.Answer = nil
				}
			} else if !bytes.Equal(udp, wire) {
				t.Fatalf("UDP and TCP differ for %s %s at %s", row.name, row.kind, endpoint)
			}
			return reply, nil
		}
		q := MailDnsQuestion{Domain: strings.TrimSuffix(apex, "."), Kind: "label", Owner: row.name, Type: row.kind, Want: row.want, Private: true}
		evidence := reader.ReadMailRecord(t.Context(), q)
		if !slices.Equal(calls, expected) || len(evidence.Authorities) != 4 {
			t.Fatalf("%s %s queries %v, want %v", row.name, row.kind, calls, expected)
		}
		state, have := "ok", row.want
		if row.name == keyOwner && !published {
			state, have = "missing", ""
		}
		for _, answer := range slices.Concat(evidence.Authorities, evidence.Validators[:]) {
			if answer.State != state || answer.Have != have {
				t.Fatalf("published %v, %s %s got %s (%s)", published, row.name, row.kind, answer.State, answer.Reason)
			}
		}
	}
}
