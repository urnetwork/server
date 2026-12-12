package monitor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/emailauth"
)

// §29.1 over synthetic resolver answers. The keys are synthetic public keys
// made for these tests from keys that were then discarded.

const (
	emailAuthTestRsa1024 = "MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDZMKijWx4N9x8QAOVyiDrhLFfMH7fmT52tSDXAEy96jAMANZAxYNwvx7bl3BCL1L5HhBT31I+ugf4StFV7rq4LMeIUIjuuJD17X9vbTIxq0tCpTBi50UBbiDxNE2aSvDYiT3Zm/wor1MivbAkc0i9u5Qk9EOhmfdrYd9A72vSmAQIDAQAB"
	emailAuthTestRsa2048 = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAufMY+2oGn4KgJ5MTvKZK0W4w7zPzolo1tTsBpyty67aW1/0KwEbWG9OGF9J90aFUTANNDbWhNgSkq4V14/V1G996C4oiuoc2WRnwEQIJUp7lVevWln2G7saq0pDUWikMwwBtvGG4Rh/wjl3gBytOpNCr7bxKH49ycBpKFZ67Qb3+wNEm++3sK1gPaVSJJ7+aX3w7zusClwhK910nMG1xpvH2e3JEyAgNZUXJT13+E6lFpbkVeHRmx2gdfw4TKz24scUqYCx5974PlEyD6EpCqaMHHLKqn6LyF6duT0Y3hnIxvou2eV/WE+kigz+vyy0rKWWiLNXNb1+ne6rh24mkmwIDAQAB"
)

var emailAuthTestNow = time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC)

// A resolver answering from a table: a name's TXT values, or a failure for
// every name when failed.
type emailAuthTestResolver struct {
	txts   map[string][]string
	failed bool
}

func (self *emailAuthTestResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	if self.failed {
		return nil, errors.New("i/o timeout")
	}
	return slices.Clone(self.txts[name]), nil
}

// The records the default domains publish on 2026-12-08, with synthetic keys
// of the published sizes.
func emailAuthTestRecords() map[string][]string {
	return map[string][]string{
		"ur.io":                       {"v=spf1 include:_spf.google.com include:amazonses.com ~all"},
		"_spf.google.com":             {"v=spf1 ip4:192.0.2.0/24 ~all"},
		"amazonses.com":               {"v=spf1 ip4:198.51.100.0/24 -all"},
		"_dmarc.ur.io":                {"v=DMARC1; p=reject; rua=mailto:aggregate@reports.example"},
		"google2048._domainkey.ur.io": {"v=DKIM1; k=rsa; p=" + emailAuthTestRsa2048},
		"brevo1._domainkey.ur.io":     {"k=rsa;p=" + emailAuthTestRsa2048},
		"brevo2._domainkey.ur.io":     {"k=rsa;p=" + emailAuthTestRsa2048},
		"w4g7i33vibzg67arjy7ydpmh3pvovx5q._domainkey.ur.io": {"p=" + emailAuthTestRsa2048},
		"ur.xyz":                              {"v=spf1 include:_spf.google.com ~all"},
		"_dmarc.ur.xyz":                       {"v=DMARC1; p=reject; sp=reject; adkim=s; aspf=s; rua=mailto:aggregate@reports.example"},
		"google._domainkey.ur.xyz":            {"v=DKIM1; k=rsa; p=" + emailAuthTestRsa2048},
		"bringyour.com":                       {"v=spf1 include:_spf.google.com include:amazonses.com ~all"},
		"_dmarc.bringyour.com":                {"v=DMARC1; p=reject; rua=mailto:reports@bringyour.example"},
		"google._domainkey.bringyour.com":     {"v=DKIM1; k=rsa; p=" + emailAuthTestRsa1024},
		"google2048._domainkey.bringyour.com": {"v=DKIM1; k=rsa; p=" + emailAuthTestRsa2048},
		// the mail switch's senders on bringyour.com (12-09): Brevo, and the
		// SES identity's active selector
		"brevo1._domainkey.bringyour.com":                           {"k=rsa;p=" + emailAuthTestRsa2048},
		"brevo2._domainkey.bringyour.com":                           {"k=rsa;p=" + emailAuthTestRsa2048},
		"yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5._domainkey.bringyour.com": {"p=" + emailAuthTestRsa2048},
		// Brevo's newsletter subdomain (12-08)
		"updates.ur.io":                   {"v=spf1 include:spf.brevo.com mx -all"},
		"spf.brevo.com":                   {"v=spf1 ip4:192.0.2.128/25 -all"},
		"_dmarc.updates.ur.io":            {"v=DMARC1; p=reject; rua=mailto:aggregate@reports.example"},
		"brevo1._domainkey.updates.ur.io": {"k=rsa;p=" + emailAuthTestRsa2048},
		"brevo2._domainkey.updates.ur.io": {"k=rsa;p=" + emailAuthTestRsa2048},
	}
}

// The names of the default domains, each of which reports its own unknown
// state.
func emailAuthTestDomainNames() []string {
	names := []string{}
	for _, domain := range emailauth.DefaultDomains() {
		names = append(names, domain.Name)
	}
	return names
}

// The default settings, each resolver answering from its own table, or
// failing when its table is nil.
func emailAuthTestSettings(tables map[string]map[string][]string) *EmailAuthSettings {
	settings := DefaultEmailAuthSettings()
	settings.NewResolver = func(address string, timeout time.Duration) emailauth.Resolver {
		table, ok := tables[address]
		return &emailAuthTestResolver{txts: table, failed: !ok || table == nil}
	}
	return settings
}

// Runs one probe once, and returns its findings' states by class and target,
// and the findings.
func emailAuthTestStates(t *testing.T, check func(ctx context.Context, env *probeEnv) ([]finding, error)) (map[string]string, []finding) {
	t.Helper()
	env, err := newProbeEnv(stormMainSettings(emailAuthTestNow, &syntheticSource{}).withDefaults())
	if err != nil {
		t.Fatal(err)
	}
	findings, err := check(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, one := range findings {
		state := one.tier
		switch {
		case one.clearHold:
			state = "hold"
		case one.healthy:
			state = "healthy"
		case one.isUnobservable():
			state = "unobservable"
		}
		states[one.class+" "+one.target] = state
	}
	return states, findings
}

// The incidents of the default domains, all in one state.
func emailAuthTestAll(state string) map[string]string {
	states := map[string]string{}
	for _, domain := range emailauth.DefaultDomains() {
		for _, incident := range emailAuthIncidents("main/email-auth", domain) {
			states[incident.class+" "+incident.target] = state
		}
	}
	return states
}

func emailAuthTestFinding(findings []finding, class string, target string) finding {
	for _, one := range findings {
		if one.class == class && one.target == target {
			return one
		}
	}
	return finding{}
}

// The records as published hold every incident healthy.
func TestEmailAuthPublishedRecordsAreHealthy(t *testing.T) {
	records := emailAuthTestRecords()
	settings := emailAuthTestSettings(map[string]map[string][]string{"1.1.1.1:53": records, "8.8.8.8:53": records})
	states, _ := emailAuthTestStates(t, emailAuthProbe{settings: settings}.check)
	want := emailAuthTestAll("healthy")
	for _, domain := range emailAuthTestDomainNames() {
		want[emailAuthUnobservableClass+" main/email-auth/"+domain] = "healthy"
	}
	if len(states) != len(want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	for key, state := range want {
		if states[key] != state {
			t.Errorf("%s: %s, want %s", key, states[key], state)
		}
	}
}

// A regression one resolver serves opens its incident, whatever the other's
// cache still holds, and the alert names what each resolver served.
func TestEmailAuthOneResolverSeesTheRegression(t *testing.T) {
	stale := emailAuthTestRecords()
	changed := emailAuthTestRecords()
	changed["_dmarc.ur.io"] = []string{"v=DMARC1; p=none; rua=mailto:aggregate@reports.example"}
	settings := emailAuthTestSettings(map[string]map[string][]string{"1.1.1.1:53": changed, "8.8.8.8:53": stale})
	states, findings := emailAuthTestStates(t, emailAuthProbe{settings: settings}.check)
	want := emailAuthTestAll("healthy")
	want[emailDmarcRegressedClass+" main/email-auth/ur.io"] = tierWarn
	for key, state := range want {
		if states[key] != state {
			t.Errorf("%s: %s, want %s", key, states[key], state)
		}
	}
	observed := emailAuthTestFinding(findings, emailDmarcRegressedClass, "main/email-auth/ur.io").observed
	for _, part := range []string{"codes=dmarc_policy_not_reject", "1.1.1.1:53=dmarc_policy_not_reject(p=none)", "8.8.8.8:53=ok", "resolvers_answered=2/2"} {
		if !strings.Contains(observed, part) {
			t.Errorf("observed %q lacks %q", observed, part)
		}
	}
}

// Each check opens its own incident: SPF for a domain, DKIM for one
// selector.
func TestEmailAuthSeparatesSpfAndEachSelector(t *testing.T) {
	records := emailAuthTestRecords()
	records["ur.xyz"] = []string{"v=spf1 include:_spf.google.com +all"}
	delete(records, "brevo2._domainkey.ur.io")
	records["w4g7i33vibzg67arjy7ydpmh3pvovx5q._domainkey.ur.io"] = []string{"p="}
	settings := emailAuthTestSettings(map[string]map[string][]string{"1.1.1.1:53": records, "8.8.8.8:53": records})
	states, findings := emailAuthTestStates(t, emailAuthProbe{settings: settings}.check)
	want := emailAuthTestAll("healthy")
	want[emailSpfRegressedClass+" main/email-auth/ur.xyz"] = tierWarn
	want[emailDkimRegressedClass+" main/email-auth/ur.io/brevo2"] = tierWarn
	want[emailDkimRegressedClass+" main/email-auth/ur.io/w4g7i33vibzg67arjy7ydpmh3pvovx5q"] = tierWarn
	for key, state := range want {
		if states[key] != state {
			t.Errorf("%s: %s, want %s", key, states[key], state)
		}
	}
	if observed := emailAuthTestFinding(findings, emailSpfRegressedClass, "main/email-auth/ur.xyz").observed; !strings.Contains(observed, "spf_permissive_all(+all)") {
		t.Errorf("the spf incident observed %q", observed)
	}
	if observed := emailAuthTestFinding(findings, emailDkimRegressedClass, "main/email-auth/ur.io/brevo2").observed; !strings.Contains(observed, "dkim_missing") {
		t.Errorf("the dkim incident observed %q", observed)
	}
	for _, one := range findings {
		if strings.Contains(one.observed, emailAuthTestRsa2048[:32]) || strings.Contains(one.observed, emailAuthTestRsa1024[:32]) {
			t.Fatalf("a key reached an alert: %s", one.observed)
		}
	}
}

// With no resolver answering, every incident of every domain holds and each
// domain reports the unknown state; one resolver answering is enough.
func TestEmailAuthHoldsWhatNoResolverAnswered(t *testing.T) {
	settings := emailAuthTestSettings(map[string]map[string][]string{})
	states, _ := emailAuthTestStates(t, emailAuthProbe{settings: settings}.check)
	want := emailAuthTestAll("hold")
	for _, domain := range emailAuthTestDomainNames() {
		want[emailAuthUnobservableClass+" main/email-auth/"+domain] = "unobservable"
	}
	for key, state := range want {
		if states[key] != state {
			t.Errorf("%s: %s, want %s", key, states[key], state)
		}
	}

	records := emailAuthTestRecords()
	settings = emailAuthTestSettings(map[string]map[string][]string{"8.8.8.8:53": records})
	states, _ = emailAuthTestStates(t, emailAuthProbe{settings: settings}.check)
	for key, state := range emailAuthTestAll("healthy") {
		if states[key] != state {
			t.Errorf("one resolver: %s: %s, want %s", key, states[key], state)
		}
	}
}

// A policy that cannot be applied is an unknown state, never healthy.
func TestEmailAuthInvalidPolicyIsUnobservable(t *testing.T) {
	settings := DefaultEmailAuthSettings()
	settings.Resolvers = nil
	states, _ := emailAuthTestStates(t, emailAuthProbe{settings: settings}.check)
	if len(states) != 1 || states[emailAuthUnobservableClass+" main/email-auth"] != "unobservable" {
		t.Fatalf("states = %v", states)
	}
}

// The incident classes are incidents, the unknown state and the weak key
// visibility.
func TestEmailAuthClassesAreClassified(t *testing.T) {
	for _, class := range []string{emailDmarcRegressedClass, emailSpfRegressedClass, emailDkimRegressedClass} {
		if isVisibilityAlertClass(class) {
			t.Errorf("%s is not an incident", class)
		}
	}
	for _, class := range []string{emailAuthUnobservableClass, emailDkimWeakKeyClass} {
		if !isVisibilityAlertClass(class) {
			t.Errorf("%s is not visibility", class)
		}
	}
}
