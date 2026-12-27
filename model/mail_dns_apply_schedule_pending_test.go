//go:build sidecar_pending

// Follow one verified Team delegation from copy or signed consent to the customer's own authorities.
package model

import (
	"bufio"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// A copied zone still needs both of the customer's authoritative addresses.
func TestMailDnsScheduleCopy(t *testing.T) {
	checkMailDnsApply(t, false)
}

// A signed provider handoff has the same observation requirement as the copy.
func TestMailDnsScheduleApply(t *testing.T) {
	checkMailDnsApply(t, true)
}

// The synthetic provider accepts only the exact template and its enrolled Team.
// A valid signature from the same service for another network is insufficient.
func mailDnsTestApply(link string, key *rsa.PublicKey, team *mailDnsCustom) (url.Values, error) {
	const endpoint = "https://consent.example/v2/domainTemplates/providers/bringyour.com/services/mail/apply?"
	raw, ok := strings.CutPrefix(link, endpoint)
	if !ok {
		return nil, ErrMailDnsRefused
	}
	signed, suffix, ok := strings.Cut(raw, "&sig=")
	suffix, keyed := strings.CutSuffix(suffix, "&key=_dck1")
	encoded, err := url.QueryUnescape(suffix)
	if !ok || !keyed || err != nil {
		return nil, ErrMailDnsRefused
	}
	signature, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, ErrMailDnsRefused
	}
	hash := sha256.Sum256([]byte(signed))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, hash[:], signature); err != nil {
		return nil, err
	}
	expected := url.Values{
		"domain": {team.domain}, "groupId": {"delegate"},
		"net": {strings.TrimSuffix(team.apex, "."+team.root)}, "acme": {team.token}, "tok": {team.policy.ReportToken},
	}
	if signed != expected.Encode() {
		return nil, ErrMailDnsRefused
	}
	return url.ParseQuery(signed)
}

// The five records in the fake provider's delegate group. Keep the expected
// expansion independent of the server's copy builder and DNS job.
func mailDnsTestTemplate(domain, root, label, token string) map[string]string {
	apex := label + "." + root
	return map[string]string{
		"ur._domainkey." + domain + ". NS":              "ns1." + root + "\nns2." + root,
		"mta-sts." + domain + ". CNAME":                 "mta-sts." + apex,
		"_mta-sts." + domain + ". CNAME":                "_mta-sts." + apex,
		"_smtp._tls." + domain + ". CNAME":              "_smtp._tls." + apex,
		"_acme-challenge.mta-sts." + domain + ". CNAME": token + ".acme." + root,
	}
}

// Serve the policy through the real sender's TLS checks using an in-memory connection.
func mailDnsApplyPolicy(t testing.TB, reader *mailDnsReader, apex string) *atomic.Int32 {
	t.Helper()
	const host = "mta-sts.shop.example"
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	reader.roots = x509.NewCertPool()
	reader.roots.AddCert(root)
	settings := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}, MinVersion: tls.VersionTLS12}
	body := "version: STSv1\r\nmode: enforce\r\nmx: mx." + strings.TrimSuffix(apex, ".") + "\r\nmax_age: 86400\r\n"
	var requests atomic.Int32
	reader.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || address != "198.51.100.74:443" {
			return nil, ErrMailDnsRefused
		}
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			if err := peer.SetDeadline(time.Now().Add(reader.limits.CheckTimeout)); err != nil {
				return
			}
			secured := tls.Server(peer, settings)
			request, err := http.ReadRequest(bufio.NewReader(secured))
			if err != nil {
				return
			}
			defer request.Body.Close()
			if secured.ConnectionState().ServerName == host && request.Host == host && request.Method == http.MethodGet && request.RequestURI == "/.well-known/mta-sts.txt" {
				requests.Add(1)
				fmt.Fprintf(secured, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			}
		}()
		return client, nil
	}
	return &requests
}

// Delegate all of the customer's NS and CNAME observations to the real resolver.
// Existing policy and unrelated label rows use the job's in-memory observation fixture.
type mailDnsApplyReader struct {
	fakeMailDnsHost
	customer *mailDnsReader
}

// Keep the policy fetch, address checks and both recursive validators on the delegation path.
func (self *mailDnsApplyReader) ReadMailRecord(ctx context.Context, q MailDnsQuestion) MailDnsEvidence {
	if q.Kind == "custom" && (q.Type == "NS" || q.Type == "CNAME") {
		return self.customer.ReadMailRecord(ctx, q)
	}
	return self.fakeMailDnsHost.ReadMailRecord(ctx, q)
}

// First simulate two agreeing caches, then one updated authority and finally both.
// Only the final observation can set the verified domain's delegation timestamp.
func checkMailDnsApply(t *testing.T, signed bool) {
	t.Helper()
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		reader := mailDnsCustomerReader(t)
		ctx := tb.Context()
		const domain = "shop.example"
		root := testDnsRoot(tb, ctx)
		settings := dnsservice.DefaultDnsSettings()
		settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
		previous := dnsZoneSettings
		dnsZoneSettings = func() *dnsservice.DnsSettings { return settings }
		tb.Cleanup(func() { dnsZoneSettings = previous })
		networkId, owner, _ := newTestVerifiedDomain(tb, ctx, newTestDomains(), domain)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			tb.Fatal(err)
		}
		var team *mailDnsCustom
		server.Tx(ctx, func(tx server.PgTx) {
			team = mailDnsCustomInTx(ctx, tx, networkId, root, domain)
		})
		if team == nil || team.token == "" || team.apex != label+"."+root {
			tb.Fatal("missing verified Team")
		}
		provider := &MailDnsProvider{Id: "dns.example", Name: "Example DNS", Groups: []string{"delegate", "dmarc"}, ApplyBase: "https://consent.example", SupportsNs: true}
		var host *MailDnsConnectHost
		if signed {
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				tb.Fatal(err)
			}
			host = &MailDnsConnectHost{SigningKey: key, Discover: func(ctx context.Context, name string) (*MailDnsProvider, error) {
				if name != "_domainconnect."+domain {
					tb.Fatal("unexpected provider discovery")
				}
				return provider, nil
			}}
		}
		owner.ClientAddress = "192.0.2.39:51301"
		request := &MailDnsConnectArgs{Domain: domain, Groups: []string{"delegate"}}
		change, err := host.Connect(request, owner, root)
		if err != nil || change == nil || change.Domain != domain {
			tb.Fatalf("delegate refused %v", err)
		}
		// the zone answers under the delegated name before the customer's host names it, though no selector is posted yet
		if apexes := testSmtpCustomDomainView(tb, ctx, root).Delegated().Apexes(); !slices.Equal(apexes, []string{"ur._domainkey." + domain + "."}) {
			tb.Fatalf("a delegation shown to the customer is answered at %v", apexes)
		}
		records := map[string]string{}
		if signed {
			if change.Provider != provider.Name || len(change.Records) != 0 {
				tb.Fatal("missing signed handoff")
			}
			key := &host.SigningKey.PublicKey
			forged := strings.Replace(change.ApplyUrl, "groupId=delegate", "groupId=dmarc", 1)
			if _, err := mailDnsTestApply(forged, key, team); !errors.Is(err, rsa.ErrVerification) {
				tb.Fatal("altered group did not fail verification")
			}
			foreign := *team
			_, foreign.apex = testDnsNetwork(tb, ctx, root)
			other := strings.TrimSuffix(foreign.apex, "."+root)
			retargeted := strings.Replace(change.ApplyUrl, "&net="+label+"&", "&net="+other+"&", 1)
			if _, err := mailDnsTestApply(retargeted, key, team); !errors.Is(err, rsa.ErrVerification) {
				tb.Fatal("altered network did not fail verification")
			}
			link, err := host.signedUrl(provider, &foreign, request.Groups)
			if err != nil {
				tb.Fatal(err)
			}
			if _, err := mailDnsTestApply(link, key, team); !errors.Is(err, ErrMailDnsRefused) {
				tb.Fatal("foreign network targets accepted")
			}
			params, err := mailDnsTestApply(change.ApplyUrl, key, team)
			if err != nil {
				tb.Fatal(err)
			}
			records = mailDnsTestTemplate(params.Get("domain"), root, params.Get("net"), params.Get("acme"))
		} else {
			if change.ApplyUrl != "" || len(change.Records) != 5 {
				tb.Fatal("wrong manual fallback")
			}
			for _, row := range change.Records {
				records[row.Owner+" "+row.Type] = row.Want
			}
		}
		if !maps.Equal(records, mailDnsTestTemplate(domain, root, label, team.token)) {
			tb.Fatal("delegation records do not match the Team")
		}
		checkMailDnsApplyObservation(tb, reader, team, records)
		if signed {
			request.Groups = []string{"dmarc"}
			if _, err := host.Connect(request, owner, root); !errors.Is(err, ErrMailDnsRefused) {
				tb.Fatal("applied over the existing policy")
			}
		}
	})
}

// Retain the production parent delegation, question validation, DNS reader and job.
// Advance only the customer addresses which have published the returned records.
func checkMailDnsApplyObservation(t testing.TB, reader *mailDnsReader, team *mailDnsCustom, records map[string]string) {
	t.Helper()
	ctx := t.Context()
	policyRequests := mailDnsApplyPolicy(t, reader, team.apex)
	exchange := reader.exchange
	authorities := []string{"192.0.2.3:53", "[2001:db8::3]:53"}
	var seen map[string][]string
	ready := 0
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		q := query.Question[0]
		key := q.Name + " " + dns.TypeToString[q.Qtype]
		value, delegated := records[key]
		if !delegated {
			if q.Name == "mta-sts."+team.domain+"." && q.Qtype == dns.TypeA && endpoint == reader.validators[0] {
				reply := new(dns.Msg).SetReply(query)
				alias := records[q.Name+" CNAME"]
				link, err := dns.NewRR(q.Name + " 60 IN CNAME " + alias)
				if err != nil {
					return nil, err
				}
				record, err := dns.NewRR(alias + " 60 IN A 198.51.100.74")
				if err != nil {
					return nil, err
				}
				reply.Answer = []dns.RR{link, record}
				return reply, nil
			}
			return exchange(ctx, query, endpoint, transport)
		}
		recursive := slices.Contains(reader.validators[:], endpoint)
		index := slices.Index(authorities, endpoint)
		if transport != "udp" || query.RecursionDesired != recursive || !recursive && index < 0 {
			t.Fatalf("unexpected lookup %s at %s", key, endpoint)
		}
		seen[key] = append(seen[key], endpoint)
		reply := new(dns.Msg).SetReply(query)
		reply.Authoritative = !recursive
		if !recursive && index >= ready {
			return reply, nil
		}
		for _, target := range strings.Split(value, "\n") {
			record, err := dns.NewRR(q.Name + " 60 IN " + dns.TypeToString[q.Qtype] + " " + target)
			if err != nil {
				t.Fatal(err)
			}
			if !recursive && q.Qtype == dns.TypeNS {
				reply.Authoritative = false
				reply.Ns = append(reply.Ns, record)
			} else {
				reply.Answer = append(reply.Answer, record)
			}
		}
		return reply, nil
	}
	policy := "v=DMARC1; p=quarantine; adkim=s"
	host := &mailDnsApplyReader{customer: reader}
	host.values = map[string]string{"_dmarc." + team.domain + ". TXT": policy}
	job := NewMailDnsJob(host)
	requireConfirmation := func(expected *time.Time) {
		t.Helper()
		var mode string
		var checked *time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT mail_delegation,mail_delegation_time FROM network_domain WHERE network_id=$1 AND domain=$2
			`, team.networkId, team.domain).Scan(&mode, &checked))
		})
		if mode != "ns" || (checked == nil) != (expected == nil) || checked != nil && !checked.Equal(*expected) {
			t.Fatalf("%d ready authorities gave mode %q and confirmation %v, want %v", ready, mode, checked, expected)
		}
	}
	requireConfirmation(nil)
	now := server.NowUtc().Truncate(time.Microsecond)
	for ready = 0; ready <= len(authorities); ready++ {
		seen = map[string][]string{}
		at := now.Add(time.Duration(ready) * time.Microsecond)
		before := policyRequests.Load()
		if err := job.check(ctx, team.networkId, team.root, &MailDnsPass{Before: at}, at); err != nil {
			t.Fatal(err)
		}
		for key := range records {
			if !slices.Equal(seen[key], slices.Concat(authorities, reader.validators[:])) {
				t.Fatalf("lookups for %s: %v", key, seen[key])
			}
		}
		if ready < len(authorities) {
			requireConfirmation(nil)
		} else {
			requireConfirmation(&at)
			if policyRequests.Load() != before+1 {
				t.Fatal("delegation confirmed without the customer policy fetch")
			}
		}
	}
	var after *mailDnsCustom
	server.Tx(ctx, func(tx server.PgTx) {
		after = mailDnsCustomInTx(ctx, tx, team.networkId, team.root, team.domain)
	})
	if after == nil || !after.dmarc.currentDmarc(server.NowUtc()) || after.dmarc.Have != policy {
		t.Fatal("missing current customer policy")
	}
}
