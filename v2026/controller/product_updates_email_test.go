package controller

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The product-updates email's pure rules (product_updates_email_controller.go,
// model/product_updates_email.go): the address rule the sdk shares, the
// consent a change records, what GET /preferences shows, the confirmation
// email's limits, link and words.

// The server refuses exactly what the sdk refuses (sdk
// TestProductUpdatesEmailProblem), so an app never sends an address the
// server turns down.
func TestProductUpdatesEmailProblemMatchesTheSdk(t *testing.T) {
	for _, email := range []string{
		"a@b.co",
		"  person@Example.COM ",
		"first.last+news@mail.example.org",
		"x@xn--bcher-kva.example",
		"名前@例え.テスト",
	} {
		if problem := model.ProductUpdatesEmailProblem(email); problem != "" {
			t.Errorf("%q: %s", email, problem)
		}
	}
	for _, email := range []string{"", "   "} {
		if problem := model.ProductUpdatesEmailProblem(email); problem != "empty" {
			t.Errorf("%q: %q, want empty", email, problem)
		}
	}
	for _, email := range []string{
		"plainaddress", "@example.com", "person@", "person@localhost", "person@example..com",
		"person@-example.com", "person@example.com-", "two@at@example.com", "has space@example.com",
		"tab\t@example.com", ".dot@example.com", "dot.@example.com", "do..t@example.com",
		"person@exa_mple.com", strings.Repeat("a", 65) + "@example.com",
		"a@" + strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + ".com",
	} {
		if problem := model.ProductUpdatesEmailProblem(email); problem != "invalid" {
			t.Errorf("%q: %q, want invalid", email, problem)
		}
	}
	if normal := model.NormalizeProductUpdatesEmail("  Person.Name@EXAMPLE.Com "); normal != "Person.Name@example.com" {
		t.Fatalf("normalized %q", normal)
	}
}

// Turning the tick on with an address records the consent evidence: the
// exact text version, the platform, version, language, surface, and whether
// the request's address was in a country that gets no marketing, never the
// country (owner, 2026-12-10: "Rule outcomes only").
func TestProductUpdatesConsentRecordsTheEvidence(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	networkId := server.NewId()
	consent, refusal := productUpdatesConsentFromArgs(&model.AccountPreferencesSetArgs{
		ProductUpdates:      true,
		ProductUpdatesEmail: " Person@EXAMPLE.com ",
		Consent: &model.ProductUpdatesConsent{
			TextVersion: "product_updates_email_1",
			Platform:    "IOS",
			AppVersion:  "2026.11.30",
			Locale:      "de-DE",
			Surface:     "prompt",
		},
	}, networkId, false, now)
	if refusal != "" {
		t.Fatalf("refused: %s", refusal)
	}
	if consent.NetworkId != networkId || consent.Email != "Person@example.com" || !consent.ConsentTime.Equal(now) {
		t.Fatalf("consent %+v", consent)
	}
	if consent.ConsentTextVersion != "product_updates_email_1" || consent.ConsentPlatform != "ios" ||
		consent.ConsentAppVersion != "2026.11.30" || consent.ConsentLocale != "de-DE" ||
		consent.ConsentSurface != "prompt" || consent.ConsentNoMarketing {
		t.Fatalf("evidence %+v", consent)
	}
	if consent.ConfirmTime != nil || consent.EndTime != nil || consent.Mailable() {
		t.Fatalf("a new consent is mailable before its confirmation: %+v", consent)
	}

	// any other surface is the Settings row; oversized fields are cut to
	// their columns
	consent, _ = productUpdatesConsentFromArgs(&model.AccountPreferencesSetArgs{
		ProductUpdates:      true,
		ProductUpdatesEmail: "a@b.co",
		Consent: &model.ProductUpdatesConsent{
			TextVersion: "product_updates_email_1",
			Platform:    strings.Repeat("p", 40),
			AppVersion:  strings.Repeat("9", 100),
			Locale:      strings.Repeat("l", 50),
			Surface:     "elsewhere",
		},
	}, networkId, true, now)
	if consent.ConsentSurface != "settings" || len(consent.ConsentPlatform) != 16 || len(consent.ConsentAppVersion) != 64 || len(consent.ConsentLocale) != 32 || !consent.ConsentNoMarketing {
		t.Fatalf("bounded evidence %+v", consent)
	}
}

func TestProductUpdatesConsentRefusals(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	consent := &model.ProductUpdatesConsent{TextVersion: "product_updates_email_1", Platform: "android", Surface: "settings"}
	for _, c := range []struct {
		args    *model.AccountPreferencesSetArgs
		refusal string
	}{
		{&model.AccountPreferencesSetArgs{ProductUpdates: true, ProductUpdatesEmail: "nope", Consent: consent}, "invalid"},
		{&model.AccountPreferencesSetArgs{ProductUpdates: true, ProductUpdatesEmail: " ", Consent: consent}, "empty"},
		// an address without the consent it was agreed under
		{&model.AccountPreferencesSetArgs{ProductUpdates: true, ProductUpdatesEmail: "a@b.co"}, "consent_required"},
		{&model.AccountPreferencesSetArgs{ProductUpdates: true, ProductUpdatesEmail: "a@b.co", Consent: &model.ProductUpdatesConsent{}}, "consent_required"},
		{&model.AccountPreferencesSetArgs{ProductUpdates: true, ProductUpdatesEmail: "a@b.co", Consent: &model.ProductUpdatesConsent{TextVersion: "Not A Version"}}, "consent_required"},
	} {
		if row, refusal := productUpdatesConsentFromArgs(c.args, server.NewId(), false, now); refusal != c.refusal || row != nil {
			t.Errorf("%+v: %q %+v, want %q", c.args, refusal, row, c.refusal)
		}
	}
}

// GET /preferences shows the live address and its confirmation; an email
// login shows no address; an ended address is not shown.
func TestProductUpdatesEmailState(t *testing.T) {
	sent := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	confirmed := sent.Add(time.Hour)
	ended := sent.Add(2 * time.Hour)

	if state := productUpdatesEmailState(true, &model.ProductUpdatesEmail{Email: "a@b.co"}); !state.EmailLogin || state.Email != "" {
		t.Fatalf("email login %+v", state)
	}
	if state := productUpdatesEmailState(false, nil); state.EmailLogin || state.Email != "" || state.Confirmed {
		t.Fatalf("none %+v", state)
	}
	pending := productUpdatesEmailState(false, &model.ProductUpdatesEmail{Email: "a@b.co", ConfirmSentTime: &sent})
	if pending.Email != "a@b.co" || pending.Confirmed || pending.ConfirmSentAt != "2026-12-03T10:00:00Z" {
		t.Fatalf("pending %+v", pending)
	}
	live := productUpdatesEmailState(false, &model.ProductUpdatesEmail{Email: "a@b.co", ConfirmSentTime: &sent, ConfirmTime: &confirmed})
	if live.Email != "a@b.co" || !live.Confirmed || live.ConfirmSentAt != "" {
		t.Fatalf("confirmed %+v", live)
	}
	gone := productUpdatesEmailState(false, &model.ProductUpdatesEmail{Email: "a@b.co", ConfirmTime: &confirmed, EndTime: &ended, EndReason: model.ProductUpdatesEmailEndSettings})
	if gone.Email != "" || gone.Confirmed {
		t.Fatalf("ended %+v", gone)
	}
}

// At most 3 confirmation emails a day per network and per address, and a
// minute apart.
func TestProductUpdatesEmailRateLimited(t *testing.T) {
	settings := DefaultProductUpdatesEmailSettings()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	recent := now.Add(-30 * time.Second)
	earlier := now.Add(-2 * time.Minute)
	for _, c := range []struct {
		networkSends int
		addressSends int
		lastSent     *time.Time
		limited      bool
	}{
		{0, 0, nil, false},
		{2, 2, &earlier, false},
		{3, 0, nil, true},
		{0, 3, nil, true},
		{0, 0, &recent, true},
	} {
		if limited := productUpdatesEmailRateLimited(settings, c.networkSends, c.addressSends, c.lastSent, now); limited != c.limited {
			t.Errorf("%+v: limited %t", c, limited)
		}
	}
}

func TestProductUpdatesConfirmTokenAndLink(t *testing.T) {
	token, tokenHash, err := newProductUpdatesConfirmToken()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != 32 {
		t.Fatalf("token %q", token)
	}
	sum := sha256.Sum256([]byte(token))
	if string(tokenHash) != string(sum[:]) || string(productUpdatesConfirmTokenHash(" "+token+" ")) != string(sum[:]) {
		t.Fatal("the row keeps the token's SHA-256")
	}
	other, _, _ := newProductUpdatesConfirmToken()
	if other == token {
		t.Fatal("two tokens are the same")
	}
	if productUpdatesConfirmTokenHash("") != nil || productUpdatesConfirmTokenHash(strings.Repeat("a", 129)) != nil {
		t.Fatal("an empty or oversized token hashes")
	}
	if link := productUpdatesConfirmUrl(DefaultProductUpdatesEmailSettings(), token); link != "https://ur.io/email/confirm?t="+token {
		t.Fatalf("link %q", link)
	}
}

func TestProductUpdatesConfirmLanguage(t *testing.T) {
	for tag, language := range map[string]string{
		"":           "en",
		"en-US":      "en",
		"de-DE":      "de",
		"de":         "de",
		"fr_CA":      "fr",
		"es":         "es",
		"es-ES":      "es",
		"es-MX":      "es-MX",
		"es-AR":      "es-419",
		"es-419":     "es-419",
		"pt":         "pt",
		"pt-BR":      "pt-BR",
		"pt-PT":      "pt-PT",
		"zh":         "zh",
		"zh-CN":      "zh",
		"zh-Hans-CN": "zh",
		"zh-Hant-TW": "zh-HK",
		"zh-HK":      "zh-HK",
		"iw-IL":      "he",
		"in":         "id",
		"fa-IR":      "fa",
		"xx-YY":      "en",
	} {
		if got := productUpdatesConfirmLanguage(tag); got != language {
			t.Errorf("%q: %q, want %q", tag, got, language)
		}
	}
}

func TestProductUpdatesConfirmStringsHaveEveryLanguage(t *testing.T) {
	if len(productUpdatesConfirmLanguages) != 30 {
		t.Fatalf("%d languages, the apps have 30", len(productUpdatesConfirmLanguages))
	}
	for key, translations := range productUpdatesConfirmStrings {
		for _, language := range productUpdatesConfirmLanguages {
			text := strings.TrimSpace(translations[language])
			if text == "" {
				t.Errorf("%s has no %s", key, language)
			}
			if key == "note" && !strings.Contains(text, "{days}") {
				t.Errorf("note[%s] does not name the days", language)
			}
		}
	}
}

// Every language renders: the subject, the button's link in both parts, the
// days filled in, the direction of the language. The email is an account
// message with nothing promotional in it.
func TestProductUpdatesConfirmEmailRendersEveryLanguage(t *testing.T) {
	const link = "https://ur.io/email/confirm?t=abc_DEF-123"
	for _, language := range productUpdatesConfirmLanguages {
		template := &ProductUpdatesConfirmTemplate{ConfirmUrl: link, Lang: language, ValidDays: 14}
		subject, bodyHtml, bodyText, err := RenderEmailTemplate(template)
		if err != nil {
			t.Fatalf("%s: %s", language, err)
		}
		if subject != productUpdatesConfirmStrings["subject"][language] {
			t.Errorf("%s subject %q", language, subject)
		}
		if !strings.Contains(bodyHtml, `href="`+link+`"`) || !strings.Contains(bodyText, link) {
			t.Errorf("%s: the link is missing", language)
		}
		if strings.Contains(bodyHtml, "{days}") || strings.Contains(bodyText, "{days}") || !strings.Contains(bodyText, "14") {
			t.Errorf("%s: the days are not filled in", language)
		}
		wantDir := "ltr"
		if language == "ar" || language == "fa" || language == "he" {
			wantDir = "rtl"
		}
		if !strings.Contains(bodyHtml, `dir="`+wantDir+`"`) {
			t.Errorf("%s: not %s", language, wantDir)
		}
		for _, promotional := range []string{"% off", "discount", "offer", "Pro "} {
			if strings.Contains(bodyText, promotional) {
				t.Errorf("%s: the confirmation carries %q", language, promotional)
			}
		}
	}
}

// The prompt's events are accepted from the apps and carry no test's arm: the
// prompt is outside the reminder test.
func TestProductUpdatesPromptEventsAreAcceptedUnstamped(t *testing.T) {
	assignments := map[string]*model.ExperimentAssignment{
		model.ExperimentSurfaceReengageReminder: {ExperimentId: "reengage_reminder_1", Variant: "holdout"},
	}
	for _, name := range []string{model.EventProductUpdatesPromptShown, model.EventProductUpdatesPromptOpened, model.EventProductUpdatesPromptDismissed} {
		if _, err := model.ValidateClientEvent(name, map[string]any{"connected_days": float64(7)}); err != nil {
			t.Errorf("%s: %s", name, err)
		}
		if assignment := clientEventAssignment(assignments, &model.OnboardingEvent{Name: name}); assignment != nil {
			t.Errorf("%s is stamped with %+v", name, assignment)
		}
	}
}
