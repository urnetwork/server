// Bind management changes to the customer's own authoritative observation.
// Verify the managed policy separately under the network's permanent label.
package model

import (
	"context"
	"strings"
	"time"
)

// A failed managed target belongs to the operator. It cannot prove the
// customer's CNAME changed or authorize replacing the customer's record.
const mailDnsManagedTarget = "managed_policy"

// Only an available, unambiguous policy can supply the customer's tags.
// A confirmed absence can start a new policy, but cannot end a delegation.
func (self *mailDnsCheck) observedDmarc() bool {
	if self == nil || self.Type != "TXT" || self.Have == "" || self.departTime != nil {
		return false
	}
	switch self.State {
	case "ok", "note":
	case "wrong":
		if self.Reason != "strict_alignment" && self.Reason != "dmarc_weakened" {
			return false
		}
	default:
		return false
	}
	_, err := parseMailDmarcPolicy(self.Have)
	return err == nil
}

// Keep consent and the manual fallback on the same freshness boundary.
func (self *mailDnsCheck) currentDmarc(now time.Time) bool {
	return self != nil && self.Type == "TXT" && self.departTime == nil && !self.lastCheck.IsZero() && !self.lastCheck.After(now) &&
		now.Sub(self.lastCheck) <= DefaultMailDnsSettings().StaleAfter &&
		(self.State == "missing" && self.Have == "" && (self.Reason == "" || self.Reason == "no_record") || self.observedDmarc())
}

// A stale cache cannot prove that the owner replaced or removed a policy.
// All the customer's authorities must agree before the job can use the answer.
func (self *MailDnsJob) checkDmarcObservation(ctx context.Context, reader MailDnsReader, target *mailDnsTarget, check *mailDnsCheck, evidence MailDnsEvidence, finding *MailDnsObservation) {
	if finding.State == "propagating" {
		proposeMailDmarc(target, check, evidence)
		return
	}
	if finding.State == "unreachable" || finding.State == "bogus" {
		return
	}
	for _, answer := range evidence.Authorities {
		if answer.State != finding.State || answer.Have != finding.Have || answer.Reason != finding.Reason {
			*finding = MailDnsObservation{State: "unreachable", Reason: "dmarc_disagreement"}
			return
		}
	}
	if target.Type == "TXT" {
		judgeMailDmarc(check, finding)
		return
	}
	if target.Type != "CNAME" || finding.State != "ok" || finding.Have != target.Want {
		return
	}
	// The expected target comes from the verified domain and its immutable
	// token. Never issue a lookup for an alias supplied by the customer.
	if target.managedPolicy == nil {
		finding.State, finding.Reason = "unreachable", mailDnsManagedTarget
		return
	}
	policy := *target.managedPolicy
	result := reader.ReadMailRecord(ctx, policy)
	hosted := &mailDnsCheck{kind: policy.Kind}
	verdict := hosted.finding(time.Time{}, result)
	if verdict.State == "ok" && verdict.Have == policy.Want {
		return
	}
	finding.State, finding.Reason = "wrong", mailDnsManagedTarget
	switch verdict.State {
	case "bogus":
		finding.State = "bogus"
		self.Alarm("hosted_dnssec", true)
	case "unreachable":
		finding.State = "unreachable"
	default:
		self.Alarm("edge_disagreement", false)
	}
}

// While caches may still hold the customer's last policy, the new one is not judged, but what the app proposes follows
// it at once: a proposal made of the last policy could lower the new one or drop its tags (CO-87).
func proposeMailDmarc(target *mailDnsTarget, check *mailDnsCheck, evidence MailDnsEvidence) {
	if target.Type != "TXT" || len(evidence.Authorities) == 0 {
		return
	}
	newest := MailDnsObservation{State: "wrong", Have: evidence.Authorities[0].Have}
	for _, answer := range evidence.Authorities {
		if answer.State != "ok" && answer.State != "wrong" || answer.Have != newest.Have || answer.Reason != "" && answer.Reason != "unexpected_value" {
			return
		}
	}
	judgeMailDmarc(check, &newest)
}

// Reconstruct the expected served copy independently of the customer's alias.
// Missing reporting configuration cannot authorize a change to the ramp.
func (self *mailDnsSnapshot) managedDmarcTarget(domain, token, step string) {
	owner := token + "._dmarc." + self.apex
	target := self.addTarget("custom", domain, "_dmarc."+domain, "CNAME", owner)
	_, served, err := managedMailDmarcPolicy(step, "", self.policy.rua())
	if step != "" && err == nil {
		target.managedPolicy = &MailDnsQuestion{
			Domain: strings.TrimSuffix(self.apex, "."), Kind: "label",
			Owner: owner, Type: "TXT", Want: served,
		}
	}
}
