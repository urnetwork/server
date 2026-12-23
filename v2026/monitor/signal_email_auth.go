package monitor

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026/emailauth"
)

// SIGNALS.md §29.1 maps to signal_email_auth.go and signal_email_auth_test.go.
// The email authentication of the domains our mail is sent from, as public
// resolvers serve it: each domain's DMARC policy, its SPF record with every
// record it includes, and the DKIM key of each selector it signs with (owner,
// 2026-12-08: "Please add the email security checks to our server/monitor
// probes", after a report that our mail could be spoofed). The judgment is
// the emailauth package's; this file asks the resolvers and turns each
// domain's findings into incidents.
//
// Every configured resolver is asked on its own and every answer judged, so
// a change one resolver's cache still hides is found from the other. A
// regression any resolver serves opens its incident: DMARC
// (email-dmarc-regressed), SPF (email-spf-regressed), or one selector's key
// (email-dkim-regressed). A domain no resolver answered for holds its
// incidents and reports email-auth-unobservable. A short DKIM key is §29.2's
// (signal_email_dkim_keys.go), in a signal of its own: its warning is a
// visibility class, and here it would hold every clear of this signal for as
// long as a short key is published.
func NewEmailAuthSignal() Signal {
	return NewEmailAuthSignalWithSettings(DefaultEmailAuthSettings())
}

// The signal with explicit settings.
func NewEmailAuthSignalWithSettings(settings *EmailAuthSettings) Signal {
	return &signalAdapter{
		number: "29.1", key: "email-auth", name: "Email authentication records",
		probe: emailAuthProbe{settings: settings},
	}
}

const emailAuthProbeId = "dns/email-auth"

// The alert classes of §29.1 and §29.2.
const (
	emailDmarcRegressedClass   = "email-dmarc-regressed"
	emailSpfRegressedClass     = "email-spf-regressed"
	emailDkimRegressedClass    = "email-dkim-regressed"
	emailAuthUnobservableClass = "email-auth-unobservable"
	emailDkimWeakKeyClass      = "email-dkim-weak-key"
)

// The settings of §29.1 and §29.2.
type EmailAuthSettings struct {
	// the domains judged and what their records must hold; the default is
	// emailauth.DefaultDomains, in code
	Domains []*emailauth.Domain
	// the public resolvers asked, each an ip:port; every answer is judged
	Resolvers []string
	// the most one lookup may take
	LookupTimeout time.Duration
	// how often the records are read
	Cadence time.Duration
	// consecutive runs with a finding before its incident opens: a record
	// mid-change is not yet an incident
	Sustain int
	// the judgment's thresholds
	Policy *emailauth.Settings
	// the resolver asked at each address; nil asks it over the DNS wire
	// protocol (emailauth.NewPublicResolver). Tests answer from a table.
	NewResolver func(address string, timeout time.Duration) emailauth.Resolver
}

// The defaults of SIGNALS.md §29.
func DefaultEmailAuthSettings() *EmailAuthSettings {
	return &EmailAuthSettings{
		Domains:       emailauth.DefaultDomains(),
		Resolvers:     []string{"1.1.1.1:53", "8.8.8.8:53"},
		LookupTimeout: 10 * time.Second,
		Cadence:       30 * time.Minute,
		Sustain:       2,
		Policy:        emailauth.DefaultSettings(),
	}
}

func (self *EmailAuthSettings) valid() bool {
	if self == nil || len(self.Domains) == 0 || len(self.Resolvers) == 0 || self.LookupTimeout <= 0 ||
		self.Cadence <= 0 || self.Sustain <= 0 || self.Policy == nil {
		return false
	}
	for _, domain := range self.Domains {
		if domain == nil || strings.TrimSpace(domain.Name) == "" {
			return false
		}
	}
	return true
}

// The resolver of one address.
func (self *EmailAuthSettings) resolver(address string) emailauth.Resolver {
	if self.NewResolver != nil {
		return self.NewResolver(address, self.LookupTimeout)
	}
	return emailauth.NewPublicResolver(address, self.LookupTimeout)
}

// The settings in force: the given ones, or the defaults.
func effectiveEmailAuthSettings(settings *EmailAuthSettings) *EmailAuthSettings {
	if settings == nil {
		return DefaultEmailAuthSettings()
	}
	return settings
}

// The cadence in force, the default when the settings give none.
func emailAuthCadence(settings *EmailAuthSettings) time.Duration {
	if 0 < settings.Cadence {
		return settings.Cadence
	}
	return DefaultEmailAuthSettings().Cadence
}

// What one resolver answered for one domain.
type emailAuthAnswer struct {
	address  string
	findings []emailauth.Finding
	err      error
}

// Asks every resolver at once, each through check, and returns their answers
// in the settings' order.
func askEmailAuthResolvers(
	ctx context.Context,
	settings *EmailAuthSettings,
	check func(ctx context.Context, resolver emailauth.Resolver) ([]emailauth.Finding, error),
) []emailAuthAnswer {
	answers := make([]emailAuthAnswer, len(settings.Resolvers))
	var wait sync.WaitGroup
	for index, address := range settings.Resolvers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			findings, err := check(ctx, settings.resolver(address))
			answers[index] = emailAuthAnswer{address: address, findings: findings, err: err}
		}()
	}
	wait.Wait()
	return answers
}

// The answers that answered, and the first failure of the rest.
func emailAuthAnswered(answers []emailAuthAnswer) ([]emailAuthAnswer, error) {
	answered := []emailAuthAnswer{}
	var failure error
	for _, answer := range answers {
		if answer.err != nil {
			if failure == nil {
				failure = answer.err
			}
			continue
		}
		answered = append(answered, answer)
	}
	return answered, failure
}

// One resolver's findings of one incident, as an alert shows them: the codes
// with their details, or ok.
func emailAuthResolverObservation(address string, findings []emailauth.Finding) string {
	if len(findings) == 0 {
		return address + "=ok"
	}
	parts := []string{}
	for _, finding := range findings {
		part := finding.Code
		if finding.Detail != "" {
			part += "(" + finding.Detail + ")"
		}
		parts = append(parts, part)
	}
	return address + "=" + strings.Join(parts, ",")
}

type emailAuthProbe struct {
	settings *EmailAuthSettings
}

func (emailAuthProbe) id() string   { return emailAuthProbeId }
func (emailAuthProbe) tier() string { return tierWarn }

func (self emailAuthProbe) cadence() time.Duration {
	return emailAuthCadence(effectiveEmailAuthSettings(self.settings))
}

func (self emailAuthProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	settings := effectiveEmailAuthSettings(self.settings)
	base := env.cfg.env + "/email-auth"
	if !settings.valid() {
		return []finding{emailAuthUnobservable(base, "", "invalid_policy", 0, len(settings.Resolvers), nil)}, nil
	}
	findings := []finding{}
	for _, domain := range settings.Domains {
		answers := askEmailAuthResolvers(ctx, settings, func(ctx context.Context, resolver emailauth.Resolver) ([]emailauth.Finding, error) {
			return emailauth.CheckDomain(ctx, resolver, domain, settings.Policy)
		})
		if err := ctx.Err(); err != nil {
			return nil, probeLifecycleError(ctx, err)
		}
		findings = append(findings, self.domainFindings(settings, base, domain, answers)...)
	}
	return findings, nil
}

// One incident of a domain: its class, its target, and the kinds and the
// selector of the findings it holds.
type emailAuthIncident struct {
	class    string
	target   string
	kind     string
	selector string
}

// The incidents of a domain, one per check and one per expected selector, in
// a fixed order.
func emailAuthIncidents(base string, domain *emailauth.Domain) []emailAuthIncident {
	target := base + "/" + domain.Name
	incidents := []emailAuthIncident{
		{class: emailDmarcRegressedClass, target: target, kind: emailauth.KindDmarc},
		{class: emailSpfRegressedClass, target: target, kind: emailauth.KindSpf},
	}
	for _, selector := range domain.DkimSelectors {
		incidents = append(incidents, emailAuthIncident{
			class:    emailDkimRegressedClass,
			target:   target + "/" + selector,
			kind:     emailauth.KindDkim,
			selector: selector,
		})
	}
	return incidents
}

func (self emailAuthProbe) domainFindings(settings *EmailAuthSettings, base string, domain *emailauth.Domain, answers []emailAuthAnswer) []finding {
	incidents := emailAuthIncidents(base, domain)
	answered, failure := emailAuthAnswered(answers)
	if len(answered) == 0 {
		findings := []finding{}
		for _, incident := range incidents {
			findings = append(findings, stormClearHold(emailAuthProbeId, incident.class, incident.target))
		}
		return append(findings, emailAuthUnobservable(base+"/"+domain.Name, domain.Name, "lookup_failed", 0, len(answers), failure))
	}
	findings := []finding{healthyFinding(emailAuthProbeId, tierWarn, emailAuthUnobservableClass, base+"/"+domain.Name)}
	for _, incident := range incidents {
		regressed := false
		observations := []string{}
		codes := []string{}
		for _, answer := range answered {
			held := []emailauth.Finding{}
			for _, one := range answer.findings {
				if one.Warning || one.Kind != incident.kind || one.Selector != incident.selector {
					continue
				}
				held = append(held, one)
				if !slices.Contains(codes, one.Code) {
					codes = append(codes, one.Code)
				}
			}
			regressed = regressed || 0 < len(held)
			observations = append(observations, emailAuthResolverObservation(answer.address, held))
		}
		if !regressed {
			findings = append(findings, healthyFinding(emailAuthProbeId, tierWarn, incident.class, incident.target))
			continue
		}
		sort.Strings(codes)
		findings = append(findings, emailAuthRegression(settings, domain, incident, codes, observations, len(answered), len(answers)))
	}
	return findings
}

// The incident of one regressed check of a domain.
func emailAuthRegression(settings *EmailAuthSettings, domain *emailauth.Domain, incident emailAuthIncident, codes []string, observations []string, answered int, asked int) finding {
	name := domain.Name
	symptom, mechanism, action := "", "", ""
	switch incident.kind {
	case emailauth.KindDmarc:
		symptom = fmt.Sprintf("The DMARC record of %s no longer rejects mail that fails authentication: %s", name, strings.Join(codes, ", "))
		mechanism = "A receiver applies the domain's DMARC policy to mail whose From names the domain but which passes neither aligned SPF nor aligned DKIM. With p=reject it refuses that mail; with p=none or quarantine, a second record, or a record it cannot parse, mail spoofing the domain is delivered or only filed as spam. sp, when present, is the policy for the domain's subdomains."
		action = fmt.Sprintf("Read _dmarc.%s at the authoritative nameservers and at each resolver (dig +short TXT _dmarc.%s @1.1.1.1). Restore one record starting v=DMARC1 with p=reject, and sp=reject or no sp; compare with the record SIGNALS.md §29.1 lists.", name, name)
	case emailauth.KindSpf:
		symptom = fmt.Sprintf("The SPF record of %s no longer limits who may send its mail: %s", name, strings.Join(codes, ", "))
		mechanism = "A receiver evaluates the domain's one SPF record, with every record it includes or redirects to, for the sending address. A missing record, a second record, more than 10 DNS-querying terms, an include of a domain without a valid record, or a record that does not parse is a permerror: the receiver has no usable SPF for the domain. A record that ends in +all, ?all or no all passes or does not judge senders it does not list. A domain held to an exact record (one that sends no mail publishes v=spf1 -all) must publish exactly it."
		action = fmt.Sprintf("Read the TXT records of %s and of each include at the authoritative nameservers (dig +short TXT %s @1.1.1.1). Restore one record starting v=spf1 that ends in -all or ~all, within 10 lookups, or a domain's exact record when emailauth.DefaultDomains holds it to one.", name, name)
	case emailauth.KindDkim:
		symptom = fmt.Sprintf("The DKIM key of selector %s of %s is gone or unusable: %s", incident.selector, name, strings.Join(codes, ", "))
		mechanism = "A receiver verifies a message's DKIM signature with the key the signature's selector publishes. A missing, duplicated, revoked (empty p=) or unparseable key fails every message signed with it, so it fails DMARC unless SPF aligns, and with p=reject it is refused."
		action = fmt.Sprintf("Read %s._domainkey.%s at the authoritative nameservers (dig +short TXT %s._domainkey.%s @1.1.1.1), following any CNAME to the sending service. Restore the key the service shows for the domain; if the selector was retired on purpose, remove it from emailauth.DefaultDomains.", incident.selector, name, incident.selector, name)
	}
	return finding{
		probeId: emailAuthProbeId, tier: tierWarn, class: incident.class, target: incident.target, sustain: settings.Sustain,
		symptom:   symptom,
		mechanism: mechanism,
		baseline:  fmt.Sprintf("Every resolver serves one DMARC record with p=reject (and sp=reject or none), one SPF record that ends in -all or ~all within 10 lookups, and a valid key for each expected selector. WARN when any resolver serves a regression for %d consecutive runs %s apart.", settings.Sustain, emailAuthCadence(settings)),
		observed:  fmt.Sprintf("domain=%s resolvers_answered=%d/%d codes=%s %s", name, answered, asked, strings.Join(codes, ","), strings.Join(observations, " ")),
		evidence:  "The TXT answers of each configured public resolver over the DNS wire protocol, judged by the emailauth package. Codes, policy values, lookup counts and key sizes only; no record text or key reaches the alert.",
		context:   "On 2026-12-08 every domain passed: DMARC p=reject on ur.io, ur.xyz and bringyour.com, SPF ending in ~all, and every expected selector held a key. ur.xyz became a Google Workspace domain that day, so its SPF includes Google and it signs with a 2048-bit `google` key. A change made at the DNS provider reaches the resolvers within the record's TTL.",
		action:    action,
		verify:    "A run reads no regression of the domain's records from any resolver.",
		playbook:  "SIGNALS.md §29.1",
	}
}

// The visibility finding of §29: the policy is invalid, or no resolver
// answered for a domain. Fixed reasons and the shared error classification
// only.
func emailAuthUnobservable(target string, domain string, reason string, answered int, asked int, err error) finding {
	observed := fmt.Sprintf("visibility_reason=%s domain=%s resolvers_answered=%d/%d", reason, domain, answered, asked)
	if err != nil {
		observed += " " + observationFailureDetails(err, classifyObservationError(err))
	}
	return finding{
		probeId: emailAuthProbeId, tier: tierWarn, class: emailAuthUnobservableClass, target: target, sustain: 2,
		symptom:   "The §29.1 signal could not read a domain's email authentication records",
		mechanism: "No configured public resolver answered every TXT question of the domain's DMARC, SPF and DKIM records (a timeout, a server failure, the monitor host's network or its outbound DNS), or the signal's policy is invalid. Whether the records regressed is unknown, not healthy.",
		baseline:  "Every run reads every record of every domain from at least one resolver.",
		observed:  observed,
		evidence:  "The fixed reason and the shared error classification only.",
		context:   "An open regression of the domain stays open while this lasts.",
		action:    "Check that the monitor host reaches the public resolvers on port 53 (dig TXT _dmarc.<domain> against each), then rerun the signal.",
		verify:    "Two consecutive runs read every record of the domain.",
		playbook:  "SIGNALS.md §29.1",
	}
}
