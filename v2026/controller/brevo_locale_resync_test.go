package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
)

// The re-sync sends each onboarding contact of a network with an email login
// its row's template locale as LOCALE, with an update that makes no contact:
// a region tag kept before goes as its template locale, a template locale as
// itself and a language no template serves as none; a network without an
// email login is not sent, and a contact Brevo does not have is skipped. A
// 429 is waited out and the contact sent again. Nothing is sent while the
// release before may still run; a run that fails ends after the last contact
// it finished, the next resumes after it, and a run after the end sends
// nothing.
func TestResyncBrevoOnboardingLocales(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()

		// a Brevo stand-in: each update by address, in order
		type put struct {
			email  string
			locale string
		}
		var stateLock sync.Mutex
		puts := []put{}
		missing := map[string]bool{}
		limitOnce := map[string]bool{}
		failing := map[string]bool{}
		testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			email, ok := strings.CutPrefix(r.URL.Path, "/v3/contacts/")
			if r.Method != http.MethodPut || !ok || r.URL.Query().Get("identifierType") != "email_id" || r.Header.Get("api-key") != "synthetic-brevo-key" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var args struct {
				Attributes map[string]string `json:"attributes"`
			}
			if err := json.Unmarshal(body, &args); err != nil || len(args.Attributes) != 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			locale, ok := args.Attributes["LOCALE"]
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			switch {
			case missing[email]:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":"document_not_found","message":"Contact does not exist"}`))
			case limitOnce[email]:
				delete(limitOnce, email)
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
			case failing[email]:
				w.WriteHeader(http.StatusBadGateway)
			default:
				puts = append(puts, put{email: email, locale: locale})
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		previousBaseUrl, previousApiKey := brevoApiBaseUrl, brevoApiKey
		brevoApiBaseUrl = testServer.URL + "/v3"
		brevoApiKey = func() string { return "synthetic-brevo-key" }
		defer func() {
			testServer.Close()
			brevoApiBaseUrl, brevoApiKey = previousBaseUrl, previousApiKey
		}()
		sent := func() []put {
			stateLock.Lock()
			defer stateLock.Unlock()
			return slices.Clone(puts)
		}

		// the onboarding rows, as the release before and the replacement left
		// them, in network id order
		type fixture struct {
			name   string
			locale string
			email  bool
		}
		fixtures := []fixture{
			{"region", "en-US", true},
			{"template", "pt-BR", true},
			{"none", "ca-ES", true},
			{"no-email", "fr-FR", false},
			{"gone", "de-DE", true},
			{"limited", "zh-Hant-TW", true},
			{"failing", "es-AR", true},
		}
		networkIds := []server.Id{}
		for range fixtures {
			networkIds = append(networkIds, server.NewId())
		}
		slices.SortFunc(networkIds, func(a server.Id, b server.Id) int {
			return strings.Compare(a.String(), b.String())
		})
		emails := map[string]string{}
		for i, f := range fixtures {
			email := model.Testing_CreateNetwork(ctx, networkIds[i], "synthetic-locale-resync-"+f.name, server.NewId())
			emails[f.name] = email
			row := &model.NetworkOnboarding{
				NetworkId: networkIds[i],
				CreatedAt: now,
				Email:     f.email,
				Platform:  onboarding.PlatformWeb,
				Locale:    f.locale,
			}
			if !model.CreateNetworkOnboarding(ctx, row) {
				t.Fatalf("onboarding row %s not created", f.name)
			}
		}
		stateLock.Lock()
		missing[emails["gone"]] = true
		limitOnce[emails["limited"]] = true
		failing[emails["failing"]] = true
		stateLock.Unlock()

		settings := &BrevoLocaleResyncSettings{
			BatchSize:              2,
			MaxRetryAfterWait:      time.Minute,
			RetryWait:              time.Millisecond,
			MaxAttempts:            2,
			MaxConsecutiveRefusals: 20,
		}

		// while the release before may still run, nothing
		result, err := ResyncBrevoOnboardingLocales(ctx, settings)
		if err != nil || !result.Waiting || 0 < len(sent()) {
			t.Fatalf("within the window: %+v, %v, sent %v", result, err, sent())
		}
		giftZoneTestMigratedAt(t, ctx, `LOCALTIMESTAMP - interval '49 hours'`)

		// the failing contact ends the run after the contacts before it
		result, err = ResyncBrevoOnboardingLocales(ctx, settings)
		want := []put{
			{emails["region"], "en"},
			{emails["template"], "pt-BR"},
			{emails["none"], ""},
			{emails["limited"], "zh-HK"},
		}
		if err == nil || result.Done || result.Updated != 4 || result.Skipped != 1 || !slices.Equal(sent(), want) {
			t.Fatalf("the failing run: %+v, %v, sent %v, want %v", result, err, sent(), want)
		}

		// the next run resumes at the failing contact
		stateLock.Lock()
		delete(failing, emails["failing"])
		stateLock.Unlock()
		result, err = ResyncBrevoOnboardingLocales(ctx, settings)
		want = append(want, put{emails["failing"], "es-419"})
		if err != nil || !result.Done || result.Updated != 1 || result.Skipped != 0 || !slices.Equal(sent(), want) {
			t.Fatalf("the resumed run: %+v, %v, sent %v, want %v", result, err, sent(), want)
		}

		// done: a run after sends nothing
		result, err = ResyncBrevoOnboardingLocales(ctx, settings)
		if err != nil || !result.AlreadyDone || !slices.Equal(sent(), want) {
			t.Fatalf("after the end: %+v, %v, sent %v", result, err, sent())
		}
	})
}
