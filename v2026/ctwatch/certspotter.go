package ctwatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// A client of Cert Spotter's issuance search (GET /v1/issuances), without an
// API key. Unauthenticated questions are rate limited (the API's
// x-ratelimit-limit read 10 an hour on 2026-12-09), so the caller asks
// sparingly and pages with the cursor instead of asking again from the start.
// Safe for concurrent use.
type CertSpotterClient struct {
	httpClient *http.Client
	settings   *CertSpotterSettings
}

// The tunables of the client.
type CertSpotterSettings struct {
	// The issuances endpoint.
	IssuancesUrl string
	// The most bytes of one response body read. A page holds at most 100
	// issuances of a few hundred bytes each.
	MaxResponseBytes int64
}

func DefaultCertSpotterSettings() *CertSpotterSettings {
	return &CertSpotterSettings{
		IssuancesUrl:     "https://api.certspotter.com/v1/issuances",
		MaxResponseBytes: 8 * 1024 * 1024,
	}
}

// NewCertSpotterClient asks through httpClient, whose timeout bounds each
// question.
func NewCertSpotterClient(httpClient *http.Client, settings *CertSpotterSettings) *CertSpotterClient {
	return &CertSpotterClient{httpClient: httpClient, settings: settings}
}

// One page of a domain's issuances, in the order Cert Spotter discovered them.
type IssuancePage struct {
	Issuances []*Issuance
	// How long the API asks the caller to wait before asking again, from its
	// Retry-After header: set on an empty page, which means the caller has
	// read every issuance discovered so far. Zero when absent.
	RetryAfter time.Duration
}

// The API refused the question for its rate limit.
type RateLimitedError struct {
	// from the Retry-After header, zero when absent
	RetryAfter time.Duration
}

func (self *RateLimitedError) Error() string {
	return "cert spotter rate limited the question"
}

// The API answered with an error other than a rate limit.
type ApiError struct {
	StatusCode int
	// the error object's code, "" when the body was not one
	Code string
}

func (self *ApiError) Error() string {
	if self.Code != "" {
		return fmt.Sprintf("cert spotter answered %d %s", self.StatusCode, self.Code)
	}
	return fmt.Sprintf("cert spotter answered %d", self.StatusCode)
}

// ListIssuances reads the next page of domain's unexpired issuances, its
// subdomains' included, with their names and issuer: the issuances discovered
// after the one whose id is after, or from the first discovered when after is
// "". An empty page means none newer is known yet.
func (self *CertSpotterClient) ListIssuances(ctx context.Context, domain string, after string) (*IssuancePage, error) {
	query := url.Values{}
	query.Set("domain", domain)
	query.Set("include_subdomains", "true")
	query.Add("expand", "dns_names")
	query.Add("expand", "issuer")
	query.Add("expand", "issuer.caa_domains")
	if after != "" {
		query.Set("after", after)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, self.settings.IssuancesUrl+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := self.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, self.settings.MaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if self.settings.MaxResponseBytes < int64(len(body)) {
		return nil, errors.New("cert spotter response is too large")
	}
	retryAfter := parseRetryAfter(response.Header.Get("Retry-After"))
	if response.StatusCode != http.StatusOK {
		var apiError struct {
			Code string `json:"code"`
		}
		json.Unmarshal(body, &apiError)
		if response.StatusCode == http.StatusTooManyRequests || apiError.Code == "rate_limited" {
			return nil, &RateLimitedError{RetryAfter: retryAfter}
		}
		return nil, &ApiError{StatusCode: response.StatusCode, Code: apiError.Code}
	}
	page := &IssuancePage{Issuances: []*Issuance{}, RetryAfter: retryAfter}
	if err := json.Unmarshal(body, &page.Issuances); err != nil {
		return nil, fmt.Errorf("cert spotter response: %w", err)
	}
	for _, issuance := range page.Issuances {
		if issuance == nil || issuance.Id == "" {
			return nil, errors.New("cert spotter response has an issuance without an id")
		}
	}
	return page, nil
}

// A Retry-After value in seconds; zero for one absent or not in seconds.
func parseRetryAfter(value string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}
