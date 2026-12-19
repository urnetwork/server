// Exercise record withdrawal and retry evidence without a DNS or credential source.
package model

import (
	"testing"
	"time"
)

// A full disappearance needs the same observation from every independent source.
func TestMailDnsDepartedEvidence(t *testing.T) {
	const want = "192.0.2.1\n192.0.2.2"
	missing := MailDnsObservation{State: "missing", Reason: "no_record"}
	replaced := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: "192.0.2.3"}
	for _, tc := range []struct {
		observation MailDnsObservation
		gone        bool
	}{
		{observation: missing, gone: true},
		{observation: replaced, gone: true},
		{observation: MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: "192.0.2.2\n192.0.2.3"}},
		{observation: MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: "192.0.2.3\n192.0.2.3"}},
		{observation: MailDnsObservation{State: "missing", Reason: "no_record", Have: "192.0.2.2"}},
		{observation: MailDnsObservation{State: "ok", Have: want}},
		{observation: MailDnsObservation{State: "unreachable", Reason: "transport"}},
		{observation: MailDnsObservation{State: "bogus", Reason: "dnssec"}},
		{observation: MailDnsObservation{State: "wrong", Reason: "multiple_records"}},
		{},
	} {
		answer := tc.observation
		proof := MailDnsEvidence{
			Authorities: []MailDnsObservation{answer, answer},
			Validators:  [2]MailDnsObservation{answer, answer},
		}
		if mailDnsRemoved(want, proof) != tc.gone {
			t.Fatalf("removal decision with %+v", answer)
		}
		if tc.gone {
			for _, source := range []*MailDnsObservation{&proof.Authorities[0], &proof.Authorities[1], &proof.Validators[0], &proof.Validators[1]} {
				*source = MailDnsObservation{}
				if mailDnsRemoved(want, proof) {
					t.Fatal("accepted incomplete removal")
				}
				*source = answer
			}
		}
	}
	proof := MailDnsEvidence{Authorities: []MailDnsObservation{missing, replaced}, Validators: [2]MailDnsObservation{missing, missing}}
	if mailDnsRemoved(want, proof) || mailDnsRemoved(want, MailDnsEvidence{}) {
		t.Fatal("accepted conflicting or absent authorities")
	}
}

// Query only bounded public names with a bound expected answer, up to day 90.
func TestMailDnsDepartureLimit(t *testing.T) {
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	limits := DefaultMailDnsSettings()
	end := now.AddDate(0, 0, 90)
	row := &mailDnsCheck{domain: "shop.example", kind: "custom", departTime: &now,
		MailRecord: MailRecord{Owner: "_dmarc.shop.example.", Type: "CNAME", Want: "token._dmarc.team.zone.example.", Reason: "remove_delegation"}}
	if !row.departure(limits, end.Add(-time.Microsecond)) || row.departure(limits, end) || row.departure(limits, now.Add(-time.Second)) {
		t.Fatal("departure limit moved")
	}
	for _, mutate := range []func(*mailDnsCheck){
		func(r *mailDnsCheck) { r.kind = "label" },
		func(r *mailDnsCheck) { r.departTime = nil },
		func(r *mailDnsCheck) { r.Reason = "delegation_removed" },
		func(r *mailDnsCheck) { r.Owner = "_dmarc.other.example." },
		func(r *mailDnsCheck) { r.Owner = "private.shop.example." },
		func(r *mailDnsCheck) { r.Owner, r.Type = "shop.example.", "TXT" },
		func(r *mailDnsCheck) { r.Type = "TXT" },
		func(r *mailDnsCheck) { r.Want = "" },
	} {
		test := *row
		mutate(&test)
		if test.departure(limits, now) {
			t.Fatalf("ineligible former record %+v", test)
		}
	}
}

// Losing the reader cannot establish health or erase the original fault clock.
func TestMailDnsCheckUnavailable(t *testing.T) {
	limits := DefaultMailDnsSettings()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	failed := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: "192.0.2.4"}
	ok := MailDnsObservation{State: "ok", Have: "192.0.2.5"}
	row := &mailDnsCheck{domain: "shop.example", kind: "custom"}
	unavailable := MailDnsObservation{State: "unreachable", Reason: "checks_unconfigured"}
	row.recordFinding(limits, now, unavailable)
	if row.State != "unreachable" || row.lastPass != nil || row.firstFail != nil {
		t.Fatal("unconfigured check inferred a failure or a pass")
	}
	row.recordFinding(limits, now, failed)
	row.recordFinding(limits, now.Add(limits.FirstRetry), failed)
	before := *row
	later := now.Add(limits.Daily)
	for _, observation := range []MailDnsObservation{
		unavailable,
		row.checkEvidence(limits, later, MailDnsEvidence{}),
		row.checkEvidence(limits, later, MailDnsEvidence{Authorities: []MailDnsObservation{ok}, Validators: [2]MailDnsObservation{ok, {}}}),
	} {
		next := row.recordFinding(limits, later, observation)
		if !next.After(later) || *row != before || !row.persistent(limits) {
			t.Fatalf("lost fault or scheduled past retry %+v at %v", row, next)
		}
	}
	evidence := MailDnsEvidence{Authorities: []MailDnsObservation{ok, ok}, Validators: [2]MailDnsObservation{ok, ok}}
	row.recordFinding(limits, later, row.checkEvidence(limits, later, evidence))
	if row.State != "ok" || row.firstFail != nil || row.lastPass == nil || !row.lastPass.Equal(later) {
		t.Fatal("complete positive evidence did not clear the fault")
	}
}
