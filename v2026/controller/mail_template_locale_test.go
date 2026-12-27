package controller

// What the mail programs keep of a reader's languages (owner decision 27,
// 2026-12-11; mail_template_locale.go): each language only as the template
// locale it resolves to, never the reported tag, whose region names a
// country; Brevo's LOCALE alike. The device's own zone stays (item 18).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
)

// The template locales a language resolves to, over every email's: a region
// is kept only where a template is written for it (es-419, pt-BR, zh-HK), a
// template locale is itself, and Turkish and Persian, which the trial mail is
// written in, are kept for it.
func TestMailTemplateLocale(t *testing.T) {
	settings := onboarding.DefaultMailLanguageSettings()
	for tag, want := range map[string]string{
		"en-IN":      "en",
		"en-US":      "en",
		"hi-IN":      "hi",
		"es-AR":      "es-419",
		"es-ES":      "es",
		"es-MX":      "es-MX",
		"pt_BR":      "pt-BR",
		"zh-Hant-TW": "zh-HK",
		"ja-JP":      "ja",
		"tr-TR":      "tr",
		"fa-IR":      "fa",
		"ca-ES":      "",
		"da-DK":      "",
		"ta":         "",
		"":           "",
	} {
		if got := mailTemplateLocale(tag, settings); got != want {
			t.Errorf("%q keeps %q, want %q", tag, got, want)
		}
		if got := onboardingTemplateLocale(tag, settings); got != want {
			t.Errorf("an onboarding row's %q keeps %q, want %q", tag, got, want)
		}
	}
	for _, locale := range mailTemplateLocales() {
		if got := mailTemplateLocale(locale, settings); got != locale {
			t.Errorf("the template locale %q keeps %q", locale, got)
		}
	}
	if got := mailTemplateLanguages([]string{"ca-ES", "es-ES", "es", "en-GB", "en-US", "ta"}, settings); !slices.Equal(got, []string{"es", "en"}) {
		t.Errorf("a list keeps %v", got)
	}
}

// A sign-up keeps its languages as template locales and the device's zone
// as it reported it; the enrollment keeps the template locale of the
// browser's first language; a device's locale on auth-client is kept the
// same way, and one no template serves leaves the row's; Brevo's LOCALE is
// the row's template locale, for a row kept before too.
func TestMailKeepsOnlyTheTemplateLocales(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		userAuth := model.Testing_CreateNetwork(ctx, networkId, "synthetic-template-locales", userId)
		createSession := session.NewLocalClientSession(ctx, "", nil)
		defer createSession.Cancel()
		createSession.Header = map[string][]string{"Accept-Language": {"en-IN,hi-IN;q=0.9,ta;q=0.8,es-AR;q=0.7"}}
		result := &model.NetworkCreateResult{Network: &model.NetworkCreateResultNetwork{NetworkId: networkId}, UserAuth: &userAuth}

		recordNetworkCreateMailContextPostPrimary(result, &model.NetworkCreateArgs{TimeZone: "Asia/Kolkata"}, createSession)
		mailContext := model.GetNetworkMailContext(ctx, networkId)
		if mailContext == nil || !slices.Equal(mailContext.Languages, []string{"en", "hi", "es-419"}) {
			t.Fatalf("the sign-up keeps %+v, want [en hi es-419]", mailContext)
		}
		if mailContext.TimeZone != "Asia/Kolkata" {
			t.Fatalf("the sign-up's zone is %q, want the device's", mailContext.TimeZone)
		}

		enrollNetworkCreateOnboardingPostPrimary(result, createSession)
		row := model.GetNetworkOnboarding(ctx, networkId)
		if row == nil || row.Locale != "en" {
			t.Fatalf("the enrollment keeps %+v, want the locale en", row)
		}

		deviceSession := session.NewLocalClientSession(ctx, "", &session.ByJwt{NetworkId: networkId, UserId: userId})
		defer deviceSession.Cancel()
		for _, c := range []struct {
			locale string
			want   string
		}{
			{"pt_BR", "pt-BR"},
			{"tr-TR", "tr"},
			// no template: the row keeps what it had
			{"da-DK", "tr"},
		} {
			RecordOnboardingClientContext(deviceSession, networkId, c.locale, "")
			if row := model.GetNetworkOnboarding(ctx, networkId); row.Locale != c.want {
				t.Fatalf("after the device reported %q the row keeps %q, want %q", c.locale, row.Locale, c.want)
			}
		}

		// Brevo's LOCALE
		var contactsLock sync.Mutex
		contacts := []map[string]any{}
		testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/contacts") {
				body, _ := io.ReadAll(r.Body)
				var contact map[string]any
				_ = json.Unmarshal(body, &contact)
				contactsLock.Lock()
				contacts = append(contacts, contact)
				contactsLock.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":1}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		previousBaseUrl, previousApiKey := brevoApiBaseUrl, brevoApiKey
		brevoApiBaseUrl = testServer.URL + "/v3"
		brevoApiKey = func() string { return "synthetic-brevo-key" }
		defer func() {
			testServer.Close()
			brevoApiBaseUrl, brevoApiKey = previousBaseUrl, previousApiKey
		}()
		for _, c := range []struct {
			locale string
			want   string
		}{
			{"tr", "tr"},
			// a row kept before
			{"en-IN", "en"},
			{"ca-ES", ""},
		} {
			if err := brevoUpsertOnboardingContact(ctx, "synthetic-template-locales@example.com", &model.NetworkOnboarding{NetworkId: networkId, Platform: onboarding.PlatformWeb, Locale: c.locale}); err != nil {
				t.Fatal(err)
			}
			contactsLock.Lock()
			if len(contacts) == 0 {
				contactsLock.Unlock()
				t.Fatalf("no contact upsert for the locale %q", c.locale)
			}
			attributes, _ := contacts[len(contacts)-1]["attributes"].(map[string]any)
			contactsLock.Unlock()
			if got, ok := attributes["LOCALE"].(string); !ok || got != c.want {
				t.Fatalf("Brevo's LOCALE for the row's %q is %#v, want %q", c.locale, attributes["LOCALE"], c.want)
			}
		}
	})
}

// The languages kept before are rewritten as the template locales they
// resolve to: a network's list, in order, once, and an onboarding row's
// locale, "" for one no template serves, exited rows included; template
// locales are passed over, and a second run changes nothing.
func TestReplaceKeptMailLanguages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		lists := map[string]struct {
			kept []string
			want []string
		}{
			"india":    {[]string{"en-IN", "hi-IN", "ta"}, []string{"en", "hi"}},
			"catalan":  {[]string{"ca-ES", "es-ES", "es"}, []string{"es"}},
			"none":     {[]string{"ca"}, []string{}},
			"template": {[]string{"es-MX", "en"}, []string{"es-MX", "en"}},
			"empty":    {[]string{}, []string{}},
		}
		listIds := map[string]server.Id{}
		for name, list := range lists {
			listIds[name] = server.NewId()
			exec(
				`INSERT INTO network_mail_context (network_id, time_zone, languages, update_time) VALUES ($1, 'Asia/Kolkata', $2, $3)`,
				listIds[name], list.kept, now,
			)
		}
		locales := map[string]struct {
			kept   string
			want   string
			exited bool
		}{
			"germany":  {"de-DE", "de", false},
			"taiwan":   {"zh-Hant-TW", "zh-HK", true},
			"catalan":  {"ca-ES", "", false},
			"template": {"pt-BR", "pt-BR", false},
			"empty":    {"", "", false},
		}
		localeIds := map[string]server.Id{}
		for name, locale := range locales {
			localeIds[name] = server.NewId()
			var exitedAt any
			if locale.exited {
				exitedAt = now
			}
			exec(
				`INSERT INTO network_onboarding (network_id, created_at, email, locale, exited_at) VALUES ($1, $2, true, $3, $4)`,
				localeIds[name], now, locale.kept, exitedAt,
			)
		}

		// three lists and three locales to rewrite
		if replaced := ReplaceKeptMailLanguages(ctx); replaced != 6 {
			t.Fatalf("the replacement changed %d rows, want 6", replaced)
		}
		for name, list := range lists {
			mailContext := model.GetNetworkMailContext(ctx, listIds[name])
			if mailContext == nil || !slices.Equal(mailContext.Languages, list.want) || mailContext.TimeZone != "Asia/Kolkata" {
				t.Errorf("%s: %+v, want the languages %v and the zone", name, mailContext, list.want)
			}
		}
		for name, locale := range locales {
			var kept string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT locale FROM network_onboarding WHERE network_id = $1`, localeIds[name]).Scan(&kept))
			})
			if kept != locale.want {
				t.Errorf("%s: the row keeps %q, want %q", name, kept, locale.want)
			}
		}
		if replaced := ReplaceKeptMailLanguages(ctx); replaced != 0 {
			t.Fatalf("a second run changed %d rows", replaced)
		}
	})
}
