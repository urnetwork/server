// Keep a customer's DMARC proposal, their own DNS and the hosted target distinct.
package model

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A strict alignment fix preserves the policy and every reporting tag.
// Lowering an inherited subdomain level later is a distinct observation.
func TestMailDnsDmarcWeakening(t *testing.T) {
	const customer = "v=DMARC1; p=quarantine; sp=reject; rua=mailto:a@shop.example; ruf=mailto:f@shop.example; fo=1"
	check := &mailDnsCheck{MailRecord: MailRecord{Type: "TXT", Want: "v=DMARC1; p=none; adkim=s; rua=mailto:token@rpt.example"}}
	finding := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: customer}
	judgeMailDmarc(check, &finding)
	if finding.Reason != "strict_alignment" || check.Want != customer+"; adkim=s" || finding.Have != customer {
		t.Fatalf("changed the customer's records %+v %+v", check, finding)
	}
	for _, policy := range []string{
		"p=none; sp=reject", "p=quarantine; sp=quarantine", "p=quarantine; sp=reject; np=none",
	} {
		record := "v=DMARC1; " + policy + "; adkim=s; rua=mailto:b@shop.example; ruf=mailto:f@shop.example"
		finding = MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: record}
		judgeMailDmarc(check, &finding)
		proposal, err := parseMailDmarcPolicy(check.Want)
		if err != nil || finding.State != "wrong" || finding.Reason != "dmarc_weakened" || finding.Have != record ||
			proposal.effective("p") != "quarantine" || proposal.effective("sp") != "reject" || proposal.effective("np") != "reject" ||
			proposal.tags["rua"] != "mailto:b@shop.example" || proposal.tags["ruf"] != "mailto:f@shop.example" {
			t.Fatalf("downgrade %q yielded %+v and %q", policy, finding, check.Want)
		}
	}
}

// A customer who makes its policy stricter is offered that policy with strict alignment from the first check that sees
// it, while caches may still hold the last one, and never the last proposal, which would lower it. Name servers that
// disagree leave the proposal as it was.
func TestMailDnsDmarcProposalFollowsAChange(t *testing.T) {
	const (
		last     = "v=DMARC1; p=quarantine; rua=mailto:a@shop.example"
		stricter = "v=DMARC1; p=reject; sp=quarantine; np=reject; fo=1; rua=mailto:a@shop.example,mailto:b@analyst.example"
	)
	job := NewMailDnsJob(&mailDmarcTestResolver{})
	target := &mailDnsTarget{MailDnsQuestion: MailDnsQuestion{Kind: "custom", Domain: "shop.example", Owner: "_dmarc.shop.example.", Type: "TXT", Want: last + "; adkim=s"}}
	stale := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: last}
	changed := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: stricter}
	for _, test := range []struct {
		authorities []MailDnsObservation
		want        string
	}{
		{authorities: []MailDnsObservation{changed, changed}, want: stricter + "; adkim=s"},
		{authorities: []MailDnsObservation{changed, stale}, want: last + "; adkim=s"},
	} {
		check := &mailDnsCheck{kind: "custom", MailRecord: MailRecord{Owner: target.Owner, Type: "TXT", Want: target.Want}}
		finding := MailDnsObservation{State: "propagating", Reason: "waiting_for_dns", Have: stricter}
		evidence := MailDnsEvidence{Authorities: test.authorities, Validators: [2]MailDnsObservation{stale, stale}}
		job.checkDmarcObservation(t.Context(), nil, target, check, evidence, &finding)
		if finding.State != "propagating" || finding.Reason != "waiting_for_dns" || check.Want != test.want {
			t.Errorf("with %+v answered the proposal is %q in state %q, not %q", test.authorities, check.Want, finding.State, test.want)
		}
	}
}

// A duplicate or stale answer cannot grant permission to replace a policy,
// even if deduplicating its TXT values yields an otherwise valid string.
func TestMailDnsDmarcConsentEvidence(t *testing.T) {
	now := time.Unix(10000, 0)
	record := "v=DMARC1; p=none; adkim=s"
	check := &mailDnsCheck{MailRecord: MailRecord{Type: "TXT", Owner: "_dmarc.shop.example.", Want: record}, lastCheck: now}
	finding := MailDnsObservation{State: "wrong", Reason: "multiple_records", Have: record}
	judgeMailDmarc(check, &finding)
	check.observe(DefaultMailDnsSettings(), now, finding)
	if check.currentDmarc(now) || check.observedDmarc() || check.Reason != "multiple_records" {
		t.Fatal("duplicate TXT authorized management")
	}
	finding = MailDnsObservation{State: "ok", Have: record}
	judgeMailDmarc(check, &finding)
	check.observe(DefaultMailDnsSettings(), now, finding)
	if check.State != "note" || !check.currentDmarc(now) || !check.observedDmarc() ||
		check.currentDmarc(now.Add(-time.Microsecond)) || check.currentDmarc(now.Add(DefaultMailDnsSettings().StaleAfter+time.Microsecond)) {
		t.Fatal("wrong consent window for a monitoring policy")
	}
	check.observe(DefaultMailDnsSettings(), now, MailDnsObservation{State: "missing"})
	if !check.currentDmarc(now) || check.observedDmarc() {
		t.Fatal("confused consent to start with proof of replacement")
	}
	check.kind = "custom"
	evidence := MailDnsEvidence{
		Authorities: []MailDnsObservation{{State: "missing"}, {State: "ok", Have: record}},
		Validators:  [2]MailDnsObservation{{State: "missing"}, {State: "missing"}},
	}
	job := NewMailDnsJob(nil)
	target := &mailDnsTarget{MailDnsQuestion: MailDnsQuestion{Type: "TXT", Want: record}}
	later := now.Add(time.Minute)
	finding = check.checkEvidence(job.Settings, later, evidence)
	job.checkDmarcObservation(t.Context(), nil, target, check, evidence, &finding)
	check.recordFinding(job.Settings, later, finding)
	if check.currentDmarc(later) || finding.Reason != "dmarc_disagreement" || !check.lastCheck.Equal(now) {
		t.Fatal("disputed absence granted consent or refreshed the earlier failure")
	}
}

// Ten days of reports should explain the hold. Even complete coverage
// cannot step enforcement up before thirty days at the current level.
func TestMailDnsDmarcEarlyWindow(t *testing.T) {
	start := time.Unix(10000, 0).UTC()
	const step = "v=DMARC1; p=none; adkim=s"
	sample := mailDmarcWindow{days: 10, reporters: 2, messages: 200}
	early := start.AddDate(0, 0, 10)
	if next, hold, err := sample.next(step, start, early); err != nil || next != step || hold != "waiting_for_reports" {
		t.Fatalf("day ten %q %q %v", next, hold, err)
	}
	sample.days = 14
	if next, hold, err := sample.next(step, start, start.AddDate(0, 0, 29)); err != nil || next != step || hold != "" {
		t.Fatalf("day twenty-nine %q %q %v", next, hold, err)
	}
	if next, hold, err := sample.next(step, start, start.AddDate(0, 0, 30)); err != nil || !strings.Contains(next, "p=quarantine") || hold != "" {
		t.Fatalf("day thirty %q %q %v", next, hold, err)
	}
}

// Only a confirmed alias can request the network's own recorded TXT.
type mailDmarcTestResolver struct {
	queries []MailDnsQuestion
	result  MailDnsObservation
}

// Supply the same observation at both authorities and validating sites.
func (self *mailDmarcTestResolver) ReadMailRecord(ctx context.Context, q MailDnsQuestion) MailDnsEvidence {
	self.queries = append(self.queries, q)
	return MailDnsEvidence{Authorities: []MailDnsObservation{self.result, self.result}, Validators: [2]MailDnsObservation{self.result, self.result}}
}

// Confirm that an alias alone cannot hide a broken policy, redirect a
// lookup, trigger a customer's repair or withdraw an existing delegation.
func TestMailDnsDmarcTargetEvidence(t *testing.T) {
	zone := &mailDnsSnapshot{apex: "team.zone.example.", policy: &DnsZoneMailPolicy{ReportHost: "rpt.example", ReportToken: "token"}}
	zone.managedDmarcTarget("shop.example", "shop", "v=DMARC1; p=quarantine; adkim=s")
	target := zone.targets[0]
	reader := &mailDmarcTestResolver{}
	job := NewMailDnsJob(reader)
	var alarms []string
	job.Alarm = func(reason string, page bool) { alarms = append(alarms, reason) }
	check := &mailDnsCheck{kind: "custom", MailRecord: MailRecord{Type: "CNAME", Want: target.Want}}
	now := time.Unix(10000, 0)
	valid := MailDnsObservation{State: "ok", Have: target.Want}
	evidence := MailDnsEvidence{Authorities: []MailDnsObservation{valid, valid}, Validators: [2]MailDnsObservation{valid, valid}}
	const want = "v=DMARC1; p=quarantine; adkim=s; rua=mailto:token@rpt.example"
	for _, test := range []struct {
		state     string
		have      string
		wantState string
	}{
		{state: "ok", have: want, wantState: "ok"},
		{state: "wrong", have: "v=DMARC1; p=none", wantState: "wrong"},
		{state: "missing", wantState: "wrong"},
		{state: "unreachable", wantState: "unreachable"},
		{state: "bogus", wantState: "bogus"},
	} {
		reader.queries = nil
		reader.result = MailDnsObservation{State: test.state, Have: test.have}
		finding := valid
		job.checkDmarcObservation(t.Context(), reader, target, check, evidence, &finding)
		if len(reader.queries) != 1 || reader.queries[0].Owner != "shop._dmarc.team.zone.example." || reader.queries[0].Kind != "label" ||
			reader.queries[0].Type != "TXT" || reader.queries[0].Want != want || finding.Have != valid.Have || finding.State != test.wantState ||
			test.state != "ok" && finding.Reason != "managed_policy" {
			t.Fatalf("target %s queried %+v yielded %+v", test.state, reader.queries, finding)
		}
		check.observe(job.Settings, now, finding)
		check.observe(job.Settings, now.Add(job.Settings.SecondRetry), finding)
		// a fault of the target that lasts shows as URnetwork's own, and is never the customer's to act on
		prompt := "ours"
		if test.wantState == "ok" {
			prompt = "hidden"
		}
		if got := check.prompt(job.Settings, true); got != prompt || check.persistent(job.Settings) {
			t.Fatalf("a network-owned target that is %s prompts %q, not %q", test.state, got, prompt)
		}
	}
	if len(alarms) != 3 || alarms[2] != "hosted_dnssec" {
		t.Fatalf("operator alarms %v", alarms)
	}
	reader.queries = nil
	bad := MailDnsObservation{State: "wrong", Have: "foreign.example."}
	finding := bad
	evidence.Authorities[0] = bad
	job.checkDmarcObservation(t.Context(), reader, target, check, evidence, &finding)
	if len(reader.queries) != 0 || finding.State != "unreachable" {
		t.Fatalf("inconsistent authorities admitted %+v", finding)
	}
	evidence.Authorities[1] = bad
	finding = bad
	job.checkDmarcObservation(t.Context(), reader, target, check, evidence, &finding)
	if len(reader.queries) != 0 || finding.State != "wrong" {
		t.Fatal("followed an unrelated target")
	}
}

// Losing the reader or part of its answer denies consent without erasing
// the previous failure. New complete evidence can authorize it again.
func TestMailDnsDmarcUnavailableConsent(t *testing.T) {
	now := time.Unix(10000, 0)
	settings := DefaultMailDnsSettings()
	for _, previous := range []MailDnsObservation{
		{State: "missing", Reason: "no_record"},
		{State: "wrong", Reason: "strict_alignment", Have: "v=DMARC1; p=reject"},
		{State: "wrong", Reason: "dmarc_weakened", Have: "v=DMARC1; p=none; adkim=s"},
	} {
		for _, reason := range []string{"checks_unconfigured", "transport", "no_authority", "dmarc_disagreement"} {
			check := &mailDnsCheck{kind: "custom", MailRecord: MailRecord{Owner: "_dmarc.shop.example.", Type: "TXT"}}
			check.recordFinding(settings, now, previous)
			later := now.Add(time.Minute)
			next := check.recordFinding(settings, later, MailDnsObservation{State: "unreachable", Reason: reason})
			if check.currentDmarc(later) || check.State != previous.State || check.Have != previous.Have ||
				check.firstFail == nil || !check.firstFail.Equal(now) || check.failCount != 1 ||
				!check.lastCheck.Equal(now) || !next.Equal(later.Add(settings.FirstRetry)) {
				t.Fatalf("%v then %s changed retry history or renewed permission", previous, reason)
			}
			check.recordFinding(settings, later, previous)
			if !check.currentDmarc(later) {
				t.Fatalf("no recovery after %s", reason)
			}
		}
	}
}
