// The API key notice's pure rules: how a key's name is shown, and which code
// may create or delete a key.
package model

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// Every statement in the server's source that creates or deletes an API key is
// in CreateApiKey or DeleteApiKey, which owe the API key notice in their
// transaction, in a team member's removal, which owes one notice for the keys
// it deletes (endNetworkMemberApiKeysInTx, QD-1214), in the delete of every
// key when a sign-in is claimed by its verified owner, which owes a notice for
// each key (auth_verify_claim.go), in RemoveExpiredApiKeys,
// whose expiry is no change anyone made and owes none (§7.8's expiry), or in
// apikey.Testing_CreateApiKey, a test fixture. A new way to create or delete a
// key must owe the notice too, and be counted here once it does.
func TestEveryApiKeyWriteOwesTheSecurityNotice(t *testing.T) {
	write := regexp.MustCompile(`(?i)\b(insert\s+into|delete\s+from|truncate(\s+table)?)\s+account_api_key\b`)
	want := map[string]int{
		// CreateApiKey's insert, with MG0's columns and without them,
		// DeleteApiKey's delete, and RemoveExpiredApiKeys' delete
		"model/account_api_key_model.go": 4,
		// a team member's removal
		"model/network_member_deny_model.go": 1,
		// the delete of every key when a sign-in is claimed by its verified
		// owner, which owes a notice for each key
		"model/auth_verify_claim.go": 1,
		// Testing_CreateApiKey
		"apikey/apikey.go": 1,
		// the synthetic rows of the account deletion's test helper
		"model/network_deletion_cleanup_testing.go": 1,
		// CreateAgentKeyForNetwork's insert, the key a purchase made with no
		// account answers with, which owes the notice in its transaction
		"model/x402_agent_network_model.go": 1,
	}
	root := ".."
	got := map[string]int{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata" || entry.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// the plain word is found much faster than the pattern that holds it
		if !bytes.Contains(bytes.ToLower(source), []byte("account_api_key")) {
			return nil
		}
		if count := len(write.FindAllIndex(source, -1)); 0 < count {
			relativePath, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			got[filepath.ToSlash(relativePath)] = count
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, count := range got {
		if want[path] != count {
			t.Errorf("%s writes account_api_key %d times, want %d: a new way to create or delete an API key must owe the security notice (security_notice_api_key.go)", path, count, want[path])
		}
	}
	for path, count := range want {
		if got[path] != count {
			t.Errorf("%s writes account_api_key %d times, want %d", path, got[path], count)
		}
	}
}

// A key's name is free text that whoever made the key chose, so a notice keeps
// it to one line in reading order: line breaks, tabs, direction overrides and
// zero-width marks count as space, space runs collapse, and the ends are
// trimmed. A long name is cut short of the limit and ends in an ellipsis.
// Applying the rule again changes nothing.
func TestSecurityNoticeApiKeyNameKeepsOneLine(t *testing.T) {
	nameMaxLength := DefaultSecurityApiKeyNoticeSettings().NameMaxLength
	long := strings.Repeat("é", DefaultAccountApiKeySettings().NameMaxLength)
	for _, c := range []struct {
		name string
		key  string
		want string
	}{
		{"plain", "deploy-bot", "deploy-bot"},
		{"spaces inside", "deploy bot 2", "deploy bot 2"},
		{"line breaks and tabs", " ops\r\n\tbot \n", "ops bot"},
		{"a forged line", "ci\nChange: Deleted", "ci Change: Deleted"},
		{"direction override", "evil\u202ecod.exe", "evil cod.exe"},
		{"zero-width marks", "zero\u200bwidth\ufeff", "zero width"},
		{"line separator", "one\u2028two", "one two"},
		{"only space", " \t\n", ""},
		{"empty", "", ""},
		{"at the limit", strings.Repeat("k", nameMaxLength), strings.Repeat("k", nameMaxLength)},
		{"two-byte characters past the limit", long, strings.Repeat("é", nameMaxLength-1) + "…"},
		{"a cut at a space", strings.Repeat("k", nameMaxLength-2) + " " + strings.Repeat("k", 10), strings.Repeat("k", nameMaxLength-2) + "…"},
	} {
		got := SecurityNoticeApiKeyName(c.key)
		if got != c.want {
			t.Errorf("%s: SecurityNoticeApiKeyName(%q) = %q, want %q", c.name, c.key, got, c.want)
		}
		if again := SecurityNoticeApiKeyName(got); again != got {
			t.Errorf("%s: applied again, %q became %q", c.name, got, again)
		}
		if nameMaxLength < utf8.RuneCountInString(got) {
			t.Errorf("%s: %q is longer than %d characters", c.name, got, nameMaxLength)
		}
		if strings.ContainsAny(got, "\r\n\t\u202e\u200b\ufeff\u2028") {
			t.Errorf("%s: %q keeps a control or format character", c.name, got)
		}
	}
}

// The name a notice shows is bounded by its settings: the default is 64
// characters, a bound of one leaves only the ellipsis of a longer name, and a
// non-positive bound shows no name at all rather than cutting below nothing.
func TestSecurityNoticeApiKeyNameFollowsItsSettings(t *testing.T) {
	if nameMaxLength := DefaultSecurityApiKeyNoticeSettings().NameMaxLength; nameMaxLength != 64 {
		t.Fatalf("the default shows %d characters of a name, want 64", nameMaxLength)
	}
	for _, c := range []struct {
		nameMaxLength int
		key           string
		want          string
	}{
		{nameMaxLength: 5, key: "deploy-bot", want: "depl\u2026"},
		{nameMaxLength: 10, key: "deploy-bot", want: "deploy-bot"},
		{nameMaxLength: 1, key: "deploy-bot", want: "\u2026"},
		{nameMaxLength: 1, key: "d", want: "d"},
		{nameMaxLength: 0, key: "deploy-bot", want: ""},
		{nameMaxLength: -1, key: "deploy-bot", want: ""},
	} {
		settings := &SecurityApiKeyNoticeSettings{NameMaxLength: c.nameMaxLength}
		got := securityNoticeApiKeyName(c.key, settings)
		if got != c.want {
			t.Errorf("under a bound of %d, %q shows as %q, want %q", c.nameMaxLength, c.key, got, c.want)
		}
		if again := securityNoticeApiKeyName(got, settings); again != got {
			t.Errorf("under a bound of %d, %q became %q applied again", c.nameMaxLength, got, again)
		}
	}
}
