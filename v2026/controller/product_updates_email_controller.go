package controller

// The product-updates email of a network with no email login (owner,
// 2026-11-30: "There is a product updates tick in the account settings.
// Adding an email address there seems like the best place to put it."). Most
// networks sign in with a seed phrase, a wallet or as a guest, so their
// product-updates tick has nowhere to send to. The Settings row of such a
// network asks for an address under the tick (sdk product_updates_email.go):
//
//   - turning the tick on with an address records the consent with its
//     evidence (model.RecordProductUpdatesEmailConsentInTx: the time, the
//     exact consent text version, the app's platform, version and language,
//     where it was turned on, and the country of the request's address) and
//     sends a confirmation email (SendProductUpdatesEmailConfirmation);
//   - the campaigns mail the address only once its link confirmed it
//     (POST /preferences/confirm-email, model.GetNetworkMailAddress), and the
//     product-updates sync puts it on Brevo's list only then;
//   - turning the tick off, an unsubscribe, or a newer address ends it, and
//     the network's removal deletes it with its Brevo contact.
//
// The mail policy reads the opt-in as consent evidence everywhere it asks
// for one (onboarding.ConsentSourceOptIn): the EU, EEA, UK, Swiss and
// Canadian sends, and an unknown country's.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// ProductUpdatesEmailSettings are the confirmation email's limits.
type ProductUpdatesEmailSettings struct {
	// how long a confirmation link works after its email went out
	ConfirmValidity time.Duration
	// the most confirmation emails a network, and an address, gets in
	// SendWindow: the address may be someone else's
	MaxSendsPerWindow int
	SendWindow        time.Duration
	// the least time between two confirmation emails of one consent
	MinSendInterval time.Duration
	// the confirmation page the link opens (ur.io's email/confirm)
	ConfirmPageUrl string
}

func DefaultProductUpdatesEmailSettings() *ProductUpdatesEmailSettings {
	return &ProductUpdatesEmailSettings{
		ConfirmValidity:   14 * 24 * time.Hour,
		MaxSendsPerWindow: 3,
		SendWindow:        24 * time.Hour,
		MinSendInterval:   time.Minute,
		ConfirmPageUrl:    "https://ur.io/email/confirm",
	}
}

// The consent text versions the apps send (sdk ProductUpdatesConsentTextVersion)
// are short lower-case names: a version the server does not know yet is kept
// as sent, so an app can ship new words first.
var productUpdatesConsentTextVersionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// The refusals a change can carry (sdk ProductUpdatesEmailError*).
const (
	productUpdatesEmailErrorEmpty       = "empty"
	productUpdatesEmailErrorInvalid     = "invalid"
	productUpdatesEmailErrorRateLimited = "rate_limited"
	productUpdatesEmailErrorEmailLogin  = "email_login"
	// the change carried an address without its consent
	productUpdatesEmailErrorConsent = "consent_required"
)

// productUpdatesEmailState is where the network's product updates go, for
// GET /preferences: its email login, or the live address on file and its
// confirmation. An ended address is not shown: the person took it back.
func productUpdatesEmailState(emailLogin bool, live *model.ProductUpdatesEmail) *model.ProductUpdatesEmailState {
	if emailLogin {
		return &model.ProductUpdatesEmailState{EmailLogin: true}
	}
	state := &model.ProductUpdatesEmailState{}
	if live == nil || !live.Live() {
		return state
	}
	state.Email = live.Email
	state.Confirmed = live.ConfirmTime != nil
	if !state.Confirmed && live.ConfirmSentTime != nil {
		state.ConfirmSentAt = live.ConfirmSentTime.UTC().Format(time.RFC3339)
	}
	return state
}

// accountPreferences is the preferences result of the network now.
//
// A client token that administers nothing (model.ClientCredentialRefusesAdmin:
// of a network that hands its client tokens to a third party's users, the Embed
// plan, or of a client an agent key opened, or of an adopted device) reads no
// address: the address is the network admin's, not the bearer's (owner decision
// 2026-12-15). Its state keeps the email login flag and leaves out the address
// and its confirmation, which the apps read as no address on file (sdk
// NewProductUpdatesView). The root token, an API key and an ordinary network's
// other client tokens read the address as before.
func accountPreferences(clientSession *session.ClientSession) *model.AccountPreferencesGetResult {
	networkId := clientSession.ByJwt.NetworkId
	preferences := model.AccountPreferencesGet(clientSession)
	if preferences == nil {
		preferences = &model.AccountPreferencesGetResult{}
	}
	emailLogin := model.NetworkHasEmailLogin(clientSession.Ctx, networkId)
	if clientSession.ByJwt.ClientId != nil && model.ClientCredentialRefusesAdmin(clientSession.Ctx, clientSession.ByJwt) {
		preferences.ProductUpdatesEmail = productUpdatesEmailState(emailLogin, nil)
		return preferences
	}
	preferences.ProductUpdatesEmail = productUpdatesEmailState(
		emailLogin,
		model.GetLatestProductUpdatesEmail(clientSession.Ctx, networkId),
	)
	return preferences
}

// productUpdatesConsentFromArgs is the consent row a change records, or the
// refusal (productUpdatesEmailError*) of its address or consent. noMarketing
// is whether the request's address was in a country that gets no marketing
// (productUpdatesAddressNoMarketing), the bit the consent keeps in place of
// the country.
func productUpdatesConsentFromArgs(
	args *model.AccountPreferencesSetArgs,
	networkId server.Id,
	noMarketing bool,
	now time.Time,
) (*model.ProductUpdatesEmail, string) {
	if problem := model.ProductUpdatesEmailProblem(args.ProductUpdatesEmail); problem != "" {
		return nil, problem
	}
	consent := args.Consent
	if consent == nil || !productUpdatesConsentTextVersionPattern.MatchString(consent.TextVersion) {
		return nil, productUpdatesEmailErrorConsent
	}
	surface := consent.Surface
	if surface != "prompt" {
		surface = "settings"
	}
	return &model.ProductUpdatesEmail{
		ConsentId:          server.NewId(),
		NetworkId:          networkId,
		Email:              model.NormalizeProductUpdatesEmail(args.ProductUpdatesEmail),
		ConsentTime:        now,
		ConsentTextVersion: consent.TextVersion,
		ConsentPlatform:    truncateConsentField(strings.ToLower(consent.Platform), 16),
		ConsentAppVersion:  truncateConsentField(consent.AppVersion, 64),
		ConsentLocale:      truncateConsentField(consent.Locale, 32),
		ConsentSurface:     surface,
		ConsentNoMarketing: noMarketing,
	}, ""
}

// productUpdatesAddressNoMarketing reports whether the request's address is in
// a country the mail policy keeps every campaign from: read now, kept as a bit,
// the country not kept (owner, 2026-12-10: "Rule outcomes only"). An unknown
// country is not one.
func productUpdatesAddressNoMarketing(clientSession *session.ClientSession) bool {
	policy := model.Onboarding().MailPolicy()
	return policy.NoMarketing(policy.Outcomes(clientCountryCode(clientSession)))
}

// truncateConsentField keeps a client-sent field within its column, on a
// rune boundary.
func truncateConsentField(value string, maxLength int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maxLength {
		return value
	}
	cut := maxLength
	for 0 < cut && !isRuneStart(value[cut]) {
		cut -= 1
	}
	return value[:cut]
}

func isRuneStart(b byte) bool {
	return b&0xC0 != 0x80
}

// productUpdatesEmailRateLimited reports whether another confirmation email
// would pass the limits: per network and per address in the window, and the
// least interval since the consent's last one.
func productUpdatesEmailRateLimited(settings *ProductUpdatesEmailSettings, networkSends int, addressSends int, lastSent *time.Time, now time.Time) bool {
	if settings.MaxSendsPerWindow <= networkSends || settings.MaxSendsPerWindow <= addressSends {
		return true
	}
	return lastSent != nil && now.Sub(*lastSent) < settings.MinSendInterval
}

func productUpdatesEmailRateLimitedNow(ctx context.Context, settings *ProductUpdatesEmailSettings, row *model.ProductUpdatesEmail, now time.Time) bool {
	networkSends, addressSends := model.ProductUpdatesEmailSendsSince(ctx, row.NetworkId, row.Email, now.Add(-settings.SendWindow))
	return productUpdatesEmailRateLimited(settings, networkSends, addressSends, row.ConfirmSentTime, now)
}

// productUpdatesEmailRateLimitedNow in the caller's transaction.
func productUpdatesEmailRateLimitedNowInTx(tx server.PgTx, ctx context.Context, settings *ProductUpdatesEmailSettings, row *model.ProductUpdatesEmail, now time.Time) bool {
	networkSends, addressSends := model.ProductUpdatesEmailSendsSinceInTx(tx, ctx, row.NetworkId, row.Email, now.Add(-settings.SendWindow))
	return productUpdatesEmailRateLimited(settings, networkSends, addressSends, row.ConfirmSentTime, now)
}

// AccountPreferencesSetBySettings is the settings screen's change: the user
// chose, so the preference's source becomes settings, or the opt-in when the
// tick turned on with an address (the campaigns' consent evidence). Sign-up
// and verification sync through AccountPreferencesSet and keep the source the
// sign-up recorded. The result carries the preferences after the change.
func AccountPreferencesSetBySettings(
	preferencesSet *model.AccountPreferencesSetArgs,
	clientSession *session.ClientSession,
) (*model.AccountPreferencesSetResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	now := server.NowUtc()
	settings := DefaultProductUpdatesEmailSettings()

	if preferencesSet.ProductUpdates && preferencesSet.ProductUpdatesEmail != "" {
		if model.NetworkHasEmailLogin(ctx, networkId) {
			// product updates go to the login: the plain tick
			result := setPlainProductUpdates(true, clientSession, now)
			result.Error = &model.AccountPreferencesSetError{Code: productUpdatesEmailErrorEmailLogin}
			return result, nil
		}
		return setProductUpdatesEmail(preferencesSet, clientSession, settings, now)
	}
	return setPlainProductUpdates(preferencesSet.ProductUpdates, clientSession, now), nil
}

// setPlainProductUpdates is the tick without an address. Turning it off also
// ends the network's address on file, which the product-updates sync then
// takes off Brevo's list. The tick, its source and its time change in one
// transaction, so a tick never carries an earlier choice's time. A network's
// changes take turns (model.LockNetworkProductUpdatesEmailInTx).
func setPlainProductUpdates(productUpdates bool, clientSession *session.ClientSession, now time.Time) *model.AccountPreferencesSetResult {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	server.Tx(ctx, func(tx server.PgTx) {
		model.LockNetworkProductUpdatesEmailInTx(tx, ctx, networkId)
		model.AccountPreferencesSetInTx(tx, ctx, networkId, productUpdates)
		model.SetNetworkProductUpdatesSourceInTx(tx, ctx, networkId, onboarding.ConsentSourceSettings, now)
		if !productUpdates {
			if ended := model.EndLiveProductUpdatesEmailInTx(tx, ctx, networkId, model.ProductUpdatesEmailEndSettings, now); ended != nil && ended.ConfirmTime != nil {
				scheduleRemoveProductUpdatesEmailFromListsInTx(tx, clientSession, ended.Email)
			}
		}
		ScheduleSyncProductUpdatesForUser(clientSession, clientSession.ByJwt.UserId, tx)
	}, server.TxReadCommitted)
	return &model.AccountPreferencesSetResult{Preferences: accountPreferences(clientSession)}
}

// setProductUpdatesEmail turns the tick on with an address for a network
// with no email login. The address waiting for its confirmation sends the
// confirmation again; any other address records a new consent, which replaces
// the one on file, and sends its confirmation. Over the limits the consent
// still holds and the result says rate_limited: a later try sends. A
// network's changes take turns (model.LockNetworkProductUpdatesEmailInTx), so
// of two copies of one change sent together the later finds the earlier's
// consent waiting, as a change sent after it does.
func setProductUpdatesEmail(
	preferencesSet *model.AccountPreferencesSetArgs,
	clientSession *session.ClientSession,
	settings *ProductUpdatesEmailSettings,
	now time.Time,
) (*model.AccountPreferencesSetResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	result := &model.AccountPreferencesSetResult{}

	consent, refusal := productUpdatesConsentFromArgs(preferencesSet, networkId, productUpdatesAddressNoMarketing(clientSession), now)
	if refusal != "" {
		result.Error = &model.AccountPreferencesSetError{Code: refusal}
		result.Preferences = accountPreferences(clientSession)
		return result, nil
	}

	recorded := false
	rateLimited := false
	server.Tx(ctx, func(tx server.PgTx) {
		// a rerun starts over
		recorded = false
		rateLimited = false
		model.LockNetworkProductUpdatesEmailInTx(tx, ctx, networkId)
		// every way the tick turns off ends the live address, so a live
		// address means the tick is on with it
		latest := model.GetLatestProductUpdatesEmailInTx(tx, ctx, networkId)
		if latest != nil && latest.Live() && strings.EqualFold(latest.Email, consent.Email) {
			if latest.ConfirmTime == nil {
				// the same address, still waiting: send its confirmation again
				rateLimited = productUpdatesEmailRateLimitedNowInTx(tx, ctx, settings, latest, now)
				if !rateLimited {
					scheduleProductUpdatesEmailConfirmationInTx(tx, clientSession, latest.ConsentId)
				}
			}
			// confirmed already: nothing to change
			return
		}
		rateLimited = productUpdatesEmailRateLimitedNowInTx(tx, ctx, settings, consent, now)
		if latest != nil && latest.Live() && latest.ConfirmTime != nil {
			// the replaced address may be on Brevo's list
			scheduleRemoveProductUpdatesEmailFromListsInTx(tx, clientSession, latest.Email)
		}
		model.RecordProductUpdatesEmailConsentInTx(tx, ctx, consent)
		// the trail never holds the address
		model.RecordAccountChangeInTx(tx, ctx, networkId, model.AccountChangeTrail{
			Change: model.AccountChangeProductUpdatesEmail,
			New:    "on, to a new address",
		})
		if !rateLimited {
			scheduleProductUpdatesEmailConfirmationInTx(tx, clientSession, consent.ConsentId)
		}
		ScheduleSyncProductUpdatesForUser(clientSession, clientSession.ByJwt.UserId, tx)
		recorded = true
	}, server.TxReadCommitted)
	if rateLimited {
		result.Error = &model.AccountPreferencesSetError{Code: productUpdatesEmailErrorRateLimited}
	}
	if recorded {
		glog.Infof("[product_updates]consent %s for network %s (%s, %s)\n", consent.ConsentId, networkId, consent.ConsentPlatform, consent.ConsentSurface)
	}
	result.Preferences = accountPreferences(clientSession)
	return result, nil
}

// ----- the confirmation email -----

// ProductUpdatesConfirmTemplate is the double opt-in's email: one button that
// opens ur.io's confirmation page, in the language of the app the consent
// came from. It is an account message (SES), not a campaign: it carries no
// offer and no promotion, as nothing promotional may go before the address
// is confirmed.
type ProductUpdatesConfirmTemplate struct {
	ConfirmUrl string
	// the consent's language (a BCP 47 tag); productUpdatesConfirmLanguage
	// picks one of productUpdatesConfirmLanguages
	Lang string
	// how long the link works, in days
	ValidDays int
	BaseTemplate
}

const productUpdatesConfirmTemplateName = "product_updates_confirm"

func (self *ProductUpdatesConfirmTemplate) Name() string {
	return productUpdatesConfirmTemplateName
}

// The consent's language (LanguageTemplate).
func (self *ProductUpdatesConfirmTemplate) Language() string {
	return productUpdatesConfirmLanguage(self.Lang)
}

// `T` (productUpdatesConfirmText in the consent's language) and `Upper` (the
// text part's headline).
func (self *ProductUpdatesConfirmTemplate) Funcs(funcs texttemplate.FuncMap) {
	self.BaseTemplate.Funcs(funcs)
	language := self.Language()
	validDays := fmt.Sprintf("%d", self.ValidDays)
	funcs["T"] = func(key string) string {
		return productUpdatesConfirmText(language, key, validDays)
	}
	funcs["Upper"] = strings.ToUpper
}

// productUpdatesConfirmLanguage is one of the email's languages for a BCP 47
// tag: the tag itself (es-419, es-MX, pt-BR, pt-PT, zh-HK), traditional
// Chinese as zh-HK, a Latin American Spanish region as es-419, then the base
// language, else English.
func productUpdatesConfirmLanguage(tag string) string {
	tag = strings.ReplaceAll(strings.TrimSpace(tag), "_", "-")
	if tag == "" {
		return productUpdatesConfirmLanguages[0]
	}
	parts := strings.Split(tag, "-")
	base := strings.ToLower(parts[0])
	region := ""
	script := ""
	for _, part := range parts[1:] {
		switch {
		case len(part) == 4:
			script = strings.ToLower(part)
		case len(part) == 2 || len(part) == 3:
			if region == "" {
				region = strings.ToUpper(part)
			}
		}
	}
	has := func(language string) bool {
		for _, supported := range productUpdatesConfirmLanguages {
			if supported == language {
				return true
			}
		}
		return false
	}
	switch base {
	case "zh":
		if script == "hant" || region == "HK" || region == "TW" || region == "MO" {
			return "zh-HK"
		}
		return "zh"
	case "es":
		switch {
		case region == "MX":
			return "es-MX"
		case region == "" || region == "ES":
			return "es"
		default:
			return "es-419"
		}
	case "pt":
		switch region {
		case "BR":
			return "pt-BR"
		case "PT":
			return "pt-PT"
		}
		return "pt"
	case "iw":
		return "he"
	case "in":
		return "id"
	}
	if has(base) {
		return base
	}
	return productUpdatesConfirmLanguages[0]
}

// productUpdatesConfirmText is the key's words in the language, with the
// link's validity in days. An unknown key panics: every key the templates use
// is in productUpdatesConfirmStrings (TestProductUpdatesConfirmEmailRendersEveryLanguage).
func productUpdatesConfirmText(language string, key string, validDays string) string {
	translations, ok := productUpdatesConfirmStrings[key]
	if !ok {
		panic(fmt.Errorf("product updates confirm string %q does not exist", key))
	}
	text, ok := translations[language]
	if !ok {
		text = translations[productUpdatesConfirmLanguages[0]]
	}
	return strings.ReplaceAll(text, "{days}", validDays)
}

// newProductUpdatesConfirmToken is a confirmation link's token, and the hash
// the row keeps: 32 random bytes, base64url.
func newProductUpdatesConfirmToken() (token string, tokenHash []byte, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return "", nil, err
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, productUpdatesConfirmTokenHash(token), nil
}

// productUpdatesConfirmTokenHash is what the row keeps of a token; nil for a
// token that can't be one of ours.
func productUpdatesConfirmTokenHash(token string) []byte {
	token = strings.TrimSpace(token)
	if token == "" || 128 < len(token) {
		return nil
	}
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// productUpdatesConfirmUrl is the link in the email: ur.io's confirmation
// page, which confirms only from its button (a mail scanner opening the link
// confirms nothing).
func productUpdatesConfirmUrl(settings *ProductUpdatesEmailSettings, token string) string {
	return settings.ConfirmPageUrl + "?t=" + url.QueryEscape(token)
}

type SendProductUpdatesEmailConfirmationArgs struct {
	ConsentId server.Id `json:"consent_id"`
}

type SendProductUpdatesEmailConfirmationResult struct {
	// sent, or why not: ended, confirmed, suppressed, rate_limited, missing
	Outcome string `json:"outcome"`
}

// Why a confirmation email does not go although its consent waits for it
// (productUpdatesConfirmationSuppression).
const (
	// the network's marketing is suppressed
	productUpdatesConfirmationSuppressedNetwork = "network_suppressed"
	// a network whose marketing is suppressed mails the address
	productUpdatesConfirmationSuppressedAddress = "address_suppressed"
	// the consent came from a country that gets no marketing
	productUpdatesConfirmationNoMarketingCountry = "no_marketing_country"
)

// productUpdatesConfirmationSuppression is why the consent's confirmation
// email must not go, or "" when it may. The confirmation asks for the
// campaigns' consent, so what keeps their mail from an address keeps it too:
//   - the network's marketing is suppressed (a bounce, a complaint, a
//     "switched" answer or an operator's suppression);
//   - the address is one a suppressed network mails, its login or an address
//     it gave for product updates (model.ProductUpdatesEmailAddressSuppressed);
//   - the consent's request came from an address in a country the mail
//     policy keeps every campaign from (no_marketing_countries), which would
//     never mail it: the bit the consent kept (ConsentNoMarketing).
//
// The consent stays on file, unconfirmed, so nothing is ever mailed to it.
func productUpdatesConfirmationSuppression(ctx context.Context, row *model.ProductUpdatesEmail) string {
	if model.GetNetworkMailState(ctx, row.NetworkId).SuppressedAt != nil {
		return productUpdatesConfirmationSuppressedNetwork
	}
	if model.ProductUpdatesEmailAddressSuppressed(ctx, row.Email) {
		return productUpdatesConfirmationSuppressedAddress
	}
	if row.ConsentNoMarketing {
		return productUpdatesConfirmationNoMarketingCountry
	}
	return ""
}

func scheduleProductUpdatesEmailConfirmationInTx(tx server.PgTx, clientSession *session.ClientSession, consentId server.Id) {
	task.ScheduleTaskInTx(
		tx,
		SendProductUpdatesEmailConfirmation,
		&SendProductUpdatesEmailConfirmationArgs{ConsentId: consentId},
		clientSession,
		task.RunOnce("send_product_updates_email_confirmation", consentId),
	)
}

// SendProductUpdatesEmailConfirmation sends a consent's confirmation email
// with a new link, unless the consent ended or confirmed meanwhile, its
// network or address is suppressed (productUpdatesConfirmationSuppression), or
// the limits refuse it. A failed send returns the error, and the task retries
// with a new link.
func SendProductUpdatesEmailConfirmation(
	args *SendProductUpdatesEmailConfirmationArgs,
	clientSession *session.ClientSession,
) (*SendProductUpdatesEmailConfirmationResult, error) {
	return sendProductUpdatesEmailConfirmation(clientSession.Ctx, args.ConsentId, DefaultProductUpdatesEmailSettings(), GetAWSMessageSender(), server.NowUtc())
}

func sendProductUpdatesEmailConfirmation(
	ctx context.Context,
	consentId server.Id,
	settings *ProductUpdatesEmailSettings,
	sender MessageSender,
	now time.Time,
) (*SendProductUpdatesEmailConfirmationResult, error) {
	row := model.GetProductUpdatesEmail(ctx, consentId)
	switch {
	case row == nil:
		return &SendProductUpdatesEmailConfirmationResult{Outcome: "missing"}, nil
	case !row.Live():
		return &SendProductUpdatesEmailConfirmationResult{Outcome: "ended"}, nil
	case row.ConfirmTime != nil:
		return &SendProductUpdatesEmailConfirmationResult{Outcome: "confirmed"}, nil
	}
	if suppression := productUpdatesConfirmationSuppression(ctx, row); suppression != "" {
		glog.Infof("[product_updates]no confirmation for consent %s: %s\n", row.ConsentId, suppression)
		return &SendProductUpdatesEmailConfirmationResult{Outcome: "suppressed"}, nil
	}
	if productUpdatesEmailRateLimitedNow(ctx, settings, row, now) {
		return &SendProductUpdatesEmailConfirmationResult{Outcome: "rate_limited"}, nil
	}
	token, tokenHash, err := newProductUpdatesConfirmToken()
	if err != nil {
		return nil, err
	}
	template := &ProductUpdatesConfirmTemplate{
		ConfirmUrl: productUpdatesConfirmUrl(settings, token),
		Lang:       row.ConsentLocale,
		ValidDays:  int(settings.ConfirmValidity / (24 * time.Hour)),
	}
	if err := sender.SendAccountMessageTemplate(row.Email, template); err != nil {
		return nil, err
	}
	if !model.MarkProductUpdatesEmailConfirmSent(ctx, row.ConsentId, tokenHash, now) {
		// ended or confirmed while the email went out: its link confirms nothing
		return &SendProductUpdatesEmailConfirmationResult{Outcome: "ended"}, nil
	}
	glog.Infof("[product_updates]confirmation sent for consent %s to %s\n", row.ConsentId, maskEmail(row.Email))
	return &SendProductUpdatesEmailConfirmationResult{Outcome: "sent"}, nil
}

func SendProductUpdatesEmailConfirmationPost(
	args *SendProductUpdatesEmailConfirmationArgs,
	result *SendProductUpdatesEmailConfirmationResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	return nil
}

// ----- the confirmation link -----

type ProductUpdatesEmailConfirmArgs struct {
	Token string `json:"token"`
}

type ProductUpdatesEmailConfirmResult struct {
	// confirmed (also for a second click), expired, invalid
	// (model.ProductUpdatesEmailConfirm*)
	Status string `json:"status"`
}

// ProductUpdatesEmailConfirm is the confirmation page's button (POST
// /preferences/confirm-email, no auth: the token is the proof). A consent
// confirmed now joins the product-updates sync, which puts the address on
// Brevo's list, and the campaigns may mail it from now on.
func ProductUpdatesEmailConfirm(
	args *ProductUpdatesEmailConfirmArgs,
	clientSession *session.ClientSession,
) (*ProductUpdatesEmailConfirmResult, error) {
	ctx := clientSession.Ctx
	settings := DefaultProductUpdatesEmailSettings()
	status, row := model.ConfirmProductUpdatesEmail(ctx, productUpdatesConfirmTokenHash(args.Token), settings.ConfirmValidity, server.NowUtc())
	if status == model.ProductUpdatesEmailConfirmConfirmed && row != nil {
		server.Tx(ctx, func(tx server.PgTx) {
			scheduleSyncProductUpdatesForNetworkInTx(tx, ctx, row.NetworkId)
		})
	}
	return &ProductUpdatesEmailConfirmResult{Status: status}, nil
}

// ----- Brevo -----

type RemoveProductUpdatesEmailFromListsArgs struct {
	// keeps the email out of task logs (task.ArgumentsForLog)
	Private bool   `json:"_private_task_arguments,omitempty"`
	Email   string `json:"email"`
}

type RemoveProductUpdatesEmailFromListsResult struct {
}

func scheduleRemoveProductUpdatesEmailFromListsInTx(tx server.PgTx, clientSession *session.ClientSession, email string) {
	task.ScheduleTaskInTx(
		tx,
		RemoveProductUpdatesEmailFromLists,
		&RemoveProductUpdatesEmailFromListsArgs{Private: true, Email: email},
		clientSession,
		task.RunOnce("remove_product_updates_email_from_lists", strings.ToLower(email)),
	)
}

// RemoveProductUpdatesEmailFromLists takes an ended product-updates address
// off Brevo's product-updates list. The address stays a contact (its
// unsubscribe, if that ended it, is Brevo's own record); the network's
// removal deletes the contact (RemoveProductUpdates).
func RemoveProductUpdatesEmailFromLists(
	args *RemoveProductUpdatesEmailFromListsArgs,
	clientSession *session.ClientSession,
) (*RemoveProductUpdatesEmailFromListsResult, error) {
	if strings.TrimSpace(args.Email) == "" {
		return &RemoveProductUpdatesEmailFromListsResult{}, nil
	}
	glog.Infof("[product_updates]remove product updates email %s from the list\n", maskEmail(args.Email))
	if err := BrevoRemoveFromList(clientSession.Ctx, args.Email, productUpdatesListId()); err != nil {
		return nil, err
	}
	return &RemoveProductUpdatesEmailFromListsResult{}, nil
}

func RemoveProductUpdatesEmailFromListsPost(
	args *RemoveProductUpdatesEmailFromListsArgs,
	result *RemoveProductUpdatesEmailFromListsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	return nil
}

// syncProductUpdatesEmail makes Brevo's product-updates list match the
// network's product-updates address: on it while the address is confirmed and
// live and the network's product updates are on, its marketing is not
// suppressed and no kept outcome keeps it from marketing (the sign-up's, which
// the caller read, and the consent's: a network with no email login often has
// no sign-up country); off it otherwise. An address that never confirmed was
// never added.
func syncProductUpdatesEmail(clientSession *session.ClientSession, networkId server.Id, mailable bool) error {
	row := model.GetLatestProductUpdatesEmail(clientSession.Ctx, networkId)
	if row == nil || row.ConfirmTime == nil {
		return nil
	}
	if row.ConsentNoMarketing {
		mailable = false
	}
	if mailable && row.Mailable() {
		glog.Infof("[product_updates]add product updates email %s to the list\n", maskEmail(row.Email))
		return BrevoAddToList(clientSession.Ctx, row.Email, productUpdatesListId())
	}
	glog.Infof("[product_updates]remove product updates email %s from the list\n", maskEmail(row.Email))
	return BrevoRemoveFromList(clientSession.Ctx, row.Email, productUpdatesListId())
}
