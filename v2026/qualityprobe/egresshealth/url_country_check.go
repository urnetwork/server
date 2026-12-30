// This file is the evidence of a URL turn's country check: one load of a site
// of the provider's country that is not scored yet, made beside the turn's
// general load.
//
// A site that is not scored must not cost a provider a scored check: a provider
// judged by fewer checks falls under the online bar, or passes it, more easily
// by chance. So the site is never drawn in place of a general destination. The
// general load is the turn's outcome, and this one is only recorded beside it.
package egresshealth

import (
	"fmt"
)

// What a turn found on one country site, after its general load. It never
// changes the turn's outcome.
type UrlProbeCountryCheckEvidence struct {
	// The load's own outcome, counted as a turn's is: total_count is 1, and
	// ok_count 1 when every leg the site declares passed.
	OkCount    int  `json:"ok_count"`
	TotalCount int  `json:"total_count"`
	TlsFailure bool `json:"tls_failure"`
	// The load's own evidence, the document of a turn that drew the site.
	Evidence *UrlProbeEvidence `json:"evidence"`
}

// Whether the site's IPv4 HTTPS leg passed, whatever its later legs did
// (UrlProbeEvidence.HttpsOk).
func (self *UrlProbeCountryCheckEvidence) HttpsOk() bool {
	return self != nil && self.TotalCount == 1 && self.Evidence.HttpsOk(self.OkCount)
}

func (self *UrlProbeCountryCheckEvidence) validate(turn *UrlProbeEvidence) error {
	if self == nil {
		return nil
	}
	if self.Evidence == nil || self.TotalCount != 1 {
		return fmt.Errorf("URL country check must carry one measured load")
	}
	if self.Evidence.CountryCheck != nil || self.Evidence.FullTest != nil || self.Evidence.E2e != nil {
		return fmt.Errorf("URL country check carries more than its load")
	}
	if self.Evidence.PolicyVersion != turn.PolicyVersion {
		return fmt.Errorf("URL country check has another policy version than its turn")
	}
	if self.Evidence.Destination.Name == turn.Destination.Name {
		return fmt.Errorf("URL country check repeats the turn's destination")
	}
	if err := self.Evidence.ValidateOutcome(self.OkCount, self.TotalCount, self.TlsFailure); err != nil {
		return fmt.Errorf("URL country check: %w", err)
	}
	return nil
}

// Validates the country check beside a submitted turn of total measured loads,
// apart from the turn's own evidence: a server stores the turn without a check
// that is not valid. A verdict by place in it is the server's to make
// (HasLegVerdict), never a prober's.
func (self *UrlProbeEvidence) ValidateCountryCheck(total int) error {
	if !self.HasCountryCheck() {
		return nil
	}
	if total != 1 {
		return fmt.Errorf("URL country check follows a load that was not measured")
	}
	if err := self.CountryCheck.validate(self); err != nil {
		return err
	}
	if self.CountryCheck.Evidence.HasLegVerdict() {
		return fmt.Errorf("URL country check carries a verdict by place")
	}
	return nil
}

func (self *UrlProbeEvidence) HasCountryCheck() bool {
	return self != nil && self.CountryCheck != nil
}

// The evidence for a server that predates the country check; self is unchanged.
func (self *UrlProbeEvidence) WithoutCountryCheck() *UrlProbeEvidence {
	if !self.HasCountryCheck() {
		return self
	}
	evidence := *self
	evidence.CountryCheck = nil
	return &evidence
}
