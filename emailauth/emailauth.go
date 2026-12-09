// Package emailauth judges a domain's published email authentication: its
// DMARC policy, its SPF record and the DKIM keys of the selectors it signs
// with, as one recursive resolver serves them. It reads public DNS only and
// knows nothing of the monitor: the monitor's signals (SIGNALS.md §29) ask
// two public resolvers through it, so one resolver's cache cannot hide a
// change (owner, 2026-12-08: "Please add the email security checks to our
// server/monitor probes").
//
// A regression is a Finding that is not a Warning:
//   - DMARC: no record, more than one, a policy (p) that is not reject, a
//     subdomain policy (sp) that is present and not reject, or a record that
//     does not parse;
//   - SPF: no record, more than one, a record that ends permissively (+all,
//     ?all, a bare all, or no all at all, which is neutral), an include of a
//     record that passes everything, more than 10 DNS lookups across its
//     includes and redirects (RFC 7208 §4.6.4), an include or redirect target
//     without exactly one SPF record, a record that does not parse, or, for a
//     domain with an exact record, any record but that one;
//   - DKIM: an expected selector without a key record, with more than one,
//     with an empty (revoked) key, or with a key that does not parse.
//
// A DKIM RSA key shorter than Settings.MinRsaKeyBits is a Warning: weak, not
// broken.
//
// No finding carries a record's key or the text of a record: a Detail is a
// policy value, a count, a key size or one of this package's own messages.
package emailauth

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

// A resolver of TXT questions. Production asks one public recursive resolver
// (NewPublicResolver); tests answer from a table.
type Resolver interface {
	// The TXT values of name, each record's character strings joined, with
	// any CNAME chain followed. A name without TXT records, or that does not
	// exist, answers no values and no error. An error is a lookup that did
	// not answer: a timeout, a server failure, a refusal.
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// The kinds of finding.
const (
	KindDmarc = "dmarc"
	KindSpf   = "spf"
	KindDkim  = "dkim"
)

// The findings, by code.
const (
	DmarcMissing                  = "dmarc_missing"
	DmarcMultiple                 = "dmarc_multiple"
	DmarcUnparseable              = "dmarc_unparseable"
	DmarcPolicyNotReject          = "dmarc_policy_not_reject"
	DmarcSubdomainPolicyNotReject = "dmarc_subdomain_policy_not_reject"

	SpfMissing        = "spf_missing"
	SpfMultiple       = "spf_multiple"
	SpfUnparseable    = "spf_unparseable"
	SpfPermissiveAll  = "spf_permissive_all"
	SpfTooManyLookups = "spf_too_many_lookups"
	SpfTargetInvalid  = "spf_target_invalid"
	SpfNotExact       = "spf_not_exact"

	DkimMissing    = "dkim_missing"
	DkimMultiple   = "dkim_multiple"
	DkimEmptyKey   = "dkim_empty_key"
	DkimInvalidKey = "dkim_invalid_key"
	DkimWeakKey    = "dkim_weak_key"
)

// One thing wrong with a domain's records, as one resolver serves them.
type Finding struct {
	Domain string
	// the DKIM selector, "" for DMARC and SPF
	Selector string
	// KindDmarc, KindSpf or KindDkim
	Kind string
	Code string
	// what decided it, safe to show: a policy value, a count or a key size
	Detail string
	// a weakness, not a regression: a short DKIM key
	Warning bool
}

// A domain and what its records must hold.
type Domain struct {
	Name string
	// When set, the domain's one SPF record must be exactly this: a domain
	// that sends no mail publishes "v=spf1 -all".
	ExactSpf string
	// The DKIM selectors the domain signs with, each of which must publish
	// a valid key. A selector being retired is left out: it may disappear.
	DkimSelectors []string
}

// The domains the monitor judges, with their expected records (owner and
// coordinator, 2026-12-08). Default on: a change here is a code change.
//   - ur.io sends through Google Workspace, Amazon SES (the active Easy DKIM
//     selector) and Brevo. Its Google selector is google2048; the 1024-bit
//     `google` selector is being retired and is not expected. An SES Easy
//     DKIM identity has three selectors and signs with one: the other two
//     (gspi5d42v3dgu44z3hxw3oxbrpthkf7n and ywtbmhsmtal5cw5xesw5h2sch5ca3dha)
//     are standbys whose keys are empty by design, so they are not expected
//     here, though SES itself requires all three CNAMEs to stay published.
//     Intercom is not used: its 1024-bit selector was deleted on 12-08 and is
//     not expected.
//   - ur.xyz became a Google Workspace domain on 12-08 (MX smtp.google.com,
//     SPF including Google), and the owner kept its Google mail the same
//     day: its SPF is judged as a sending domain's, not held to
//     "v=spf1 -all", and its Google selector `google` (2048-bit) is expected.
//   - bringyour.com's Google selector is google2048 (12-08); its 1024-bit
//     `google` selector is being retired, like ur.io's, and is not expected.
//     bringyour.com is also the ready sender of account mail and Brevo mail if
//     ur.io's DNS fails (the mail switch, 12-09), so its SES identity's active
//     Easy DKIM selector and Brevo's two selectors are expected too; its two
//     SES standby selectors are not, as on ur.io.
//   - updates.ur.io is Brevo's newsletter subdomain: its own SPF (Brevo and
//     its MX), its own DMARC (reject) and Brevo's two selectors. Without
//     them Brevo's newsletters fail DMARC under ur.io's reject (owner,
//     2026-12-08: "please go ahead").
func DefaultDomains() []*Domain {
	return []*Domain{
		{
			Name: "ur.io",
			DkimSelectors: []string{
				"google2048",
				"brevo1",
				"brevo2",
				"w4g7i33vibzg67arjy7ydpmh3pvovx5q",
			},
		},
		{
			Name:          "ur.xyz",
			DkimSelectors: []string{"google"},
		},
		{
			Name: "bringyour.com",
			DkimSelectors: []string{
				"google2048",
				"brevo1",
				"brevo2",
				"yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5",
			},
		},
		{
			Name:          "updates.ur.io",
			DkimSelectors: []string{"brevo1", "brevo2"},
		},
	}
}

// The judgment's tunables (connect/CODESTYLE.md "Tunables live in settings").
type Settings struct {
	// An RSA DKIM key shorter than this many bits is a Warning. 2048 is what
	// Google and Amazon SES generate today; 1024-bit keys are within reach of
	// a well-funded factoring effort. Non-positive warns of no key.
	MinRsaKeyBits int
}

func DefaultSettings() *Settings {
	return &Settings{
		MinRsaKeyBits: 2048,
	}
}

// CheckDomain judges every record of domain as resolver serves them: its
// DMARC, its SPF and its DKIM selectors. An error is a lookup that did not
// answer, and nothing is judged then.
func CheckDomain(ctx context.Context, resolver Resolver, domain *Domain, settings *Settings) ([]Finding, error) {
	findings := []Finding{}
	for _, check := range []func() ([]Finding, error){
		func() ([]Finding, error) {
			return CheckDmarc(ctx, resolver, domain)
		},
		func() ([]Finding, error) {
			return CheckSpf(ctx, resolver, domain)
		},
		func() ([]Finding, error) {
			return CheckDkim(ctx, resolver, domain, settings)
		},
	} {
		checked, err := check()
		if err != nil {
			return nil, err
		}
		findings = append(findings, checked...)
	}
	return findings, nil
}

// The names a domain's records live at.
func dmarcName(domain string) string {
	return "_dmarc." + domain
}

func dkimName(selector string, domain string) string {
	return selector + "._domainkey." + domain
}

// A Resolver that asks one recursive resolver over the DNS wire protocol (UDP,
// then TCP when an answer is truncated), with Go's own client, which follows
// a CNAME chain in the answer as a mail receiver's resolver does. The platform
// resolver and its search list are never used: every name is asked as an
// absolute name of the given server.
type publicResolver struct {
	resolver *net.Resolver
	// the most a lookup may take
	timeout time.Duration
}

// NewPublicResolver asks the recursive resolver at server (ip:port), each
// lookup bounded by timeout.
func NewPublicResolver(server string, timeout time.Duration) Resolver {
	dialer := &net.Dialer{}
	return &publicResolver{
		resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network string, address string) (net.Conn, error) {
				// the network Go's client chose (udp, or tcp for a truncated
				// answer), to the one server
				return dialer.DialContext(ctx, network, server)
			},
		},
		timeout: timeout,
	}
}

func (self *publicResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	if 0 < self.timeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, self.timeout)
		defer cancel()
	}
	txts, err := self.resolver.LookupTXT(ctx, strings.TrimSuffix(name, ".")+".")
	if notFound(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return txts, nil
}

// Whether a lookup's error says the name has no TXT records or does not
// exist: an answer, not a failure.
func notFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}
