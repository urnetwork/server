package mailcheck

import (
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
)

const testMessageId = "aaaaaaaaaaaaaaaaaaaaaaaaaa@" + testDomain

// Only the message whose Message-ID is the one that was sent counts, and of its fields only the topmost.
func TestReadTakesTheOneMessage(t *testing.T) {
	mail, settings := newTestMail(t)
	mailboxes := testMailboxes(settings)
	mail.deliver(t, Gmail, "INBOX", "x"+testMessageId, "Authentication-Results: longer; spf=pass")
	mail.deliver(t, Gmail, "INBOX", testMessageId+".example", "Authentication-Results: other; spf=pass")
	mail.deliver(t, Gmail, "INBOX", "second@"+testDomain, "Authentication-Results: two ids; spf=pass", "Message-ID: <"+testMessageId+">")
	mail.deliver(t, Gmail, "Private", testMessageId, "Authentication-Results: another folder; spf=pass")
	if found, err := mailboxes.Read(t.Context(), Gmail, []string{testMessageId}); err != nil || len(found) != 0 {
		t.Fatalf("read %+v, %v", found, err)
	}
	mail.deliver(t, Gmail, "INBOX", testMessageId, "ARC-Authentication-Results: i=1; sealed", "authentication-results:\r\n\tprovider;\r\n\tspf=pass\r\n\t (words)", "Authentication-Results: sender; spf=pass")
	found, err := mailboxes.Read(t.Context(), Gmail, []string{testMessageId})
	if err != nil || len(found) != 1 || *found[testMessageId] != (landing{results: "provider; spf=pass (words)"}) {
		t.Fatalf("read %+v, %v", found[testMessageId], err)
	}
	// a message the provider said nothing of is read, and says so
	mail.deliver(t, Yahoo, "INBOX", testMessageId)
	if found, err = mailboxes.Read(t.Context(), Yahoo, []string{testMessageId}); err != nil || found[testMessageId] == nil || found[testMessageId].results != "" {
		t.Errorf("a message with no result: %+v, %v", found, err)
	}
}

// The folder that the server marks as spam is the one that is read, whatever its name.
func TestMarkedSpamFolder(t *testing.T) {
	mail, settings := newTestMail(t, imap.CapSpecialUse, imap.CapListExtended)
	mail.marked = "Private"
	mail.deliver(t, Yahoo, "Private", testMessageId, "Authentication-Results: x; spf=pass")
	found, err := testMailboxes(settings).Read(t.Context(), Yahoo, []string{testMessageId})
	if err != nil || found[testMessageId] == nil || !found[testMessageId].spam {
		t.Fatalf("read %+v, %v", found, err)
	}
}

// A refused sign-in is told from a server that has trouble, and neither gives the server's own words away.
func TestMailboxRefusals(t *testing.T) {
	mail, settings := newTestMail(t)
	mailboxes := testMailboxes(settings)
	for _, test := range []struct {
		refusal *imap.Error
		want    error
	}{
		{&imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeUnavailable, Text: "private words"}, errMailboxConnect},
		{&imap.Error{Type: imap.StatusResponseTypeNo, Text: "private words"}, errMailboxSignIn},
	} {
		mail.refusal = test.refusal
		for _, provider := range Providers() {
			if _, err := mailboxes.Read(t.Context(), provider, []string{testMessageId}); err != test.want {
				t.Errorf("%s with %q: %v", provider, test.refusal.Code, err)
			}
			// the refused token is given up: the stand-in's needs no renewal
			mailboxes.outlook.access = testAccess()
		}
	}
	// a server nobody trusts gets no password
	mail.refusal = nil
	settings.Tls = nil
	if _, err := mailboxes.Read(t.Context(), Gmail, []string{testMessageId}); err != errMailboxConnect {
		t.Errorf("a server with a strange certificate: %v", err)
	}
	if opened := mail.openedFolders(); len(opened) != 0 {
		t.Errorf("opened %q", opened)
	}
}

// Without UIDPLUS an EXPUNGE takes whatever is marked deleted: another's mark keeps it from running.
func TestDeleteLeavesAnothersMark(t *testing.T) {
	mail, settings := newTestMail(t)
	mailboxes := testMailboxes(settings)
	mail.deliver(t, Yahoo, "INBOX", testMessageId)
	if _, err := mail.users[testMailbox(Yahoo)].Append("INBOX", strings.NewReader("Subject: marked\r\n\r\n"), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagDeleted}}); err != nil {
		t.Fatal(err)
	}
	if gone, err := mailboxes.Delete(t.Context(), Yahoo, []string{testMessageId}); err != errMailboxDelete || mail.count(t, Yahoo, "INBOX") != 2 {
		t.Errorf("gone %q, %v, %d left", gone, err, mail.count(t, Yahoo, "INBOX"))
	}
	// what was never there is gone
	if gone, err := mailboxes.Delete(t.Context(), Outlook, []string{testMessageId}); err != nil || !slices.Equal(gone, []string{testMessageId}) {
		t.Errorf("gone %q, %v", gone, err)
	}
}
