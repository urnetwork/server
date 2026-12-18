package model

// D-MAILDNS-13, QD-2060. The operator pins each approved DNS host out
// of band. DNS can select an approved identity, never a URL or credential.

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"
	"gopkg.in/yaml.v3"
)

// Both approval switches are independent of each host's onboarding.
type mailDnsProviderSettings struct {
	Template    bool                  `yaml:"template_approved"`
	W11         bool                  `yaml:"w11_approved"`
	Fingerprint string                `yaml:"dck1_spki_sha256"`
	Hosts       []mailDnsHostSettings `yaml:"hosts"`
}

// Identity is the exact _domainconnect TXT data. Only Name may be
// displayed on the strength of a configured nameserver suffix alone.
type mailDnsHostSettings struct {
	Identity    string   `yaml:"identity"`
	Name        string   `yaml:"name"`
	Nameservers []string `yaml:"nameserver_suffixes"`
	Approved    bool     `yaml:"onboarded"`
	Apply       string   `yaml:"apply_base"`
	Groups      []string `yaml:"groups"`
	Ns          bool     `yaml:"ns"`
}

// The API supplies settings, the private key loader and only the site's existing validators.
func NewMailDnsConnectHost(root string, config []byte, readKey func() []byte) *MailDnsConnectHost {
	reader, ok := NewMailDnsReader(root).(*mailDnsReader)
	if !ok {
		return nil
	}
	return reader.connectHost(config, readKey)
}

func (self *mailDnsReader) connectHost(config []byte, readKey func() []byte) *MailDnsConnectHost {
	if len(config) == 0 || len(config) > 64<<10 {
		return nil
	}
	var settings mailDnsProviderSettings
	decoder := yaml.NewDecoder(bytes.NewReader(config))
	decoder.KnownFields(true)
	if decoder.Decode(&settings) != nil || decoder.Decode(new(any)) != io.EOF || !settings.valid() {
		return nil
	}
	host := &MailDnsConnectHost{
		Discover: func(ctx context.Context, name string) (*MailDnsProvider, error) {
			bounded, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			return self.discoverHost(bounded, name, &settings), nil
		},
	}
	if settings.Template && settings.W11 && readKey != nil &&
		slices.ContainsFunc(settings.Hosts, func(entry mailDnsHostSettings) bool { return entry.Approved }) {
		host.SigningKey = settings.key(readKey())
	}
	return host
}

// Require a single dedicated RSA private key matching the pinned public
// key. No parser error, key data or digest is passed through to callers.
func (self *mailDnsProviderSettings) key(data []byte) *rsa.PrivateKey {
	if len(data) == 0 || len(data) > 32<<10 || !bytes.HasPrefix(data, []byte("-----BEGIN PRIVATE KEY-----")) {
		return nil
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok || key.N.BitLen() < 2048 || key.N.BitLen() > 8192 || key.Validate() != nil {
		return nil
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	sum := sha256.Sum256(public)
	if err != nil || hex.EncodeToString(sum[:]) != self.Fingerprint {
		return nil
	}
	return key
}

func (self *mailDnsProviderSettings) valid() bool {
	if len(self.Hosts) == 0 || len(self.Hosts) > 128 {
		return false
	}
	ids := map[string]bool{}
	for _, entry := range self.Hosts {
		if ids[entry.Identity] || len(entry.Identity) == 0 || len(entry.Identity) > 253 ||
			len(entry.Name) == 0 || len(entry.Name) > 80 || strings.TrimSpace(entry.Name) != entry.Name {
			return false
		}
		ids[entry.Identity] = true
		for _, c := range entry.Identity {
			if c < '!' || c > '~' {
				return false
			}
		}
		for _, c := range entry.Name {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(" .&-_", c)) {
				return false
			}
		}
		for _, suffix := range entry.Nameservers {
			if !mailDnsProviderHostname(suffix) {
				return false
			}
		}
		if !entry.Approved {
			continue
		}
		apply, err := url.Parse(entry.Apply)
		if err != nil || apply.Scheme != "https" || apply.User != nil || !mailDnsProviderHostname(apply.Host) ||
			apply.RawQuery != "" || apply.ForceQuery || apply.Fragment != "" || apply.RawPath != "" ||
			strings.ContainsAny(entry.Apply, "#%\\") || strings.Contains(apply.Path, "..") || len(entry.Apply) > 512 ||
			len(entry.Groups) == 0 || len(entry.Groups) > 4 {
			return false
		}
		for i, group := range entry.Groups {
			if !slices.Contains([]string{"delegate", "mx", "managed", "dmarc"}, group) || slices.Contains(entry.Groups[:i], group) {
				return false
			}
		}
	}
	return true
}

func mailDnsProviderHostname(name string) bool {
	if len(name) > 253 || !strings.Contains(name, ".") || strings.HasSuffix(name, ".") {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// Require the same complete answer from both configured resolvers. No
// DNS-supplied address, alias or URL is followed by the application.
func (self *mailDnsReader) providerAnswer(ctx context.Context, name string, qtype uint16) ([]string, bool) {
	var first []string
	for i, address := range self.validators {
		reply, err := self.ask(ctx, name, qtype, address, true)
		if err != nil || reply == nil || !reply.Response || reply.Truncated || reply.Rcode != dns.RcodeSuccess && reply.Rcode != dns.RcodeNameError ||
			len(reply.Question) != 1 || !strings.EqualFold(reply.Question[0].Name, dns.Fqdn(name)) || reply.Question[0].Qtype != qtype ||
			reply.Question[0].Qclass != dns.ClassINET || len(reply.Answer) > 32 {
			return nil, false
		}
		var values []string
		for _, rr := range reply.Answer {
			if rr.Header().Rrtype == dns.TypeRRSIG {
				continue
			}
			if reply.Rcode != dns.RcodeSuccess || rr.Header().Class != dns.ClassINET || !strings.EqualFold(rr.Header().Name, dns.Fqdn(name)) {
				return nil, false
			}
			switch r := rr.(type) {
			case *dns.TXT:
				if qtype != dns.TypeTXT || len(values) != 0 {
					return nil, false
				}
				values = append(values, strings.Join(r.Txt, ""))
			case *dns.NS:
				ns := strings.TrimSuffix(strings.ToLower(r.Ns), ".")
				if qtype != dns.TypeNS || !mailDnsProviderHostname(ns) {
					return nil, false
				}
				values = append(values, ns)
			default:
				return nil, false
			}
		}
		slices.Sort(values)
		if i == 0 {
			first = values
		} else if !slices.Equal(first, values) {
			return nil, false
		}
	}
	return first, true
}

// Nameservers afford a display name only. A conflicting or ambiguous
// approved suffix cannot select or override another provider.
func (self *mailDnsReader) discoverHost(ctx context.Context, name string, settings *mailDnsProviderSettings) *MailDnsProvider {
	domain, ok := strings.CutPrefix(name, "_domainconnect.")
	if !ok || !mailDnsProviderHostname(domain) {
		return nil
	}
	txt, valid := self.providerAnswer(ctx, name, dns.TypeTXT)
	if !valid {
		return nil
	}
	servers, valid := self.providerAnswer(ctx, domain, dns.TypeNS)
	if !valid {
		return nil
	}
	var display, selected *mailDnsHostSettings
	for i := range settings.Hosts {
		entry := &settings.Hosts[i]
		if len(txt) == 1 && txt[0] == entry.Identity {
			selected = entry
		}
		for _, server := range servers {
			for _, suffix := range entry.Nameservers {
				if server == suffix || strings.HasSuffix(server, "."+suffix) {
					if display != nil && display != entry {
						return nil
					}
					display = entry
				}
			}
		}
	}
	if display != nil {
		for _, server := range servers {
			if !slices.ContainsFunc(display.Nameservers, func(suffix string) bool {
				return server == suffix || strings.HasSuffix(server, "."+suffix)
			}) {
				return nil
			}
		}
		if selected != nil && selected != display {
			return nil
		}
	}
	if selected == nil {
		if display != nil {
			return &MailDnsProvider{Name: display.Name}
		}
		return nil
	}
	if !selected.Approved {
		return &MailDnsProvider{Name: selected.Name}
	}
	return &MailDnsProvider{Id: selected.Identity, Name: selected.Name, ApplyBase: selected.Apply, Groups: selected.Groups, SupportsNs: selected.Ns}
}
