package controller

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The account mail sender can be switched without a restart. email.yml is
// config: each process reads it once, so a new sender there takes a config
// release and a restart of every service that sends. The vault's
// email_sender.yml is read on every send instead, so a sender written there
// reaches the running services as soon as the file is delivered to the hosts.
// It exists for the switch of account mail from one sending domain to another
// that the operators keep ready (xops CLOUDFLARE.md, the mail switch):
//
//	company_sender_email: "URnetwork <support@example.com>"
//	reply_to_email: "support@example.com"
//
// Both keys are optional. A key that is missing or empty keeps email.yml's
// value; without the file, email.yml's values hold. A file that does not
// parse, or a key that is not one email address, is reported and ignored, so a
// bad edit falls back to email.yml rather than stopping account mail. Every
// domain a sender may name must be a verified identity in SES.
const accountEmailSenderVaultResourceName = "email_sender.yml"

// A bad email_sender.yml is reported at most once in this interval: the file
// is read on every send.
const accountEmailSenderReportInterval = 10 * time.Minute

type accountEmailSenderYaml struct {
	CompanySenderEmail string `yaml:"company_sender_email"`
	ReplyToEmail       string `yaml:"reply_to_email"`
}

// The sender and reply-to of the next account email: the vault's
// email_sender.yml where it names them, else email.yml's. An empty reply-to
// means replies go to the sender.
func accountEmailSender(config *EmailConfig) (sender string, replyTo string) {
	sender = strings.TrimSpace(config.CompanySenderEmail)
	replyTo = strings.TrimSpace(config.ReplyToEmail)
	defer func() {
		noteAccountEmailSender(sender, replyTo)
	}()

	resource, err := server.Vault.SimpleResource(accountEmailSenderVaultResourceName)
	if err != nil {
		// not configured
		return
	}
	var vault accountEmailSenderYaml
	if err := resource.UnmarshalYamlE(&vault); err != nil {
		reportAccountEmailSenderVault(err)
		return
	}
	if value := strings.TrimSpace(vault.CompanySenderEmail); value != "" {
		if err := checkAccountEmailAddress(value); err != nil {
			reportAccountEmailSenderVault(fmt.Errorf("company_sender_email: %w", err))
		} else {
			sender = value
		}
	}
	if value := strings.TrimSpace(vault.ReplyToEmail); value != "" {
		if err := checkAccountEmailAddress(value); err != nil {
			reportAccountEmailSenderVault(fmt.Errorf("reply_to_email: %w", err))
		} else {
			replyTo = value
		}
	}
	return
}

// One email address, with or without a display name.
func checkAccountEmailAddress(value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return errors.New("not one line")
	}
	addresses, err := mail.ParseAddressList(value)
	if err != nil {
		return errors.New("not an email address")
	}
	if len(addresses) != 1 {
		return errors.New("not one email address")
	}
	return nil
}

var accountEmailSenderLastReport atomic.Int64

func reportAccountEmailSenderVault(err error) {
	now := time.Now().UnixNano()
	last := accountEmailSenderLastReport.Load()
	if now-last < int64(accountEmailSenderReportInterval) || !accountEmailSenderLastReport.CompareAndSwap(last, now) {
		return
	}
	glog.Warningf("[email]the vault's %s is ignored where it is invalid: %s\n", accountEmailSenderVaultResourceName, err)
}

// The sender and reply-to this process last sent with, so a switch shows in
// the log once, when it takes effect.
var accountEmailSenderNoted = struct {
	lock    sync.Mutex
	sender  string
	replyTo string
	noted   bool
}{}

func noteAccountEmailSender(sender string, replyTo string) {
	accountEmailSenderNoted.lock.Lock()
	defer accountEmailSenderNoted.lock.Unlock()
	if accountEmailSenderNoted.noted && accountEmailSenderNoted.sender == sender && accountEmailSenderNoted.replyTo == replyTo {
		return
	}
	accountEmailSenderNoted.noted = true
	accountEmailSenderNoted.sender = sender
	accountEmailSenderNoted.replyTo = replyTo
	if replyTo == "" {
		replyTo = "(the sender)"
	}
	glog.Infof("[email]account email is sent as %s, replies to %s\n", sender, replyTo)
}
