// Exercise mail transport policy and TLS negotiation with controlled sender connections.
package model

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/tlsedgeservice"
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

// A check's connection whose time a test ends, so that no sample depends on
// how fast the machine is.
type mailDnsTimedConn struct {
	net.Conn
	// whether the check gave the connection a deadline
	limited atomic.Bool
}

func (self *mailDnsTimedConn) SetDeadline(deadline time.Time) error {
	self.limited.Store(true)
	return self.Conn.SetDeadline(deadline)
}

// Brings the deadline the check gave forward to now. A check that gave none
// waits on, as it would for a receiver.
func (self *mailDnsTimedConn) end() {
	if self.limited.Load() {
		self.Conn.SetDeadline(time.Unix(1, 0))
	}
}

// The mail records check reads one network's TLSA and policy rows while its
// receivers are in each of these states. Only the key decides a TLSA, only
// MTA-STS asks for a trusted certificate, a handshake the router closes with no
// receiver online is coverage, and one that nothing answers in time says nothing.
func TestMailDnsMailHostRows(t *testing.T) {
	const domain, mailHost, policyHost = "label.zone.example", "mx.label.zone.example", "mta-sts.label.zone.example"
	now := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	for _, sample := range []struct {
		receivers                 string
		mailTrusted, otherKey     bool
		policyTrusted             bool
		alert                     tlsedgeservice.TlsAlertCode
		silent                    bool
		tlsaState, tlsaReason     string
		policyState, policyReason string
	}{
		{receivers: "certified", mailTrusted: true, policyTrusted: true, tlsaState: "ok", policyState: "ok"},
		{receivers: "self-signed", tlsaState: "ok", policyState: "wrong", policyReason: "policy_tls"},
		{receivers: "self-signed behind a certified policy", policyTrusted: true, tlsaState: "ok",
			policyState: "wrong", policyReason: "mx_certificate"},
		{receivers: "serving another key", mailTrusted: true, policyTrusted: true, otherKey: true,
			tlsaState: "wrong", tlsaReason: "mx_tlsa", policyState: "ok"},
		{receivers: "none online", alert: tlsedgeservice.TlsAlertInternalError, tlsaState: "by_design", tlsaReason: "no_receiver",
			policyState: "by_design", policyReason: "no_receiver"},
		{receivers: "of no known name", alert: tlsedgeservice.TlsAlertUnrecognizedName, tlsaState: "wrong", tlsaReason: "mx_starttls",
			policyState: "wrong", policyReason: "policy_tls"},
		{receivers: "just gone", alert: tlsedgeservice.TlsAlertInternalError, silent: true, tlsaState: "unreachable", tlsaReason: "mx_timeout",
			policyState: "unreachable", policyReason: "mx_timeout"},
	} {
		receiver, err := sidecartest.NewScriptedMx(mailHost, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := sidecartest.NewMxCertificate(policyHost, false)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		if sample.mailTrusted {
			roots.AddCert(receiver.Certificate())
		}
		if sample.policyTrusted {
			roots.AddCert(certificate.Leaf)
		}
		digest := sha256.Sum256(receiver.Certificate().RawSubjectPublicKeyInfo)
		if sample.otherKey {
			digest[0] ^= 1
		}
		tlsa := MailDnsQuestion{Domain: domain, Kind: "label", Owner: "_25._tcp." + mailHost + ".", Type: "TLSA",
			Want: "3 1 1 " + strings.ToUpper(hex.EncodeToString(digest[:]))}
		policy := MailDnsQuestion{Domain: domain, Kind: "label", Owner: "_mta-sts." + domain + ".", Type: "TXT",
			Want: "v=STSv1; id=20261217143000", MxHosts: []string{mailHost + "."}}
		answers := map[string]string{
			tlsa.Owner + "TLSA":  tlsa.Owner + " 300 IN TLSA " + tlsa.Want,
			policy.Owner + "TXT": policy.Owner + " 300 IN TXT \"" + policy.Want + "\"",
			mailHost + ".A":      mailHost + ". 300 IN A 198.51.100.25",
			policyHost + ".A":    policyHost + ". 300 IN A 198.51.100.44",
		}
		reader := &mailDnsReader{authorities: []string{"ns1", "ns2"}, validators: [2]string{"inside", "outside"}, roots: roots}
		// ends the time of the row being read
		var giveUp context.CancelFunc
		reader.exchange = func(_ context.Context, query *dns.Msg, endpoint, _ string) (*dns.Msg, error) {
			reply := new(dns.Msg).SetReply(query)
			recursive := slices.Contains(reader.validators[:], endpoint)
			reply.Authoritative, reply.AuthenticatedData = !recursive, recursive
			if answer, ok := answers[query.Question[0].Name+dns.TypeToString[query.Question[0].Qtype]]; ok {
				record, err := dns.NewRR(answer)
				if err != nil {
					return nil, err
				}
				reply.Answer = []dns.RR{record}
			}
			return reply, nil
		}
		closed := func(conn net.Conn, over func()) {
			if _, err := tlsedgeservice.ReadClientHello(conn, 64*1024); err != nil {
				t.Errorf("%s: hello: %v", sample.receivers, err)
				return
			}
			if sample.silent {
				// nothing more, and the check's time ends
				over()
				io.Copy(io.Discard, conn)
				return
			}
			if err := tlsedgeservice.WriteTlsAlert(conn, sample.alert); err != nil {
				t.Errorf("%s: alert: %v", sample.receivers, err)
			}
		}
		var serving sync.WaitGroup
		reader.dial = func(ctx context.Context, _, address string) (net.Conn, error) {
			// as any dialer: a policy host that took all of the check's time leaves none for the mail host
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			client, server := sidecartest.NewMxPipe(
				&net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 40000}, &net.TCPAddr{IP: net.IPv4(198, 51, 100, 25), Port: 25})
			var timed *mailDnsTimedConn
			if sample.silent {
				// a connection whose deadline ends a read
				client, server = net.Pipe()
				timed = &mailDnsTimedConn{Conn: client}
				client = timed
			}
			serving.Add(1)
			go func() {
				defer serving.Done()
				defer server.Close()
				switch {
				case address == "198.51.100.25:25" && sample.alert == 0:
					receiver.ServeMx(server)
				case address == "198.51.100.25:25":
					lines := bufio.NewReader(server)
					fmt.Fprintf(server, "220 %s ESMTP\r\n", mailHost)
					lines.ReadString('\n')
					fmt.Fprintf(server, "250-%s\r\n250 STARTTLS\r\n", mailHost)
					lines.ReadString('\n')
					fmt.Fprint(server, "220 go ahead\r\n")
					closed(server, func() { timed.end() })
				case address == "198.51.100.44:443" && sample.alert == 0:
					secured := tls.Server(server, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
					if _, err := http.ReadRequest(bufio.NewReader(secured)); err != nil {
						// a refused certificate ends here
						return
					}
					body := sidecar.MtaStsPolicy(mailHost, nil)
					fmt.Fprintf(secured, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				case address == "198.51.100.44:443":
					// the dial outlives the request, so the host ends it
					closed(server, func() {
						giveUp()
						server.Close()
					})
				default:
					t.Errorf("%s: dialed %s", sample.receivers, address)
				}
			}()
			return client, nil
		}
		for _, row := range []struct {
			question      MailDnsQuestion
			state, reason string
		}{
			{question: tlsa, state: sample.tlsaState, reason: sample.tlsaReason},
			{question: policy, state: sample.policyState, reason: sample.policyReason},
		} {
			var ctx context.Context
			ctx, giveUp = context.WithCancel(t.Context())
			check := &mailDnsCheck{domain: domain, kind: "label"}
			found := check.checkEvidence(DefaultMailDnsSettings(), now, reader.ReadMailRecord(ctx, row.question))
			giveUp()
			if found.State != row.state || found.Reason != row.reason {
				t.Errorf("receivers %s: %s reads %s %q, expected %s %q", sample.receivers, row.question.Owner, found.State, found.Reason, row.state, row.reason)
			}
		}
		serving.Wait()
		if len(receiver.Transactions()) != 0 {
			t.Errorf("receivers %s: the check sent a message", sample.receivers)
		}
	}
}

// No receiver online hides neither a record missing at the resolvers nor a key
// that was wrong before, and it clears a record that has since been written.
func TestMailDnsNoReceiverKeepsFaults(t *testing.T) {
	now := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
	settings := DefaultMailDnsSettings()
	answered := MailDnsObservation{State: "ok", Have: "3 1 1 AA"}
	asleep := MailDnsObservation{State: "ok", Have: "3 1 1 AA", Reason: mailDnsNoReceiver}
	absent := MailDnsObservation{State: "missing", Reason: "no_record"}
	for _, sample := range []struct {
		before        MailDnsObservation
		validators    [2]MailDnsObservation
		state, reason string
		failing       bool
	}{
		{validators: [2]MailDnsObservation{answered, answered}, state: "by_design", reason: "no_receiver"},
		{validators: [2]MailDnsObservation{absent, absent}, state: "missing", reason: "no_record", failing: true},
		{before: MailDnsObservation{State: "wrong", Reason: "mx_tlsa"}, validators: [2]MailDnsObservation{answered, answered},
			state: "wrong", reason: "mx_tlsa", failing: true},
		{before: absent, validators: [2]MailDnsObservation{answered, answered}, state: "by_design", reason: "no_receiver"},
	} {
		check := &mailDnsCheck{domain: "label.zone.example", kind: "label"}
		if sample.before.State != "" {
			check.recordFinding(settings, now.Add(-time.Hour), sample.before)
		}
		evidence := MailDnsEvidence{Authorities: []MailDnsObservation{asleep, answered}, Validators: sample.validators}
		check.recordFinding(settings, now, check.checkEvidence(settings, now, evidence))
		if check.State != sample.state || check.Reason != sample.reason || (check.firstFail != nil) != sample.failing {
			t.Errorf("after %+v with %+v: %s %q, failing since %v", sample.before, sample.validators, check.State, check.Reason, check.firstFail)
		}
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
	// the check's time ends once the host has its hello, however long the dial took
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	released := make(chan error, 1)
	reader.dial = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			_, err := server.Read(make([]byte, 1))
			cancel()
			if err == nil {
				_, err = io.Copy(io.Discard, server)
			}
			if err == io.EOF {
				err = nil
			}
			released <- err
		}()
		return client, nil
	}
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
