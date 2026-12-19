package controller

// The one-time re-sync of the onboarding contacts' Brevo LOCALE to the
// template locale their row keeps (owner decision 27, 2026-12-11;
// mail_template_locale.go). The release before gave a contact LOCALE as its
// row's locale, a region tag such as "en-US" or a language no template
// serves, when it made the contact at enrollment, and only an enrollment sends
// it, so a contact made before the deploy keeps that value. The rows were
// rewritten to template locales (ReplaceKeptMailLanguages, nightly from the
// deploy) with no record of what they kept, so the re-sync sends the contact
// of every onboarding row of a network with an email login its row's template
// locale, the value a contact already has included.
//
// Each contact is named by its network's admin email, the address the
// campaign sends to, and updated with PUT /contacts/{email}, which never makes
// a contact: one Brevo does not have, never made or removed since, stays
// gone. `bringyourctl db replace-kept-places` runs it once the release before
// is gone, as that release gives a contact it makes its row's tag. Paced under
// the contacts limit every contacts call of the account shares (10 a second,
// 36,000 an hour; product_updates_initial_sync.go), and a 429's wait is waited
// out. One-time and resumable: the last network it finished and its end are
// kept in redis, so a run cut short resumes after the last contact it
// finished, and a run after one that reached the end sends nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The re-sync's state in redis: the last network it finished, and when it
// reached the end.
const (
	brevoLocaleResyncStateKey   = "{brevo_locale}resync"
	brevoLocaleResyncAfterField = "after"
	brevoLocaleResyncDoneField  = "done"
)

// The operation a contact update's errors name.
const brevoOperationUpdateContact brevoProductUpdatesOperation = "update-contact"

// BrevoLocaleResyncSettings bound the re-sync.
type BrevoLocaleResyncSettings struct {
	// rows read from the database at a time, in network id order
	BatchSize int
	// the most Brevo calls a second, spaced evenly. 2, 7,200 an hour, leaves
	// the initial product-updates sync its 6 and the campaigns' upserts and
	// the per-user syncs 2 of the account's 10 a second, under its 36,000 an
	// hour. Non-positive does not pace (tests).
	CallsPerSecond float64
	// the longest wait a 429 can ask that the run takes; a longer one ends
	// the run with the 429, and a rerun resumes
	MaxRetryAfterWait time.Duration
	// the wait after a 429 that names none, and after a failed call before
	// the contact is sent again
	RetryWait time.Duration
	// sends of one contact that fail, a 429 included, before the run ends
	// with the last failure
	MaxAttempts int
	// contacts Brevo refuses in a row (a 400, as when the LOCALE attribute is
	// missing) before the run ends with the refusal
	MaxConsecutiveRefusals int
	// called after each batch with the run's tally so far; nil for none
	Progress func(result *BrevoLocaleResyncResult)
}

func DefaultBrevoLocaleResyncSettings() *BrevoLocaleResyncSettings {
	return &BrevoLocaleResyncSettings{
		BatchSize:              100,
		CallsPerSecond:         2,
		MaxRetryAfterWait:      15 * time.Minute,
		RetryWait:              10 * time.Second,
		MaxAttempts:            5,
		MaxConsecutiveRefusals: 20,
	}
}

// BrevoLocaleResyncResult is what one run did.
type BrevoLocaleResyncResult struct {
	// the release before may still run: nothing was sent
	Waiting bool
	// a run before reached the end: nothing was sent
	AlreadyDone bool
	// contacts whose LOCALE Brevo took
	Updated int64
	// rows of a network with no admin login, and contacts Brevo does not have
	// or refused
	Skipped int64
	// the run reached the last row and marked the re-sync done
	Done bool
}

// ResyncBrevoOnboardingLocales sends each onboarding contact its row's
// template locale as LOCALE, once, after the release before is gone (see
// above). Returns what it did; an error ends the run after the last contact
// it finished, which a rerun resumes from.
func ResyncBrevoOnboardingLocales(ctx context.Context, settings *BrevoLocaleResyncSettings) (*BrevoLocaleResyncResult, error) {
	result := &BrevoLocaleResyncResult{}
	if server.ReleaseBeforeMayRun(ctx, server.MailPolicyOutcomesSchemaVersion()) {
		result.Waiting = true
		return result, nil
	}
	var state map[string]string
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		state, err = r.HGetAll(ctx, brevoLocaleResyncStateKey).Result()
		server.Raise(err)
	})
	if state[brevoLocaleResyncDoneField] != "" {
		result.AlreadyDone = true
		return result, nil
	}
	after := server.Id{}
	if value := state[brevoLocaleResyncAfterField]; value != "" {
		if networkId, err := server.ParseId(value); err == nil {
			after = networkId
		}
	}
	finished := func(networkId server.Id) {
		after = networkId
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.HSet(ctx, brevoLocaleResyncStateKey, brevoLocaleResyncAfterField, networkId.String()).Err())
		})
	}

	languageSettings := model.Onboarding().EffectiveMailLanguageSettings()
	limiter := newProductUpdatesCallLimiter(settings.CallsPerSecond)
	clock := productUpdatesWallClock{}
	// the limiter's slots end only with the context
	deadline := time.Now().Add(100 * 365 * 24 * time.Hour)
	consecutiveRefusals := 0
	for {
		rows := model.ListNetworkOnboardingLocales(ctx, after, max(1, settings.BatchSize))
		for _, row := range rows {
			_, email, ok := model.GetNetworkAdminUserAuth(ctx, row.NetworkId)
			if !ok || email == "" {
				result.Skipped += 1
				finished(row.NetworkId)
				continue
			}
			attributes := map[string]string{
				"LOCALE": onboardingTemplateLocale(row.Locale, languageSettings),
			}
			for attempt := 1; ; attempt += 1 {
				if _, err := limiter.acquire(ctx, clock, deadline); err != nil {
					return result, err
				}
				err := brevoUpdateContactAttributes(ctx, email, attributes)
				var updateErr *brevoContactUpdateError
				var limited *brevoRateLimitError
				switch {
				case err == nil:
					result.Updated += 1
					consecutiveRefusals = 0
				case errors.Is(err, errBrevoContactMissing):
					result.Skipped += 1
					consecutiveRefusals = 0
				case errors.As(err, &updateErr) && updateErr.refused:
					result.Skipped += 1
					consecutiveRefusals += 1
					if 0 < settings.MaxConsecutiveRefusals && settings.MaxConsecutiveRefusals <= consecutiveRefusals {
						return result, err
					}
				case errors.As(err, &updateErr) && updateErr.fatal:
					return result, err
				default:
					// a 429, a failure of Brevo's or the transport's: wait, and
					// send the contact again
					wait := settings.RetryWait
					if errors.As(err, &limited) {
						if limitedWait, ok := limited.wait(clock.Now()); ok {
							wait = limitedWait
						}
						if settings.MaxRetryAfterWait < wait {
							return result, err
						}
					}
					if max(1, settings.MaxAttempts) <= attempt {
						return result, err
					}
					limiter.pause(clock.Now().Add(wait))
					continue
				}
				break
			}
			finished(row.NetworkId)
		}
		if settings.Progress != nil {
			settings.Progress(result)
		}
		if len(rows) < max(1, settings.BatchSize) {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.HSet(ctx, brevoLocaleResyncStateKey, brevoLocaleResyncDoneField, server.NowUtc().Format(time.RFC3339)).Err())
			})
			result.Done = true
			return result, nil
		}
	}
}

// Brevo has no contact with the address.
var errBrevoContactMissing = errors.New("no such contact in Brevo")

// A contact update Brevo did not take, by what the re-sync does with it.
type brevoContactUpdateError struct {
	err error
	// Brevo refused the contact (a 400 or a 422): skipped
	refused bool
	// the account cannot update contacts (a 401 or a 403): the run ends
	fatal bool
}

func (self *brevoContactUpdateError) Error() string {
	return self.err.Error()
}

type brevoContactUpdateArgs struct {
	Attributes map[string]string `json:"attributes"`
}

// brevoUpdateContactAttributes sets attributes of the contact with the address:
// PUT /contacts/{email}?identifierType=email_id, 204 with no body on success.
// It never makes a contact: errBrevoContactMissing when Brevo has none. A 429
// is a *brevoRateLimitError with its wait, any other failure a
// *brevoContactUpdateError; neither names the address.
func brevoUpdateContactAttributes(ctx context.Context, email string, attributes map[string]string) error {
	body, err := json.Marshal(&brevoContactUpdateArgs{Attributes: attributes})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s?identifierType=email_id", brevoApiUrl("contacts/"+brevoPathSegment(email)))
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return &brevoContactUpdateError{err: brevoProductUpdatesRequestError(brevoOperationUpdateContact, nil, err), fatal: true}
	}
	request.Header.Add("Content-Type", "application/json")
	brevoHeader(request.Header)
	response, err := server.DefaultHttpClient().Do(request)
	if err != nil {
		// the transport's error names the url, and so the address: not kept
		return &brevoContactUpdateError{err: brevoProductUpdatesRequestError(brevoOperationUpdateContact, nil, err)}
	}
	defer response.Body.Close()
	status := server.NewStatusFromResponse(response)
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil {
		return &brevoContactUpdateError{err: brevoProductUpdatesRequestError(brevoOperationUpdateContact, status, err)}
	}
	switch code := response.StatusCode; {
	case 200 <= code && code < 300:
		return nil
	case code == http.StatusTooManyRequests:
		bounded := func(value string) string {
			if brevoRateLimitHeaderLength < len(value) {
				return value[:brevoRateLimitHeaderLength]
			}
			return value
		}
		return &brevoRateLimitError{
			operation: brevoOperationUpdateContact,
			headers: brevoRateLimitHeaders{
				retryAfter: bounded(response.Header.Get("Retry-After")),
				reset:      bounded(response.Header.Get("x-sib-ratelimit-reset")),
			},
		}
	}
	r, _ := brevoResponseJsonObject[BrevoContactResult](response, responseBody)
	err = brevoProductUpdatesError(brevoOperationUpdateContact, status, r.Code, brevoFailureProviderRejection)
	switch code := response.StatusCode; {
	case code == http.StatusNotFound || r.Code == "document_not_found":
		return errBrevoContactMissing
	case code == http.StatusBadRequest || code == http.StatusUnprocessableEntity:
		return &brevoContactUpdateError{err: err, refused: true}
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return &brevoContactUpdateError{err: err, fatal: true}
	default:
		return &brevoContactUpdateError{err: err}
	}
}
