package controller

// Every account email has a stream, every SES call carries it as Feedback-ID
// identifiers, and an email a recipient can stop goes only with a working
// RFC 8058 one-click unsubscribe: both headers and the footer link, minted for
// its recipient and stream. Transactional mail never carries one. The SES calls
// go to a local stand-in endpoint.

import (
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The templates a recipient can stop, and their streams. Pinned: making a
// security code or notice unsubscribable fails here, and so does adding an
// unsubscribable stream without saying so.
var accountEmailUnsubscribableTestTemplates = map[string]EmailUnsubscribeStream{
	"gift_ending":                 EmailUnsubscribeStreamProductUpdates,
	"subscription_epoch_earnings": EmailUnsubscribeStreamEpochEarnings,
}

// The templates embedded in the binary, by the names their files carry.
func accountEmailTestTemplateNames(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := fs.ReadDir(emailTemplates, emailTemplateDir)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".subject.txt")
		if ok {
			names[name] = true
		}
	}
	if len(names) < 25 {
		t.Fatalf("found only %d templates", len(names))
	}
	return names
}

// Every embedded template has a stream, so none can be sent without one; every
// stream names its template, its class and its SES tag values are values SES
// accepts, and no class reads as a template (Gmail's feedback loop wants each
// identifier in one field only).
func TestEveryEmailTemplateHasAStream(t *testing.T) {
	names := accountEmailTestTemplateNames(t)
	for name := range names {
		stream, err := accountEmailStreamOf(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if stream.feedbackId != name {
			t.Errorf("%s: feedback id %q, want the template's name", name, stream.feedbackId)
		}
		for _, tag := range stream.feedbackIdTags() {
			if !sesMessageTagValuePattern.MatchString(tag[1]) {
				t.Errorf("%s: tag %s value %q is not one SES accepts", name, tag[0], tag[1])
			}
		}
		if names[string(stream.class)] {
			t.Errorf("%s: class %q is also a template's name", name, stream.class)
		}
	}
	for name := range accountEmailStreams {
		if !names[name] {
			t.Errorf("stream for %s, which has no template", name)
		}
	}
	if _, err := accountEmailStreamOf("no_such_template"); err == nil {
		t.Fatal("a template with no stream has one")
	}
}

// Sign-in and other codes, password and security notices, and every other
// transactional email cannot be unsubscribed from: only the pinned marketing
// and subscribed templates can.
func TestOnlyMarketingAndSubscribedEmailsCanBeUnsubscribed(t *testing.T) {
	for name, stream := range accountEmailStreams {
		want := accountEmailUnsubscribableTestTemplates[name]
		if stream.unsubscribe != want {
			t.Errorf("%s: unsubscribe stream %q, want %q", name, stream.unsubscribe, want)
		}
		if stream.class == accountEmailClassSecurity && stream.unsubscribe != "" {
			t.Errorf("%s: a security email can be unsubscribed from", name)
		}
	}
	for _, name := range []string{"auth_verify", "auth_password_reset", "auth_password_set", "auth_email_change_code", "account_wallet_disconnect_code", "security_sign_in_changed", "security_payout_wallet_changed", "security_api_key_changed"} {
		if stream := accountEmailStreams[name]; stream.class != accountEmailClassSecurity {
			t.Errorf("%s: class %q, want security", name, stream.class)
		}
	}
}

// Access changes, spending and retention warnings, and abuse actions are
// transactional. Their feedback tags keep the three kinds of notices apart.
func TestNetworkNoticesUseTransactionalStreams(t *testing.T) {
	want := map[string]accountEmailClass{
		"security_auth_key_changed":          accountEmailClassSecurity,
		"security_network_authority_changed": accountEmailClassSecurity,
		"security_recovery_code_used":        accountEmailClassSecurity,
		"indexer_restarted":                  accountEmailClassSecurity,
		"compute_notice":                     accountEmailClassBilling,
		"storage_grace_warning":              accountEmailClassBilling,
		"storage_plan_end":                   accountEmailClassBilling,
		"team_seat_wait":                     accountEmailClassBilling,
		"team_seat_ready":                    accountEmailClassBilling,
		"team_store_renewal":                 accountEmailClassBilling,
		"team_plan_ended":                    accountEmailClassBilling,
		"abuse_action_notice":                accountEmailClassNotice,
		"network_name_notice":                accountEmailClassSecurity,
	}
	for name, class := range want {
		stream, err := accountEmailStreamOf(name)
		if err != nil {
			t.Error(err)
			continue
		}
		if stream.class != class || stream.unsubscribe != "" {
			t.Errorf("%s: class %q, unsubscribe %q, want transactional %q", name, stream.class, stream.unsubscribe, class)
		}
	}
}

// The parts of one raw SES message.
type accountEmailTestRawMessage struct {
	header   mail.Header
	bodyText string
	bodyHtml string
}

// Decodes the raw message of a SendRawEmail call, both body parts included.
func accountEmailTestReadRaw(t testing.TB, form url.Values) *accountEmailTestRawMessage {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(form.Get("RawMessage.Data"))
	if err != nil {
		t.Fatal(err)
	}
	message, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	out := &accountEmailTestRawMessage{header: message.Header}
	mediaType, params, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("Content-Type %q (%v), want multipart/alternative", message.Header.Get("Content-Type"), err)
	}
	reader := multipart.NewReader(message.Body, params["boundary"])
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(quotedprintable.NewReader(part))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.HasPrefix(part.Header.Get("Content-Type"), "text/plain"):
			out.bodyText = string(content)
		case strings.HasPrefix(part.Header.Get("Content-Type"), "text/html"):
			out.bodyHtml = string(content)
		}
	}
	return out
}

// The SES call the endpoint saw, parsed.
func accountEmailTestCall(t testing.TB, endpoint *awsEndpointFixture) url.Values {
	t.Helper()
	request := endpoint.receivedRequest()
	if request == nil {
		t.Fatal("the endpoint saw no SES call")
	}
	if err := request.ParseForm(); err != nil {
		t.Fatal(err)
	}
	return request.PostForm
}

// The SES message tags of a call, by name.
func accountEmailTestTags(form url.Values) map[string]string {
	tags := map[string]string{}
	for i := 1; ; i += 1 {
		name := form.Get("Tags.member." + strconv.Itoa(i) + ".Name")
		if name == "" {
			return tags
		}
		tags[name] = form.Get("Tags.member." + strconv.Itoa(i) + ".Value")
	}
}

var accountEmailTestUnsubscribeUrlPattern = regexp.MustCompile(`^<(https://api\.` + regexp.QuoteMeta(emailUnsubscribeTestDomain) + `/email/unsubscribe/[A-Za-z0-9_-]+)>$`)

// The root cause: a marketing email (the gift-ending offer) and a subscribed
// one (the epoch earnings email) went out through SES SendEmail, which writes
// no List-Unsubscribe header, so Gmail offered no one-click unsubscribe and a
// recipient who wanted out could only report spam. Each now goes as raw MIME
// with List-Unsubscribe (one https link) and
// List-Unsubscribe-Post: List-Unsubscribe=One-Click, in that order, and the
// footer of both bodies carries the same link.
func TestMarketingAndSubscribedEmailsCarryOneClickUnsubscribe(t *testing.T) {
	t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	networkId := server.NewId()
	for _, template := range []Template{
		&GiftEndingTemplate{EndTime: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), Lang: "en"},
		&EpochEarningsTemplate{Epoch: 9, Points: 12.5, ShareBps: 10, Rank: 3, Total: 40, EpochEnd: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(template.Name(), func(t *testing.T) {
			endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendRawEmailResponse)
			sender := emailUnsubscribeTestSender(endpoint, &emailUnsubscribeTestGate{allow: true})
			err := sendWithGuard(t, func() error {
				return sender.SendAccountMessageTemplate("reader@synthetic.example", template, AccountEmailNetwork(networkId))
			})
			if err != nil {
				t.Fatalf("send error = %v", err)
			}
			form := accountEmailTestCall(t, endpoint)
			if form.Get("Action") != "SendRawEmail" {
				t.Fatalf("SES call %s, want SendRawEmail: SendEmail cannot carry List-Unsubscribe", form.Get("Action"))
			}
			message := accountEmailTestReadRaw(t, form)
			match := accountEmailTestUnsubscribeUrlPattern.FindStringSubmatch(message.header.Get("List-Unsubscribe"))
			if match == nil {
				t.Fatalf("List-Unsubscribe = %q, want one https link to the unsubscribe endpoint", message.header.Get("List-Unsubscribe"))
			}
			if post := message.header.Get("List-Unsubscribe-Post"); post != "List-Unsubscribe=One-Click" {
				t.Fatalf("List-Unsubscribe-Post = %q, want List-Unsubscribe=One-Click", post)
			}
			raw, _ := base64.StdEncoding.DecodeString(form.Get("RawMessage.Data"))
			if unsubscribe, post := strings.Index(string(raw), "\r\nList-Unsubscribe:"), strings.Index(string(raw), "\r\nList-Unsubscribe-Post:"); unsubscribe < 0 || post < unsubscribe {
				t.Fatal("List-Unsubscribe-Post does not follow List-Unsubscribe")
			}
			link := match[1]
			if !strings.Contains(message.bodyText, link) {
				t.Errorf("the text footer lacks the unsubscribe link:\n%s", message.bodyText)
			}
			if !strings.Contains(message.bodyHtml, `href="`+link+`"`) {
				t.Errorf("the html footer lacks the unsubscribe link")
			}
		})
	}
}

// The link is minted for the recipient and the stream: its token names the
// stream and the network, and verifies only for the address the email went to.
func TestOneClickUnsubscribeLinkNamesItsRecipientAndStream(t *testing.T) {
	t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	networkId := server.NewId()
	endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendRawEmailResponse)
	gate := &emailUnsubscribeTestGate{allow: true}
	sender := emailUnsubscribeTestSender(endpoint, gate)
	err := sendWithGuard(t, func() error {
		return sender.SendAccountMessageTemplate("Reader@Synthetic.example", &EpochEarningsTemplate{Epoch: 9, Points: 1, EpochEnd: time.Now()}, AccountEmailNetwork(networkId))
	})
	if err != nil {
		t.Fatalf("send error = %v", err)
	}
	if len(gate.checks) != 1 || gate.checks[0].stream != EmailUnsubscribeStreamEpochEarnings || gate.checks[0].networkId != networkId || gate.checks[0].userAuth != "reader@synthetic.example" {
		t.Fatalf("gate checks %+v, want one for the stream, the network and the normalized recipient", gate.checks)
	}
	message := accountEmailTestReadRaw(t, accountEmailTestCall(t, endpoint))
	match := accountEmailTestUnsubscribeUrlPattern.FindStringSubmatch(message.header.Get("List-Unsubscribe"))
	if match == nil {
		t.Fatalf("List-Unsubscribe = %q", message.header.Get("List-Unsubscribe"))
	}
	token := strings.TrimPrefix(match[1], "https://api."+emailUnsubscribeTestDomain+emailUnsubscribePathPrefix)
	if strings.Contains(strings.ToLower(match[1]), "reader") {
		t.Fatal("the link names the address")
	}
	stream, tokenNetworkId, payload, mac, err := parseEmailUnsubscribeToken(token)
	if err != nil || stream != EmailUnsubscribeStreamEpochEarnings || tokenNetworkId != networkId {
		t.Fatalf("token names %q %s (%v), want the epoch earnings stream and the network", stream, tokenNetworkId, err)
	}
	verifyKey := emailUnsubscribeTestVerifyKey(emailUnsubscribeTestKey)
	if !verifyEmailUnsubscribeToken(verifyKey, payload, mac, "reader@synthetic.example") {
		t.Fatal("the token does not verify for its recipient")
	}
	if verifyEmailUnsubscribeToken(verifyKey, payload, mac, "someone-else@synthetic.example") {
		t.Fatal("the token verifies for another address")
	}
}

// Every SES call carries its stream in the ses:feedback-id-a (template) and
// ses:feedback-id-b (class) tags, which SES writes into its Feedback-ID
// header, with no configuration set and with one: a sign-in code (SendEmail),
// a gift with files and the gift-ending offer (SendRawEmail). With a
// configuration set the template tag stays.
func TestEveryAccountEmailCarriesItsFeedbackIdTags(t *testing.T) {
	t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
	networkId := server.NewId()
	for _, configurationSet := range []string{"", "synthetic-set"} {
		withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender, ConfigurationSet: configurationSet})
		for _, sample := range []struct {
			template Template
			response string
			action   string
			class    string
		}{
			{&AuthVerifyTemplate{VerifyCode: "SYNTHETIC1"}, accountEmailSenderTestSendEmailResponse, "SendEmail", "security"},
			{func() Template {
				order, codes := giftEmailTestOrder("en", model.GiftDeliveryThem, 1, "Sam", true)
				return giftFriendTestTemplate(order, codes, 0)
			}(), accountEmailSenderTestSendRawEmailResponse, "SendRawEmail", "billing"},
			{&GiftEndingTemplate{EndTime: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), Lang: "en"}, accountEmailSenderTestSendRawEmailResponse, "SendRawEmail", "marketing"},
		} {
			endpoint := newAwsEndpoint(t, "text/xml", sample.response)
			sender := emailUnsubscribeTestSender(endpoint, &emailUnsubscribeTestGate{allow: true})
			err := sendWithGuard(t, func() error {
				return sender.SendAccountMessageTemplate("reader@synthetic.example", sample.template, AccountEmailNetwork(networkId))
			})
			if err != nil {
				t.Fatalf("%s: send error = %v", sample.template.Name(), err)
			}
			form := accountEmailTestCall(t, endpoint)
			if form.Get("Action") != sample.action {
				t.Fatalf("%s: SES call %s, want %s", sample.template.Name(), form.Get("Action"), sample.action)
			}
			tags := accountEmailTestTags(form)
			if tags["ses:feedback-id-a"] != sample.template.Name() || tags["ses:feedback-id-b"] != sample.class {
				t.Errorf("%s (configuration set %q): tags %v, want ses:feedback-id-a=%s and ses:feedback-id-b=%s", sample.template.Name(), configurationSet, tags, sample.template.Name(), sample.class)
			}
			if configurationSet == "" {
				if form.Get("ConfigurationSetName") != "" || tags["template"] != "" {
					t.Errorf("%s: a configuration set or its template tag without one configured: %v", sample.template.Name(), form)
				}
			} else if form.Get("ConfigurationSetName") != configurationSet || tags["template"] != sample.template.Name() {
				t.Errorf("%s: configuration set %q and template tag %q, want %q and the template", sample.template.Name(), form.Get("ConfigurationSetName"), tags["template"], configurationSet)
			}
		}
	}
}

// A sign-in code, a security notice and the hosted proxy port 25 warning are
// sent and carry no unsubscribe: no header, no footer link, and SendEmail as
// before.
func TestTransactionalEmailsCarryNoUnsubscribe(t *testing.T) {
	t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	for _, template := range []Template{
		&AuthVerifyTemplate{VerifyCode: "SYNTHETIC1"},
		&AuthPasswordResetTemplate{ResetCode: "SYNTHETIC2"},
		&AuthPasswordSetTemplate{},
		hostedProxySmtpWarningSample(),
	} {
		endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendEmailResponse)
		gate := &emailUnsubscribeTestGate{allow: true}
		sender := emailUnsubscribeTestSender(endpoint, gate)
		err := sendWithGuard(t, func() error {
			return sender.SendAccountMessageTemplate("reader@synthetic.example", template, AccountEmailNetwork(server.NewId()))
		})
		if err != nil {
			t.Fatalf("%s: send error = %v", template.Name(), err)
		}
		form := accountEmailTestCall(t, endpoint)
		if form.Get("Action") != "SendEmail" {
			t.Fatalf("%s: SES call %s, want SendEmail", template.Name(), form.Get("Action"))
		}
		if strings.Contains(form.Get("Message.Body.Text.Data"), "/email/unsubscribe/") || strings.Contains(form.Get("Message.Body.Html.Data"), "/email/unsubscribe/") {
			t.Errorf("%s: a transactional email carries an unsubscribe link", template.Name())
		}
		if len(gate.checks) != 0 {
			t.Errorf("%s: a transactional email asked the unsubscribe gate", template.Name())
		}
	}
}

// Marketing and subscribed mail never goes without its link: a send that
// names no network, has no signing key or no domain fails, and SES is not
// called.
func TestUnsubscribableEmailIsNeverSentWithoutItsLink(t *testing.T) {
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	template := &GiftEndingTemplate{EndTime: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), Lang: "en"}
	for _, test := range []struct {
		name   string
		domain string
		key    emailUnsubscribeSigningKey
		opts   []any
	}{
		{"no network", emailUnsubscribeTestDomain, nil, nil},
		{"no key", emailUnsubscribeTestDomain, func() ([]byte, error) { return nil, errors.New("no signing key") }, []any{AccountEmailNetwork(server.NewId())}},
		{"no domain", "", nil, []any{AccountEmailNetwork(server.NewId())}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("WARP_DOMAIN", test.domain)
			endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendRawEmailResponse)
			sender := emailUnsubscribeTestSender(endpoint, &emailUnsubscribeTestGate{allow: true})
			if test.key != nil {
				sender.unsubscribeSigningKey = test.key
			}
			err := sendWithGuard(t, func() error {
				return sender.SendAccountMessageTemplate("reader@synthetic.example", template, test.opts...)
			})
			if err == nil {
				t.Fatal("the email was sent without its unsubscribe link")
			}
			if count := endpoint.requestCount.Load(); count != 0 {
				t.Fatalf("SES was called %d times", count)
			}
		})
	}
	// and the direct send refuses an unsubscribable template too
	endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendRawEmailResponse)
	sender := emailUnsubscribeTestSender(endpoint, &emailUnsubscribeTestGate{allow: true})
	if err := sender.sendEmail("reader@synthetic.example", template.Name(), "subject", "<p>html</p>", "text"); err == nil || endpoint.requestCount.Load() != 0 {
		t.Fatalf("a direct send of %s without its link: error %v, %d SES calls", template.Name(), err, endpoint.requestCount.Load())
	}
}

// A recipient who unsubscribed from the stream gets nothing: SES is not
// called, no send is counted (the send metric's results are SES calls'), and
// the caller sees a delivered message (an outbox message is done, not
// retried).
func TestUnsubscribedRecipientIsNotSent(t *testing.T) {
	t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendRawEmailResponse)
	gate := &emailUnsubscribeTestGate{allow: false}
	sender := emailUnsubscribeTestSender(endpoint, gate)
	before := map[string]float64{}
	for _, result := range []string{"sent", "failed", "timeout"} {
		before[result] = testutil.ToFloat64(accountMessageSendCounter.WithLabelValues(accountMessageChannelEmail, result))
	}
	err := sendWithGuard(t, func() error {
		return sender.SendAccountMessageTemplate("reader@synthetic.example", &EpochEarningsTemplate{Epoch: 9, Points: 1, EpochEnd: time.Now()}, AccountEmailNetwork(server.NewId()))
	})
	if err != nil {
		t.Fatalf("send error = %v, want none", err)
	}
	if count := endpoint.requestCount.Load(); count != 0 {
		t.Fatalf("SES was called %d times", count)
	}
	if len(gate.checks) != 1 || gate.checks[0].stream != EmailUnsubscribeStreamEpochEarnings {
		t.Fatalf("gate checks %+v, want one for the earnings stream", gate.checks)
	}
	for result, value := range before {
		if delta := testutil.ToFloat64(accountMessageSendCounter.WithLabelValues(accountMessageChannelEmail, result)) - value; delta != 0 {
			t.Fatalf("counted %v %s sends for a message not sent", delta, result)
		}
	}
}
