package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The Windows app's events never reached the table: its locale was MRT's
// Language qualifier, the user's languages separated by semicolons, and every
// event was refused because that list is not one token. Builds already
// installed keep sending the list until they update, so the server reads a
// list's first language, the one the app's strings resolved with.
func TestNormalizeClientEventReadsALocaleListAsItsFirstLanguage(t *testing.T) {
	now := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	cases := []struct {
		locale         string
		expectedLocale string
	}{
		// MRT's Language qualifier
		{locale: "en-US;zh-Hans-CN", expectedLocale: "en-US"},
		{locale: "zh-Hans-CN;en-US;fa-IR", expectedLocale: "zh-Hans-CN"},
		// an Accept-Language style list
		{locale: "de-DE,de;q=0.9", expectedLocale: "de-DE"},
		// an Apple locale identifier with ICU keywords
		{locale: "en_US@calendar=japanese", expectedLocale: "en_US"},
		// one tag is itself
		{locale: "pt-BR", expectedLocale: "pt-BR"},
	}
	for _, c := range cases {
		event, err := normalizeClientEvent(&ClientEvent{
			Name:       model.EventConnectFirst,
			Platform:   "windows",
			AppVersion: "2026.11.28-1111314070",
			Locale:     c.locale,
			Session:    "s_0123456789abcdef",
		}, now)
		if err != nil {
			t.Errorf("locale %q: refused: %v", c.locale, err)
			continue
		}
		connect.AssertEqual(t, c.expectedLocale, event.Locale)
		connect.AssertEqual(t, "windows", event.Platform)
	}

	// a locale that is still not one token is refused, as before
	_, err := normalizeClientEvent(&ClientEvent{
		Name:     model.EventConnectFirst,
		Platform: "windows",
		Locale:   strings.Repeat("a", 33) + ";en-US",
	}, now)
	connect.AssertEqual(t, true, err != nil)
}
