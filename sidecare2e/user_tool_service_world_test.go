//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The services a person connects in the TOOL cases, all beyond the exits:
// Google and Microsoft as the signed compute policy lists them, the person's
// employer with an issuer of its own, the calendars the first two keep, and
// the API each service's agents call. The person signs in at each issuer in
// their own browser, which reaches it from the person's own address and never
// through an exit.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userToolEmployerHost     = "login.studio.example"
	userToolEmployerRealm    = "staff"
	userToolEmployerClientId = "sidecar-desktop"
	userToolEmployerApiHost  = "notes.studio.example"
	userToolEmployerScope    = "notes"
	userToolGoogleApiHost    = "notes.google.example"
	userToolGoogleScope      = "https://www.googleapis.example/auth/notes"
	userToolMicrosoftApiHost = "notes.microsoft.example"
	userToolMicrosoftScope   = "Notes.ReadWrite"

	userToolGoogleCalendarScope    = "https://www.googleapis.example/auth/calendar"
	userToolMicrosoftCalendarScope = "Calendars.ReadWrite"
)

var userToolCalendarTools = []string{
	sidecar.CalendarToolList, sidecar.CalendarToolAdd, sidecar.CalendarToolUpdate, sidecar.CalendarToolDelete,
}

// The companies a person connects accounts of: Google, Microsoft, a studio and an employer, each a stand-in.
type userToolServices struct {
	t      testing.TB
	public *userPublicNet
	// the employer's issuer's clock, which a case steps past an access token's life; the others keep real time, so a
	// device still takes the ID token of a sign-in there
	employerClock *directFixtureClock
	// Google's and Microsoft's clock, real time until a case steps it past what an unused sign-in lives
	providerClock *directFixtureClock
	google        *computetest.FakeOauthIssuer
	microsoft     *computetest.FakeOauthIssuer
	employer      *computetest.FakeOauthIssuer
	calendar      *computetest.FakeCalendarServer
	// the notes each service keeps for its accounts
	googleNotes    *userToolServiceApi
	microsoftNotes *userToolServiceApi
	employerNotes  *userToolServiceApi
	policies       *computetest.FakeComputePolicy
	signed         *computetest.FakeSignedPolicy
	tickets        *computetest.FakeTicketHost

	stateLock sync.Mutex
	shown     []string
}

// The issuers whose authorities a device must trust before its first sign-in.
func userToolServiceIssuers() []string {
	return []string{
		"https://" + computetest.FakeGoogleAccountsHost,
		"https://" + computetest.FakeMicrosoftLoginHost + "/common/v2.0",
		"https://" + userToolEmployerHost + "/realms/" + userToolEmployerRealm,
	}
}

// Starts the companies, each with its sign-in and its API.
func startUserToolServices(t testing.TB, public *userPublicNet) *userToolServices {
	t.Helper()
	self := &userToolServices{t: t, public: public, employerClock: &directFixtureClock{}, providerClock: &directFixtureClock{}}
	self.google = self.startIssuer(&computetest.FakeOauthIssuerArgs{Mode: computetest.FakeOauthIssuerGoogle, Clock: self.providerClock}, "203.0.113.80")
	self.microsoft = self.startIssuer(&computetest.FakeOauthIssuerArgs{Mode: computetest.FakeOauthIssuerMicrosoft, Clock: self.providerClock}, "203.0.113.90")
	self.employer = self.startIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Host: userToolEmployerHost, Realm: userToolEmployerRealm, Clock: self.employerClock,
	}, "203.0.113.100")
	if err := self.employer.AddClient(&computetest.FakeOauthClientArgs{
		Id: userToolEmployerClientId, Platform: computetest.FakeOauthPlatformAny, RedirectUris: []string{"http://127.0.0.1/cb/custom"},
	}); err != nil {
		t.Fatal(err)
	}
	issuers := slices.Collect(func(yield func(string) bool) {
		for _, issuer := range []*computetest.FakeOauthIssuer{self.google, self.microsoft, self.employer} {
			if !yield(issuer.Issuer()) {
				return
			}
		}
	})
	if trusted := userToolServiceIssuers(); !slices.Equal(issuers, trusted) {
		t.Fatalf("the issuers are %v, and a device trusts %v", issuers, trusted)
	}

	calendar, err := computetest.NewFakeCalendarServer(&computetest.FakeCalendarServerArgs{
		Clock: sidecar.RealClock{}, Seed: userPublicNetSeed, TokenCheck: self.calendarToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(calendar.Close)
	self.calendar = calendar
	for index, host := range []string{
		computetest.FakeCalendarCaldavHost, computetest.FakeCalendarIcsHost, computetest.FakeCalendarGoogleHost, computetest.FakeCalendarGraphHost,
	} {
		public.serve(host, netip.AddrFrom4([4]byte{203, 0, 113, byte(120 + index)}), func(ctx context.Context) (net.Conn, error) {
			return calendar.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
		})
	}
	self.googleNotes = self.startApi(userToolGoogleApiHost, "203.0.113.130", self.google, userToolGoogleScope)
	self.microsoftNotes = self.startApi(userToolMicrosoftApiHost, "203.0.113.131", self.microsoft, userToolMicrosoftScope)
	self.employerNotes = self.startApi(userToolEmployerApiHost, "203.0.113.132", self.employer, userToolEmployerScope)
	self.signPolicy()
	return self
}

// Serves one issuer at addresses from first on, a host each.
func (self *userToolServices) startIssuer(args *computetest.FakeOauthIssuerArgs, first string) *computetest.FakeOauthIssuer {
	self.t.Helper()
	args.Seed = userPublicNetSeed
	issuer, err := computetest.NewFakeOauthIssuer(args)
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(issuer.Close)
	addr := netip.MustParseAddr(first)
	for _, host := range issuer.Hosts() {
		self.public.serve(host, addr, func(ctx context.Context) (net.Conn, error) {
			return issuer.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
		})
		addr = addr.Next()
	}
	return issuer
}

// The account whose calendar a token opens, at either service.
func (self *userToolServices) calendarToken(token string) (string, []string, bool) {
	for _, issuer := range []*computetest.FakeOauthIssuer{self.google, self.microsoft} {
		if _, known := issuer.Grant(token); known {
			return issuer.CheckAccessToken(token)
		}
	}
	return self.google.CheckAccessToken(token)
}

// Signs the compute policy that lists Google and Microsoft, as the owner's
// signers would once each passed its review.
func (self *userToolServices) signPolicy() {
	t := self.t
	t.Helper()
	line := []json.RawMessage{}
	for _, definition := range []*sidecar.ServiceDefinition{self.googleDefinition(), self.microsoftDefinition()} {
		encoded, err := definition.Json()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sidecar.ParseServiceDefinition(encoded, nil); err != nil {
			t.Fatalf("the policy's %s: %v", definition.Id, err)
		}
		line = append(line, encoded)
	}
	services, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	if self.policies, err = computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name()}); err != nil {
		t.Fatal(err)
	}
	policy := self.policies.NewPolicy(1)
	policy.Services = services
	if self.signed, err = self.policies.Sign(policy, computetest.FakePolicySignerPolicy); err != nil {
		t.Fatal(err)
	}
	self.tickets = self.policies.NewTicketHost()
	self.tickets.Publish(self.signed)
}

// Gives a device the signed policy, as its fetch from the policy's hosts does.
func (self *userToolServices) install(ctx context.Context, core *sidecar.Sidecar) {
	t := self.t
	t.Helper()
	device, err := self.policies.NewDevice(&computetest.FakePolicyDeviceArgs{
		Release: self.signed, Sources: []sidecar.ComputePolicySource{self.tickets}, Clock: sidecar.RealClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := device.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
		t.Fatal(err)
	}
}

// Google as the signed policy describes it, with a client for each platform.
func (self *userToolServices) googleDefinition() *sidecar.ServiceDefinition {
	self.t.Helper()
	clients := map[computetest.FakeOauthPlatform]*computetest.FakeOauthClientArgs{}
	for _, platform := range []computetest.FakeOauthPlatform{
		computetest.FakeOauthPlatformDesktop, computetest.FakeOauthPlatformIos, computetest.FakeOauthPlatformAndroid,
	} {
		client, ok := self.google.Client(platform)
		if !ok {
			self.t.Fatalf("the fake Google registers no %s client", platform)
		}
		clients[platform] = client
	}
	iosScheme, _, _ := strings.Cut(clients[computetest.FakeOauthPlatformIos].RedirectUris[0], ":")
	return &sidecar.ServiceDefinition{
		Id: "google", Name: "Google",
		Issuer: &sidecar.ServiceIssuer{
			Url: self.google.Issuer(), Discovery: sidecar.ServiceDiscoveryOidc, IssAlso: []string{computetest.FakeGoogleAccountsHost},
		},
		Hosts: self.google.Hosts(),
		Clients: []*sidecar.ServiceDefinitionClient{
			{
				Platform: sidecar.ServicePlatformDesktop, ClientId: clients[computetest.FakeOauthPlatformDesktop].Id,
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectLoopback, Path: "/cb/google"},
			},
			{
				Platform: sidecar.ServicePlatformIos, ClientId: clients[computetest.FakeOauthPlatformIos].Id,
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectIosCallback, Path: "/cb/google", Scheme: iosScheme},
			},
			// Google gives an Android app no redirect at all (CO-35)
			{
				Platform: sidecar.ServicePlatformAndroid, ClientId: clients[computetest.FakeOauthPlatformAndroid].Id,
				Redirect:   &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectAndroidAuthorization},
				Revocation: sidecar.ServiceRevocationAndroidRevokeAccess,
			},
		},
		Binding: sidecar.ServiceBindingPerPlatform, Offline: &sidecar.ServiceOffline{Kind: sidecar.ServiceOfflineImplicit},
		Identity: &sidecar.ServiceIdentity{Scopes: []string{"openid", "email"}, Claim: "email"},
		Features: []*sidecar.ServiceFeature{
			{
				Name: "calendar", Scopes: []string{userToolGoogleCalendarScope}, Tools: userToolCalendarTools,
				Words: []*sidecar.ServiceFeatureWord{{Locale: "en", Text: "See, add, change and delete events on the calendars you own"}},
			},
			{
				Name: "notes", Scopes: []string{userToolGoogleScope}, Tools: []string{},
				Words: []*sidecar.ServiceFeatureWord{{Locale: "en", Text: "See and add to the notes you keep"}},
			},
		},
		ApiHosts: &sidecar.ServiceApiHosts{
			Hosts:   []string{computetest.FakeCalendarGoogleHost, userToolGoogleApiHost},
			Default: computetest.FakeCalendarGoogleHost,
		},
		Rules: []*sidecar.ServiceRule{
			{Class: sidecar.ServiceRuleRefused, Path: "/**/acl/**"},
			{Class: sidecar.ServiceRuleTyped, Path: "/calendar/v3/**", Feature: "calendar", Tools: userToolCalendarTools},
			{Class: sidecar.ServiceRuleRead, Methods: []string{"GET"}, Path: "/v1/notes/**", Feature: "notes"},
			{Class: sidecar.ServiceRuleWrite, Methods: []string{"POST"}, Path: "/v1/notes", Feature: "notes"},
		},
		Mask: []string{}, Rotation: &sidecar.ServiceRotation{Kind: sidecar.ServiceRotationNone},
		Revocation: &sidecar.ServiceRevocation{Kind: sidecar.ServiceRevocationRfc7009},
		ModelRule:  sidecar.ServiceModelLimitedUse, Confirm: sidecar.ServiceConfirmSession, Egress: sidecar.AclComputeEgressAuto,
		Gate: "G-CONN-google", Disclosure: "connect:google",
	}
}

// Microsoft as the signed policy describes it.
func (self *userToolServices) microsoftDefinition() *sidecar.ServiceDefinition {
	self.t.Helper()
	client, ok := self.microsoft.Client(computetest.FakeOauthPlatformAny)
	if !ok {
		self.t.Fatal("the fake Microsoft registers no client")
	}
	return &sidecar.ServiceDefinition{
		Id: "microsoft", Name: "Microsoft",
		Issuer: &sidecar.ServiceIssuer{
			Url: self.microsoft.Issuer(), Discovery: sidecar.ServiceDiscoveryOidc, IssTemplate: self.microsoft.IssuerTemplate(),
		},
		Hosts: self.microsoft.Hosts(),
		Clients: []*sidecar.ServiceDefinitionClient{
			{
				Platform: sidecar.ServicePlatformDesktop, ClientId: client.Id,
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectLoopback, Path: "/cb/microsoft"},
			},
			{
				Platform: sidecar.ServicePlatformIos, ClientId: client.Id,
				Redirect: &sidecar.ServiceRedirect{Kind: sidecar.ServiceRedirectIosCallback, Path: "/cb/microsoft", Scheme: "example.urnetwork"},
			},
			{
				Platform: sidecar.ServicePlatformAndroid, ClientId: client.Id,
				Redirect: &sidecar.ServiceRedirect{
					Kind: sidecar.ServiceRedirectAndroidAppLink, Host: "oauth.ur.example", Path: "/cb/microsoft", Scheme: "example.urnetwork.android",
				},
			},
		},
		Binding: sidecar.ServiceBindingPerClient, Offline: &sidecar.ServiceOffline{Kind: sidecar.ServiceOfflineScope, Scope: "offline_access"},
		Identity: &sidecar.ServiceIdentity{Scopes: []string{"openid", "profile"}, Claim: "preferred_username"},
		Features: []*sidecar.ServiceFeature{
			{
				Name: "calendar", Scopes: []string{userToolMicrosoftCalendarScope}, Tools: userToolCalendarTools,
				Words: []*sidecar.ServiceFeatureWord{{Locale: "en", Text: "See, add, change and delete events on your calendars"}},
			},
			{
				Name: "notes", Scopes: []string{userToolMicrosoftScope}, Tools: []string{},
				Words: []*sidecar.ServiceFeatureWord{{Locale: "en", Text: "See and add to your notes"}},
			},
		},
		ApiHosts: &sidecar.ServiceApiHosts{
			Hosts:   []string{computetest.FakeCalendarGraphHost, userToolMicrosoftApiHost},
			Default: computetest.FakeCalendarGraphHost,
		},
		PathsCaseInsensitive: true,
		Rules: []*sidecar.ServiceRule{
			{Class: sidecar.ServiceRuleRefused, Path: "/*/subscriptions/**"},
			{Class: sidecar.ServiceRuleTyped, Path: "/*/me/**/events/**", Feature: "calendar", Tools: userToolCalendarTools},
			{Class: sidecar.ServiceRuleTyped, Path: "/*/me/**/calendars/**", Feature: "calendar", Tools: userToolCalendarTools},
			{Class: sidecar.ServiceRuleRead, Methods: []string{"GET"}, Path: "/v1/notes/**", Feature: "notes"},
			{Class: sidecar.ServiceRuleWrite, Methods: []string{"POST"}, Path: "/v1/notes", Feature: "notes"},
		},
		Mask: []string{}, Rotation: &sidecar.ServiceRotation{Kind: sidecar.ServiceRotationRotating},
		Revocation: &sidecar.ServiceRevocation{Kind: sidecar.ServiceRevocationNone, Pages: []*sidecar.ServiceRevocationPage{{
			Accounts: sidecar.ServiceAccountAny, Url: "https://" + computetest.FakeMicrosoftLoginHost + "/consent/manage",
		}}},
		ModelRule: sidecar.ServiceModelAny, Egress: sidecar.AclComputeEgressAuto,
		Gate: "G-CONN-microsoft", Disclosure: "connect:microsoft",
	}
}

// Every issuer, for a check they all owe.
func (self *userToolServices) issuers() []*computetest.FakeOauthIssuer {
	return []*computetest.FakeOauthIssuer{self.google, self.microsoft, self.employer}
}

// Every credential an issuer made or took, for a scan of everything else.
func (self *userToolServices) secrets() map[string]string {
	secrets := map[string]string{}
	for _, issuer := range self.issuers() {
		for index, presentation := range issuer.Presentations() {
			secrets[fmt.Sprintf("%s's %s, presented %d", issuer.Mode(), presentation.Kind, index)] = presentation.Token
		}
		for index, grant := range issuer.Grants() {
			if grant.RefreshToken != "" {
				secrets[fmt.Sprintf("%s's refresh token of grant %d", issuer.Mode(), index)] = grant.RefreshToken
			}
		}
	}
	return secrets
}

// The person's browser, on their own device and from its own address. It opens
// a sign-in's page, does what consent says there and follows the redirect.
type userToolBrowser struct {
	services *userToolServices

	stateLock sync.Mutex
	consent   *computetest.FakeOauthConsent
	redirects []*computetest.FakeOauthRedirect
	// somebody else's state, which the browser brings back in place of the sign-in's own
	state string
	// a phone's or a tablet's, whose system hands a sign-in's redirect to the app that opened the page
	handheld bool
	// the pages a replacement sent the person to first, where they removed the app
	removedAt []string
}

// A browser whose person answers as consent says.
func (self *userToolServices) browser(consent *computetest.FakeOauthConsent) *userToolBrowser {
	return &userToolBrowser{services: self, consent: consent}
}

// Opens one sign-in's page and answers where it sent the browser, once the
// loopback that waits for it has answered.
func (self *userToolBrowser) visit(ctx context.Context, address string) (*computetest.FakeOauthRedirect, *computetest.FakeOauthDelivery, error) {
	parsed, err := url.Parse(address)
	if err != nil {
		return nil, nil, err
	}
	for _, issuer := range self.services.issuers() {
		if !slices.Contains(issuer.Hosts(), parsed.Hostname()) {
			continue
		}
		redirect, err := issuer.SignIn(ctx, address, self.consent)
		if err != nil {
			return nil, nil, err
		}
		if redirect.Url == "" {
			return redirect, nil, fmt.Errorf("the issuer showed a page: %d %s", redirect.PageStatus, redirect.PageError)
		}
		if self.state != "" {
			back, err := url.Parse(redirect.Url)
			if err != nil {
				return nil, nil, err
			}
			query := back.Query()
			query.Set("state", self.state)
			back.RawQuery, redirect.State = query.Encode(), self.state
			redirect.Url = back.String()
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.redirects = append(self.redirects, redirect)
		}()
		if self.handheld {
			return redirect, nil, nil
		}
		delivery, err := issuer.Deliver(ctx, redirect)
		return redirect, delivery, err
	}
	return nil, nil, fmt.Errorf("no issuer serves %s", parsed.Hostname())
}

// See sdk.SidecarConnectHost: the app opens the page here, once the person has
// removed the app at each page the request sends them to first. A desktop's
// loopback takes the redirect, so there is no callback to hand back; a phone's
// system captured it.
func (self *userToolBrowser) Open(requestJson string) (string, error) {
	var request struct {
		Url   string                           `json:"url"`
		Pages []*sidecar.ServiceRevocationPage `json:"pages"`
	}
	if err := json.Unmarshal([]byte(requestJson), &request); err != nil {
		return "", err
	}
	for _, page := range request.Pages {
		if err := self.removeApp(page.Url); err != nil {
			return "", err
		}
	}
	redirect, _, err := self.visit(self.services.t.Context(), request.Url)
	if err != nil || !self.handheld {
		return "", err
	}
	return redirect.Url, nil
}

// Removes the app at a provider's own page, which ends what the person granted
// it, as a provider that ends no single token has them do.
func (self *userToolBrowser) removeApp(page string) error {
	parsed, err := url.Parse(page)
	if err != nil {
		return err
	}
	for _, issuer := range self.services.issuers() {
		if !slices.Contains(issuer.Hosts(), parsed.Hostname()) {
			continue
		}
		for _, grant := range issuer.Grants() {
			if grant.User == self.consent.User && !grant.Ended {
				if err := issuer.EndGrant(grant.RefreshToken); err != nil {
					return err
				}
			}
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.removedAt = append(self.removedAt, page)
		return nil
	}
	return fmt.Errorf("no issuer serves %s", parsed.Hostname())
}

// See sdk.SidecarConnectHost: an Android phone's AuthorizationClient, for the
// account the person has on it. Any other device has no Play services.
func (self *userToolBrowser) Authorize(requestJson string) (string, error) {
	const declined = `{"error":"declined"}`
	if !self.handheld {
		return declined, nil
	}
	var request struct {
		Account     string   `json:"account"`
		Scopes      []string `json:"scopes"`
		Interactive bool     `json:"interactive"`
		Revoke      bool     `json:"revoke"`
	}
	if err := json.Unmarshal([]byte(requestJson), &request); err != nil {
		return "", err
	}
	google, user := self.services.google, self.consent.User
	if request.Account != "" && request.Account != user+"@oauth.example" {
		return `{"error":"account_missing"}`, nil
	}
	if request.Revoke {
		// revokeAccess() of an account that granted this app nothing ends nothing
		if err := google.RevokeAndroidAccess(user); err != nil && !errors.Is(err, computetest.ErrFakeOauthUnknown) {
			return "", err
		}
		return `{}`, nil
	}
	answer, err := google.AuthorizeAndroid(&computetest.FakeGoogleAndroidRequest{User: user, Scopes: request.Scopes, Consent: request.Interactive})
	if err != nil {
		return "", err
	}
	if !answer.Granted {
		if answer.ConsentShown && !request.Interactive {
			return `{"error":"consent_required"}`, nil
		}
		return declined, nil
	}
	encoded, err := json.Marshal(map[string]any{
		"access_token": answer.AccessToken, "scopes": answer.Scopes,
		"expires_in_seconds": int64(answer.ExpiresAt.Sub(self.services.providerClock.Now()) / time.Second),
	})
	return string(encoded), err
}

// Runs a sign-in at the desk's terminal to its end: each question answered,
// the disclosure read and acknowledged where it is asked, and the page the
// command prints opened in the browser. It answers the whole terminal.
func (self *userToolServices) signInAtDesk(ctx context.Context, desk *userToolDesk, browser *userToolBrowser, args ...string) (string, error) {
	self.t.Helper()
	const (
		secret     = "(empty for none): "
		question   = " [y/N] "
		disclosure = "or anything else for Not now: "
		page       = "Sign in at:"
	)
	terminal := startUserToolTerminal(self.t, desk.cli.command(ctx, desk.cli.executable, args...))
	defer func() {
		self.show(terminal.screen())
		if self.t.Failed() {
			self.t.Logf("ur %s ran at a desk that reads itself as %s", strings.Join(args, " "), userToolStanding(ctx, desk.core))
		}
	}()
	for {
		_, asked := terminal.expectAny(secret, question, disclosure, page)
		switch asked {
		case 0:
			terminal.answer("")
		case 1:
			terminal.answer("y")
		case 2:
			terminal.answer(sidecar.HarnessDisclosureAcknowledgment)
		default:
			terminal.expect("\n")
			if _, _, err := browser.visit(ctx, strings.TrimSpace(terminal.expect("\n"))); err != nil {
				self.t.Fatalf("sign in at the page ur %s printed: %v", strings.Join(args, " "), err)
			}
			return terminal.wait()
		}
	}
}

// What a device's verified state says of it, for a failure to name: a refusal at the terminal says only that the device
// does not approve.
func userToolStanding(ctx context.Context, core *sidecar.Sidecar) string {
	state := core.ConfigFollower().Client().State()
	acl, err := state.Acl()
	if err != nil {
		return err.Error()
	}
	identity := core.Identity()
	admission := state.Sidecar(identity.SidecarId)
	if admission == nil {
		return "admitted nowhere"
	}
	views, err := sidecar.SettledConnectionRead(ctx, core, core.ConnectionViews)
	return fmt.Sprintf("version %d, consented %t, approval-capable %t, tags %d, ephemeral %t, capabilities %d, revoked at %d, %d connections, %v",
		core.ConfigFollower().Client().Pin().GetVersion(), acl.ConsentedFor(identity.SidecarId, admission.MemberId), acl.ApprovalCapable(identity.SidecarId),
		len(admission.TagIds), admission.Ephemeral, admission.Row.GetCapabilities(), admission.Row.GetRevokedAt(), len(views), err)
}

// How a sign-in ended, as the app heard it.
type userToolSignedIn struct {
	Connection  *sidecar.ConnectionView          `json:"connection"`
	FeaturesOff []string                         `json:"features_off"`
	Refusal     *sidecar.DaemonConnectionRefusal `json:"refusal"`
}

// The end as the app heard it, for a failure to name.
func (self *userToolSignedIn) String() string {
	text, err := json.Marshal(self)
	if err != nil {
		return err.Error()
	}
	return string(text)
}

// Passes on the address the app opens for a sign-in.
type userToolConnectListener chan string

// See sdk.SidecarConnectListener.
func (self userToolConnectListener) ConnectEnded(resultJson string) {
	self <- resultJson
}

// Runs one sign-in of the app's to its end in the browser.
func (self *userToolServices) signInApp(ctx context.Context, app *sdk.Sidecar, browser *userToolBrowser,
	begin func(*sdk.SidecarConnections, sdk.SidecarConnectListener) error) *userToolSignedIn {
	self.t.Helper()
	app.SetConnectHost(browser)
	ended := make(userToolConnectListener, 1)
	if err := begin(app.Connections(), ended); err != nil {
		self.t.Fatalf("begin the sign-in in the app: %v", err)
	}
	select {
	case text := <-ended:
		self.show(text)
		signedIn := &userToolSignedIn{}
		if err := json.Unmarshal([]byte(text), signedIn); err != nil {
			self.t.Fatalf("the app heard %s: %v", text, err)
		}
		return signedIn
	case <-ctx.Done():
		self.t.Fatalf("the app never heard how the sign-in ended: %v", ctx.Err())
		return nil
	}
}

// Connects a service in the app. A first use of it is refused until the person
// has read its disclosure there.
func (self *userToolServices) connectInApp(ctx context.Context, app *sdk.Sidecar, browser *userToolBrowser, request string, disclosure string) *userToolSignedIn {
	self.t.Helper()
	if disclosure != "" {
		app.SetConnectHost(browser)
		if err := app.Connections().Connect(request, make(userToolConnectListener, 1)); err == nil ||
			!strings.Contains(err.Error(), sidecar.ComputeDisclosureCodeRequired) {
			self.t.Fatalf("the app began a sign-in before %s was read: %v", disclosure, err)
		}
		// she reads it on the app's own list, which the app holds an acknowledgement to
		if view := safetyRouteView(self.t, app, disclosure); view.Covered {
			self.t.Fatalf("%s was acknowledged before it was read in the app", disclosure)
		}
		if err := app.AckDisclosure(disclosure); err != nil {
			self.t.Fatalf("acknowledge %s in the app: %v", disclosure, err)
		}
	}
	return self.signInApp(ctx, app, browser, func(connections *sdk.SidecarConnections, listener sdk.SidecarConnectListener) error {
		return connections.Connect(request, listener)
	})
}

// Waits until a device's own copy of the person's connections names label.
func (self *userToolServices) awaitConnection(ctx context.Context, core *sidecar.Sidecar, label string, check func(*sidecar.ConnectionView) bool) *sidecar.ConnectionView {
	self.t.Helper()
	var view *sidecar.ConnectionView
	defer func() {
		if self.t.Failed() {
			self.t.Logf("the device that waited for %s reads itself as %s, and the connection as %+v", label, userToolStanding(ctx, core), view)
		}
	}()
	awaitPassiveVaultT3(self.t, ctx, "the connection "+label+" on another device", func(step context.Context) (bool, error) {
		read, err := core.ConnectionViewByLabel(step, label)
		if err != nil {
			if errors.Is(err, sidecar.ErrConnectionNotFound) || errors.Is(err, sidecar.ErrConnectionRefused) || churnLoadTransient(err) != "" {
				return false, nil
			}
			return false, err
		}
		view = read
		return check == nil || check(read), nil
	})
	return view
}

// Keeps what a person was shown, for the scan of requireNoSecret.
func (self *userToolServices) show(text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.shown = append(self.shown, text)
}

// Fails where a credential of any issuer stands in what the person or a model
// was shown.
func (self *userToolServices) requireNoSecret(texts ...string) {
	self.t.Helper()
	shown := func() []string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Concat(self.shown, texts)
	}()
	secrets := self.secrets()
	if len(secrets) == 0 {
		self.t.Fatal("no issuer made a credential to look for")
	}
	for name, secret := range secrets {
		for _, text := range shown {
			if strings.Contains(text, secret) {
				self.t.Errorf("the person or a model was shown %s", name)
			}
		}
	}
}

// One call a service's API took.
type userToolServiceCall struct {
	Account     string
	Method      string
	Path        string
	Query       string
	ContentType string
	Body        string
	Status      int
}

// A service's API: the notes one account keeps, listed, read and added to by
// the bearer token of a grant that covers scope.
type userToolServiceApi struct {
	issuer *computetest.FakeOauthIssuer
	scope  string

	stateLock sync.Mutex
	notes     []*userToolNote
	calls     []*userToolServiceCall
}

// One note of the studio's.
type userToolNote struct {
	Id    string `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// Puts a service's API on the public net, behind its issuer.
func (self *userToolServices) startApi(host string, addr string, issuer *computetest.FakeOauthIssuer, scope string) *userToolServiceApi {
	api := &userToolServiceApi{issuer: issuer, scope: scope}
	self.public.web.AddSite(&computetest.FakeWebSite{Name: host, Answers: [][]netip.Addr{{netip.MustParseAddr(addr)}}, Handler: api})
	self.public.setAnswer(host, netip.MustParseAddr(addr))
	return api
}

// Keeps one more note.
func (self *userToolServiceApi) keep(title string, text string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.keepWithLock(title, text)
}

// Keeps a note, and answers its id. The caller holds the state lock.
func (self *userToolServiceApi) keepWithLock(title string, text string) string {
	id := fmt.Sprintf("note-%d", len(self.notes)+1)
	self.notes = append(self.notes, &userToolNote{Id: id, Title: title, Text: text})
	return id
}

// Every call taken, in order.
func (self *userToolServiceApi) taken() []*userToolServiceCall {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.calls)
}

// The calls of method, in order.
func (self *userToolServiceApi) takenBy(method string) []*userToolServiceCall {
	return slices.DeleteFunc(self.taken(), func(call *userToolServiceCall) bool { return call.Method != method })
}

// The studio's API: takes a call by its token, and answers from its notes.
func (self *userToolServiceApi) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		return
	}
	call := &userToolServiceCall{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, ContentType: r.Header.Get("Content-Type"), Body: string(body),
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	account, scopes, ok := self.issuer.CheckAccessToken(token)
	call.Account = account
	var answer any
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	note, _ := strings.CutPrefix(r.URL.Path, "/v1/notes/")
	index := slices.IndexFunc(self.notes, func(kept *userToolNote) bool { return kept.Id == note })
	switch {
	case !ok:
		call.Status = http.StatusUnauthorized
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		answer = map[string]string{"error": "invalid_token"}
	case !slices.Contains(scopes, self.scope):
		call.Status, answer = http.StatusForbidden, map[string]string{"error": "insufficient_scope"}
	case r.Method == http.MethodGet && r.URL.Path == "/v1/notes":
		titles := []map[string]string{}
		for _, kept := range self.notes {
			titles = append(titles, map[string]string{"id": kept.Id, "title": kept.Title})
		}
		call.Status, answer = http.StatusOK, map[string]any{"notes": titles}
	case r.Method == http.MethodGet && 0 <= index:
		call.Status, answer = http.StatusOK, self.notes[index]
	case r.Method == http.MethodPost && r.URL.Path == "/v1/notes":
		added := &userToolNote{}
		if json.Unmarshal(body, added) != nil {
			call.Status, answer = http.StatusBadRequest, map[string]string{"error": "invalid_request"}
			break
		}
		call.Status, answer = http.StatusCreated, map[string]string{"id": self.keepWithLock(added.Title, added.Text)}
	default:
		call.Status, answer = http.StatusNotFound, map[string]string{"error": "not_found"}
	}
	self.calls = append(self.calls, call)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(call.Status)
	json.NewEncoder(w).Encode(answer)
}
