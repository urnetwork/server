// Exercise customer delegation and policy checks through the job's reader.
// The exchanges, addresses and certificate belong to this in-memory host.
package model

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// The parent and child have distinct addresses. Glue is deliberately
// unrelated. Only the validator's exact address records lead to a server.
func mailDnsCustomerReader(t *testing.T) *mailDnsReader {
	t.Helper()
	reader := &mailDnsReader{validators: [2]string{"inside", "outside"}, limits: DefaultMailDnsSettings()}
	reader.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("unexpected sender connection")
		return nil, ErrMailDnsRefused
	}
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		reply := new(dns.Msg).SetReply(query)
		q := query.Question[0]
		recursive := slices.Contains(reader.validators[:], endpoint)
		if recursive != query.RecursionDesired || transport != "udp" && transport != "tcp" {
			return nil, ErrMailDnsRefused
		}
		rows := func(values ...string) []dns.RR {
			var records []dns.RR
			for _, value := range values {
				record, err := dns.NewRR(value)
				if err != nil {
					t.Error(err)
					return nil
				}
				records = append(records, record)
			}
			return records
		}
		switch {
		case recursive && q.Name == "example." && q.Qtype == dns.TypeNS:
			reply.Answer = rows("example. 60 IN NS ns1.registry.example.", "example. 60 IN NS ns2.registry.example.")
		case recursive && q.Name == "shop.example." && q.Qtype == dns.TypeNS:
			// The legacy reader asked the child directly, skipping its parent.
			reply.Answer = rows("shop.example. 60 IN NS dns.host.example.")
		case recursive && (q.Qtype == dns.TypeA || q.Qtype == dns.TypeAAAA):
			switch q.Name {
			case "ns1.registry.example.":
				if q.Qtype == dns.TypeA {
					reply.Answer = rows("ns1.registry.example. 60 IN A 192.0.2.1")
				}
			case "ns2.registry.example.":
				if q.Qtype == dns.TypeAAAA {
					reply.Answer = rows("ns2.registry.example. 60 IN AAAA 2001:db8::2")
				}
			case "dns.host.example.":
				if q.Qtype == dns.TypeA {
					reply.Answer = rows("dns.host.example. 60 IN A 192.0.2.3")
				} else {
					reply.Answer = rows("dns.host.example. 60 IN AAAA 2001:db8::3")
				}
			case "mx.shop.example.":
				if q.Qtype == dns.TypeA {
					reply.Answer = rows("mx.shop.example. 60 IN A 192.0.2.4")
				}
			case "mta-sts.shop.example.":
				if q.Qtype == dns.TypeA {
					reply.Answer = rows("mta-sts.shop.example. 60 IN CNAME mta-sts.label.zone.example.", "mta-sts.label.zone.example. 60 IN A 198.51.100.74")
				}
			case "mta-sts.label.zone.example.":
				if q.Qtype == dns.TypeA {
					reply.Answer = rows("mta-sts.label.zone.example. 60 IN A 198.51.100.74")
				}
			default:
				return nil, ErrMailDnsRefused
			}
		case endpoint == "192.0.2.1:53" || endpoint == "[2001:db8::2]:53":
			if q.Name != "shop.example." || q.Qtype != dns.TypeNS {
				return nil, ErrMailDnsRefused
			}
			reply.Ns = rows("shop.example. 60 IN NS dns.host.example.")
			reply.Extra = rows("dns.host.example. 60 IN A 203.0.113.90")
			reply.Truncated = endpoint == "192.0.2.1:53" && transport == "udp"
		case recursive || endpoint == "192.0.2.3:53" || endpoint == "[2001:db8::3]:53":
			switch q.Qtype {
			case dns.TypeNS:
				names := rows(q.Name+" 60 IN NS ns1.zone.example.", q.Name+" 60 IN NS ns2.zone.example.")
				if recursive {
					reply.Answer = names
				} else {
					reply.Ns = names
				}
			case dns.TypeCNAME:
				reply.Authoritative = !recursive
				reply.Answer = rows(q.Name + " 60 IN CNAME _mta-sts.label.zone.example.")
			case dns.TypeA:
				reply.Authoritative = true
				reply.Answer = rows(q.Name + " 60 IN A 192.0.2.4")
			default:
				return nil, ErrMailDnsRefused
			}
		default:
			t.Errorf("unexpected destination %s", endpoint)
			return nil, ErrMailDnsRefused
		}
		return reply, nil
	}
	return reader
}

// A properly delegated selector zone answers with a referral at the
// customer's servers and with its apex record at both validators.
func TestMailDnsCustomerDelegation(t *testing.T) {
	for _, owner := range []string{"ur._domainkey.shop.example.", "_domainkey.shop.example."} {
		reader := mailDnsCustomerReader(t)
		exchange := reader.exchange
		var visited []string
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			if !query.RecursionDesired {
				visited = append(visited, endpoint+"/"+transport)
			}
			return exchange(ctx, query, endpoint, transport)
		}
		q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: owner, Type: "NS", Want: "ns1.zone.example.\nns2.zone.example."}
		found := reader.ReadMailRecord(t.Context(), q)
		expected := []string{"192.0.2.1:53/udp", "192.0.2.1:53/tcp", "[2001:db8::2]:53/udp", "192.0.2.3:53/udp", "[2001:db8::3]:53/udp"}
		if !slices.Equal(visited, expected) || len(found.Authorities) != 2 {
			t.Fatalf("%s used %v and saw %+v", owner, visited, found)
		}
		for _, answer := range slices.Concat(found.Authorities, found.Validators[:]) {
			if answer.State != "ok" || answer.Have != q.Want || answer.ReplacedTtl != time.Minute {
				t.Fatalf("%s read %+v", owner, answer)
			}
		}
	}
}

// A disagreement, wrong zone, forged address or failed exchange cannot
// reduce the number of required authorities or authorize glue.
func TestMailDnsCustomerParentRefusal(t *testing.T) {
	for _, fault := range []string{"unrelated zone", "different parent", "wrong address owner", "unspecified", "unavailable", "truncated stream", "mismatched reply"} {
		reader := mailDnsCustomerReader(t)
		exchange := reader.exchange
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			reply, err := exchange(ctx, query, endpoint, transport)
			if err != nil {
				return nil, err
			}
			if endpoint == "192.0.2.3:53" || endpoint == "[2001:db8::3]:53" {
				t.Fatalf("%s reached a child authority", fault)
			}
			if endpoint == "[2001:db8::2]:53" {
				switch fault {
				case "unrelated zone":
					reply.Ns[0].Header().Name = "other.example."
				case "different parent":
					reply.Ns[0].(*dns.NS).Ns = "other.example."
				case "unavailable":
					return reply, context.DeadlineExceeded
				case "mismatched reply":
					reply.Id++
				}
			}
			if fault == "truncated stream" && transport == "tcp" {
				reply.Truncated = true
			}
			q := query.Question[0]
			if q.Name == "dns.host.example." && q.Qtype == dns.TypeA {
				switch fault {
				case "wrong address owner":
					reply.Answer[0].Header().Name = "other.example."
				case "unspecified":
					reply.Answer[0].(*dns.A).A = net.IPv4zero
				}
			}
			return reply, nil
		}
		q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "ur._domainkey.shop.example.", Type: "NS", Want: "ns1.zone.example.\nns2.zone.example."}
		if result := reader.ReadMailRecord(t.Context(), q); len(result.Authorities) != 0 {
			t.Fatalf("%s accepted %+v", fault, result)
		}
	}
}

// An address in a response cannot stand in for an absent or different
// expected interface supplied by the service owner.
func TestMailDnsCustomerStrictAddress(t *testing.T) {
	reader := mailDnsCustomerReader(t)
	q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "mx.shop.example.", Type: "A"}
	if found := reader.ReadMailRecord(t.Context(), q); len(found.Authorities) != 0 {
		t.Fatalf("unknown interface accepted %+v", found)
	}
	for _, expected := range []struct{ address, state string }{
		{address: "192.0.2.4", state: "ok"},
		{address: "192.0.2.9", state: "wrong"},
	} {
		q.Want = expected.address
		found := reader.ReadMailRecord(t.Context(), q)
		if len(found.Authorities) != 2 || found.Authorities[0].State != expected.state || found.Authorities[1].State != expected.state {
			t.Fatalf("%s got %+v", expected.address, found)
		}
	}
}

// The customer name stays on both the request and the TLS handshake even
// when the connected address comes from the network's policy alias.
func TestMailDnsCustomerPolicyAlias(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const host = "mta-sts.shop.example"
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	settings := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}, MinVersion: tls.VersionTLS12}
	for _, split := range []bool{false, true} {
		reader := mailDnsCustomerReader(t)
		reader.roots = x509.NewCertPool()
		reader.roots.AddCert(certificate)
		exchange := reader.exchange
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			reply, err := exchange(ctx, query, endpoint, transport)
			if err == nil && split && query.Question[0].Name == host+"." && query.Question[0].Qtype == dns.TypeA {
				reply.Answer = reply.Answer[:1]
			}
			return reply, err
		}
		var calls atomic.Int32
		done := make(chan error, 1)
		reader.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "198.51.100.74:443" || network != "tcp" || calls.Add(1) != 1 {
				return nil, ErrMailDnsRefused
			}
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				secured := tls.Server(server, settings)
				request, err := http.ReadRequest(bufio.NewReader(secured))
				if err != nil {
					done <- err
					return
				}
				defer request.Body.Close()
				if secured.ConnectionState().ServerName != host || request.Host != host ||
					request.Method != http.MethodGet || request.RequestURI != "/.well-known/mta-sts.txt" {
					done <- fmt.Errorf("policy fetched for %s on %s", request.Host, secured.ConnectionState().ServerName)
					return
				}
				const body = "version: STSv1\r\nmode: enforce\r\nmx: mx.label.zone.example\r\nmax_age: 86400\r\n"
				_, err = fmt.Fprintf(secured, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				done <- err
			}()
			return client, nil
		}
		q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "_mta-sts.shop.example.", Type: "CNAME",
			Want: "_mta-sts.label.zone.example.", MxHosts: []string{"mx.label.zone.example."}}
		found := reader.ReadMailRecord(t.Context(), q)
		if calls.Load() != 1 {
			t.Fatalf("split %v made %d policy connections, got %+v", split, calls.Load(), found)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(found.Authorities) != 2 || found.Authorities[0].State != "ok" {
			t.Fatalf("split %v failed %+v", split, found)
		}
	}
}

// A policy alias never authorizes another name, a loop, unrelated records
// or a nonpublic address. A failed transport cannot supply a usable result.
func TestMailDnsCustomerPolicyRefusal(t *testing.T) {
	for _, fault := range []string{"loop", "chain", "foreign", "unrelated", "nonpublic", "transport", "truncated", "bad question"} {
		reader := mailDnsCustomerReader(t)
		exchange := reader.exchange
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			reply, err := exchange(ctx, query, endpoint, transport)
			q := query.Question[0]
			if err != nil || q.Name != "mta-sts.shop.example." || q.Qtype != dns.TypeA {
				return reply, err
			}
			link := reply.Answer[0].(*dns.CNAME)
			switch fault {
			case "loop":
				link.Target = q.Name
			case "chain":
				reply.Answer = append(reply.Answer, &dns.CNAME{Hdr: dns.RR_Header{Name: link.Target, Class: dns.ClassINET, Rrtype: dns.TypeCNAME}, Target: q.Name})
			case "foreign":
				link.Target = "mta-sts.other.example."
				reply.Answer[1].Header().Name = link.Target
			case "unrelated":
				reply.Answer[1].Header().Name = q.Name
			case "nonpublic":
				reply.Answer[1].(*dns.A).A = net.IPv4zero
			case "transport":
				return reply, context.DeadlineExceeded
			case "truncated":
				reply.Truncated = true
			case "bad question":
				reply.Question = nil
			}
			return reply, nil
		}
		q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "_mta-sts.shop.example.", Type: "CNAME",
			Want: "_mta-sts.label.zone.example.", MxHosts: []string{"mx.label.zone.example."}}
		found := reader.ReadMailRecord(t.Context(), q)
		if len(found.Authorities) != 2 || found.Authorities[0].Reason != "policy_tls" {
			t.Fatalf("%s accepted %+v", fault, found)
		}
	}
}

// The last serving policy can remain reachable during a drain. Only the
// actual record at the former owner matters, and no sender probe may run.
func TestMailDnsCustomerDeparture(t *testing.T) {
	for _, sample := range []struct{ scenario, state, value string }{
		{scenario: "retained", state: "ok", value: "_mta-sts.label.zone.example."},
		{scenario: "replaced", state: "wrong", value: "_mta-sts.other.example."},
		{scenario: "removed", state: "missing"},
		{scenario: "empty", state: "unreachable"},
		{scenario: "other zone", state: "unreachable"},
		{scenario: "unrelated", state: "unreachable"},
		{scenario: "failed", state: "unreachable"},
	} {
		reader := mailDnsCustomerReader(t)
		exchange := reader.exchange
		q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "_mta-sts.shop.example.", Type: "CNAME",
			Want: "_mta-sts.label.zone.example.", MxHosts: []string{"mx.label.zone.example."}, Departed: true}
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			reply, err := exchange(ctx, query, endpoint, transport)
			if err != nil || query.Question[0].Name != q.Owner {
				return reply, err
			}
			switch sample.scenario {
			case "replaced":
				reply.Answer[0].(*dns.CNAME).Target = sample.value
			case "removed", "other zone", "empty":
				reply.Answer = nil
				if sample.scenario != "empty" {
					name := "shop.example."
					if sample.scenario == "other zone" {
						name = "other.example."
					}
					reply.Ns = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60},
						Ns: "dns.host.example.", Mbox: "postmaster.host.example.", Minttl: 60}}
				}
			case "unrelated":
				reply.Answer[0].Header().Name = "_mta-sts.other.example."
			case "failed":
				return reply, context.DeadlineExceeded
			}
			return reply, nil
		}
		found := reader.ReadMailRecord(t.Context(), q)
		if len(found.Authorities) != 2 {
			t.Fatalf("missing observations for %s", sample.scenario)
		}
		for _, answer := range slices.Concat(found.Authorities, found.Validators[:]) {
			if answer.State != sample.state || answer.Have != sample.value {
				t.Fatalf("%s read %+v", sample.scenario, answer)
			}
		}
	}
}

// Hosted parent and child zones can share a server. An authoritative
// answer works there. A referral for a different owner never confirms it.
func TestMailDnsCustomerReferralScope(t *testing.T) {
	for _, sample := range []struct{ scenario, state string }{
		{scenario: "cohosted", state: "ok"},
		{scenario: "wrong owner", state: "unreachable"},
		{scenario: "empty", state: "unreachable"},
		{scenario: "wrong target", state: "wrong"},
	} {
		reader := mailDnsCustomerReader(t)
		exchange := reader.exchange
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			reply, err := exchange(ctx, query, endpoint, transport)
			if err != nil || query.RecursionDesired {
				return reply, err
			}
			if sample.scenario == "cohosted" {
				reply.Authoritative = true
				reply.Answer, reply.Ns = reply.Ns, nil
			} else if query.Question[0].Name == "ur._domainkey.shop.example." {
				switch sample.scenario {
				case "wrong owner":
					reply.Ns[0].Header().Name = "ur._domainkey.other.example."
				case "empty":
					reply.Ns = nil
				case "wrong target":
					reply.Ns[1].(*dns.NS).Ns = "ns2.other.example."
				}
			}
			return reply, nil
		}
		q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "ur._domainkey.shop.example.", Type: "NS", Want: "ns1.zone.example.\nns2.zone.example."}
		found := reader.ReadMailRecord(t.Context(), q)
		if len(found.Authorities) != 2 || found.Authorities[0].State != sample.state || found.Authorities[1].State != sample.state {
			t.Fatalf("%s read %+v", sample.scenario, found)
		}
	}
}

// The presence of a different policy cannot be ruled out while its
// alternate type is unavailable, even if the first lookup is negative.
func TestMailDnsCustomerPolicyTypeFailure(t *testing.T) {
	reader := mailDnsCustomerReader(t)
	exchange := reader.exchange
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		if query.Question[0].Name != "_dmarc.shop.example." {
			return exchange(ctx, query, endpoint, transport)
		}
		if query.Question[0].Qtype == dns.TypeCNAME {
			return nil, context.DeadlineExceeded
		}
		reply := new(dns.Msg).SetReply(query)
		reply.Authoritative = !query.RecursionDesired
		return reply, nil
	}
	q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "_dmarc.shop.example.", Type: "TXT", Want: "v=DMARC1; p=none; adkim=s"}
	found := reader.ReadMailRecord(t.Context(), q)
	if len(found.Authorities) != 2 || found.Authorities[0].State != "unreachable" || found.Authorities[1].State != "unreachable" {
		t.Fatalf("incomplete policy observation %+v", found)
	}
}

// A former owner's alias can disappear while the new owner publishes an
// independent policy. The watch never reads that policy.
func TestMailDnsCustomerDepartureIgnoresPolicy(t *testing.T) {
	reader := mailDnsCustomerReader(t)
	exchange := reader.exchange
	q := MailDnsQuestion{Domain: "shop.example", Kind: "custom", Owner: "_dmarc.shop.example.", Type: "CNAME",
		Want: "token._dmarc.label.zone.example.", Departed: true}
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		if query.Question[0].Name != q.Owner {
			return exchange(ctx, query, endpoint, transport)
		}
		if query.Question[0].Qtype != dns.TypeCNAME {
			t.Fatal("read a new owner's policy")
		}
		reply := new(dns.Msg).SetReply(query)
		reply.Authoritative = !query.RecursionDesired
		reply.Ns = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Name: "shop.example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60},
			Ns: "dns.host.example.", Mbox: "postmaster.host.example.", Minttl: 60}}
		return reply, nil
	}
	found := reader.ReadMailRecord(t.Context(), q)
	if len(found.Authorities) != 2 {
		t.Fatalf("missing observations %+v", found)
	}
	for _, answer := range slices.Concat(found.Authorities, found.Validators[:]) {
		if answer.State != "missing" || answer.Have != "" {
			t.Fatalf("expected removed alias, got %+v", answer)
		}
	}
}
