// Where the daily check of sent mail is configured: config/<env>/mail_auth.yml, one file that the site's monitor, the
// operator's program (server/cli/mailcheck) and smtpedge read, so no copy can drift. It holds no secret and no mail
// address. The mailboxes, their app passwords and the test network's own addresses are in the vault's
// mail_auth_mailboxes.yml, which cli/mailcheck alone reads: the monitor sees only that the file is there.
//
// With no mail_auth.yml, or no mailboxes in the vault, the check is off. The site's monitor then says so once in its
// log and reports the check configured off at each run (configuredOff), which is no incident and never reads as fine.
// A file that is there and doesn't hold warns as a check that can't be made does.
package monitor

import (
	"bytes"
	"errors"
	"io"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/dnshost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/dnsservice"
)

// The vault's file with the test mailboxes and the test network's addresses. Its content is cli/mailcheck's.
const MailAuthMailboxesFileName = "mail_auth_mailboxes.yml"

// The names each provider signs its results with, where the file gives none. A pin covers the names under it: Yahoo's
// are its hosts', which change. Outlook.com writes no name in Authentication-Results (mailAuthProviderField).
const (
	mailAuthGmailService   = "mx.google.com"
	mailAuthOutlookService = "mx.microsoft.com"
	mailAuthYahooService   = "yahoo.com"
)

// What cli/mailcheck alone takes from mail_auth.yml. Each has a default there.
type MailAuthProgramSettings struct {
	// Private folders of the operator's: the journal and the Outlook.com sign-in, and the test network's own profile of
	// `ur`. Beside the socket's folder by default.
	State   string `yaml:"state"`
	Profile string `yaml:"profile"`
	// The installed `ur`.
	Ur string `yaml:"ur"`
	// host:port of each provider's IMAP over TLS.
	GmailServer   string `yaml:"gmail_server"`
	OutlookServer string `yaml:"outlook_server"`
	YahooServer   string `yaml:"yahoo_server"`
	// The operator's own app at Microsoft, a public client that allows device codes; no secret belongs to it.
	OutlookClientId  string `yaml:"outlook_client_id"`
	OutlookDeviceUrl string `yaml:"outlook_device_url"`
	OutlookTokenUrl  string `yaml:"outlook_token_url"`
}

// mail_auth.yml.
type mailAuthFile struct {
	MailAuthSettings `yaml:",inline"`
	Program          MailAuthProgramSettings `yaml:"program"`
}

var errMailAuthFile = errors.New(model.MailAuthFileName + " does not read: a name in it is misspelled or its form is wrong")

// The file's content, or why the check is off. A file that doesn't read gives an error and never its content.
func loadMailAuthFile() (file *mailAuthFile, off string, err error) {
	resource, err := server.Config.SimpleResource(model.MailAuthFileName)
	if err != nil {
		return nil, "config has no " + model.MailAuthFileName, nil
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, "", errMailAuthFile
	}
	file = &mailAuthFile{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(file); err != nil && !errors.Is(err, io.EOF) {
		return nil, "", errMailAuthFile
	}
	for _, service := range []struct {
		pin   *string
		value string
	}{{&file.Gmail, mailAuthGmailService}, {&file.Outlook, mailAuthOutlookService}, {&file.Yahoo, mailAuthYahooService}} {
		if *service.pin == "" {
			*service.pin = service.value
		}
	}
	if _, err := server.Vault.SimpleResource(MailAuthMailboxesFileName); err != nil {
		return file, "vault has no " + MailAuthMailboxesFileName + ", so no test mailboxes are set", nil
	}
	return file, "", nil
}

// Puts mail_auth.yml into the site's canary settings: the check's, why it is off, or settings that don't hold, which
// warn.
func (self *DnsCanarySettings) loadMailAuth() {
	if self.Source != dnsservice.DnsCanarySourceSite {
		return
	}
	file, off, err := loadMailAuthFile()
	switch {
	case err != nil:
		self.MailAuth = &MailAuthSettings{}
	case off != "":
		self.MailAuthOff = off
	default:
		self.MailAuth = &file.MailAuthSettings
	}
}

// What cli/mailcheck serves the monitor with: the same file, the same host inventory and the same limits. off says why
// there is nothing to serve, with whatever the file holds already. An error is a constant text that names the setting.
func LoadMailAuthBridge() (settings *DnsCanarySettings, program *MailAuthProgramSettings, off string, err error) {
	file, off, err := loadMailAuthFile()
	if err != nil {
		return nil, nil, "", err
	}
	if file == nil {
		return nil, nil, off, nil
	}
	settings = DefaultDnsCanarySettings()
	settings.MailAuth = &file.MailAuthSettings
	if settings.Dns, err = dnshost.LoadHostDnsSettings(); err != nil {
		return nil, nil, "", errors.New(dnshost.HostDnsFileName + " does not read")
	}
	if fault := settings.MailAuth.fault(settings); fault != "" {
		return settings, &file.Program, off, errors.New(fault)
	}
	return settings, &file.Program, off, nil
}
