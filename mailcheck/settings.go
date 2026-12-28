// Package mailcheck is the operator's side of the daily check that Gmail, Outlook.com and Yahoo take and authenticate
// URnetwork's mail (DESIGN §15.9.1's canary; QD-2238): the far end of the site monitor's private socket, which
// server/cli/mailcheck runs beside the monitor, as the same user.
//
//	send   once per UTC day, sending address and provider, from URnetwork's own test network through the installed
//	       `ur`, so by the way of anybody's mail: the daemon, the outbox, the proof and smtpedge (sender.go). The
//	       journal is written before the send (journal.go)
//	name   the edge would dial from the address with the fewest connections, so the program names each message's address
//	       at smtpedge's Redis, and believes a result only once the edge took that address (model.NameSmtpTestSendingAddress)
//	read   over IMAP with TLS, in the inbox and the spam folder alone, only a message whose Message-ID was sent, only
//	       its Message-ID and Authentication-Results; the topmost result, which is the provider's (mailbox.go)
//	clear  the program's own messages leave the test mailboxes after 7 days
//
// The monitor asks each minute until a day is complete. An answer takes no time: the work is done in the background and
// a delivery reads pending meanwhile (checker.go).
//
// The mail comes from the network's ordinary address alone. `ur` writes from a category's address only when a person
// asks, so categories are not in this check: whoever runs it sends one such message by hand (OWNER-STEPS), and
// sidecare2e's user_mail_category_parity_test.go holds both kinds to the same servers, signature and alignment.
//
// An address, a header, a password and a token go to no log, no error and no answer but the field itself. The secrets
// are in the vault's mail_auth_mailboxes.yml and, for Outlook.com, in the program's own private folder.
package mailcheck

import (
	"bytes"
	"crypto/tls"
	"errors"
	"net/mail"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/monitor"
)

// The monitor's codes of the providers.
const (
	Gmail   = "gmail"
	Outlook = "outlook"
	Yahoo   = "yahoo"
)

// In the monitor's order.
func Providers() []string {
	return []string{Gmail, Outlook, Yahoo}
}

// A provider's name as a person reads it.
func ProviderName(provider string) string {
	return map[string]string{Gmail: "Gmail", Outlook: "Outlook.com", Yahoo: "Yahoo"}[provider]
}

// The vault's mail_auth_mailboxes.yml.
type mailboxesFile struct {
	// The test network's own address, which the mail comes from.
	Network struct {
		Address string `yaml:"address"`
	} `yaml:"network"`
	Gmail   mailboxEntry `yaml:"gmail"`
	Outlook mailboxEntry `yaml:"outlook"`
	Yahoo   mailboxEntry `yaml:"yahoo"`
}

// One test mailbox. Outlook.com takes no app password: `mailcheck login outlook` signs in once.
type mailboxEntry struct {
	Address     string `yaml:"address"`
	AppPassword string `yaml:"app_password"`
}

// Everything the program runs on. Load fills it; a test sets its own.
type Settings struct {
	// The monitor's settings: the socket, the pins, the sending addresses.
	Bridge *monitor.DnsCanarySettings

	// Private folders: the journal and the Outlook.com sign-in, and the profile of `ur`.
	StateFolder   string
	ProfileFolder string
	UrPath        string

	// Where the mail comes from: the test network's address.
	Address string
	// By provider.
	Mailboxes map[string]*Mailbox

	OutlookClientId  string
	OutlookDeviceUrl string
	OutlookTokenUrl  string

	// The longest one send, one look into a mailbox and one sign-in at Microsoft may take.
	SendTimeout    time.Duration
	MailboxTimeout time.Duration
	TokenTimeout   time.Duration
	// The least time between two looks into the mailboxes, and before the same mail is asked for again that `ur` did not
	// send.
	ReadInterval time.Duration
	SendInterval time.Duration
	// How long a test message stays in its mailbox, and how long the journal keeps one that can't be deleted.
	KeepTimeout   time.Duration
	ForgetTimeout time.Duration

	// The certificates the mailboxes' servers are held to: the system's where nil.
	Tls *tls.Config
}

// One provider's test mailbox.
type Mailbox struct {
	// host:port of IMAP over TLS.
	Server string
	// The names of the spam folder and the trash where the server marks none (RFC 6154).
	SpamFolder  string
	TrashFolder string

	Address     string
	AppPassword string
}

// The settings before any file: the providers' public servers.
func DefaultSettings() *Settings {
	return &Settings{
		UrPath: "/usr/local/bin/ur",
		Mailboxes: map[string]*Mailbox{
			Gmail:   {Server: "imap.gmail.com:993", SpamFolder: "[Gmail]/Spam", TrashFolder: "[Gmail]/Trash"},
			Outlook: {Server: "outlook.office365.com:993", SpamFolder: "Junk", TrashFolder: "Deleted"},
			Yahoo:   {Server: "imap.mail.yahoo.com:993", SpamFolder: "Bulk", TrashFolder: "Trash"},
		},
		OutlookDeviceUrl: "https://login.microsoftonline.com/consumers/oauth2/v2.0/devicecode",
		OutlookTokenUrl:  "https://login.microsoftonline.com/consumers/oauth2/v2.0/token",
		SendTimeout:      2 * time.Minute,
		MailboxTimeout:   time.Minute,
		TokenTimeout:     30 * time.Second,
		ReadInterval:     20 * time.Second,
		SendInterval:     5 * time.Minute,
		KeepTimeout:      7 * 24 * time.Hour,
		ForgetTimeout:    60 * 24 * time.Hour,
	}
}

// The settings of config's mail_auth.yml and the vault's mail_auth_mailboxes.yml. off says why there is nothing to do.
// An error names the setting that is missing or wrong, never its value; the settings come with it as far as they read,
// for `mailcheck login`, `mailcheck ur` and `mailcheck status`.
func Load() (settings *Settings, off string, err error) {
	bridge, program, off, err := monitor.LoadMailAuthBridge()
	if program == nil {
		return nil, off, err
	}
	settings = DefaultSettings()
	settings.Bridge = bridge
	folder := filepath.Dir(bridge.MailAuth.Socket)
	settings.StateFolder, settings.ProfileFolder = filepath.Join(folder, "state"), filepath.Join(folder, "ur")
	for _, value := range []struct {
		to   *string
		from string
	}{
		{&settings.StateFolder, program.State}, {&settings.ProfileFolder, program.Profile}, {&settings.UrPath, program.Ur},
		{&settings.Mailboxes[Gmail].Server, program.GmailServer}, {&settings.Mailboxes[Outlook].Server, program.OutlookServer},
		{&settings.Mailboxes[Yahoo].Server, program.YahooServer}, {&settings.OutlookClientId, program.OutlookClientId},
		{&settings.OutlookDeviceUrl, program.OutlookDeviceUrl}, {&settings.OutlookTokenUrl, program.OutlookTokenUrl},
	} {
		if value.from != "" {
			*value.to = value.from
		}
	}
	if err != nil || off != "" {
		return settings, off, err
	}
	resource, err := server.Vault.SimpleResource(monitor.MailAuthMailboxesFileName)
	if err != nil {
		return settings, "", errors.New(monitor.MailAuthMailboxesFileName + " is not in the vault")
	}
	data, err := resource.BytesE()
	if err != nil {
		return settings, "", errors.New(monitor.MailAuthMailboxesFileName + " does not read")
	}
	return settings, "", settings.addMailboxes(data)
}

// The mailboxes and the senders in data, the vault file's content.
func (self *Settings) addMailboxes(data []byte) error {
	file := &mailboxesFile{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if decoder.Decode(file) != nil {
		return errors.New(monitor.MailAuthMailboxesFileName + " does not read: a name in it is misspelled or its form is wrong")
	}
	missing := func(what string) error {
		return errors.New(monitor.MailAuthMailboxesFileName + ": " + what)
	}
	self.Address = strings.ToLower(file.Network.Address)
	if !isAddress(self.Address) {
		return missing("network's address is missing or is no mail address")
	}
	if _, domain, _ := strings.Cut(self.Address, "@"); domain != self.Bridge.MailAuth.NetworkDomain {
		return missing("network's address is not at mail_auth.yml's network_domain")
	}
	for provider, entry := range map[string]mailboxEntry{Gmail: file.Gmail, Outlook: file.Outlook, Yahoo: file.Yahoo} {
		if !isAddress(entry.Address) {
			return missing(provider + "'s address is missing or is no mail address")
		}
		mailbox := self.Mailboxes[provider]
		mailbox.Address = entry.Address
		// both providers show the password in groups with spaces between
		mailbox.AppPassword = strings.Join(strings.Fields(entry.AppPassword), "")
		if provider != Outlook && mailbox.AppPassword == "" {
			return missing(provider + "'s app_password is missing")
		}
	}
	for name, path := range map[string]string{"state": self.StateFolder, "profile": self.ProfileFolder, "ur": self.UrPath} {
		if !filepath.IsAbs(path) {
			return errors.New("mail_auth.yml: program's " + name + " is not a full path")
		}
	}
	if urSocketPathMaxByteCount < len(urSocketPath(self.ProfileFolder)) {
		return errors.New("mail_auth.yml: program's profile is too long a path for the socket of `ur` in it")
	}
	if self.OutlookClientId == "" {
		return errors.New("mail_auth.yml: program's outlook_client_id is missing")
	}
	return nil
}

// Whether text is one bare mail address.
func isAddress(text string) bool {
	parsed, err := mail.ParseAddress(text)
	return err == nil && parsed.Address == text && parsed.Name == "" && !strings.ContainsAny(text, " \t\r\n\"<>")
}
