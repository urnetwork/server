// Resolve a signed mail setup request against the configured provider list and fixed HTTPS endpoints.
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
	limits      mailDnsProviderLimits
	Template    bool                  `yaml:"template_approved"`
	W11         bool                  `yaml:"w11_approved"`
	Fingerprint string                `yaml:"dck1_spki_sha256"`
	Hosts       []mailDnsHostSettings `yaml:"hosts"`
}

// QD-702. Deployment data cannot override the protocol and resource bounds.
type mailDnsProviderLimits struct {
	configMaxBytes int
	keyMaxBytes    int
	rsaMinimumBits int
	rsaMaximumBits int
	maxHosts       int
	nameMaxBytes   int
	hostMaxBytes   int
	labelMaxBytes  int
	baseMaxBytes   int
	answerMaxCount int
	timeout        time.Duration
}

// Bound the local configuration, identity list and signing material independently of the provider.
func defaultMailDnsProviderSettings() *mailDnsProviderSettings {
	return &mailDnsProviderSettings{limits: mailDnsProviderLimits{
		configMaxBytes: 64 * 1024, keyMaxBytes: 32 * 1024, rsaMinimumBits: 2048, rsaMaximumBits: 8192,
		maxHosts: 128, nameMaxBytes: 80, hostMaxBytes: 253, labelMaxBytes: 63, baseMaxBytes: 512,
		answerMaxCount: 32, timeout: 8 * time.Second,
	}}
}

// The configured identity is exact. An omitted NS capability is unknown,
// distinct from an explicit refusal to delegate at an underscore owner.
type mailDnsHostSettings struct {
	Identity    string   `yaml:"identity"`
	Name        string   `yaml:"name"`
	Nameservers []string `yaml:"nameserver_suffixes"`
	Approved    bool     `yaml:"onboarded"`
	Apply       string   `yaml:"apply_base"`
	Groups      []string `yaml:"groups"`
	Ns          *bool    `yaml:"ns"`
}

// The API supplies settings, the private key loader and only the site's existing validators.
func NewMailDnsConnectHost(root string, config []byte, readKey func() []byte) *MailDnsConnectHost {
	reader, ok := NewMailDnsReader(root).(*mailDnsReader)
	if !ok {
		return nil
	}
	return reader.connectHost(config, readKey)
}

// Load the configured hosts using the production bounds.
func (self *mailDnsReader) connectHost(config []byte, readKey func() []byte) *MailDnsConnectHost {
	return self.loadConnectHost(defaultMailDnsProviderSettings(), config, readKey)
}

// Tests may tighten the limits without accepting any values from a provider.
func (self *mailDnsReader) loadConnectHost(settings *mailDnsProviderSettings, config []byte, readKey func() []byte) *MailDnsConnectHost {
	if len(config) == 0 || len(config) > settings.limits.configMaxBytes {
		return nil
	}
	decoder := yaml.NewDecoder(bytes.NewReader(config))
	decoder.KnownFields(true)
	if decoder.Decode(settings) != nil || decoder.Decode(new(any)) != io.EOF || !settings.valid() {
		return nil
	}
	host := &MailDnsConnectHost{
		Discover: func(ctx context.Context, name string) (*MailDnsProvider, error) {
			bounded, cancel := context.WithTimeout(ctx, settings.limits.timeout)
			defer cancel()
			return self.discoverHost(bounded, name, settings), nil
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
	if len(data) == 0 || len(data) > self.limits.keyMaxBytes || !bytes.HasPrefix(data, []byte("-----BEGIN PRIVATE KEY-----")) {
		return nil
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok || key.N.BitLen() < self.limits.rsaMinimumBits || key.N.BitLen() > self.limits.rsaMaximumBits || key.Validate() != nil {
		return nil
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	sum := sha256.Sum256(public)
	if err != nil || hex.EncodeToString(sum[:]) != self.Fingerprint {
		return nil
	}
	return key
}

// Reject ambiguous provider names, malformed destinations and invalid signing parameters.
func (self *mailDnsProviderSettings) valid() bool {
	if len(self.Hosts) == 0 || len(self.Hosts) > self.limits.maxHosts {
		return false
	}
	ids := map[string]bool{}
	for _, entry := range self.Hosts {
		if ids[entry.Identity] || len(entry.Identity) == 0 || len(entry.Identity) > self.limits.hostMaxBytes ||
			len(entry.Name) == 0 || len(entry.Name) > self.limits.nameMaxBytes || strings.TrimSpace(entry.Name) != entry.Name {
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
			if !self.hostname(suffix) {
				return false
			}
		}
		if !entry.Approved {
			continue
		}
		apply, err := url.Parse(entry.Apply)
		if err != nil || apply.Scheme != "https" || apply.User != nil || !self.hostname(apply.Host) ||
			apply.RawQuery != "" || apply.ForceQuery || apply.Fragment != "" || apply.RawPath != "" ||
			strings.ContainsAny(entry.Apply, "#%\\") || strings.Contains(apply.Path, "..") || len(entry.Apply) > self.limits.baseMaxBytes ||
			len(entry.Groups) == 0 || len(entry.Groups) > len(mailDnsConnectGroups()) {
			return false
		}
		for i, group := range entry.Groups {
			if !slices.Contains(mailDnsConnectGroups(), group) || slices.Contains(entry.Groups[:i], group) {
				return false
			}
		}
	}
	return true
}

// Accept fully qualified DNS hosts without IP literals or ambiguous labels.
func (self *mailDnsProviderSettings) hostname(name string) bool {
	if len(name) > self.limits.hostMaxBytes || !strings.Contains(name, ".") || strings.HasSuffix(name, ".") {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > self.limits.labelMaxBytes || label[0] == '-' || label[len(label)-1] == '-' {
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
func (self *mailDnsReader) providerAnswer(ctx context.Context, name string, qtype uint16, settings *mailDnsProviderSettings) ([]string, bool) {
	var first []string
	for i, address := range self.validators {
		reply, err := self.ask(ctx, name, qtype, address, true)
		if err != nil || reply == nil || !reply.Response || reply.Truncated || reply.Rcode != dns.RcodeSuccess && reply.Rcode != dns.RcodeNameError ||
			len(reply.Question) != 1 || !strings.EqualFold(reply.Question[0].Name, dns.Fqdn(name)) || reply.Question[0].Qtype != qtype ||
			reply.Question[0].Qclass != dns.ClassINET || len(reply.Answer) > settings.limits.answerMaxCount {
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
				if qtype != dns.TypeNS || !settings.hostname(ns) {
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

// A matched name never grants signing. A configured refusal can guide
// manual setup when the exact identity or the entire NS set identifies it.
func (self *mailDnsHostSettings) display() *MailDnsProvider {
	return &MailDnsProvider{
		Name: self.Name, SupportsNs: self.Ns != nil && *self.Ns,
		RefusesNs: self.Ns != nil && !*self.Ns,
	}
}

// A conflicting or ambiguous suffix cannot select or override another provider.
func (self *mailDnsReader) discoverHost(ctx context.Context, name string, settings *mailDnsProviderSettings) *MailDnsProvider {
	domain, ok := strings.CutPrefix(name, "_domainconnect.")
	if !ok || !settings.hostname(domain) {
		return nil
	}
	txt, valid := self.providerAnswer(ctx, name, dns.TypeTXT, settings)
	if !valid {
		return nil
	}
	servers, valid := self.providerAnswer(ctx, domain, dns.TypeNS, settings)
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
			if len(txt) == 0 {
				return display.display()
			}
			return &MailDnsProvider{Name: display.Name}
		}
		return nil
	}
	provider := selected.display()
	if selected.Approved {
		provider.Id, provider.ApplyBase, provider.Groups = selected.Identity, selected.Apply, selected.Groups
	}
	return provider
}
