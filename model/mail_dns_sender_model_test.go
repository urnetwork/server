// Exercise mail transport policy and TLS negotiation with controlled sender connections.
package model

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The MTA-STS fetch and STARTTLS exchange use the synthetic MX world.
// No MAIL command is sent, even on a certificate mismatch.
func TestMailDnsMxWorld(t *testing.T) {
	world, err := sidecartest.NewMxWorld(nil)
	if err != nil {
		t.Fatal(err)
	}
	host := "mx.mail.example"
	receiver, err := sidecartest.NewScriptedMx(host, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ip := netip.MustParseAddr("192.0.2.56")
	if err := world.AddZone("mail.example", nil); err != nil {
		t.Fatal(err)
	}
	if err := world.AddMx(host, ip, receiver, sidecartest.MxTlsaFor(receiver.Certificate())); err != nil {
		t.Fatal(err)
	}
	if err := world.SetMtaStsPolicy("mail.example", "20261217143000", sidecar.MtaStsPolicy(host, nil)); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(receiver.Certificate())
	sender := &mailDnsSender{
		transport: world.MtaStsTransport(), roots: roots,
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != host+":25" {
				t.Fatalf("unexpected address %s", address)
			}
			return world.DialMx(ctx, netip.MustParseAddr("192.0.2.1"), ip)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if reason := sender.policy(ctx, "mail.example", []string{host}, 14*24*time.Hour); reason != "" {
		t.Fatal(reason)
	}
	if reason := sender.policy(ctx, "mail.example", []string{"other.mail.example"}, 14*24*time.Hour); reason != "policy_mx" {
		t.Fatalf("foreign MX %q", reason)
	}
	digest := sha256.Sum256(receiver.Certificate().RawSubjectPublicKeyInfo)
	if reason := sender.startTls(ctx, host, "3 1 1 "+hex.EncodeToString(digest[:])); reason != "" {
		t.Fatal(reason)
	}
	if reason := sender.startTls(ctx, host, "3 1 1 00"); reason != "mx_tlsa" {
		t.Fatalf("wrong TLSA %q", reason)
	}
	world.Wait()
	if len(receiver.Transactions()) != 0 {
		t.Fatal("sender probe sent a message")
	}
}

// A policy host that takes the hello and never answers it costs the check its
// time limit and no more: the connection closes with the check.
func TestMailDnsStalledPolicyHost(t *testing.T) {
	reader := &mailDnsReader{validators: [2]string{"inside", "outside"}, limits: DefaultMailDnsSettings()}
	reader.limits.CheckTimeout = 200 * time.Millisecond
	reader.exchange = func(_ context.Context, query *dns.Msg, _, _ string) (*dns.Msg, error) {
		reply := new(dns.Msg).SetReply(query)
		if q := query.Question[0]; q.Qtype == dns.TypeA {
			reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(198, 51, 100, 44)}}
		}
		return reply, nil
	}
	released := make(chan error, 1)
	reader.dial = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			_, err := io.Copy(io.Discard, server)
			released <- err
		}()
		return client, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), reader.limits.CheckTimeout)
	defer cancel()
	if reason := reader.sender("").policy(ctx, "mail.example", []string{"mx.mail.example"}, 14*24*time.Hour); reason != "policy_tls" {
		t.Fatalf("a stalled policy host reads %q", reason)
	}
	select {
	case err := <-released:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the check left its connection to the policy host open")
	}
}
