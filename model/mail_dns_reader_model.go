// Compare authoritative and validated mail records while keeping private names inside their permitted scope.
package model

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"
)

// The worker talks only to its configured validating resolvers and to the
// authorities. It never falls back to the system resolver for a private name.
type mailDnsReader struct {
	spf         mailDnsSpfPolicy
	limits      *MailDnsSettings
	authorities []string
	validators  [2]string
	exchange    func(context.Context, *dns.Msg, string, string) (*dns.Msg, error)
}

// Use the configured zone settings to choose the authorities and validating resolvers.
func NewMailDnsReader(root string) MailDnsReader {
	return MailDnsReaderFor(root, dnsZoneSettings())
}

// The monitor supplies its own site settings.
func MailDnsReaderFor(root string, settings *dnsservice.DnsSettings) MailDnsReader {
	records := settings.RootRecords[dnsLabelRoot(root)]
	if records == nil || len(settings.MailValidators) != 2 {
		return nil
	}
	reader := &mailDnsReader{limits: DefaultMailDnsSettings()}
	reader.spf = newMailDnsSpfPolicy(root, settings)
	for index, endpoint := range settings.MailValidators {
		address, err := netip.ParseAddrPort(endpoint)
		if err != nil || !address.Addr().IsPrivate() && !address.Addr().IsLoopback() {
			return nil
		}
		reader.validators[index] = address.String()
	}
	if reader.validators[0] == reader.validators[1] {
		return nil
	}
	for _, ns := range []string{"ns1", "ns2"} {
		if len(records.Glue[ns]) == 0 {
			return nil
		}
		for _, ip := range records.Glue[ns] {
			reader.authorities = append(reader.authorities, net.JoinHostPort(ip, "53"))
		}
	}
	return reader
}

// Use one job's limits without changing the reader shared by another job.
func (self *MailDnsJob) readerForCheck() MailDnsReader {
	reader, ok := self.Reader.(*mailDnsReader)
	if !ok {
		return self.Reader
	}
	if reader == nil {
		return nil
	}
	local := *reader
	local.limits = self.Settings
	return &local
}

// Apply the same resolver budget to both transports.
func (self *mailDnsReader) client(transport string) *dns.Client {
	return &dns.Client{Net: transport, Timeout: self.limits.effective().ResolverTimeout}
}

// Keep the synthetic exchange local to a reader. Only the production reader opens a connection.
func (self *mailDnsReader) query(ctx context.Context, message *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
	if self.exchange != nil {
		return self.exchange(ctx, message, endpoint, transport)
	}
	answer, _, err := self.client(transport).ExchangeContext(ctx, message, endpoint)
	return answer, err
}

// The policy published for a custom domain has a separate maximum age.
func (self *mailDnsReader) policyAge(kind string) time.Duration {
	limits := self.limits.effective()
	if kind == "custom" {
		return limits.CustomPolicyAge
	}
	return limits.RootPolicyAge
}

// Query one server, retrying over TCP when a UDP response is too large or truncated.
func (self *mailDnsReader) ask(ctx context.Context, name string, rrtype uint16, address string, recursive bool) (*dns.Msg, error) {
	request := new(dns.Msg)
	request.SetQuestion(dns.Fqdn(name), rrtype)
	request.RecursionDesired = recursive
	if recursive {
		request.SetEdns0(self.limits.effective().DnsEdnsMaxBytes, true)
	}
	answer, err := self.query(ctx, request, address, "udp")
	if err == nil && answer != nil && (answer.Truncated || answer.Len() > self.limits.effective().DnsUdpMaxBytes) {
		return self.query(ctx, request, address, "tcp")
	}
	return answer, err
}

// Customer authorities come from the reserved validators. No input from
// DNS may point this lookup at a private or link-local host.
func (self *mailDnsReader) customerAuthorities(ctx context.Context, domain string) []string {
	result, err := self.ask(ctx, domain, dns.TypeNS, self.validators[0], true)
	if err != nil || result == nil {
		return nil
	}
	addresses := []string{}
	for _, row := range result.Answer {
		ns, ok := row.(*dns.NS)
		if !ok || !strings.EqualFold(ns.Hdr.Name, dns.Fqdn(domain)) {
			continue
		}
		for _, rrtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
			reply, err := self.ask(ctx, ns.Ns, rrtype, self.validators[0], true)
			if err != nil || reply == nil {
				continue
			}
			for _, record := range reply.Answer {
				var ip net.IP
				switch value := record.(type) {
				case *dns.A:
					ip = value.A
				case *dns.AAAA:
					ip = value.AAAA
				}
				if ip.IsGlobalUnicast() && !ip.IsPrivate() {
					addresses = append(addresses, net.JoinHostPort(ip.String(), "53"))
				}
			}
		}
	}
	slices.Sort(addresses)
	return slices.Compact(addresses)
}

// Normalize DNS names, addresses, text fragments and certificate digests for comparison.
func mailDnsRecordValue(record dns.RR) string {
	switch row := record.(type) {
	case *dns.PTR:
		return dns.CanonicalName(row.Ptr)
	case *dns.MX:
		return fmt.Sprintf("%d %s", row.Preference, dns.CanonicalName(row.Mx))
	case *dns.CNAME:
		return dns.CanonicalName(row.Target)
	case *dns.NS:
		return dns.CanonicalName(row.Ns)
	case *dns.A:
		return row.A.String()
	case *dns.AAAA:
		return row.AAAA.String()
	case *dns.TXT:
		return strings.Join(row.Txt, "")
	case *dns.TLSA:
		return fmt.Sprintf("%d %d %d %s", row.Usage, row.Selector, row.MatchingType, strings.ToUpper(row.Certificate))
	}
	return ""
}

// Require usable key material and reject selectors marked for testing.
func mailDnsDkimValid(value string) bool {
	var key string
	for _, pair := range strings.Split(value, ";") {
		name, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || name == "t" && strings.Contains(v, "y") {
			return false
		}
		if name == "p" {
			if key != "" {
				return false
			}
			key = v
		}
	}
	wire, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return false
	}
	parsed, err := x509.ParsePKIXPublicKey(wire)
	rsaKey, ok := parsed.(*rsa.PublicKey)
	return err == nil && ok && rsaKey.N.BitLen() == 2048
}

// Distinguish an authoritative mismatch from an incomplete, unavailable or invalid response.
func (self *mailDnsReader) judgeMailDnsAnswer(q MailDnsQuestion, reply *dns.Msg, recursive bool) MailDnsObservation {
	limits := self.limits.effective()
	answer := MailDnsObservation{State: "unreachable", Reason: "transport"}
	if reply == nil {
		return answer
	}
	if reply.Rcode == dns.RcodeServerFailure && recursive {
		if opt := reply.IsEdns0(); opt != nil {
			for _, option := range opt.Option {
				if ede, ok := option.(*dns.EDNS0_EDE); ok && ede.InfoCode == dns.ExtendedErrorCodeDNSBogus {
					return MailDnsObservation{State: "bogus", Reason: "dnssec"}
				}
			}
		}
	}
	if reply.Rcode != dns.RcodeSuccess && reply.Rcode != dns.RcodeNameError || !recursive && !reply.Authoritative {
		return answer
	}
	for _, record := range reply.Ns {
		if soa, ok := record.(*dns.SOA); ok {
			answer.SoaMinimum = time.Duration(soa.Minttl) * time.Second
			answer.SoaTtl = time.Duration(soa.Hdr.Ttl) * time.Second
		}
	}
	var values []string
	for _, record := range reply.Answer {
		header := record.Header()
		if header.Rrtype != dns.StringToType[q.Type] || !strings.EqualFold(header.Name, q.Owner) {
			continue
		}
		value := mailDnsRecordValue(record)
		if q.Type == "TXT" && strings.HasPrefix(q.Want, "v=") {
			version, _, _ := strings.Cut(q.Want, ";")
			version, _, _ = strings.Cut(version, " ")
			if version == "v=spf1" {
				token, _, _ := strings.Cut(value, " ")
				if !strings.EqualFold(token, version) {
					continue
				}
			} else if !strings.HasPrefix(strings.ToLower(value), strings.ToLower(version)) {
				continue
			}
		}
		values = append(values, value)
		answer.ReplacedTtl = max(answer.ReplacedTtl, time.Duration(header.Ttl)*time.Second)
	}
	answer.Have = mailDnsCanonicalValues(values)
	if len(values) == 0 {
		answer.State, answer.Reason = "missing", "no_record"
		return answer
	}
	answer.State, answer.Reason = "wrong", "unexpected_value"
	if q.Type == "TXT" && len(values) != 1 {
		answer.Reason = "multiple_records"
		return answer
	}
	if q.Kind != "custom" && !recursive {
		if len(reply.Ns) != 0 || len(reply.Extra) != 0 {
			answer.Reason = "nonminimal_answer"
			return answer
		}
		if q.Type == "TXT" && reply.Len() > limits.DnsUdpMaxBytes && (q.Owner != dns.Fqdn(q.Domain) || reply.Len() > int(limits.DnsEdnsMaxBytes)) {
			answer.Reason = "large_answer"
			return answer
		}
	}
	if q.Type == "TLSA" && recursive && !reply.AuthenticatedData {
		answer.State, answer.Reason = "bogus", "unsigned_tlsa"
		return answer
	}
	if strings.HasPrefix(q.Want, "v=DKIM1") && !mailDnsDkimValid(answer.Have) {
		answer.Reason = "invalid_key"
		return answer
	}
	if strings.HasPrefix(q.Want, "v=spf1") && len(answer.Have) > limits.SpfMaxBytes || strings.HasPrefix(q.Want, "v=DMARC1") && len(answer.Have) > limits.DmarcMaxBytes {
		answer.Reason = "large_record"
		return answer
	}
	if q.Want == answer.Have || q.Want == "" && (q.Type == "A" || q.Type == "AAAA") {
		answer.State, answer.Reason = "ok", ""
	}
	return answer
}

// Gather bounded observations, including a conflicting DMARC record of the other type.
func (self *mailDnsReader) ReadMailRecord(ctx context.Context, q MailDnsQuestion) MailDnsEvidence {
	ctx, cancel := context.WithTimeout(ctx, self.limits.effective().CheckTimeout)
	defer cancel()
	evidence := MailDnsEvidence{}
	authorities := self.authorities
	if q.Kind == "custom" {
		if q.Private {
			return evidence
		}
		authorities = self.customerAuthorities(ctx, q.Domain)
	}
	if q.Kind == "platform" {
		authorities = nil
	}
	for _, address := range authorities {
		reply, _ := self.ask(ctx, q.Owner, dns.StringToType[q.Type], address, false)
		answer := self.judgeMailDnsAnswer(q, reply, false)
		if answer.State == "missing" && q.Kind == "custom" && strings.HasPrefix(q.Owner, "_dmarc.") {
			other := q
			if q.Type == "CNAME" {
				other.Type, other.Want = "TXT", "v=DMARC1"
			} else {
				other.Type, other.Want = "CNAME", ""
			}
			alternate, _ := self.ask(ctx, q.Owner, dns.StringToType[other.Type], address, false)
			if observed := self.judgeMailDnsAnswer(other, alternate, false); observed.Have != "" {
				answer.State, answer.Reason, answer.Have = "wrong", "other_policy", observed.Have
			}
		}
		evidence.Authorities = append(evidence.Authorities, answer)
	}
	for index, address := range self.validators {
		reply, _ := self.ask(ctx, q.Owner, dns.StringToType[q.Type], address, true)
		evidence.Validators[index] = self.judgeMailDnsAnswer(q, reply, true)
		self.checkMailDnsSpf(ctx, q, address, &evidence.Validators[index])
	}
	if q.Kind == "platform" {
		// External platform names are checked from both private validating sites.
		seen := evidence.Validators[0]
		if evidence.Validators[1].State == "ok" {
			seen = evidence.Validators[1]
		}
		evidence.Authorities = []MailDnsObservation{seen}
	}
	if !q.Private && len(evidence.Authorities) > 0 && evidence.Authorities[0].State == "ok" {
		var reason string
		switch {
		case q.Type == "TLSA" && q.Want != "" && strings.HasPrefix(q.Owner, "_25._tcp."):
			reason = self.sender().startTls(ctx, strings.TrimPrefix(q.Owner, "_25._tcp."), q.Want)
		case strings.HasPrefix(q.Owner, "_mta-sts.") && len(q.MxHosts) > 0:
			reason = self.sender().policy(ctx, q.Domain, q.MxHosts, self.policyAge(q.Kind))
		}
		if reason != "" {
			evidence.Authorities[0].State, evidence.Authorities[0].Reason = "wrong", reason
			if reason == "mx_unreachable" {
				evidence.Authorities[0].State = "unreachable"
			}
		}
	}
	return evidence
}
