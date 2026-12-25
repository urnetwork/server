//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The git host a THR case's repositories are on: beyond the volunteers' exits, as any service of the public internet
// is, with people of its own and an issuer that signs them in. A person connects it at their desk's terminal, with ur
// connect and their browser; from then on the desk's scanner reads what the host says of their repositories, and nobody
// passes it a credential.

package sidecare2e

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thrHostIssuerHost = "login.git.example"
	thrHostClientId   = "sidecar-at-the-git-host"
	// the label of a person's connection to it
	thrHostLabel = "git"
)

// What a person lets the connection do: the host's reads alone.
var thrHostScopes = []string{"contents:read", "pull_requests:read", "checks:read", "statuses:read"}

// The git host of the THR cases, on a clock of the case's own.
type thrHost struct {
	*computetest.FakeGitHost
	t      testing.TB
	issuer *computetest.FakeOauthIssuer
	// the host's own time, which every commit made with one of its clients and every pull request carries
	clock *directFixtureClock
}

// Serves a git host with an account for each login, a user of its issuer too.
func startThrHost(t testing.TB, public *userPublicNet, logins ...string) *thrHost {
	t.Helper()
	issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Clock: &directFixtureClock{}, Seed: userPublicNetSeed, Host: thrHostIssuerHost, Realm: "people",
		Scopes: append([]string{"openid", "offline_access"}, thrHostScopes...),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	if err := issuer.AddClient(&computetest.FakeOauthClientArgs{
		Id: thrHostClientId, Platform: computetest.FakeOauthPlatformAny, RedirectUris: []string{"http://127.0.0.1/cb/custom"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, login := range logins {
		if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: login}); err != nil {
			t.Fatal(err)
		}
	}
	self := &thrHost{t: t, issuer: issuer, clock: &directFixtureClock{}}
	self.FakeGitHost = newWorldGitHost(t, &computetest.FakeGitHostArgs{Clock: self.clock, Seed: userPublicNetSeed, TokenCheck: issuer.CheckAccessToken}, logins...)
	if err := self.ServeIssuer(issuer); err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddr("203.0.113.140")
	for _, name := range append([]string{computetest.FakeGitHostName}, issuer.Hosts()...) {
		public.serve(name, addr, func(ctx context.Context) (net.Conn, error) {
			return self.DialContext(ctx, "tcp", net.JoinHostPort(name, "443"))
		})
		addr = addr.Next()
	}
	return self
}

// Runs act with the host's time ago before now, when the work it does was done.
func (self *thrHost) at(ago time.Duration, act func()) {
	self.t.Helper()
	self.clock.Advance(-ago)
	defer self.clock.Advance(ago)
	act()
}

// Adds login's private repository name, which each of writers may push to, holding one file.
func (self *thrHost) addRepository(ctx context.Context, login string, name string, writers ...string) string {
	self.t.Helper()
	collaborators := map[string]computetest.FakeGitRole{}
	for _, writer := range writers {
		collaborators[writer] = computetest.FakeGitRoleWrite
	}
	if err := self.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{
		Owner: login, Name: name, Private: true, Collaborators: collaborators, Files: map[string]string{"README.md": "# " + name + "\n"},
	}); err != nil {
		self.t.Fatal(err)
	}
	return login + "/" + name
}

// Opens author's pull request of head.
func (self *thrHost) openPull(ctx context.Context, fullName string, author string, title string, head string, reviewers ...string) *computetest.FakeGitPull {
	self.t.Helper()
	pull, err := self.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: fullName, Author: author, Title: title, Head: head, RequestedReviewers: reviewers})
	if err != nil {
		self.t.Fatalf("open %s's pull request of %s: %v", author, head, err)
	}
	return pull
}

// Connects the host at the desk's terminal as login: ur connect with the host's issuer, each question answered, the
// disclosure acknowledged, and the page it prints opened in the person's browser.
func (self *thrHost) connect(ctx context.Context, desk *userToolDesk, login string) {
	self.t.Helper()
	const (
		secret     = "(empty for none): "
		question   = " [y/N] "
		disclosure = "or anything else for Not now: "
		page       = "Sign in at:"
	)
	args := []string{"connect", "--issuer=" + self.issuer.Issuer(), "--client-id=" + thrHostClientId, "--api-host=" + computetest.FakeGitHostName, "--label=" + thrHostLabel}
	for _, scope := range thrHostScopes {
		args = append(args, "--scope="+scope)
	}
	terminal := startUserToolTerminal(self.t, desk.cli.command(ctx, desk.cli.executable, args...))
	for asked := -1; asked != 3; {
		switch _, asked = terminal.expectAny(secret, question, disclosure, page); asked {
		case 0:
			terminal.answer("")
		case 1:
			terminal.answer("y")
		case 2:
			terminal.answer(sidecar.HarnessDisclosureAcknowledgment)
		}
	}
	terminal.expect("\n")
	redirect, err := self.issuer.SignIn(ctx, strings.TrimSpace(terminal.expect("\n")), &computetest.FakeOauthConsent{User: login})
	if err != nil || redirect.Url == "" {
		self.t.Fatalf("%s's browser at the page ur connect printed: %+v %v", login, redirect, err)
	}
	if _, err := self.issuer.Deliver(ctx, redirect); err != nil {
		self.t.Fatalf("return %s from the sign-in: %v", login, err)
	}
	if screen, err := terminal.wait(); err != nil {
		self.t.Fatalf("ur connect as %s: %v\n%s", login, err, screen)
	}
	self.t.Cleanup(func() {
		if self.t.Failed() {
			requests := self.connectionRequests(login)
			for _, request := range requests[max(0, len(requests)-20):] {
				self.t.Logf("the connection asked the git host %s %s?%s: %s %d", request.Method, request.Path, request.RawQuery, request.Operation, request.Status)
			}
		}
	})
}

// What login's connection asked of the host, their own git left out.
func (self *thrHost) connectionRequests(login string) []*computetest.FakeGitRequest {
	return slices.DeleteFunc(self.Requests(), func(request *computetest.FakeGitRequest) bool { return request.Token != login+"'s connection" })
}

// Fails unless login's connection read the host, and only read it.
func (self *thrHost) checkOnlyReads(login string) {
	self.t.Helper()
	requests := self.connectionRequests(login)
	if len(requests) == 0 {
		self.t.Fatalf("nothing read the host through %s's connection", login)
	}
	for _, request := range requests {
		if !request.Reads() || request.Applied {
			self.t.Errorf("%s's connection changed the host: %s %s", login, request.Method, request.Path)
		}
	}
}

// Every token the host's issuer gave or took, for a scan of the hosted side.
func (self *thrHost) secrets() map[string]string {
	secrets := map[string]string{}
	for index, presentation := range self.issuer.Presentations() {
		secrets[fmt.Sprintf("the git host's %s, presented %d", presentation.Kind, index)] = presentation.Token
	}
	return secrets
}
