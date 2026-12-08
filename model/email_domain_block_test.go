package model

import (
	"strings"
	"testing"
)

// An entry is a DNS name of two or more labels that is not a public suffix,
// normalized to lowercase without a trailing dot.
func TestNormalizeEmailDomainBlockEntry(t *testing.T) {
	cases := []struct {
		entry  string
		domain string
		ok     bool
	}{
		{entry: "farm.example", domain: "farm.example", ok: true},
		{entry: " Farm.Example. ", domain: "farm.example", ok: true},
		{entry: "mail.farm.example", domain: "mail.farm.example", ok: true},
		{entry: "example", ok: false},
		{entry: "com", ok: false},
		{entry: "co.uk", ok: false},
		{entry: "*.farm.example", ok: false},
		{entry: "user@farm.example", ok: false},
		{entry: "farm..example", ok: false},
		{entry: "-farm.example", ok: false},
		{entry: "farm_mail.example", ok: false},
		{entry: "192.0.2.1", ok: false},
		{entry: "", ok: false},
	}
	for _, c := range cases {
		domain, ok := normalizeEmailDomainBlockEntry(c.entry)
		if ok != c.ok || (ok && domain != c.domain) {
			t.Errorf("normalizeEmailDomainBlockEntry(%q) = %q, %t; want %q, %t", c.entry, domain, ok, c.domain, c.ok)
		}
	}
}

// One malformed entry rejects the whole list.
func TestParseEmailDomainBlockEntriesRejectsTheWholeList(t *testing.T) {
	domains, ok := parseEmailDomainBlockEntries([]string{"farm.example", "other.example"})
	if !ok || len(domains) != 2 || !domains["farm.example"] || !domains["other.example"] {
		t.Fatalf("a well-formed list parsed as %v, %t", domains, ok)
	}
	domains, ok = parseEmailDomainBlockEntries([]string{"farm.example", "com"})
	if ok || len(domains) != 0 {
		t.Fatalf("a list with a public suffix parsed as %v, %t; want nothing", domains, ok)
	}
}

// The committed lists are well formed, as the vault list must be, and block no
// large mailbox provider.
func TestCommittedEmailDomainBlockListsAreWellFormed(t *testing.T) {
	for name, conf := range map[string]string{
		"disposable_email_blocklist.conf": disposableEmailBlocklistConf,
		"farm_email_domains.conf":         farmEmailDomainsConf,
	} {
		entries := emailDomainBlockConfEntries(conf)
		if len(entries) == 0 {
			t.Fatalf("%s has no entries", name)
		}
		if _, ok := parseEmailDomainBlockEntries(entries); !ok {
			for _, entry := range entries {
				if _, valid := normalizeEmailDomainBlockEntry(entry); !valid {
					t.Errorf("%s: %q is not a registrable domain", name, entry)
				}
			}
		}
	}
	for _, domain := range DefaultUserAuthCodeDomainLimitSettings().ProviderDomains {
		if committedEmailDomainBlock()[domain] {
			t.Errorf("the provider domain %s is blocked", domain)
		}
	}
}

// The message is the first of the reader's languages it has, English for none.
func TestEmailDomainBlockedMessageLanguage(t *testing.T) {
	for purpose, messages := range emailDomainBlockedMessages {
		for _, language := range []string{"en", "es", "de", "zh", "ru", "ar"} {
			if messages[language] == "" {
				t.Fatalf("the %s refusal has no %s message", purpose, language)
			}
		}
	}
	cases := []struct {
		languages []string
		want      string
	}{
		{languages: nil, want: "en"},
		{languages: []string{"fr-FR", "de-CH"}, want: "de"},
		{languages: []string{"zh_Hans_CN"}, want: "zh"},
		{languages: []string{"RU"}, want: "ru"},
		{languages: []string{"pt-BR"}, want: "en"},
	}
	for _, c := range cases {
		got := emailDomainBlockedMessage(emailDomainBlockedSignUp, c.languages)
		if want := emailDomainBlockedMessages[emailDomainBlockedSignUp][c.want]; got != want {
			t.Errorf("languages %v: %q, want the %s message", c.languages, got, c.want)
		}
	}
	if message := emailDomainBlockedMessage(emailDomainBlockedSignUp, nil); !strings.Contains(message, "Google, Apple or a seed phrase") {
		t.Fatalf("the English sign-up refusal does not name the other sign-ins: %q", message)
	}
}
