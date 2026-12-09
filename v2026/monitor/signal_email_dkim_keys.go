package monitor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/emailauth"
)

// SIGNALS.md §29.2 maps to signal_email_dkim_keys.go and
// signal_email_dkim_keys_test.go. The DKIM keys of the selectors our domains
// sign with that are shorter than emailauth.Settings.MinRsaKeyBits (2048): a
// weak key, not a broken one, reported in the visibility class
// email-dkim-weak-key and never as an incident (coordinator, 2026-12-08).
// Since 12-08 no expected key is short: Google's 1024-bit `google` selectors
// of ur.io and bringyour.com are being retired for google2048, and ur.io's
// 1024-bit intercom selector was deleted (Intercom is not used); none of them
// is expected.
//
// It is a signal of its own because a visibility alert holds every clear of
// its signal: in §29.1 a short key would keep a fixed DMARC or SPF regression
// open for as long as the key is published. Here it holds only the weak-key
// warnings, so a key rotated while another is still short clears once none
// is. The selectors, resolvers and thresholds are §29.1's
// (EmailAuthSettings); a selector no resolver answered for holds its warning,
// and §29.1 reports the lookup failure.
func NewEmailDkimKeysSignal() Signal {
	return NewEmailDkimKeysSignalWithSettings(DefaultEmailAuthSettings())
}

// The signal with explicit settings.
func NewEmailDkimKeysSignalWithSettings(settings *EmailAuthSettings) Signal {
	return &signalAdapter{
		number: "29.2", key: "email-dkim-keys", name: "Email DKIM key strength",
		probe: emailDkimKeysProbe{settings: settings},
	}
}

const emailDkimKeysProbeId = "dns/email-dkim-keys"

type emailDkimKeysProbe struct {
	settings *EmailAuthSettings
}

func (emailDkimKeysProbe) id() string   { return emailDkimKeysProbeId }
func (emailDkimKeysProbe) tier() string { return tierWarn }

func (self emailDkimKeysProbe) cadence() time.Duration {
	return emailAuthCadence(effectiveEmailAuthSettings(self.settings))
}

func (self emailDkimKeysProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	settings := effectiveEmailAuthSettings(self.settings)
	if !settings.valid() {
		// §29.1 reports the invalid policy
		return nil, nil
	}
	base := env.cfg.env + "/email-dkim-keys"
	findings := []finding{}
	for _, domain := range settings.Domains {
		if len(domain.DkimSelectors) == 0 {
			continue
		}
		answers := askEmailAuthResolvers(ctx, settings, func(ctx context.Context, resolver emailauth.Resolver) ([]emailauth.Finding, error) {
			return emailauth.CheckDkim(ctx, resolver, domain, settings.Policy)
		})
		if err := ctx.Err(); err != nil {
			return nil, probeLifecycleError(ctx, err)
		}
		answered, _ := emailAuthAnswered(answers)
		for _, selector := range domain.DkimSelectors {
			target := base + "/" + domain.Name + "/" + selector
			if len(answered) == 0 {
				findings = append(findings, stormClearHold(emailDkimKeysProbeId, emailDkimWeakKeyClass, target))
				continue
			}
			weak := false
			observations := []string{}
			for _, answer := range answered {
				held := []emailauth.Finding{}
				for _, one := range answer.findings {
					if one.Warning && one.Code == emailauth.DkimWeakKey && one.Selector == selector {
						held = append(held, one)
					}
				}
				weak = weak || 0 < len(held)
				observations = append(observations, emailAuthResolverObservation(answer.address, held))
			}
			if !weak {
				findings = append(findings, healthyFinding(emailDkimKeysProbeId, tierWarn, emailDkimWeakKeyClass, target))
				continue
			}
			findings = append(findings, finding{
				probeId: emailDkimKeysProbeId, tier: tierWarn, class: emailDkimWeakKeyClass, target: target, sustain: settings.Sustain,
				symptom:   fmt.Sprintf("The DKIM key of selector %s of %s is shorter than %d bits", selector, domain.Name, settings.Policy.MinRsaKeyBits),
				mechanism: "A receiver verifies a message's DKIM signature with the key its selector publishes. A 1024-bit RSA key is within reach of a well-funded factoring effort; whoever factors it can sign mail as the domain and pass DKIM and DMARC. Google and Amazon SES generate 2048-bit keys.",
				baseline:  fmt.Sprintf("Every expected selector publishes an RSA key of at least %d bits, or an Ed25519 key.", settings.Policy.MinRsaKeyBits),
				observed:  fmt.Sprintf("domain=%s selector=%s resolvers_answered=%d/%d %s", domain.Name, selector, len(answered), len(answers), strings.Join(observations, " ")),
				evidence:  "The TXT answers of each configured public resolver over the DNS wire protocol, the key's modulus length read by the emailauth package. The size only; no key reaches the alert.",
				context:   "No expected selector was short on 2026-12-08: every one published a 2048-bit key. A visibility class: it reports a weakness, never an incident, and while any selector is short no warning of this signal clears.",
				action:    fmt.Sprintf("Rotate the key at the sending service to %d bits or more (Google Workspace: Apps > Gmail > Authenticate email, a new selector, then start authentication; Brevo, SES and Intercom generate their own), publish the new selector, update emailauth.DefaultDomains, and remove the old selector once the service signs with the new one.", settings.Policy.MinRsaKeyBits),
				verify:    "A run reads a key of the threshold or longer for the selector, or the selector is no longer expected.",
				playbook:  "SIGNALS.md §29.2",
			})
		}
	}
	return findings, nil
}
