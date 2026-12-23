package api

// The one-click unsubscribe link through the API's own route table, with no
// credential and no cookie (RFC 8058): a GET answers a confirmation page that
// changes nothing, and a POST of a link that is not well formed is refused
// before any database read. Neither redirects, sets a cookie or may be cached.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/router"
)

// A well formed token of the epoch earnings stream (version 1, stream 2, a
// network id, a MAC); the GET page reads only its stream.
const emailUnsubscribeRouteTestToken = "AQIAAAAAAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAAAAAAAA"

func emailUnsubscribeRouteServe(t *testing.T, method string, path string, body string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(server.WithoutPostgres(context.Background()))
	defer cancel()
	routes := router.NewRouter(ctx, Routes())
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Cookie", "synthetic=1")
	recorder := httptest.NewRecorder()
	routes.ServeHTTP(recorder, req)
	if attempts := server.PacketPostgresAttempts(ctx); attempts != 0 {
		t.Fatalf("%s %s read the database %d times", method, path, attempts)
	}
	return recorder
}

func emailUnsubscribeRouteCheckHeaders(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	header := recorder.Header()
	if !strings.HasPrefix(header.Get("Content-Type"), "text/html") || header.Get("Cache-Control") != "no-store" {
		t.Errorf("Content-Type %q, Cache-Control %q", header.Get("Content-Type"), header.Get("Cache-Control"))
	}
	if header.Get("Location") != "" || header.Get("Set-Cookie") != "" {
		t.Errorf("Location %q, Set-Cookie %q: the link must not redirect or set a cookie", header.Get("Location"), header.Get("Set-Cookie"))
	}
}

func TestEmailUnsubscribeGetShowsAPageThatPostsOneClick(t *testing.T) {
	recorder := emailUnsubscribeRouteServe(t, http.MethodGet, "/email/unsubscribe/"+emailUnsubscribeRouteTestToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET answered %d: %s", recorder.Code, recorder.Body.String())
	}
	emailUnsubscribeRouteCheckHeaders(t, recorder)
	page := recorder.Body.String()
	for _, want := range []string{`<form method="post">`, `name="List-Unsubscribe" value="One-Click"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

func TestEmailUnsubscribePostOfAMalformedLinkIsRefused(t *testing.T) {
	for _, token := range []string{"not-a-token", strings.Repeat("A", 46), emailUnsubscribeRouteTestToken + "AA"} {
		recorder := emailUnsubscribeRouteServe(t, http.MethodPost, "/email/unsubscribe/"+token, "List-Unsubscribe=One-Click")
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("POST %s answered %d, want 400", token, recorder.Code)
		}
		emailUnsubscribeRouteCheckHeaders(t, recorder)
	}
}
