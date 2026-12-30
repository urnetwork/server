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
	"sync/atomic"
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
	// every connection the reader opens, DNS, mail and policy; nil dials the network
	dial  func(context.Context, string, string) (net.Conn, error)
	roots *x509.CertPool
}

// The network a test stack gives every reader in place of the internet, whose
// authorities listen on port 53 of public addresses and whose mail and policy
// hosts chain to public roots.
type MailDnsNetwork struct {
	Dial  func(ctx context.Context, network string, address string) (net.Conn, error)
	Roots *x509.CertPool
}

// The test stack's network (Testing_SetMailDnsNetwork), nil for the internet.
var mailDnsNetworkOverride atomic.Pointer[MailDnsNetwork]

// Every reader made until restore reaches its servers through network.
func Testing_SetMailDnsNetwork(network *MailDnsNetwork) (restore func()) {
	previous := mailDnsNetworkOverride.Swap(network)
	return func() {
		mailDnsNetworkOverride.Store(previous)
	}
}

// What a resolver's reply to question shows, for a test stack that answers for its own names. nil for none.
func Testing_JudgeMailRecord(question MailDnsQuestion, reply *dns.Msg) MailDnsObservation {
	reader := &mailDnsReader{limits: DefaultMailDnsSettings()}
	return reader.judgeMailDnsAnswer(question, reply, true)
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
	if network := mailDnsNetworkOverride.Load(); network != nil {
		reader.dial, reader.roots = network.Dial, network.Roots
	}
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
	if self.dial == nil {
		answer, _, err := self.client(transport).ExchangeContext(ctx, message, endpoint)
		return answer, err
	}
	conn, err := self.dial(ctx, transport, endpoint)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	answer, _, err := self.client(transport).ExchangeWithConnContext(ctx, message, &dns.Conn{Conn: conn})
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

// The bytes of an answer as its server sent it. A message read off the wire no longer knows that its names were
// compressed, and its own Len counts each of them in full: a selector's answer that fits in 512 bytes came to 582.
func mailDnsWireLen(answer *dns.Msg) int {
	compressed := *answer
	compressed.Compress = true
	return compressed.Len()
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
	if err == nil && answer != nil && (answer.Truncated || mailDnsWireLen(answer) > self.limits.effective().DnsUdpMaxBytes) {
		answer, err = self.query(ctx, request, address, "tcp")
	}
	if err != nil {
		return nil, err
	}
	if answer == nil || answer.Truncated || !answer.Response || answer.Id != request.Id || answer.Opcode != request.Opcode ||
		len(answer.Question) != 1 || answer.Question[0].Qtype != rrtype || answer.Question[0].Qclass != dns.ClassINET ||
		!strings.EqualFold(answer.Question[0].Name, dns.Fqdn(name)) {
		return nil, ErrMailDnsRefused
	}
	return answer, nil
}

// The validators supply addresses for exact server names. Only the policy
// host may use the one alias specified by the network's own records.
func (self *mailDnsReader) addresses(ctx context.Context, host, alias string, rrtype uint16) ([]string, error) {
	name := dns.CanonicalName(host)
	settings := defaultMailDnsProviderSettings()
	for {
		if !settings.hostname(strings.TrimSuffix(name, ".")) {
			return nil, ErrMailDnsRefused
		}
		reply, err := self.ask(ctx, name, rrtype, self.validators[0], true)
		if err != nil {
			return nil, err
		}
		if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) > settings.limits.answerMaxCount {
			return nil, ErrMailDnsRefused
		}
		target := name
		for _, record := range reply.Answer {
			if link, ok := record.(*dns.CNAME); ok {
				if target != name || alias == "" || alias == name || link.Hdr.Class != dns.ClassINET ||
					dns.CanonicalName(link.Hdr.Name) != name || dns.CanonicalName(link.Target) != alias ||
					!settings.hostname(strings.TrimSuffix(alias, ".")) {
					return nil, ErrMailDnsRefused
				}
				target = alias
			}
		}
		var addresses []string
		for _, record := range reply.Answer {
			if record.Header().Rrtype == dns.TypeRRSIG || record.Header().Rrtype == dns.TypeCNAME {
				continue
			}
			header := record.Header()
			if header.Rrtype != rrtype || header.Class != dns.ClassINET || dns.CanonicalName(header.Name) != target {
				return nil, ErrMailDnsRefused
			}
			ip, err := netip.ParseAddr(mailDnsRecordValue(record))
			if err != nil || ip.Is4() != (rrtype == dns.TypeA) || !ip.IsGlobalUnicast() || ip.IsPrivate() ||
				netip.MustParsePrefix("100.64.0.0/10").Contains(ip) || netip.MustParsePrefix("0.0.0.0/8").Contains(ip) ||
				netip.MustParsePrefix("240.0.0.0/4").Contains(ip) || ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
				return nil, ErrMailDnsRefused
			}
			addresses = append(addresses, ip.String())
		}
		if len(addresses) > 0 || target == name {
			return addresses, nil
		}
		// Some recursive replies contain just the alias. Ask for its exact
		// target once, disallowing any further link or cycle.
		name, alias = target, ""
	}
}

// Resolve each nameserver independently, ignoring glue in a referral.
// A missing server must not silently reduce the required quorum.
func (self *mailDnsReader) authorityAddresses(ctx context.Context, names []string) []string {
	var endpoints []string
	for _, name := range names {
		start := len(endpoints)
		for _, rrtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
			addresses, err := self.addresses(ctx, name, "", rrtype)
			if err != nil {
				return nil
			}
			for _, address := range addresses {
				endpoints = append(endpoints, net.JoinHostPort(address, "53"))
			}
		}
		if len(endpoints) == start {
			return nil
		}
	}
	slices.Sort(endpoints)
	return slices.Compact(endpoints)
}

// A parent may also serve its child, in which case the names are authoritative
// answers. Otherwise the delegation must be a referral at the exact zone cut.
func mailDnsDelegation(reply *dns.Msg, owner string) ([]dns.RR, bool) {
	if reply.Rcode != dns.RcodeSuccess {
		return nil, false
	}
	records := reply.Answer
	if !reply.Authoritative {
		if len(records) != 0 {
			return nil, false
		}
		records = reply.Ns
	}
	settings := defaultMailDnsProviderSettings()
	if len(records) > settings.limits.answerMaxCount {
		return nil, false
	}
	var names []dns.RR
	for _, record := range records {
		header := record.Header()
		if header.Class != dns.ClassINET || !strings.EqualFold(header.Name, owner) {
			return nil, false
		}
		if header.Rrtype == dns.TypeRRSIG || !reply.Authoritative && header.Rrtype == dns.TypeDS {
			continue
		}
		ns, ok := record.(*dns.NS)
		if !ok || !settings.hostname(strings.TrimSuffix(dns.CanonicalName(ns.Ns), ".")) {
			return nil, false
		}
		names = append(names, ns)
	}
	return names, len(names) > 0
}

// Start at the enclosing zone. Both validators must name the same parent
// servers and those servers must agree on the delegation before we use it.
func (self *mailDnsReader) customerAuthorities(ctx context.Context, domain string) []string {
	domain = dns.CanonicalName(domain)
	settings := defaultMailDnsProviderSettings()
	if !settings.hostname(strings.TrimSuffix(domain, ".")) {
		return nil
	}
	var servers []string
	parent := domain
	for len(servers) == 0 {
		_, parent, _ = strings.Cut(parent, ".")
		if parent == "" {
			return nil
		}
		var ok bool
		servers, ok = self.providerAnswer(ctx, parent, dns.TypeNS, settings)
		if !ok {
			return nil
		}
	}
	parents := self.authorityAddresses(ctx, servers)
	var children []string
	for index, endpoint := range parents {
		reply, err := self.ask(ctx, domain, dns.TypeNS, endpoint, false)
		if err != nil {
			return nil
		}
		records, ok := mailDnsDelegation(reply, domain)
		if !ok {
			// A verified subdomain can share the enclosing zone. Require
			// its negative answer to carry that zone's own authority.
			if !reply.Authoritative || reply.Rcode != dns.RcodeSuccess || len(reply.Answer) != 0 ||
				!slices.ContainsFunc(reply.Ns, func(record dns.RR) bool {
					soa, ok := record.(*dns.SOA)
					return ok && soa.Hdr.Class == dns.ClassINET && dns.CanonicalName(soa.Hdr.Name) == parent
				}) {
				return nil
			}
		}
		var names []string
		for _, record := range records {
			names = append(names, mailDnsRecordValue(record))
		}
		slices.Sort(names)
		names = slices.Compact(names)
		if index == 0 {
			children = names
		} else if !slices.Equal(children, names) {
			return nil
		}
	}
	if len(children) == 0 {
		return parents
	}
	return self.authorityAddresses(ctx, children)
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
	records := reply.Answer
	if !recursive && !reply.Authoritative && q.Kind == "custom" && q.Type == "NS" &&
		(q.Owner == "ur._domainkey."+dns.Fqdn(q.Domain) || q.Owner == "_domainkey."+dns.Fqdn(q.Domain)) {
		var ok bool
		records, ok = mailDnsDelegation(reply, q.Owner)
		if !ok {
			return answer
		}
	} else if reply.Rcode != dns.RcodeSuccess && reply.Rcode != dns.RcodeNameError || !recursive && !reply.Authoritative {
		return answer
	}
	for _, record := range reply.Ns {
		if soa, ok := record.(*dns.SOA); ok {
			answer.SoaMinimum = time.Duration(soa.Minttl) * time.Second
			answer.SoaTtl = time.Duration(soa.Hdr.Ttl) * time.Second
		}
	}
	var values []string
	for _, record := range records {
		header := record.Header()
		if header.Rrtype == dns.TypeRRSIG {
			continue
		}
		if header.Class != dns.ClassINET || header.Rrtype != dns.StringToType[q.Type] || !strings.EqualFold(header.Name, q.Owner) {
			// An unrelated answer cannot prove a former owner's record is gone.
			if q.Departed {
				return answer
			}
			continue
		}
		value := mailDnsRecordValue(record)
		if q.Departed && (value == "" || reply.Rcode != dns.RcodeSuccess) {
			return answer
		}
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
		if q.Departed {
			// A bare empty answer cannot end the watch. Require a negative
			// answer from the enclosing zone at each observation point.
			if len(records) != 0 || !slices.ContainsFunc(reply.Ns, func(record dns.RR) bool {
				soa, ok := record.(*dns.SOA)
				return ok && soa.Hdr.Class == dns.ClassINET && soa.Hdr.Name != "." && dns.IsSubDomain(soa.Hdr.Name, q.Owner)
			}) {
				return answer
			}
		}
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
		// Only the domain's own TXT set, which holds its owner's records too, may be longer than an answer without EDNS. A
		// selector may not, a burner's included: no label is drawn that is too long for one.
		limit := limits.DnsUdpMaxBytes
		if q.Owner == dns.Fqdn(q.Domain) {
			limit = max(limit, int(limits.DnsEdnsMaxBytes))
		}
		if q.Type == "TXT" && limit < mailDnsWireLen(reply) {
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
	if q.Want == answer.Have || q.Kind != "custom" && q.Want == "" && (q.Type == "A" || q.Type == "AAAA") {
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
		if q.Private || !dns.IsSubDomain(dns.Fqdn(q.Domain), q.Owner) || !q.Departed && q.Want == "" && (q.Type == "A" || q.Type == "AAAA") {
			return evidence
		}
		authorities = self.customerAuthorities(ctx, q.Domain)
		if len(authorities) == 0 {
			return evidence
		}
	}
	if q.Kind == "platform" {
		authorities = nil
	}
	for _, address := range authorities {
		reply, _ := self.ask(ctx, q.Owner, dns.StringToType[q.Type], address, false)
		answer := self.judgeMailDnsAnswer(q, reply, false)
		if !q.Departed && answer.State == "missing" && q.Kind == "custom" && strings.HasPrefix(q.Owner, "_dmarc.") {
			other := q
			if q.Type == "CNAME" {
				other.Type, other.Want = "TXT", "v=DMARC1"
			} else {
				other.Type, other.Want = "CNAME", ""
			}
			alternate, _ := self.ask(ctx, q.Owner, dns.StringToType[other.Type], address, false)
			observed := self.judgeMailDnsAnswer(other, alternate, false)
			if observed.Have != "" {
				answer.State, answer.Reason, answer.Have = "wrong", "other_policy", observed.Have
			} else if observed.State != "missing" {
				answer = observed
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
	if !q.Departed && !q.Private && len(evidence.Authorities) > 0 && evidence.Authorities[0].State == "ok" {
		var reason string
		switch {
		case q.Type == "TLSA" && q.Want != "" && strings.HasPrefix(q.Owner, "_25._tcp."):
			reason = self.sender("").startTls(ctx, strings.TrimPrefix(q.Owner, "_25._tcp."), q.Want)
		case strings.HasPrefix(q.Owner, "_mta-sts.") && len(q.MxHosts) > 0:
			alias := ""
			if q.Kind == "custom" && q.Type == "CNAME" && strings.HasPrefix(q.Want, "_mta-sts.") {
				alias = dns.CanonicalName(strings.TrimPrefix(q.Want, "_"))
			}
			reason = self.sender(alias).mtaSts(ctx, q.Domain, q.MxHosts, self.policyAge(q.Kind))
		}
		switch reason {
		case "":
		case mailDnsNoReceiver:
			// The record itself is right. Judge the other sources first.
			evidence.Authorities[0].Reason = reason
		case "mx_unreachable", mailDnsNoAnswer:
			evidence.Authorities[0].State, evidence.Authorities[0].Reason = "unreachable", reason
		default:
			evidence.Authorities[0].State, evidence.Authorities[0].Reason = "wrong", reason
		}
	}
	return evidence
}
