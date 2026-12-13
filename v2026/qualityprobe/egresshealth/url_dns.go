// The DNS phase of a URL leg, by resolver server (qualityprobe.UrlDnsPhase):
// which server's answer the leg used, and how the others it tried ended.
// Bounded diagnostic data like the rest of the evidence; no verdict, stage or
// count depends on it. It names resolver servers by their own public
// addresses alone: never the looked up name, an answer, or anything of the
// provider.
package egresshealth

import (
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe"
)

const (
	// The most waves a phase's evidence may name, the most servers it may say
	// were tried, and the longest outcome, stage and resolver, in bytes.
	urlProbeDnsMaxWaves       = 16
	urlProbeDnsMaxServers     = 64
	urlProbeDnsMaxTokenLength = 64
)

// The DNS phase of one leg's final request, the one dns_ms times. The history
// keeps one for every leg of every load, so it is kept short: whole
// milliseconds, and the servers that ended alike named together.
type UrlProbeDnsEvidence struct {
	// qualityprobe.UrlDnsOutcome*
	Outcome string `json:"outcome"`
	// The server whose answer the request used, by address, and whether it was
	// asked over plain DNS rather than DNS over HTTPS; or a
	// qualityprobe.UrlDnsResolver* value when no server can be named. Absent
	// when nothing answered.
	Resolver string `json:"resolver,omitempty"`
	Plain    bool   `json:"plain,omitempty"`
	// From the phase's start to that server's first packet, and from there to
	// its answer; absent, as zero is, when no server can be named.
	StartMillis int64 `json:"start_ms,omitempty"`
	Millis      int64 `json:"ms,omitempty"`
	// How many resolver waves it made, and how many servers they tried. A wave
	// that ended waiting for a route to the provider tried none.
	Waves int `json:"waves"`
	Tried int `json:"tried"`
	// The other servers tried, in order, less the ones another server's answer
	// beat after they had connected: those were working as far as they got,
	// and are counted in Tried alone.
	Attempts []UrlProbeDnsAttempts `json:"attempts,omitempty"`
}

// The resolver servers of a leg's DNS phase whose attempts ended alike
// (qualityprobe.UrlDnsAttempt).
type UrlProbeDnsAttempts struct {
	// their addresses
	Servers []string `json:"servers"`
	// they were asked over plain DNS
	Plain bool `json:"plain,omitempty"`
	// the wave that asked them, from 0
	Wave int `json:"wave,omitempty"`
	// qualityprobe.UrlDnsAttempt*
	Outcome string `json:"outcome"`
	// what they had still to do, qualityprobe.UrlDnsStage*
	Stage string `json:"stage,omitempty"`
	// from the phase's start to their first packet, and from there to their
	// reset or the end of their wave
	StartMillis int64 `json:"start_ms"`
	Millis      int64 `json:"ms"`
}

// The evidence of a leg's DNS phase, or nil when it made none. What it keeps
// is always within the bounds validate sets, so that a phase can never have
// its evidence refused, which would cost the outcome.
func urlProbeDnsEvidenceOf(phase *qualityprobe.UrlDnsPhase) *UrlProbeDnsEvidence {
	if phase == nil || phase.Outcome == "" {
		return nil
	}
	millis := func(d time.Duration) int64 { return max(0, d).Round(time.Millisecond).Milliseconds() }
	evidence := &UrlProbeDnsEvidence{
		Outcome:  urlProbeDnsToken(phase.Outcome),
		Resolver: urlProbeDnsToken(phase.Resolver),
		Waves:    min(max(0, phase.Waves), urlProbeDnsMaxWaves),
		Tried:    min(len(phase.Attempts), urlProbeDnsMaxServers),
	}
	for _, attempt := range phase.Attempts[:evidence.Tried] {
		if attempt.Outcome == qualityprobe.UrlDnsAttemptAnswer && attempt.Server == phase.Resolver {
			evidence.Plain = attempt.Plain
			evidence.StartMillis, evidence.Millis = millis(attempt.Start), millis(attempt.Elapsed)
			continue
		}
		if attempt.Outcome == "" || validateUrlProbeDnsServer(attempt.Server) != nil {
			continue
		}
		if attempt.Outcome == qualityprobe.UrlDnsAttemptBeaten && attempt.Stage != qualityprobe.UrlDnsStageConnect {
			continue
		}
		ended := UrlProbeDnsAttempts{
			Plain:       attempt.Plain,
			Wave:        min(max(0, attempt.Wave), urlProbeDnsMaxWaves),
			Outcome:     urlProbeDnsToken(attempt.Outcome),
			Stage:       urlProbeDnsToken(attempt.Stage),
			StartMillis: millis(attempt.Start),
			Millis:      millis(attempt.Elapsed),
		}
		alike := slices.IndexFunc(evidence.Attempts, func(attempts UrlProbeDnsAttempts) bool { return attempts.endedAlike(ended) })
		if alike < 0 {
			alike = len(evidence.Attempts)
			evidence.Attempts = append(evidence.Attempts, ended)
		}
		evidence.Attempts[alike].Servers = append(evidence.Attempts[alike].Servers, attempt.Server)
	}
	return evidence
}

// Whether other's attempts ended as these did, whatever their servers.
func (self UrlProbeDnsAttempts) endedAlike(other UrlProbeDnsAttempts) bool {
	return self.Plain == other.Plain && self.Wave == other.Wave && self.Outcome == other.Outcome && self.Stage == other.Stage &&
		self.StartMillis == other.StartMillis && self.Millis == other.Millis
}

// token, cut to the longest the evidence carries.
func urlProbeDnsToken(token string) string {
	return token[:min(len(token), urlProbeDnsMaxTokenLength)]
}

// A resolver server is named by its address.
func validateUrlProbeDnsServer(server string) error {
	if urlProbeDnsMaxTokenLength < len(server) {
		return fmt.Errorf("resolver server name is too long")
	}
	_, err := netip.ParseAddr(server)
	return err
}

// Validates one leg's DNS record: bounds, and servers named by address.
func (self *UrlProbeDnsEvidence) validate(noun string) error {
	if self == nil {
		return nil
	}
	if self.Outcome == "" || urlProbeDnsMaxTokenLength < len(self.Outcome) || urlProbeDnsMaxTokenLength < len(self.Resolver) ||
		self.StartMillis < 0 || self.Millis < 0 ||
		self.Waves < 0 || urlProbeDnsMaxWaves < self.Waves || self.Tried < 0 || urlProbeDnsMaxServers < self.Tried {
		return fmt.Errorf("%s DNS evidence exceeds its bounds", noun)
	}
	serverCount := 0
	for _, attempts := range self.Attempts {
		if len(attempts.Servers) == 0 || attempts.Outcome == "" ||
			urlProbeDnsMaxTokenLength < len(attempts.Outcome) || urlProbeDnsMaxTokenLength < len(attempts.Stage) ||
			attempts.StartMillis < 0 || attempts.Millis < 0 || attempts.Wave < 0 || urlProbeDnsMaxWaves < attempts.Wave {
			return fmt.Errorf("%s DNS evidence exceeds its bounds", noun)
		}
		for _, server := range attempts.Servers {
			if err := validateUrlProbeDnsServer(server); err != nil {
				return fmt.Errorf("%s DNS evidence names a resolver server by other than an address", noun)
			}
		}
		serverCount += len(attempts.Servers)
	}
	if self.Tried < serverCount {
		return fmt.Errorf("%s DNS evidence names more resolver servers than it tried", noun)
	}
	return nil
}

// The outcome's evidence without any leg's DNS phase, for a server that
// predates it and refuses a field it does not know; the evidence itself,
// which is not changed, when it carries none.
func (self *UrlProbeEvidence) WithoutDns() *UrlProbeEvidence {
	withoutLeg := func(leg *UrlProbeH3Evidence) *UrlProbeH3Evidence {
		if leg == nil || leg.Dns == nil {
			return leg
		}
		copied := *leg
		copied.Dns = nil
		return &copied
	}
	if !self.HasDns() {
		return self
	}
	evidence := *self
	evidence.Dns = nil
	evidence.H3 = withoutLeg(self.H3)
	if self.Ipv6 != nil {
		leg := *self.Ipv6
		leg.Dns = nil
		leg.H3 = withoutLeg(self.Ipv6.H3)
		evidence.Ipv6 = &leg
	}
	return &evidence
}

// Whether any leg of the outcome carries its DNS phase.
func (self *UrlProbeEvidence) HasDns() bool {
	if self == nil {
		return false
	}
	if self.Dns != nil || (self.H3 != nil && self.H3.Dns != nil) {
		return true
	}
	leg := self.Ipv6
	return leg != nil && (leg.Dns != nil || (leg.H3 != nil && leg.H3.Dns != nil))
}
