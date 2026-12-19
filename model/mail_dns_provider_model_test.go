// Verify provider selection, explicit consent and manual fallback using synthetic host data.
package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"

	"github.com/miekg/dns"
)

// Only two synthetic resolver endpoints are ever asked. A discovered
// value, even one that looks like a URL, cannot become a transport target.
func TestMailDnsProviderSelectionAndOnboarding(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := sha256.Sum256(public)
	pin := hex.EncodeToString(fingerprint[:])
	config := fmt.Sprintf(`template_approved: true
w11_approved: true
dck1_spki_sha256: %s
hosts:
  - identity: dns.example
    name: Example DNS
    nameserver_suffixes: [ns.example]
    onboarded: true
    apply_base: https://consent.example
    groups: [delegate, mx, managed]
    ns: true
  - identity: other.example
    name: Other DNS
    nameserver_suffixes: [other.example]
`, pin)
	loads := 0
	read := func() []byte {
		loads++
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	reader := &mailDnsReader{validators: [2]string{"local-one", "local-two"}}
	txt, ns := "dns.example", "provider.ns.example."
	var ambiguous, disagree bool
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		if endpoint != "local-one" && endpoint != "local-two" || transport != "udp" {
			t.Fatal("unexpected lookup target")
		}
		reply := new(dns.Msg).SetReply(query)
		q := query.Question[0]
		header := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 60}
		switch q.Name {
		case "_domainconnect.shop.example.":
			if q.Qtype != dns.TypeTXT {
				t.Fatal("wrong discovery type")
			}
			if txt != "" {
				value := txt
				if disagree && endpoint == "local-two" {
					value = "other.example"
				}
				row := &dns.TXT{Hdr: header, Txt: []string{value}}
				reply.Answer = []dns.RR{row}
				if ambiguous {
					reply.Answer = append(reply.Answer, row)
				}
			}
		case "shop.example.":
			if q.Qtype != dns.TypeNS {
				t.Fatal("wrong display lookup")
			}
			reply.Answer = []dns.RR{&dns.NS{Hdr: header, Ns: ns}}
		default:
			t.Fatal("a lookup followed a DNS answer")
		}
		return reply, nil
	}
	discover := func(settings string) (*MailDnsConnectHost, *MailDnsProvider) {
		t.Helper()
		host := reader.connectHost([]byte(settings), read)
		if host == nil {
			t.Fatal("valid host configuration refused")
		}
		provider, err := host.Discover(context.Background(), "_domainconnect.shop.example")
		if err != nil {
			t.Fatal(err)
		}
		return host, provider
	}
	limits := defaultMailDnsProviderSettings()
	limits.limits.nameMaxBytes = len("Example DNS") - 1
	if reader.loadConnectHost(limits, []byte(config), read) != nil || loads != 0 {
		t.Fatal("provider display name bypassed the configured bound")
	}
	host, provider := discover(config)
	if host.SigningKey == nil || loads != 1 || provider == nil || provider.Name != "Example DNS" ||
		provider.Id != txt || !provider.SupportsNs || provider.ApplyBase != "https://consent.example" ||
		strings.Join(provider.Groups, ",") != "delegate,mx,managed" {
		t.Fatal("approved synchronous provider not selected")
	}
	for _, setting := range []string{"w11_approved", "template_approved", "onboarded"} {
		before := loads
		off, _ := discover(strings.Replace(config, setting+": true", setting+": false", 1))
		if off.SigningKey != nil || loads != before {
			t.Fatal("unapproved settings loaded a key", setting)
		}
	}
	mismatch, _ := discover(strings.Replace(config, pin, strings.Repeat("0", 64), 1))
	if mismatch.SigningKey != nil {
		t.Fatal("wrong public-key pin enabled signing")
	}
	for _, bad := range []string{
		strings.Replace(config, "https://consent.example", "http://consent.example", 1),
		strings.Replace(config, "https://consent.example", "https://user@consent.example", 1),
		strings.Replace(config, "https://consent.example", "https://127.0.0.1", 1),
		strings.Replace(config, "delegate, mx", "delegate, unknown", 1),
		strings.Replace(config, "identity: other.example", "identity: dns.example", 1),
		config + "token: forbidden\n",
	} {
		if reader.connectHost([]byte(bad), read) != nil {
			t.Fatal("unsafe host settings accepted")
		}
	}
	for _, trial := range []struct {
		txt, ns                      string
		ambiguous, disagree, display bool
	}{
		{"", "host.ns.example.", false, false, true},
		{"https://untrusted.example", "host.ns.example.", false, false, true},
		{"", "host.badns.example.", false, false, false},
		{"dns.example", "host.other.example.", false, false, false},
		{"dns.example", "host.ns.example.", true, false, false},
		{"dns.example", "host.ns.example.", false, true, false},
	} {
		txt, ns, ambiguous, disagree = trial.txt, trial.ns, trial.ambiguous, trial.disagree
		_, found := discover(config)
		if trial.display {
			if found == nil || found.Name != "Example DNS" || found.Id != "" || found.ApplyBase != "" {
				t.Fatal("nameservers did not yield display-only evidence")
			}
		} else if found != nil {
			t.Fatal("conflicting discovery revealed a provider")
		}
	}
}
