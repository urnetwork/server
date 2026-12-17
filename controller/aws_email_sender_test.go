// The account mail sender follows the vault's email_sender.yml on every send:
// writing the file switches the From (and Reply-To) of the next email without a
// restart, removing it switches back, and a file that is not valid leaves
// email.yml's sender in place. The SES calls go to a local stand-in endpoint.
package controller

import (
	"encoding/base64"
	"net/mail"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const (
	accountEmailSenderTestConfigSender = "Synthetic Config <config-sender@synthetic.example>"
	accountEmailSenderTestVaultSender  = "Synthetic Vault <vault-sender@synthetic.example>"

	accountEmailSenderTestSendEmailResponse = `<SendEmailResponse xmlns="http://ses.amazonaws.com/doc/2010-12-01/">
  <SendEmailResult>
    <MessageId>synthetic-message-id</MessageId>
  </SendEmailResult>
  <ResponseMetadata>
    <RequestId>synthetic-request-id</RequestId>
  </ResponseMetadata>
</SendEmailResponse>`
	accountEmailSenderTestSendRawEmailResponse = `<SendRawEmailResponse xmlns="http://ses.amazonaws.com/doc/2010-12-01/">
  <SendRawEmailResult>
    <MessageId>synthetic-message-id</MessageId>
  </SendRawEmailResult>
  <ResponseMetadata>
    <RequestId>synthetic-request-id</RequestId>
  </ResponseMetadata>
</SendRawEmailResponse>`
)

// email.yml as config, for one test: the process reads the real file once, so
// the test stands in for it.
func withAccountEmailSenderTestConfig(t *testing.T, config *EmailConfig) {
	t.Helper()
	previous := EnvEmailConfig
	EnvEmailConfig = func() *EmailConfig {
		return config
	}
	t.Cleanup(func() {
		EnvEmailConfig = previous
	})
}

// The vault's email_sender.yml, until the returned func or the test's end.
func pushAccountEmailSenderTestVault(t *testing.T, yaml string) func() {
	t.Helper()
	pop := server.Vault.PushSimpleResource(accountEmailSenderVaultResourceName, []byte(yaml))
	t.Cleanup(pop)
	return pop
}

// Use the email configuration installed by withAccountEmailSenderTestConfig.
// The general AWS endpoint fixture supplies its own fixed sender for tests
// that exercise timeouts without configuring email.
func (self *awsEndpointFixture) accountEmailSender() *AWSMessageSender {
	sender := self.sender(5 * time.Second)
	sender.emailConfig = EnvEmailConfig()
	return sender
}

// Sends the verify code email and returns the SES call's form.
func accountEmailSenderTestSend(t *testing.T, endpoint *awsEndpointFixture, sendOpts ...any) url.Values {
	t.Helper()
	sender := endpoint.accountEmailSender()
	err := sendWithGuard(t, func() error {
		return sender.SendAccountMessageTemplate("recipient@synthetic.example", &AuthVerifyTemplate{VerifyCode: "SYNTHETIC1"}, sendOpts...)
	})
	if err != nil {
		t.Fatalf("send error = %v, want none", err)
	}
	request := endpoint.receivedRequest()
	if request == nil {
		t.Fatal("the endpoint saw no SES call")
	}
	if err := request.ParseForm(); err != nil {
		t.Fatal(err)
	}
	if request.PostForm.Get("Action") != "SendEmail" {
		t.Fatalf("SES call = %v, want SendEmail", request.PostForm)
	}
	return request.PostForm
}

// Writing the vault file switches the next send's From and Reply-To, and
// removing it switches them back, with no restart in between: email.yml was
// read once, and the vault file is read on every send.
func TestAccountEmailSenderFollowsTheVaultFileOnEverySend(t *testing.T) {
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendEmailResponse)

	form := accountEmailSenderTestSend(t, endpoint)
	if form.Get("Source") != accountEmailSenderTestConfigSender || form.Get("ReplyToAddresses.member.1") != "" {
		t.Fatalf("without the vault file: Source %q, Reply-To %q; want email.yml's sender and no reply-to", form.Get("Source"), form.Get("ReplyToAddresses.member.1"))
	}

	pop := pushAccountEmailSenderTestVault(t, "company_sender_email: \""+accountEmailSenderTestVaultSender+"\"\nreply_to_email: replies@synthetic.example\n")
	form = accountEmailSenderTestSend(t, endpoint)
	if form.Get("Source") != accountEmailSenderTestVaultSender || form.Get("ReplyToAddresses.member.1") != "replies@synthetic.example" {
		t.Fatalf("with the vault file: Source %q, Reply-To %q; want the vault's", form.Get("Source"), form.Get("ReplyToAddresses.member.1"))
	}

	pop()
	form = accountEmailSenderTestSend(t, endpoint)
	if form.Get("Source") != accountEmailSenderTestConfigSender || form.Get("ReplyToAddresses.member.1") != "" {
		t.Fatalf("after the vault file is gone: Source %q, Reply-To %q; want email.yml's again", form.Get("Source"), form.Get("ReplyToAddresses.member.1"))
	}
}

// A sender a caller names for one email still wins over the vault file.
func TestAccountEmailSenderOptionWinsOverTheVaultFile(t *testing.T) {
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	pushAccountEmailSenderTestVault(t, "company_sender_email: \""+accountEmailSenderTestVaultSender+"\"\n")
	endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendEmailResponse)

	form := accountEmailSenderTestSend(t, endpoint, SenderEmail("explicit@synthetic.example"))
	if form.Get("Source") != "explicit@synthetic.example" {
		t.Fatalf("Source = %q, want the caller's sender", form.Get("Source"))
	}
}

// An email with files (SendRawEmail) is sent from the vault's sender too, in
// the envelope and the From header; a template's own reply-to still wins over
// the vault's.
func TestAccountEmailSenderAppliesToRawEmail(t *testing.T) {
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	pushAccountEmailSenderTestVault(t, "company_sender_email: \""+accountEmailSenderTestVaultSender+"\"\nreply_to_email: replies@synthetic.example\n")
	endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendRawEmailResponse)
	sender := endpoint.accountEmailSender()

	order, codes := giftEmailTestOrder("en", model.GiftDeliveryThem, 1, "Sam", true)
	err := sendWithGuard(t, func() error {
		return sender.SendAccountMessageTemplate("friend@example.invalid", giftFriendTestTemplate(order, codes, 0))
	})
	if err != nil {
		t.Fatalf("send error = %v", err)
	}
	request := endpoint.receivedRequest()
	if request == nil || request.ParseForm() != nil {
		t.Fatal("the endpoint saw no SES call")
	}
	form := request.PostForm
	if form.Get("Action") != "SendRawEmail" || form.Get("Source") != accountEmailSenderTestVaultSender {
		t.Fatalf("SES call %s from %q, want SendRawEmail from the vault's sender", form.Get("Action"), form.Get("Source"))
	}
	raw, err := base64.StdEncoding.DecodeString(form.Get("RawMessage.Data"))
	if err != nil {
		t.Fatal(err)
	}
	message, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	from, err := mail.ParseAddress(message.Header.Get("From"))
	if err != nil || from.Address != "vault-sender@synthetic.example" {
		t.Fatalf("From = %q (%v), want the vault's sender", message.Header.Get("From"), err)
	}
	if message.Header.Get("Reply-To") != "giver@example.invalid" {
		t.Fatalf("Reply-To = %q, want the template's", message.Header.Get("Reply-To"))
	}
}

// What a vault file holds decides the sender and reply-to; a file that does
// not parse, or a key that is not one email address on one line, falls back
// to email.yml's value for that key.
func TestAccountEmailSenderVaultFileValues(t *testing.T) {
	config := &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender, ReplyToEmail: "config-replies@synthetic.example"}
	for _, test := range []struct {
		name        string
		yaml        string
		wantSender  string
		wantReplyTo string
	}{
		{"no file", "", accountEmailSenderTestConfigSender, "config-replies@synthetic.example"},
		{"both keys", "company_sender_email: vault-sender@synthetic.example\nreply_to_email: vault-replies@synthetic.example\n", "vault-sender@synthetic.example", "vault-replies@synthetic.example"},
		{"a display name", "company_sender_email: \"" + accountEmailSenderTestVaultSender + "\"\n", accountEmailSenderTestVaultSender, "config-replies@synthetic.example"},
		{"only a reply-to", "reply_to_email: vault-replies@synthetic.example\n", accountEmailSenderTestConfigSender, "vault-replies@synthetic.example"},
		{"empty keys", "company_sender_email: \"\"\nreply_to_email: \"  \"\n", accountEmailSenderTestConfigSender, "config-replies@synthetic.example"},
		{"other keys only", "configuration_set: synthetic\n", accountEmailSenderTestConfigSender, "config-replies@synthetic.example"},
		{"does not parse", "company_sender_email: [vault-sender@synthetic.example\n", accountEmailSenderTestConfigSender, "config-replies@synthetic.example"},
		{"not an address", "company_sender_email: not an address\n", accountEmailSenderTestConfigSender, "config-replies@synthetic.example"},
		{"two addresses", "company_sender_email: a@synthetic.example, b@synthetic.example\n", accountEmailSenderTestConfigSender, "config-replies@synthetic.example"},
		{"a second line", "company_sender_email: \"vault-sender@synthetic.example\\r\\nBcc: other@synthetic.example\"\n", accountEmailSenderTestConfigSender, "config-replies@synthetic.example"},
		{"a bad reply-to only", "company_sender_email: vault-sender@synthetic.example\nreply_to_email: not an address\n", "vault-sender@synthetic.example", "config-replies@synthetic.example"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.yaml != "" {
				pushAccountEmailSenderTestVault(t, test.yaml)
			}
			sender, replyTo := accountEmailSender(config)
			if sender != test.wantSender || replyTo != test.wantReplyTo {
				t.Fatalf("sender %q, reply-to %q; want %q, %q", sender, replyTo, test.wantSender, test.wantReplyTo)
			}
		})
	}
}
