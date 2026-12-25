package controller

// One-click unsubscribe (RFC 8058) for the account emails a recipient can stop
// (account_email_stream.go): an offer, and the recurring epoch earnings email.
//
// Each such email carries
//
//	List-Unsubscribe: <https://api.<WARP_DOMAIN>/email/unsubscribe/<token>>
//	List-Unsubscribe-Post: List-Unsubscribe=One-Click
//
// and the same link in its footer. A mailbox provider's unsubscribe button
// POSTs to the link, with no sign-in and no cookie; the POST records the
// opt-out at once and answers with a short page. A GET (a person who opened
// the footer link, or a link scanner) changes nothing: it shows a page whose
// button makes the POST.
//
// The token names the stream and the network the email went to, and its MAC
// covers the recipient's address too, without carrying it:
//
//	token = base64url(version || stream || network id || mac)
//	mac   = HMAC-SHA256(key, version || stream || network id || 0 || address)[:16]
//
// The key is derived from the vault's JWT signing keys for this purpose alone
// (session.DerivedKeys), so it never sits in code, config or logs, and an
// email signed with a key the deployment still holds keeps a working link.
// The POST reads the network's admin login, and only a token minted for that
// address and that stream verifies: a token from one email cannot stop
// another stream, or the same stream for another address. Nothing in a token
// or a URL names the address.
//
// What an opt-out stops:
//   - product_updates: the product updates preference, as Brevo's unsubscribe
//     webhook does (AccountProductUpdatesUnsubscribeForEmail and the address
//     on file for product updates), and the Brevo lists follow at the next
//     product-updates sync. Every campaign and the gift-ending offer read it.
//   - epoch_earnings: a record of the address (model/email_unsubscribe_model.go)
//     that the earnings email's send checks. The account turns the email back
//     on, or off, from Settings (epoch_earnings_email_setting.go), which
//     removes or records the same row.
//
// The send of an unsubscribable email checks the stream at send time too
// (emailUnsubscribeGate), so a message queued before an opt-out is not sent.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Labels the HMAC key derived from the JWT signing keys.
const emailUnsubscribeTokenKeyPurpose = "urnetwork-email-unsubscribe-v1"

const emailUnsubscribeTokenVersion byte = 1

// The bytes of the MAC a token keeps.
const emailUnsubscribeMacLength = 16

// version, stream, network id, mac
const emailUnsubscribeTokenLength = 1 + 1 + 16 + emailUnsubscribeMacLength

// The path of the link, under the API's public origin.
const emailUnsubscribePathPrefix = "/email/unsubscribe/"

// Bounds each database read and write an unsubscribe or a send's check makes.
const emailUnsubscribeDbTimeout = 10 * time.Second

var (
	errEmailUnsubscribeTokenInvalid = errors.New("invalid unsubscribe link")
)

// Each stream's code in a token. A code is never reused for another stream.
var emailUnsubscribeStreamCodes = map[EmailUnsubscribeStream]byte{
	EmailUnsubscribeStreamProductUpdates: 1,
	EmailUnsubscribeStreamEpochEarnings:  2,
}

func emailUnsubscribeStreamOfCode(code byte) (EmailUnsubscribeStream, bool) {
	for stream, streamCode := range emailUnsubscribeStreamCodes {
		if streamCode == code {
			return stream, true
		}
	}
	return "", false
}

// What a page says each stream is.
var emailUnsubscribeStreamLabels = map[EmailUnsubscribeStream]string{
	EmailUnsubscribeStreamProductUpdates: "URnetwork product updates and offers",
	EmailUnsubscribeStreamEpochEarnings:  "URnetwork epoch earnings emails",
}

// The keys a token is signed and verified with, the signing key first.
type emailUnsubscribeKeys func() [][]byte

func defaultEmailUnsubscribeKeys() [][]byte {
	return session.DerivedKeys(emailUnsubscribeTokenKeyPurpose)
}

func emailUnsubscribeMac(key []byte, payload []byte, userAuth string) []byte {
	normalUserAuth, _ := model.NormalUserAuth(userAuth)
	if normalUserAuth == "" {
		normalUserAuth = userAuth
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	mac.Write([]byte{0})
	mac.Write([]byte(normalUserAuth))
	return mac.Sum(nil)[:emailUnsubscribeMacLength]
}

func emailUnsubscribePayload(stream EmailUnsubscribeStream, networkId server.Id) ([]byte, error) {
	code, ok := emailUnsubscribeStreamCodes[stream]
	if !ok {
		return nil, fmt.Errorf("unsubscribe stream %q has no code", stream)
	}
	if networkId == (server.Id{}) {
		return nil, errors.New("an unsubscribe link needs its network")
	}
	payload := make([]byte, 0, emailUnsubscribeTokenLength)
	payload = append(payload, emailUnsubscribeTokenVersion, code)
	payload = append(payload, networkId.Bytes()...)
	return payload, nil
}

// Signs a token for the stream, the network and the address the email goes to.
func signEmailUnsubscribeToken(key []byte, stream EmailUnsubscribeStream, networkId server.Id, userAuth string) (string, error) {
	if len(key) == 0 {
		return "", errors.New("no unsubscribe signing key")
	}
	if strings.TrimSpace(userAuth) == "" {
		return "", errors.New("an unsubscribe link needs its recipient")
	}
	payload, err := emailUnsubscribePayload(stream, networkId)
	if err != nil {
		return "", err
	}
	token := append(payload, emailUnsubscribeMac(key, payload, userAuth)...)
	return base64.RawURLEncoding.EncodeToString(token), nil
}

// The stream and network a token names, before its MAC is checked. Anything
// but a well formed token of a known stream is invalid.
func parseEmailUnsubscribeToken(token string) (stream EmailUnsubscribeStream, networkId server.Id, payload []byte, mac []byte, err error) {
	token = strings.TrimSpace(token)
	if token == "" || 64 < len(token) {
		err = errEmailUnsubscribeTokenInvalid
		return
	}
	raw, decodeErr := base64.RawURLEncoding.Strict().DecodeString(token)
	if decodeErr != nil || len(raw) != emailUnsubscribeTokenLength || raw[0] != emailUnsubscribeTokenVersion {
		err = errEmailUnsubscribeTokenInvalid
		return
	}
	var ok bool
	if stream, ok = emailUnsubscribeStreamOfCode(raw[1]); !ok {
		err = errEmailUnsubscribeTokenInvalid
		return
	}
	if networkId, err = server.IdFromBytes(raw[2:18]); err != nil || networkId == (server.Id{}) {
		err = errEmailUnsubscribeTokenInvalid
		return
	}
	payload = raw[:18]
	mac = raw[18:]
	return
}

// Whether the token was signed, with one of the keys, for its stream, its
// network and this address.
func verifyEmailUnsubscribeToken(keys [][]byte, payload []byte, mac []byte, userAuth string) bool {
	if strings.TrimSpace(userAuth) == "" {
		return false
	}
	for _, key := range keys {
		if hmac.Equal(emailUnsubscribeMac(key, payload, userAuth), mac) {
			return true
		}
	}
	return false
}

// The link for the stream, the network and the address:
// https://api.<WARP_DOMAIN>/email/unsubscribe/<token>.
func emailUnsubscribeUrl(keys emailUnsubscribeKeys, stream EmailUnsubscribeStream, networkId server.Id, userAuth string) (string, error) {
	domain, err := server.Domain()
	if err != nil {
		return "", fmt.Errorf("an unsubscribe link needs the API's domain: %w", err)
	}
	signingKeys := keys()
	if len(signingKeys) == 0 {
		return "", errors.New("no unsubscribe signing key")
	}
	token, err := signEmailUnsubscribeToken(signingKeys[0], stream, networkId, userAuth)
	if err != nil {
		return "", err
	}
	return "https://api." + domain + emailUnsubscribePathPrefix + token, nil
}

// ----- the send's check -----

// Whether the stream may still go to the address of the network's admin. The
// production gate reads the database; tests of the sender stand in for it.
type emailUnsubscribeGate interface {
	allowed(ctx context.Context, stream EmailUnsubscribeStream, networkId server.Id, userAuth string) (bool, error)
}

type dbEmailUnsubscribeGate struct{}

func (dbEmailUnsubscribeGate) allowed(ctx context.Context, stream EmailUnsubscribeStream, networkId server.Id, userAuth string) (allowed bool, returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			returnErr = fmt.Errorf("unsubscribe check: %v", r)
		}
	}()
	switch stream {
	case EmailUnsubscribeStreamProductUpdates:
		mail := model.GetNetworkMailState(ctx, networkId)
		return mail.ProductUpdates && mail.SuppressedAt == nil, nil
	case EmailUnsubscribeStreamEpochEarnings:
		return !model.HasEmailUnsubscribe(ctx, userAuth, string(stream)), nil
	default:
		return false, fmt.Errorf("unsubscribe stream %q is unknown", stream)
	}
}

// ----- the link's page -----

// What a GET or a POST of the link answers: an HTTP status and a small page.
type EmailUnsubscribeResponse struct {
	StatusCode int
	Html       string
}

// The page a GET shows: it changes nothing, and its button makes the POST
// (link scanners open links; only the POST unsubscribes).
func EmailUnsubscribeGet(token string) *EmailUnsubscribeResponse {
	stream, _, _, _, err := parseEmailUnsubscribeToken(token)
	if err != nil {
		return &EmailUnsubscribeResponse{
			StatusCode: 400,
			Html:       emailUnsubscribePage("This link isn't valid", "This unsubscribe link isn't valid. If you keep getting email you don't want, write to support@ur.io.", ""),
		}
	}
	form := `<form method="post"><input type="hidden" name="List-Unsubscribe" value="One-Click"><button type="submit">Unsubscribe</button></form>`
	return &EmailUnsubscribeResponse{
		StatusCode: 200,
		Html:       emailUnsubscribePage("Unsubscribe", fmt.Sprintf("Stop %s to this address?", emailUnsubscribeStreamLabels[stream]), form),
	}
}

// Unsubscribes the address a POSTed link was minted for from its stream, and
// answers with a short page (a mailbox provider ignores it). A link that does
// not verify changes nothing.
func EmailUnsubscribePost(ctx context.Context, token string) *EmailUnsubscribeResponse {
	return emailUnsubscribePost(ctx, token, defaultEmailUnsubscribeKeys, server.NowUtc())
}

func emailUnsubscribePost(ctx context.Context, token string, keys emailUnsubscribeKeys, now time.Time) *EmailUnsubscribeResponse {
	invalid := &EmailUnsubscribeResponse{
		StatusCode: 400,
		Html:       emailUnsubscribePage("This link isn't valid", "This unsubscribe link isn't valid. If you keep getting email you don't want, write to support@ur.io.", ""),
	}
	stream, networkId, payload, mac, err := parseEmailUnsubscribeToken(token)
	if err != nil {
		return invalid
	}
	dbCtx, cancel := context.WithTimeout(ctx, emailUnsubscribeDbTimeout)
	defer cancel()

	recorded, err := func() (recorded bool, returnErr error) {
		defer func() {
			if r := recover(); r != nil {
				returnErr = fmt.Errorf("%v", r)
			}
		}()
		adminUserId, userAuth, ok := model.GetNetworkAdminUserIdAndUserAuth(dbCtx, networkId)
		if !ok || !strings.Contains(userAuth, "@") {
			return false, errEmailUnsubscribeTokenInvalid
		}
		verified := verifyEmailUnsubscribeToken(keys(), payload, mac, userAuth)
		if !verified {
			// a key version the vault gained after this process read its keys
			session.RereadKeys()
			verified = verifyEmailUnsubscribeToken(keys(), payload, mac, userAuth)
		}
		if !verified {
			return false, errEmailUnsubscribeTokenInvalid
		}
		switch stream {
		case EmailUnsubscribeStreamProductUpdates:
			// as Brevo's unsubscribe does (BrevoWebhook), then the lists follow
			model.AccountProductUpdatesUnsubscribeForEmail(dbCtx, userAuth, now)
			model.UnsubscribeProductUpdatesEmailForEmail(dbCtx, userAuth, now)
			clientSession := session.NewLocalClientSession(dbCtx, "", nil)
			defer clientSession.Cancel()
			server.Tx(dbCtx, func(tx server.PgTx) {
				ScheduleSyncProductUpdatesForUser(clientSession, adminUserId, tx)
			})
			return true, nil
		case EmailUnsubscribeStreamEpochEarnings:
			model.AddEmailUnsubscribe(dbCtx, userAuth, string(stream), now)
			return true, nil
		default:
			return false, errEmailUnsubscribeTokenInvalid
		}
	}()
	if errors.Is(err, errEmailUnsubscribeTokenInvalid) {
		return invalid
	}
	if err != nil || !recorded {
		// the line names the stream only, never the network or the address
		glog.Errorf("[email]unsubscribe from %s could not be recorded: %s\n", stream, err)
		return &EmailUnsubscribeResponse{
			StatusCode: 503,
			Html:       emailUnsubscribePage("Try again", "We couldn't record this just now. Please try the link again in a few minutes.", ""),
		}
	}
	glog.V(1).Infof("[email]unsubscribed from %s\n", stream)
	return &EmailUnsubscribeResponse{
		StatusCode: 200,
		Html:       emailUnsubscribePage("You're unsubscribed", fmt.Sprintf("You won't get %s at this address again.", emailUnsubscribeStreamLabels[stream]), ""),
	}
}

// A page with a title, one line, and an optional form. Every text is escaped.
func emailUnsubscribePage(title string, line string, form string) string {
	return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>` + html.EscapeString(title) + ` · URnetwork</title>
<style>body{margin:0;padding:48px 24px;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;background:#f8f8f8;color:#101010}main{max-width:480px;margin:0 auto}h1{font-size:24px}p{font-size:16px;line-height:1.5}button{font-size:16px;padding:12px 28px;border:0;border-radius:100px;background:#0039de;color:#fff;cursor:pointer}</style>
</head>
<body>
<main>
<h1>` + html.EscapeString(title) + `</h1>
<p>` + html.EscapeString(line) + `</p>
` + form + `
</main>
</body>
</html>
`
}
