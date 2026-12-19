// Exercise history attribution, departed domains and the safe fields of a managed policy hold.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A time and an action cannot identify a record. The current authorized target must also be unambiguous.
func TestMailDnsHistoryTargetRequiresVisibleRecord(t *testing.T) {
	network := server.NewId()
	key := mailDnsKey{domain: "acme.example", owner: "_dmarc.acme.example.", rrtype: "CNAME"}
	target := mailDnsAuditTarget(network, key)
	if target == mailDnsAuditTarget(server.NewId(), key) || target == mailDnsAuditTarget(network, mailDnsKey{domain: "acme.example", owner: key.owner, rrtype: "TXT"}) ||
		mailDnsAuditTarget(network, mailDnsKey{domain: "a", owner: "bc", rrtype: "TXT"}) == mailDnsAuditTarget(network, mailDnsKey{domain: "ab", owner: "c", rrtype: "TXT"}) {
		t.Fatal("target crossed an owner, domain, network or RR type")
	}
	now := time.Unix(1733200000, 0)
	record := &MailRecord{Owner: key.owner, Type: key.rrtype}
	zone := &MailDomain{Domain: key.domain, Kind: "custom", Records: []*MailRecord{record}}
	answer := &MailRecords{Domains: []*MailDomain{zone}}
	offer := answer.visibleTargets(network)[target]
	offer.add("step.reject", now, false)
	offer.add("unsigned 100 192.0.2.0/24", now, true)
	offer.add("manage.invalid", now, true)
	if len(zone.History) != 0 {
		t.Fatal("an unapproved action reached history")
	}
	offer.add("step.reject", now, true)
	if len(zone.History) != 1 || zone.History[0].Owner != key.owner || zone.History[0].Action != "step.reject" {
		t.Fatal("authorized transition missing")
	}
	zone.Records = append(zone.Records, record)
	if answer.visibleTargets(network)[target] != nil {
		t.Fatal("ambiguous owner still visible")
	}
	zone.Records = zone.Records[:1]
	zone.Departed = now.UnixMilli()
	if answer.visibleTargets(network)[target] != nil {
		t.Fatal("departed domain still in history")
	}
	zone.Departed = 0
	zone.Records = nil
	if answer.visibleTargets(network)[target] != nil {
		t.Fatal("removed row still in history")
	}
}

// Only known hold states, aggregate counts and coarse network prefixes may reach an administrator.
func TestMailDnsHoldDetailBoundaries(t *testing.T) {
	for _, hold := range []string{"unsigned 1 192.0.2.39/32", "unsigned 0 192.0.2.0/24", "unsigned 7 192.0.2.5/24", "unsigned 9 2001:db8::1/64", "unknown cause"} {
		if mailDnsVisibleHold(hold) != "" {
			t.Fatal("unbounded hold returned")
		}
	}
	for _, hold := range []string{"unsigned 120 192.0.2.0/24", "unsigned 7 2001:db8::/48", "waiting_for_reports", "cache", "removed"} {
		if mailDnsVisibleHold(hold) != hold {
			t.Fatal("current aggregate missing")
		}
	}
	if mailDnsPolicyStage("v=DMARC1; p=quarantine; rua=mailto:admin@example.com") != "quarantine" {
		t.Fatal("stage not isolated")
	}
}
