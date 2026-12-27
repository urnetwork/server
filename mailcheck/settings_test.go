package mailcheck

import (
	"bytes"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/monitor"
)

const testMailboxesFile = `network: {address: UR@check.ur.example}
gmail: {address: private-box@gmail.example, app_password: abcd abcd abcd abcd}
outlook: {address: private-box@outlook.example}
yahoo: {address: private-box@yahoo.example, app_password: abcdabcdabcdabcd}
`

// The vault's file gives the mailboxes and the sender. What is missing is named, and no value ever is.
func TestMailboxesFile(t *testing.T) {
	_, settings := newTestMail(t)
	settings.OutlookClientId = "our-own-app"
	if err := settings.addMailboxes([]byte(testMailboxesFile)); err != nil {
		t.Fatal(err)
	}
	if settings.Address != "ur@"+testDomain || settings.Mailboxes[Gmail].AppPassword != testPassword || settings.Mailboxes[Outlook].Address != "private-box@outlook.example" {
		t.Errorf("read %+v", settings)
	}
	for name, change := range map[string][2]string{
		"network's address is not at":  {"UR@check.ur.example", "ur@private.example"},
		"network's address is missing": {"UR@check.ur.example", ""},
		"gmail's app_password":         {", app_password: abcd abcd abcd abcd", ""},
		"yahoo's address":              {"private-box@yahoo.example", "private box"},
		"does not read":                {"outlook:", "outlok:"},
	} {
		file := strings.Replace(testMailboxesFile, change[0], change[1], 1)
		if err := settings.addMailboxes([]byte(file)); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "private") {
			t.Errorf("%s: %v", name, err)
		}
	}
	settings.OutlookClientId = ""
	if err := settings.addMailboxes([]byte(testMailboxesFile)); err == nil || !strings.Contains(err.Error(), "outlook_client_id") {
		t.Errorf("no app at Microsoft: %v", err)
	}
	settings.OutlookClientId, settings.ProfileFolder = "our-own-app", "/srv/"+strings.Repeat("long/", 20)
	if err := settings.addMailboxes([]byte(testMailboxesFile)); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a profile whose socket `ur` can't make: %v", err)
	}
}

// With no file, or no mailboxes, there is nothing to serve, and status says which.
func TestOffIsSaid(t *testing.T) {
	const file = "socket: /srv/check/s\nnetwork_domain: check.ur.example\n"
	settings, off, err := Load()
	if settings != nil || !strings.Contains(off, model.MailAuthFileName) || err != nil {
		t.Fatalf("with no file: %v, off %q, %v", settings, off, err)
	}
	defer server.Config.PushSimpleResource(model.MailAuthFileName, []byte(file+"network_domian: private\n"))()
	if settings, _, err := Load(); settings != nil || err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("a file that doesn't read: %v, %v", settings, err)
	}
	_, settings = newTestMail(t)
	for _, test := range []struct {
		off  string
		err  error
		want string
	}{{"vault has no " + monitor.MailAuthMailboxesFileName, nil, "is off: vault has no"}, {"", errPrivate, "can't run: "}, {"", nil, "not signed in"}} {
		out := &bytes.Buffer{}
		if err := settings.WriteStatus(out, test.off, test.err); err != nil || !strings.Contains(out.String(), test.want) || strings.Contains(out.String(), "private-box") {
			t.Errorf("status with %q, %v: %q, %v", test.off, test.err, out, err)
		}
	}
}
