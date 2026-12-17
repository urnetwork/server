package model

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// The addresses at every subdomain of a domain share its budget; anything
// that is not an email address has none.
func TestUserAuthCodeDomain(t *testing.T) {
	cases := []struct {
		userAuth string
		domain   string
		ok       bool
	}{
		{userAuth: "a@catchall.example", domain: "catchall.example", ok: true},
		{userAuth: "b@x1.catchall.example", domain: "catchall.example", ok: true},
		{userAuth: "c@x2.y.catchall.example", domain: "catchall.example", ok: true},
		{userAuth: "d@other.example.", domain: "other.example", ok: true},
		{userAuth: "e@example", domain: "example", ok: true},
		{userAuth: "+16095550100", ok: false},
		{userAuth: "f@", ok: false},
		{userAuth: "@catchall.example", ok: false},
		{userAuth: "", ok: false},
	}
	for _, c := range cases {
		domain, ok := userAuthCodeDomain(c.userAuth)
		if ok != c.ok || domain != c.domain {
			t.Errorf("userAuthCodeDomain(%q) = %q, %t; want %q, %t", c.userAuth, domain, ok, c.domain, c.ok)
		}
	}
}

// A provider's domain has the provider limit, any other the domain limit.
func TestUserAuthCodeDomainLimitByProvider(t *testing.T) {
	settings := &UserAuthCodeDomainLimitSettings{
		Window:              time.Hour,
		DomainLimit:         2,
		ProviderDomainLimit: 3,
		ProviderDomains:     []string{"provider.example"},
	}
	if limit := settings.limit("provider.example"); limit != 3 {
		t.Fatalf("provider limit %d, want 3", limit)
	}
	if limit := settings.limit("catchall.example"); limit != 2 {
		t.Fatalf("domain limit %d, want 2", limit)
	}

	defaults := DefaultUserAuthCodeDomainLimitSettings()
	if defaults.Window != time.Hour || defaults.DomainLimit <= 0 || defaults.ProviderDomainLimit <= defaults.DomainLimit {
		t.Fatalf("default budget %+v: want an hourly budget with a larger provider limit", defaults)
	}
	for _, domain := range defaults.ProviderDomains {
		if registrable, ok := userAuthCodeDomain("a@" + domain); !ok || registrable != domain {
			t.Fatalf("provider domain %q is not a registrable domain (%q)", domain, registrable)
		}
	}
	// each call returns a new instance
	defaults.ProviderDomains[0] = "changed.example"
	if DefaultUserAuthCodeDomainLimitSettings().ProviderDomains[0] == "changed.example" {
		t.Fatalf("the default settings share their provider list")
	}
}

// A counter key names a hash of the domain, never the domain, and changes with
// the window.
func TestUserAuthCodeDomainKey(t *testing.T) {
	settings := &UserAuthCodeDomainLimitSettings{Window: time.Hour, DomainLimit: 2}
	now := time.Date(2026, 12, 8, 20, 30, 0, 0, time.UTC)

	key, end := userAuthCodeDomainKey("catchall.example", now, settings)
	if strings.Contains(key, "catchall") {
		t.Fatalf("key %q names the domain", key)
	}
	if want := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC); !end.Equal(want) {
		t.Fatalf("window end %s, want %s", end, want)
	}
	if sameKey, _ := userAuthCodeDomainKey("catchall.example", now.Add(29*time.Minute), settings); sameKey != key {
		t.Fatalf("a later time in the window has key %q, want %q", sameKey, key)
	}
	if nextKey, _ := userAuthCodeDomainKey("catchall.example", now.Add(30*time.Minute), settings); nextKey == key {
		t.Fatalf("the next window has the same key %q", key)
	}
	if otherKey, _ := userAuthCodeDomainKey("other.example", now, settings); otherKey == key {
		t.Fatalf("another domain has the same key %q", key)
	}
}

// The production budget against the email sign-ups of the 14 days to
// 2026-12-09 (EMAIL1.md, section 4), at two codes a sign-up as the farm was
// sent (everyone else was sent 1.1 to 1.4): every provider domain admits the
// busiest hour any provider domain had, any other domain admits twice the
// busiest hour of a domain that was not plainly a farm's, and the farm's
// catch-all domain is sent at most one code in fifty of a typical hour's.
func TestDefaultUserAuthCodeDomainLimitFitsObservedVolume(t *testing.T) {
	const codesPerSignUp = 2
	// the busiest hour at any provider domain
	const providerPeakSignUps = 311
	// the busiest hour at any other domain that was not plainly a farm's
	const otherDomainPeakSignUps = 15
	// the farm's catch-all domain in a typical hour
	const farmHourSignUps = 2900

	defaults := DefaultUserAuthCodeDomainLimitSettings()
	if len(defaults.ProviderDomains) == 0 {
		t.Fatal("the production budget has no provider domains")
	}
	for _, domain := range defaults.ProviderDomains {
		if limit := defaults.limit(domain); limit < codesPerSignUp*providerPeakSignUps {
			t.Errorf("provider domain %s: limit %d is under the busiest provider hour, %d codes", domain, limit, codesPerSignUp*providerPeakSignUps)
		}
	}
	limit := defaults.limit("catchall.example")
	if limit < 2*codesPerSignUp*otherDomainPeakSignUps {
		t.Errorf("domain limit %d is under twice the busiest hour of a domain that was not a farm's, %d codes", limit, 2*codesPerSignUp*otherDomainPeakSignUps)
	}
	if codesPerSignUp*farmHourSignUps < 50*limit {
		t.Errorf("domain limit %d admits more than one in fifty of the farm domain's %d codes an hour", limit, codesPerSignUp*farmHourSignUps)
	}
}

// An email change spends the production domain budget, on by default, with a
// provider list of its own on every call.
func TestDefaultEmailChangeSettingsSpendTheDomainBudget(t *testing.T) {
	settings := DefaultEmailChangeSettings()
	if defaults := DefaultUserAuthCodeDomainLimitSettings(); !reflect.DeepEqual(settings.CodeDomainLimit, *defaults) {
		t.Fatalf("the email change domain budget %+v is not the production budget %+v", settings.CodeDomainLimit, *defaults)
	}
	settings.CodeDomainLimit.ProviderDomains[0] = "changed.example"
	if DefaultEmailChangeSettings().CodeDomainLimit.ProviderDomains[0] == "changed.example" {
		t.Fatal("the default email change settings share their provider list")
	}
}
