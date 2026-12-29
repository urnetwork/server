package monitor

import (
	"strings"
	"testing"
)

// §29.2 over synthetic resolver answers (signal_email_auth_test.go): a
// 1024-bit key warns in the visibility class, a 2048-bit key does not, a
// retiring selector is not judged, and a selector no resolver answered for
// holds.
func TestEmailDkimKeysWarnsOfShortKeysOnly(t *testing.T) {
	records := emailAuthTestRecords()
	records["brevo2._domainkey.ur.io"] = []string{"k=rsa;p=" + emailAuthTestRsa1024}
	settings := emailAuthTestSettings(map[string]map[string][]string{"1.1.1.1:53": records, "8.8.8.8:53": records})
	states, findings := emailAuthTestStates(t, emailDkimKeysProbe{settings: settings}.check)
	want := map[string]string{
		emailDkimWeakKeyClass + " main/email-dkim-keys/ur.io/google2048":                       "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/ur.io/brevo1":                           "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/ur.io/brevo2":                           "unobservable",
		emailDkimWeakKeyClass + " main/email-dkim-keys/ur.io/w4g7i33vibzg67arjy7ydpmh3pvovx5q": "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/ur.xyz/google":                          "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/bringyour.com/google2048":               "healthy",
		// the selectors emailauth.DefaultDomains gained on 2026-12-08
		// (97b46323d, 4576b6ee9), whose records the fixture holds since c33c0bbda
		emailDkimWeakKeyClass + " main/email-dkim-keys/bringyour.com/brevo1":                           "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/bringyour.com/brevo2":                           "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/bringyour.com/yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5": "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/updates.ur.io/brevo1":                           "healthy",
		emailDkimWeakKeyClass + " main/email-dkim-keys/updates.ur.io/brevo2":                           "healthy",
	}
	if len(states) != len(want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	for key, state := range want {
		if states[key] != state {
			t.Errorf("%s: %s, want %s", key, states[key], state)
		}
	}
	observed := emailAuthTestFinding(findings, emailDkimWeakKeyClass, "main/email-dkim-keys/ur.io/brevo2").observed
	for _, part := range []string{"1.1.1.1:53=dkim_weak_key(bits=1024)", "8.8.8.8:53=dkim_weak_key(bits=1024)"} {
		if !strings.Contains(observed, part) {
			t.Errorf("observed %q lacks %q", observed, part)
		}
	}

	failed := emailAuthTestSettings(map[string]map[string][]string{})
	states, _ = emailAuthTestStates(t, emailDkimKeysProbe{settings: failed}.check)
	for key := range want {
		if states[key] != "hold" {
			t.Errorf("no resolver: %s: %s, want hold", key, states[key])
		}
	}
}

// The keys as published, every one 2048 bits, raise no warning: since 12-08
// no expected selector is short.
func TestEmailDkimKeysPublishedRecordsAreHealthy(t *testing.T) {
	records := emailAuthTestRecords()
	settings := emailAuthTestSettings(map[string]map[string][]string{"1.1.1.1:53": records, "8.8.8.8:53": records})
	states, _ := emailAuthTestStates(t, emailDkimKeysProbe{settings: settings}.check)
	if len(states) == 0 {
		t.Fatal("no selector was judged")
	}
	for key, state := range states {
		if state != "healthy" {
			t.Errorf("%s: %s, want healthy", key, state)
		}
	}
}
