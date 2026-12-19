// Evaluate the SPF policies the service publishes at each reserved validator.
package model

import (
	"context"
	"strings"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"
)

// A shared SPF fault remains visible for operators. Neither the network
// nor a custom domain administrator can repair that target.
const mailDnsSpfTarget = "spf_target"

// Freeze the sender set with the reader. DNS can supply evidence for a name,
// but only the local settings can authorize a lookup or a sending address.
type mailDnsSpfPolicy struct {
	owner         string
	record        string
	heloAddresses map[string]string
}

// Use the DNS host's exact ordered IPv4 list, including its empty -all policy.
func newMailDnsSpfPolicy(root string, settings *dnsservice.DnsSettings) mailDnsSpfPolicy {
	if settings.TxtStringMaxByteCount <= 0 {
		return mailDnsSpfPolicy{}
	}
	policy := mailDnsSpfPolicy{
		owner:         dnsSpfIncludeLabel + "." + dnsLabelRoot(root),
		record:        mailDnsValues(&dnsservice.DnsRecordSet{Type: dns.TypeTXT, Rdata: []string{dnsservice.DnsSpfRdata(settings)}}),
		heloAddresses: map[string]string{},
	}
	for _, sender := range settings.SendingAddresses {
		if !sender.Address.Is4() {
			return mailDnsSpfPolicy{}
		}
		policy.heloAddresses[dns.CanonicalName(sender.Name)] = sender.Address.String()
	}
	return policy
}

// Match the complete policy before following any term. The only permitted
// DNS terms are one include of the literal ip4 list or one HELO a. This bounds
// an accepted path to one of ten terms and at most one void lookup of two,
// even when a sender would have matched before the end of the record.
func (self *mailDnsReader) checkMailDnsSpf(ctx context.Context, q MailDnsQuestion, validator string, answer *MailDnsObservation) {
	if q.Departed || q.Type != "TXT" || !strings.HasPrefix(q.Want, "v=spf1") || answer.State != "ok" {
		return
	}
	policy := self.spf
	switch {
	case q.Owner == policy.owner:
		if answer.Have == policy.record {
			return
		}
	case q.Kind == "platform":
		if address, ok := policy.heloAddresses[q.Owner]; ok && answer.Have == "v=spf1 a -all" {
			self.checkSpfAddress(ctx, validator, q.Owner, address, answer)
			return
		}
	case q.Owner == "b."+dns.CanonicalName(q.Domain):
		if policy.owner != "" && answer.Have == "v=spf1 include:"+strings.TrimSuffix(policy.owner, ".")+" ~all" {
			self.checkSpfTarget(ctx, validator, MailDnsQuestion{Owner: policy.owner, Type: "TXT", Want: policy.record}, answer)
			return
		}
	case answer.Have == dnsSpfNone:
		return
	}
	answer.State, answer.Reason = "wrong", "spf_policy"
}

// The a mechanism covers both families. Only the configured IPv4 sender
// may pass, so even a correct A record needs a successful empty AAAA answer.
func (self *mailDnsReader) checkSpfAddress(ctx context.Context, validator, owner, address string, answer *MailDnsObservation) {
	self.checkSpfTarget(ctx, validator, MailDnsQuestion{Owner: owner, Type: "A", Want: address}, answer)
	if answer.State == "ok" {
		self.checkSpfTarget(ctx, validator, MailDnsQuestion{Owner: owner, Type: "AAAA"}, answer)
	}
}

// Preserve the original owner's evidence and distinguish a failed lookup
// from a policy that names a missing, aliased or unauthorized target.
func (self *mailDnsReader) checkSpfTarget(ctx context.Context, validator string, target MailDnsQuestion, answer *MailDnsObservation) {
	reply, _ := self.ask(ctx, target.Owner, dns.StringToType[target.Type], validator, true)
	result := self.judgeMailDnsAnswer(target, reply, true)
	if result.State == "bogus" || result.State == "unreachable" {
		answer.State, answer.Reason = result.State, mailDnsSpfTarget
		return
	}
	valid := result.State == "ok"
	if target.Type == "AAAA" {
		valid = result.State == "missing"
	}
	for _, record := range reply.Answer {
		header := record.Header()
		if header.Class != dns.ClassINET || !strings.EqualFold(header.Name, target.Owner) ||
			header.Rrtype != dns.TypeRRSIG && header.Rrtype != dns.StringToType[target.Type] {
			valid = false
		}
	}
	if !valid || reply.Rcode != dns.RcodeSuccess {
		answer.State, answer.Reason = "wrong", mailDnsSpfTarget
	}
}
