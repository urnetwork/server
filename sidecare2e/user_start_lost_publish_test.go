//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-4 for what a stolen device served to others: its site, its certificate and its DKIM selector.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A native device's credential at api, as its daemon holds it.
type userStart4Bearer struct {
	world  *World
	native *userVariantNative
}

// The device's own token.
func (self *userStart4Bearer) Bearer() string {
	return "Bearer " + self.world.T3().Api().ClientToken(self.native.Binding.ClientId)
}

// Dana's desktop is stolen while it serves a site of hers to everyone and signs her mail. She removes it on her laptop,
// and the desktop runs on. Within 90 seconds the visitor's open stream has ended and the edge knows nobody by the
// site's name, the authority takes the desktop's certificate back, and no mail it signs verifies any more: its selector
// has left the zone, and the laptop's stands. What the desktop asks for next is refused, and Dana serves the site from
// her laptop instead.
func TestE2eUserStart4EndsWhatTheDesktopServed(t *testing.T) {
	settings := defaultUserWeb1Settings()
	// a network's own policy says that its devices send mail, before one may publish a selector
	settings.Policy = func(policy string) string {
		const grants = `{ "grants": [`
		if strings.Count(policy, grants) != 1 {
			t.Fatal("the starting policy has another shape")
		}
		return strings.Replace(policy, grants, grants+strings.Join(defaultWorldSmokeMailSettings().AclGrants, ", ")+",", 1)
	}
	run := newUserVariantRun(t, "START-4", userVariantHosted, userVariantStore)
	runUserWebWorld(t, run, settings, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		defer worldRunConfigLogEffects(world.World.T3().Context())()
		closing, laptop := world.closing, world.Laptop
		desktop := world.AddNative(ctx, t, "desktop")
		closing.joined(world, desktop)
		world.trustIssuer(ctx, t, desktop)
		desktop.AwaitConfig(ctx, t, world.Phone.app.Core().ConfigFollower().Client().Pin().GetVersion())
		world.openBridge(ctx, t, desktop)

		// it serves her site, and both computers sign mail of the network's domain
		app := newUserWeb1App(t, desktop.Name, world.privacy.Canary("app-page"), run.Seed, 1024)
		site := world.publish(ctx, t, desktop, "photos", app.target(), sidecar.TlsPublishAudiencePublic)
		domain := strings.TrimPrefix(site.serverName, site.host+".")
		lost, kept := openUserStart4Selector(ctx, t, world, desktop, domain), openUserStart4Selector(ctx, t, world, laptop, domain)
		visitor := world.browser(t, "a visitor")
		visitor.opensPublic(ctx, t, site, app, "/")
		stream := visitor.talk(ctx, t, site)
		defer stream.Close()
		visitor.says(t, stream, "before the theft")

		desktopId := desktop.Binding.SidecarId.String()
		expectUserStart4Unsent(t, world, desktop)
		removing := laptop.Revoke(ctx, t, desktopId, time.Now())
		shown := removing.Await("Revoke it? [y/N] ")
		if !strings.Contains(shown, desktopId+" as compromise, from entry ") {
			t.Fatalf("the laptop does not show which device goes: %q", shown)
		}
		// with chaos api takes the removal and its answer is lost: the laptop says so, and sends the same statements again,
		// of which the log holds one. On a store of Dana's own the removal is in that store's log at once, and api is away as
		// the laptop tells it. The laptop came by an auth key, so api would take the removal from it at no time: Dana ends
		// what the desktop served there herself, at ur.io (DESIGN.md 7.10; owner decision 1592)
		signed, fault := "device "+desktopId+" revoked at entry ", userLostConfigDelta()
		switch {
		case run.Variant == userVariantStore:
			fault = sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/remove-client", Status: http.StatusServiceUnavailable, Count: 1}
		case run.Picks(0, 1):
			signed = "the network's answer was lost, so the same statements are sent again until they land"
		}
		disturbed := run.Disturb(t, world.World, 0, 1, fault)
		removing.Answer("yes")
		words := removing.Finish()
		if !strings.Contains(words, signed) {
			t.Fatalf("the laptop answers Dana's yes with %q", words)
		}
		disturbed()
		if run.Variant == userVariantStore {
			removeUserSignIn(ctx, t, world.userVariantWorld, server.Id(desktop.Binding.ClientId))
		}
		closing.statements = append(closing.statements, "sidecar_revoke by "+laptop.Name)
		closing.Screens().Showed(laptop.Name, "removal", shown+words)
		closing.Screens().Says(laptop.Name, "removal", desktopId)

		closeCtx, cancel := context.WithTimeout(ctx, userStart4CloseTimeout)
		defer cancel()
		if err := s5Wait(closeCtx, func() error {
			if err := visitor.tries(stream, "after the theft"); err == nil {
				return errors.New("the desktop still answers its visitor")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		world.awaitListeners(closeCtx, t, site)
		world.namesNobody(closeCtx, t, site)
		lost.awaitGone(closeCtx, t, world)
		world.awaitRevokedCertificate(closeCtx, t, desktop)
		// what the desktop asks for from now on
		if _, err := newUserStart4Dkim(world, desktop).Current(ctx, domain); err == nil {
			t.Error("the removed desktop published another selector")
		}
		again := desktop.Terminal(ctx, t, "bridge", "public-tls", site.host+":"+app.target(), "--audience="+sidecar.TlsPublishAudiencePublic, "--expires=1h")
		if words, err := again.End(); err == nil {
			t.Errorf("the removed desktop publishes again: %s", words)
		}
		world.awaitListeners(ctx, t, site)

		// the laptop goes on. Its daemon is a process of its own, whose log says what holds it back where it does not
		defer func() {
			if t.Failed() {
				t.Logf("%s", laptop.recentLogs())
			}
		}()
		kept.await(ctx, t, world)
		moved := newUserWeb1App(t, laptop.Name, world.privacy.Canary("app-page"), run.Seed, 1024)
		world.browser(t, "a later visitor").opensPublic(ctx, t, world.publish(ctx, t, laptop, site.host, moved.target(), sidecar.TlsPublishAudiencePublic), moved, "/")
	})
}

// Accounts for what the devices that stay and the edge were still sending gone, with which no contract is made any more:
// each sequence gives up after its 30 seconds, and a session's handshake after its minute. A device holds up to three
// sequences to another, for what it asks, what it answers and its session's own controls, and the edge only asks. The one
// that asks opens the handshake, which needs it for a second 30 seconds.
func expectUserStart4Unsent(t testing.TB, world *userWeb1World, gone *userVariantNative) {
	t.Helper()
	type sender struct {
		name, clientId string
		sequenceEnds   int
	}
	senders := []sender{
		{name: "the phone", clientId: world.Phone.app.Core().Identity().ClientId.String(), sequenceEnds: 4},
		{name: "the laptop", clientId: world.Laptop.Binding.ClientId.String(), sequenceEnds: 4},
	}
	if world.Nas != nil {
		senders = append(senders, sender{name: "the NAS", clientId: world.Nas.Binding.ClientId.String(), sequenceEnds: 4})
	}
	for index, clientId := range world.World.edgeClientIds("tlsedge", worldTlsEdgeSettings(world.World.HostsSettings()).Clients) {
		senders = append(senders, sender{name: fmt.Sprintf("the edge's client %d", index), clientId: clientId.String(), sequenceEnds: 2})
	}
	goneId, surprises := gone.Binding.ClientId.String(), world.closing.Surprises()
	for _, from := range senders {
		if err := surprises.Expect(from.name+" still had something to send the "+gone.Name+" once removed", sidecartest.CaseSurpriseError,
			`\[s\]`+from.clientId+`->\[\]\.\.\.`+goneId+` s\([0-9a-f-]+\) exit could not create contract\.$`, 0, from.sequenceEnds); err != nil {
			t.Fatal(err)
		}
		if err := surprises.Expect(from.name+" was still opening a session with the "+gone.Name+" once removed", sidecartest.CaseSurpriseError,
			`\[tls\]`+from.clientId+` client c=false `+goneId+caseHandshakeUnanswered, 0, 1); err != nil {
			t.Fatal(err)
		}
	}
}

// The DKIM keys of the device as its daemon's sender keeps them, published on the device's own credential.
func newUserStart4Dkim(world *userWeb1World, native *userVariantNative) *sidecar.SmtpDkimKeys {
	return sidecar.NewSmtpDkimKeys(&worldMemorySecrets{values: map[string][]byte{}},
		&worldDkimPublisher{world: world.World, device: &userStart4Bearer{world: world.World, native: native}},
		sidecar.DefaultSmtpSenderSettings(), sidecar.RealClock{}, nil)
}

// The selector whose key signs one computer's mail.
type userStart4Selector struct {
	selector, domain string
}

// Publishes the selector the device's first mail of domain would, and waits until the zone answers it.
func openUserStart4Selector(ctx context.Context, t testing.TB, world *userWeb1World, native *userVariantNative, domain string) *userStart4Selector {
	t.Helper()
	published, err := newUserStart4Dkim(world, native).Current(ctx, domain)
	if err != nil {
		t.Fatalf("publish the %s's selector: %v", native.Name, err)
	}
	self := &userStart4Selector{selector: published.Selector, domain: domain}
	self.await(ctx, t, world)
	return self
}

// The selector's name in DNS.
func (self *userStart4Selector) name() string {
	return self.selector + "._domainkey." + self.domain + "."
}

// Waits until the DNS edge answers the device's public key at its selector.
func (self *userStart4Selector) await(ctx context.Context, t testing.TB, world *userWeb1World) {
	t.Helper()
	if _, err := world.World.AwaitDnsAnswer(ctx, self.name(), dns.TypeTXT, func(answer *dns.Msg) bool {
		return answer.Authoritative && dnsAnswerSigned(answer, dns.TypeTXT) && !dnsAnswerHoldsSignedTxt(answer, self.name(), dnsCertsNullSpf)
	}, nil); err != nil {
		t.Fatal(err)
	}
	key, err := model.FindSmtpDkimKey(ctx, self.selector, self.domain)
	if err != nil || key == nil || !key.RetireTime.IsZero() {
		t.Fatalf("the selector %s does not stand at api: %+v, %v", self.selector, key, err)
	}
}

// Waits until the zone denies that the name exists, as a signed zone does to who asks for signatures (NXNAME). Beside
// another computer's selector it is not the wildcard's either.
func (self *userStart4Selector) awaitGone(ctx context.Context, t testing.TB, world *userWeb1World) {
	t.Helper()
	settings := DefaultWorldDnsSettings()
	settings.Timeout = userStart4CloseTimeout
	if answer, err := world.World.AwaitDnsAnswer(ctx, self.name(), dns.TypeTXT, func(answer *dns.Msg) bool {
		return answer.Authoritative && len(answer.Answer) == 0 &&
			slices.ContainsFunc(answer.Ns, func(record dns.RR) bool {
				denial, ok := record.(*dns.NSEC)
				return ok && dns.CanonicalName(denial.Hdr.Name) == dns.CanonicalName(self.name()) && slices.Contains(denial.TypeBitMap, dns.TypeNXNAME)
			})
	}, settings); err != nil {
		t.Fatalf("%v: %v", err, answer)
	}
}

// Waits until the authority has taken the device's certificate back, moving the certs worker to it once.
func (self *userWeb1World) awaitRevokedCertificate(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	if _, err := dnsCertsKick(ctx, "tls_cert_revocations"); err != nil {
		t.Fatal(err)
	}
	if err := s5Wait(ctx, func() error {
		row, err := self.certificate(ctx, native.Name, native.Binding.SidecarId)
		if err != nil {
			return err
		}
		if row.State != sidecar.TlsCertStateRevoked {
			return fmt.Errorf("the %s's certificate is %s", native.Name, row.State)
		}
		return nil
	}); err != nil {
		t.Fatalf("%v\n%s", err, self.stack.DescribeCerts())
	}
}
