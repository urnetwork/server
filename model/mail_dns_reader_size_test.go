// The size the mail records check judges a selector's answer by is the one its server sent (DESIGN §15.9.1's 512 bytes
// without EDNS).
package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"slices"
	"strings"
	"testing"

	"github.com/miekg/dns"
)

// A selector whose answer is 512 bytes on the wire is right and needs no second query over TCP, and one byte more is a
// large answer, at a burner's name too: a receiver that asks without EDNS may not get it. Each is read back from the
// wire, where a message forgets that its names were compressed.
func TestMailDnsSelectorSizeIsTheWireSize(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "k7q2m9abcd.ur.network"
	value := smtpDkimRecordValue(der)
	limits := DefaultMailDnsSettings()
	for _, want := range []struct {
		name       string
		burner     bool
		size       int
		state      string
		reason     string
		transports []string
	}{
		{name: "maple-1234", size: 512, state: "ok", transports: []string{"udp"}},
		{name: "walnut-1234", size: 513, state: "wrong", reason: "large_answer", transports: []string{"udp", "tcp"}},
		{name: "maple-1234", burner: true, size: 512, state: "ok", transports: []string{"udp"}},
		{name: "walnut-1234", burner: true, size: 513, state: "wrong", reason: "large_answer", transports: []string{"udp", "tcp"}},
	} {
		owner := strings.Repeat("x", 26) + "._domainkey." + want.name + "." + domain + "."
		transports := []string{}
		reader := &mailDnsReader{limits: limits, exchange: func(_ context.Context, query *dns.Msg, _ string, transport string) (*dns.Msg, error) {
			transports = append(transports, transport)
			reply := new(dns.Msg).SetReply(query)
			reply.Authoritative, reply.Compress = true, true
			reply.Answer = []dns.RR{&dns.TXT{
				Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 3600},
				Txt: []string{value[:255], value[255:]},
			}}
			wire, err := reply.Pack()
			if err != nil {
				return nil, err
			}
			if len(wire) != want.size {
				t.Fatalf("%s's answer is %d bytes, not %d", want.name, len(wire), want.size)
			}
			read := new(dns.Msg)
			return read, read.Unpack(wire)
		}}
		reply, err := reader.ask(t.Context(), owner, dns.TypeTXT, "fake", false)
		if err != nil || !slices.Equal(transports, want.transports) {
			t.Fatalf("%s was asked for over %v: %v", want.name, transports, err)
		}
		got := reader.judgeMailDnsAnswer(MailDnsQuestion{Kind: "label", Domain: domain, Owner: owner, Type: "TXT", Want: value, Private: want.burner}, reply, false)
		if got.State != want.state || got.Reason != want.reason {
			t.Errorf("%s's selector, a burner's %t, reads %s (%s), not %s (%s)", want.name, want.burner, got.State, got.Reason, want.state, want.reason)
		}
	}
}
