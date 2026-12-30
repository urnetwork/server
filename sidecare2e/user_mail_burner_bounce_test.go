//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// BOUNCE-1 (DESIGN-THIRD-PASS.md entry 5, part G; §15.9's Burn; RFC 7505): mail to a deleted Burner address bounces at
// once with every device off. A device deletes two of its three addresses and ends; from then on the dns edge alone
// answers the null MX at both, signed, which the sending resolver every device mails through reads as a domain that
// takes no mail, while the third address still answers the network's MX.
//
// A stock mail server's half runs under bounce1-private.sh, which starts Postfix behind a caching resolver in a network
// namespace of loopback alone and shares UR_BOUNCE1_DIR with this test: mail to the address the resolver never asked for
// bounces within a minute and is never deferred, and mail to the one it held the old answer of bounces once that
// answer's TTL ends. Without the directory that half is skipped, and the log says so.

package sidecare2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The directory bounce1-private.sh shares with the test.
const bounceMtaDirectoryEnv = "UR_BOUNCE1_DIR"

// BOUNCE-1. On a chaos run the edge restarts between the burns and the answers, so what refuses the mail is the zone's row.
func TestE2eUserBounce1(t *testing.T) {
	run := newUserVariantRun(t, "BOUNCE-1", userVariantHosted)
	mta := newBounceMta(t)
	closeSettings := defaultCaseCloseSettings("BOUNCE-1")
	if mta != nil {
		// a resolver holds the old answer for its whole TTL
		closeSettings.Close.Bound += bounceMxTtl + 2*bounceMtaRetryInterval
	}
	closing := newCaseClose(t, "BOUNCE-1", closeSettings)
	closing.leaveOut("the network's devices take no mail and send none", sidecartest.CaseCheckOnce)
	closing.leaveOut("an answer of DNS draws on no balance", sidecartest.CaseCheckMoney)
	closing.leaveOut("the server keeps a burn's statement, which no device lists", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case is what others' servers read once every screen is off", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		settings.Hosts = defaultE2eHostsSettings()
		// the world's start, and the resolver's whole hold of the old answer
		settings.Hosts.CaseTimeout = 15 * time.Minute
		joinUserMailWorld(closing, settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()

		network, err := world.AddNetwork(ctx, "bounce", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		if err := worldAgeNetwork(ctx, network.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		if _, err := world.SaveAclPolicy(ctx, network, owner, worldAclPolicy(defaultWorldSmokeMailSettings().AclGrants...)); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallDeviceGate(ctx, owner, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		mailSettings := DefaultWorldMailSettings()
		ownerMail, err := world.StartMail(ctx, owner, false, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, owner, ownerMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		zone, err := worldDeviceZone(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		networkMx := "10 mx." + dns.CanonicalName(dns.Fqdn(zone.Apex()))
		capture := world.T3().Net().Capture()
		create := func(shop string) (address string, domain string) {
			t.Helper()
			// nothing but the device may hold the site's name
			site := "https://" + capture.CanaryText(shop) + ".example/signup"
			created, err := ownerMail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: site})
			if err != nil {
				t.Fatal(err)
			}
			entry, err := ownerMail.VaultEntry(ctx, created.EntryId)
			if err != nil || entry.GetTitle() != site || entry.GetAddress() != created.Address {
				t.Fatalf("the address's entry isn't for the site it was made for: %v", err)
			}
			closing.Screens().Showed("the owner's device", "addresses", entry.GetTitle()+" "+entry.GetAddress())
			_, domain, ok := strings.Cut(created.Address, "@")
			if !ok {
				t.Fatal("a burner's address has no domain")
			}
			if _, err := world.AwaitDnsAnswer(ctx, domain, dns.TypeMX, func(answer *dns.Msg) bool {
				return slices.Equal(bounceMxValues(answer), []string{networkMx})
			}, nil); err != nil {
				t.Fatalf("a live burner's MX: %v", err)
			}
			return created.Address, domain
		}
		unseen, unseenDomain := create("the seed shop's site")
		cached, cachedDomain := create("the lamp shop's site")
		_, liveDomain := create("the book shop's site")
		mta.start(ctx, t, world)
		mta.requireMx(ctx, t, cachedDomain, networkMx)

		for _, address := range []string{unseen, cached} {
			if err := ownerMail.Burn(ctx, address); err != nil {
				t.Fatal(err)
			}
		}
		// the network's only device ends, so nothing but DNS answers for it
		owner.Close()
		if run.Chaos {
			if err := world.Restart(WorldBlockDnsedge); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}

		awaitBurnedNullMx(ctx, t, world, unseenDomain)
		awaitBurnedNullMx(ctx, t, world, cachedDomain)
		anchors, err := world.dnssec.Anchors()
		if err != nil {
			t.Fatal(err)
		}
		resolver := sidecar.NewSmtpMxDnsResolver(world.dnssec, anchors, nil, sidecar.RealClock{})
		for _, domain := range []string{unseenDomain, cachedDomain} {
			answer, err := resolver.LookupMx(ctx, domain)
			if err != nil || !answer.Secure || !answer.NullMx || len(answer.Hosts) != 0 {
				t.Fatalf("a sender reads a deleted address as %+v: %v", answer, err)
			}
		}
		if answer, err := world.DnsQuery(ctx, liveDomain, dns.TypeMX, nil); err != nil || !slices.Equal(bounceMxValues(answer), []string{networkMx}) {
			t.Fatalf("the address that stays answers %v: %v", answer, err)
		}

		// both are sent before either is waited for, so the held answer's TTL runs meanwhile
		mta.send(t, "unseen", unseen)
		mta.send(t, "cached", cached)
		if deferred := mta.awaitBounce(ctx, t, unseen, time.Minute); deferred {
			t.Fatal("mail to a deleted address was deferred before it bounced")
		}
		mta.awaitBounce(ctx, t, cached, bounceMxTtl+2*bounceMtaRetryInterval)
		run.Complete()
		closing.finish(ctx, t)
	})
}

// answer's MX records as "<preference> <exchange>".
func bounceMxValues(answer *dns.Msg) []string {
	values := []string{}
	for _, record := range answer.Answer {
		if mx, ok := record.(*dns.MX); ok {
			values = append(values, fmt.Sprintf("%d %s", mx.Preference, dns.CanonicalName(mx.Mx)))
		}
	}
	return values
}

const (
	// How long a resolver may hold the network's MX (§12.7).
	bounceMxTtl = 300 * time.Second
	// How often bounce1-private.sh's Postfix tries a deferred message again.
	bounceMtaRetryInterval = 30 * time.Second
	bounceMtaPollInterval  = 250 * time.Millisecond
	// Where the script's caching resolver listens, inside its own namespace.
	bounceMtaResolver = "127.0.0.1:53"
)

// bounce1-private.sh's Postfix, reached through files alone: the test writes edge and send/<name>, the script writes
// ready and mail.log. Every method does nothing on a nil *bounceMta, a run without the script.
type bounceMta struct {
	directory string
}

func newBounceMta(t *testing.T) *bounceMta {
	t.Helper()
	directory := os.Getenv(bounceMtaDirectoryEnv)
	if directory == "" {
		t.Logf("%s is not set: the stock mail server's half does not run", bounceMtaDirectoryEnv)
		return nil
	}
	if !filepath.IsAbs(directory) {
		t.Fatalf("%s must be absolute", bounceMtaDirectoryEnv)
	}
	return &bounceMta{directory: directory}
}

// Writes the file whole, so the script never reads half of it.
func (self *bounceMta) write(t testing.TB, name string, text string) {
	t.Helper()
	path := filepath.Join(self.directory, name)
	if err := os.WriteFile(path+".part", []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".part", path); err != nil {
		t.Fatal(err)
	}
}

// Asks done every bounceMtaPollInterval until it answers true or timeout passes, and answers whether it did.
func (self *bounceMta) await(ctx context.Context, timeout time.Duration, done func() bool) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for !done() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(bounceMtaPollInterval):
		}
	}
	return true
}

// Tells the script the root and the edge that serves it, and waits for its resolver and Postfix.
func (self *bounceMta) start(ctx context.Context, t testing.TB, world *World) {
	t.Helper()
	if self == nil {
		return
	}
	host, port, err := net.SplitHostPort(world.Block(WorldBlockDnsedge).UdpAddress())
	if err != nil {
		t.Fatal(err)
	}
	self.write(t, "edge", fmt.Sprintf("%s %s %s\n", world.HostsSettings().DnsRoot, host, port))
	if !self.await(ctx, time.Minute, func() bool {
		_, err := os.Stat(filepath.Join(self.directory, "ready"))
		return err == nil
	}) {
		t.Fatal("bounce1-private.sh did not start its mail server")
	}
}

// Has the caching resolver hold domain's MX, which must be want.
func (self *bounceMta) requireMx(ctx context.Context, t testing.TB, domain string, want string) {
	t.Helper()
	if self == nil {
		return
	}
	question := new(dns.Msg)
	question.SetQuestion(dns.Fqdn(domain), dns.TypeMX)
	answer, _, err := (&dns.Client{Net: "udp", Timeout: 10 * time.Second}).ExchangeContext(ctx, question, bounceMtaResolver)
	if err != nil || !slices.Equal(bounceMxValues(answer), []string{want}) {
		t.Fatalf("the caching resolver answers %v: %v", answer, err)
	}
}

// Has Postfix take a message to recipient.
func (self *bounceMta) send(t testing.TB, name string, recipient string) {
	t.Helper()
	if self == nil {
		return
	}
	self.write(t, filepath.Join("send", name), recipient+"\n")
}

// Waits until Postfix logs that its message to recipient bounced at the null MX, and answers whether it was deferred
// before.
func (self *bounceMta) awaitBounce(ctx context.Context, t testing.TB, recipient string, timeout time.Duration) (deferred bool) {
	t.Helper()
	if self == nil {
		return false
	}
	startTime := time.Now()
	if !self.await(ctx, timeout, func() bool {
		log, err := os.ReadFile(filepath.Join(self.directory, "mail.log"))
		if err != nil {
			return false
		}
		deferred = false
		for line := range strings.Lines(string(log)) {
			if !strings.Contains(line, "to=<"+recipient+">") {
				continue
			}
			deferred = deferred || strings.Contains(line, "status=deferred")
			if strings.Contains(line, "status=bounced") && strings.Contains(line, "nullMX") {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("mail to a deleted address did not bounce within %s (deferred %t)", timeout, deferred)
	}
	t.Logf("Mail to a deleted address bounced after %s", time.Since(startTime).Round(time.Second))
	return deferred
}
