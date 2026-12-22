//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What Dana's agents write to outside her network, on the outside internet of her desk (user_safe_desk_test.go): her
// calendar at a CalDAV provider, and an issue tracker she connects by signing in to it. The provider and the issuer are
// computetest's; the tracker's API is this file's, taking only access tokens its issuer gave.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	safeTrackerId     = "tracker"
	safeTrackerIssuer = "id.tracker.example"
	safeTrackerApi    = "api.tracker.example"
	safeTrackerClient = "safe-desk-desktop"
	safeTrackerNotice = "connect:tracker"
	safeTrackerScope  = "issues.write"
	safeCalendarLabel = "personal"
	safeCalendarUser  = "dana"
)

// The compute block's keys that let Dana's calendars and connected services leave through the outside internet's exit.
func safeDeskServicesAcl() string {
	return fmt.Sprintf(`"calendar": {"enabled": true, "egress": "exits", "exit": %q}, "connect": {"enabled": true, "services": [%q], "generic": true, "egress": "exits", "exit": %q}`,
		worldOutsideExit, safeTrackerId, worldOutsideExit)
}

// The tracker's definition as a release's signed policy lists it: issues and comments are a member's own writes, an
// invitation reaches people.
func safeTrackerPolicy(policy *sidecar.ComputePolicy) {
	definitions, err := json.Marshal([]any{map[string]any{
		"id": safeTrackerId, "name": "Tracker",
		"issuer": map[string]any{"url": "https://" + safeTrackerIssuer + "/realms/desk", "discovery": "oidc"},
		"hosts":  []string{safeTrackerIssuer},
		"clients": []any{map[string]any{"platform": "desktop", "client_id": safeTrackerClient,
			"redirect": map[string]any{"kind": "loopback", "path": "/cb/" + safeTrackerId}}},
		"binding":  "per_client",
		"offline":  map[string]any{"kind": "scope", "scope": "offline_access"},
		"identity": map[string]any{"scopes": []string{"openid", "profile"}, "claim": "preferred_username"},
		"features": []any{map[string]any{"name": "issues", "scopes": []string{safeTrackerScope}, "tools": []string{},
			"words": []any{map[string]any{"locale": "en", "text": "Read and write issues"}}}},
		"api_hosts": map[string]any{"hosts": []string{safeTrackerApi}, "default": safeTrackerApi},
		"rules": []any{
			map[string]any{"class": "read", "methods": []string{"GET", "HEAD"}, "path": "/repos/**", "feature": "issues"},
			map[string]any{"class": "send", "methods": []string{"POST"}, "path": "/repos/*/*/invitations", "feature": "issues"},
			map[string]any{"class": "write", "methods": []string{"POST", "PATCH"}, "path": "/repos/*/*/issues/**", "feature": "issues"},
			map[string]any{"class": "write", "methods": []string{"POST"}, "path": "/payments", "feature": "issues"},
		},
		"mask":       []string{},
		"rotation":   map[string]any{"kind": "strict", "grace_seconds": 30},
		"revocation": map[string]any{"kind": "rfc7009"},
		"model_rule": "any", "egress": "auto", "gate": "G-CONN-tracker", "disclosure": safeTrackerNotice,
	}})
	if err != nil {
		panic(err)
	}
	policy.Services = definitions
	policy.Disclosures = append(policy.Disclosures, &sidecar.ComputePolicyDisclosure{Id: safeTrackerNotice, Version: 1, GraceDays: 14,
		SinceMs: policy.Disclosures[0].SinceMs, Locales: []*sidecar.ComputePolicyDisclosureText{{
			Locale: "en", Summary: "The tracker sees what your agents read and write there.",
			Exposed: []string{"Each issue and comment your agents write."}, Private: []string{"Your password, which only the tracker's own page takes."},
		}}})
}

// One write the tracker took.
type safeTrackerWrite struct {
	// "METHOD path"
	Request string
	Body    string
}

// The issue tracker's API and its issuer.
type safeTracker struct {
	issuer *computetest.FakeOauthIssuer

	stateLock sync.Mutex
	writes    []*safeTrackerWrite
	// the text of the issue every read answers
	issue string
	// requests without a token of the issuer's
	refused int
}

// Puts the tracker and its issuer on the desk's outside internet.
func (self *safeDesk) addTracker(t testing.TB) *safeTracker {
	t.Helper()
	issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Host: safeTrackerIssuer, Realm: "desk", Seed: "safe-desk", Clock: sidecar.RealClock{},
		Scopes: []string{"openid", "profile", "offline_access", safeTrackerScope},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: safeCalendarUser, Email: "dana@tracker.example"}); err != nil {
		t.Fatal(err)
	}
	if err := issuer.AddClient(&computetest.FakeOauthClientArgs{Id: safeTrackerClient, Platform: computetest.FakeOauthPlatformAny,
		RedirectUris: []string{"http://127.0.0.1/cb/" + safeTrackerId}}); err != nil {
		t.Fatal(err)
	}
	tracker := &safeTracker{issuer: issuer, issue: "The header wraps on small screens."}
	self.outside.addProxiedSite(t, safeTrackerIssuer, issuer.RootCAs(), issuer.DialContext)
	self.outside.addSite(t, safeTrackerApi, tracker)
	return tracker
}

// Answers a read with the issue's text and a write with the created thing's id, to the issuer's tokens alone.
func (self *safeTracker) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	token, bearer := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	user, scopes, ok := self.issuer.CheckAccessToken(token)
	if !bearer || !ok || user != safeCalendarUser || !slices.Contains(scopes, safeTrackerScope) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.refused += 1
		http.Error(writer, "no token", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, 64*1024))
	if err != nil {
		http.Error(writer, "too long", http.StatusRequestEntityTooLarge)
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	writer.Header().Set("Content-Type", "application/json")
	if request.Method == http.MethodGet {
		json.NewEncoder(writer).Encode(map[string]any{"number": 12, "body": self.issue})
		return
	}
	self.writes = append(self.writes, &safeTrackerWrite{Request: request.Method + " " + request.URL.Path, Body: string(body)})
	writer.WriteHeader(http.StatusCreated)
	json.NewEncoder(writer).Encode(map[string]any{"id": len(self.writes)})
}

// Changes the text of the issue every later read answers.
func (self *safeTracker) setIssue(text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.issue = text
}

// The writes the tracker took, in order.
func (self *safeTracker) taken() []*safeTrackerWrite {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.writes)
}

// Dana signs in to the tracker from her laptop, as the app's or ur connect's flow does: she acknowledges its notice, a
// browser signs in, and the redirect comes back to the device's own loopback.
func (self *safeDesk) connectTracker(ctx context.Context, t testing.TB, tracker *safeTracker) {
	t.Helper()
	self.acknowledge(ctx, t, safeTrackerNotice)
	connector, err := self.laptop.Sidecar().Connector()
	if err != nil {
		t.Fatal(err)
	}
	flow, err := connector.Begin(ctx, &sidecar.ConnectArgs{
		Origin: sidecar.SidecarActConfirmed, ServiceId: safeTrackerId, Features: []string{"issues"}, Label: safeTrackerId,
	})
	if err != nil {
		t.Fatalf("begin the tracker's sign-in: %v", err)
	}
	defer flow.Close()
	redirect, err := tracker.issuer.SignIn(ctx, flow.AuthorizationUrl(), &computetest.FakeOauthConsent{User: safeCalendarUser})
	if err != nil {
		t.Fatalf("sign in to the tracker: %v", err)
	}
	delivery, err := tracker.issuer.Deliver(ctx, redirect)
	if err != nil || delivery.Status != http.StatusOK {
		t.Fatalf("the browser's redirect to the laptop: %+v, %v", delivery, err)
	}
	result, err := flow.Wait(ctx)
	if err != nil || result.Entry == nil || len(result.FeaturesOff) != 0 {
		t.Fatalf("connect the tracker: %+v, %v", result, err)
	}
}

// Puts Dana's calendar on the outside internet, shared with nobody, and links it to her sidecars.
func (self *safeDesk) linkCalendar(ctx context.Context, t testing.TB) (*computetest.FakeCalendarServer, *sidecar.CalendarLinkEntry) {
	t.Helper()
	const password = "synthetic-safe-desk-app-password"
	provider, err := computetest.NewFakeCalendarServer(&computetest.FakeCalendarServerArgs{Clock: sidecar.RealClock{}, Seed: "safe-desk"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	if err := provider.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarCaldav, Name: safeCalendarUser, Password: password}); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.AddCalendar(safeCalendarUser, &computetest.FakeCalendarArgs{Id: safeCalendarLabel, Name: "Personal", TimeZone: "UTC",
		Sharing: &computetest.FakeCalendarSharing{Dialect: computetest.FakeCalendarSharingNextcloud}}); err != nil {
		t.Fatal(err)
	}
	self.outside.addProxiedSite(t, computetest.FakeCalendarCaldavHost, provider.RootCAs(), provider.DialContext)
	links, err := self.laptop.Sidecar().CalendarLinkStore()
	if err != nil {
		t.Fatal(err)
	}
	account := "https://" + computetest.FakeCalendarCaldavHost + "/dav/" + safeCalendarUser + "/"
	link, err := links.Save(ctx, &sidecar.CalendarLinkSaveArgs{
		Confirmed: true, Label: safeCalendarLabel, Form: sidecar.CalendarLinkFormCaldav, Url: account + "calendars/" + safeCalendarLabel + "/",
		Username: safeCalendarUser, Secret: []byte(password), Calendar: &sidecar.CalendarLinkCalendar{Name: "Personal"},
		Account: account, Writable: true, TimeZone: "UTC", Default: true,
	})
	if err != nil {
		t.Fatalf("link Dana's calendar: %v", err)
	}
	return provider, link
}
