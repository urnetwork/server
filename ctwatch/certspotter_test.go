package ctwatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// A page as the API sent it on 2026-12-09 (one issuance, synthetic hashes
// and a name that is nobody's).
const testIssuancePageJson = `[{"id":"17000000002","tbs_sha256":"aa00000000000000000000000000000000000000000000000000000000000001","cert_sha256":"bb00000000000000000000000000000000000000000000000000000000000001","dns_names":["unknown.ur.example","www.example.org"],"pubkey_sha256":"cc00000000000000000000000000000000000000000000000000000000000001","issuer":{"friendly_name":"Let's Encrypt","caa_domains":["letsencrypt.org"],"pubkey_sha256":"dd00000000000000000000000000000000000000000000000000000000000001","name":"C=US, O=Let's Encrypt, CN=YE2"},"not_before":"2026-10-24T12:00:00Z","not_after":"2027-01-22T12:00:00Z","revoked":false}]`

// A question names the domain, its subdomains, the three expansions the judge
// reads and the cursor; a page parses with its issuances in order.
func TestListIssuancesAsksWithTheCursor(t *testing.T) {
	var gotQuery map[string][]string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotQuery = request.URL.Query()
		writer.Header().Set("Content-Type", "application/json")
		writer.Write([]byte(testIssuancePageJson))
	}))
	defer server.Close()
	settings := DefaultCertSpotterSettings()
	settings.IssuancesUrl = server.URL + "/v1/issuances"
	page, err := NewCertSpotterClient(server.Client(), settings).ListIssuances(context.Background(), "ur.example", "17000000001")
	if err != nil {
		t.Fatal(err)
	}
	if gotQuery["domain"][0] != "ur.example" || gotQuery["include_subdomains"][0] != "true" || gotQuery["after"][0] != "17000000001" ||
		!slices.Equal(gotQuery["expand"], []string{"dns_names", "issuer", "issuer.caa_domains"}) {
		t.Fatalf("query = %v", gotQuery)
	}
	if len(page.Issuances) != 1 || page.RetryAfter != 0 {
		t.Fatalf("page = %+v", page)
	}
	issuance := page.Issuances[0]
	if issuance.Id != "17000000002" || issuance.Issuer.FriendlyName != "Let's Encrypt" || !slices.Equal(issuance.Issuer.CaaDomains, []string{"letsencrypt.org"}) ||
		!slices.Equal(issuance.DnsNames, []string{"unknown.ur.example", "www.example.org"}) ||
		!issuance.NotAfter.Equal(time.Date(2027, 1, 22, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("issuance = %+v", *issuance)
	}
	// the first question has no cursor
	if _, err := NewCertSpotterClient(server.Client(), settings).ListIssuances(context.Background(), "ur.example", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotQuery["after"]; ok {
		t.Fatalf("a first question sends a cursor: %v", gotQuery)
	}
}

// An empty page carries the API's Retry-After; a rate limit, whether by its
// status or its error code, is a RateLimitedError with the wait; another
// error is an ApiError; a body too large or an issuance without an id is
// refused.
func TestListIssuancesAnswers(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		header map[string]string
		body   string
		check  func(t *testing.T, page *IssuancePage, err error)
	}{
		{
			name: "caught up", status: 200, header: map[string]string{"Retry-After": "3600"}, body: "[]",
			check: func(t *testing.T, page *IssuancePage, err error) {
				if err != nil || len(page.Issuances) != 0 || page.RetryAfter != time.Hour {
					t.Fatalf("page %+v err %v", page, err)
				}
			},
		},
		{
			name: "rate limited", status: 429, header: map[string]string{"Retry-After": "1200"}, body: `{"code":"rate_limited","message":"Client request rate has exceeded what your subscription allows"}`,
			check: func(t *testing.T, page *IssuancePage, err error) {
				var rateLimited *RateLimitedError
				if !errors.As(err, &rateLimited) || rateLimited.RetryAfter != 20*time.Minute {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "rate limited by code", status: 403, body: `{"code":"rate_limited"}`,
			check: func(t *testing.T, page *IssuancePage, err error) {
				var rateLimited *RateLimitedError
				if !errors.As(err, &rateLimited) || rateLimited.RetryAfter != 0 {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "bad request", status: 400, body: `{"code":"invalid_domain","message":"..."}`,
			check: func(t *testing.T, page *IssuancePage, err error) {
				var apiError *ApiError
				if !errors.As(err, &apiError) || apiError.StatusCode != 400 || apiError.Code != "invalid_domain" {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "server error", status: 502, body: "<html>bad gateway</html>",
			check: func(t *testing.T, page *IssuancePage, err error) {
				var apiError *ApiError
				if !errors.As(err, &apiError) || apiError.StatusCode != 502 || apiError.Code != "" {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "too large", status: 200, body: "[" + strings.Repeat(" ", 2048) + "]",
			check: func(t *testing.T, page *IssuancePage, err error) {
				if err == nil || !strings.Contains(err.Error(), "too large") {
					t.Fatalf("err %v", err)
				}
			},
		},
		{
			name: "no id", status: 200, body: `[{"tbs_sha256":"aa"}]`,
			check: func(t *testing.T, page *IssuancePage, err error) {
				if err == nil {
					t.Fatal("an issuance without an id was accepted")
				}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				for key, value := range c.header {
					writer.Header().Set(key, value)
				}
				writer.WriteHeader(c.status)
				writer.Write([]byte(c.body))
			}))
			defer server.Close()
			settings := DefaultCertSpotterSettings()
			settings.IssuancesUrl = server.URL
			settings.MaxResponseBytes = 1024
			page, err := NewCertSpotterClient(server.Client(), settings).ListIssuances(context.Background(), "ur.io", "")
			c.check(t, page, err)
		})
	}
}
