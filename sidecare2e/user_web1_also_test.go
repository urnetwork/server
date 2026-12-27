//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-1's Also cases: what happens to a member at the app while Dana's laptop sleeps, its certificate renews and the
// edge restarts, a second device of hers that joins the name and leaves it, and a certificate for the name that no
// device of hers ordered.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A member uses the app while the laptop sleeps past its lease and wakes, its certificate renews and the edge host
// restarts: she never signs in again, and a stream that is not cut goes on over the renewal.
func TestE2eUserWeb1Interruptions(t *testing.T) {
	runUserWeb1(t, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		app := newUserWeb1App(t, "Dana's laptop", world.privacy.Canary("app-page"), world.run.Seed, world.settings.DownloadByteCount)
		site := world.publish(ctx, t, world.Laptop, userWeb1AppHost, app.target(), sidecar.TlsPublishAudienceMembers)
		member := world.browser(t, "a member")
		member.signIn(ctx, t, site, world.member, "/")
		stream := member.reopens(ctx, t, site, app)
		defer func() { stream.Close() }()

		// asleep, the laptop renews no lease, and the edge has nobody to pass a visitor to
		wake := world.Laptop.sleep(t)
		if err := s5Wait(ctx, func() error {
			if listeners := world.listeners(ctx, t, site.port, site.host); len(listeners) != 0 {
				return errors.New("the sleeping laptop still holds its name")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		served := app.served()
		world.namesNobody(ctx, t, site)
		if app.served() != served {
			t.Fatal("the app served a visitor while the laptop slept")
		}
		wake()
		stream.Close()
		stream = member.reopens(ctx, t, site, app)

		// the certificate renews under the open stream
		before := member.shown()
		renewed := world.renew(ctx, t, world.Laptop)
		if err := s5Wait(ctx, func() error {
			member.opens(ctx, t, site, app, "/")
			if shown := member.shown(); !shown.Equal(renewed) {
				return fmt.Errorf("the site still shows certificate %x", shown.SerialNumber)
			}
			return nil
		}); err != nil {
			t.Fatalf("%v\n%s", err, world.Laptop.recentLogs())
		}
		if before.Equal(renewed) || !bytes.Equal(before.RawSubjectPublicKeyInfo, renewed.RawSubjectPublicKeyInfo) {
			t.Fatal("the renewal is no new certificate on the laptop's own key")
		}
		member.says(t, stream, "over the renewal")

		// the edge host restarts: what it carried ends, and the next visit finds the laptop
		if err := world.World.Restart(WorldBlockTlsedge); err != nil {
			t.Fatal(err)
		}
		if err := member.tries(stream, "over the restarted edge"); err == nil {
			t.Fatal("a stream outlived the edge that carried it")
		}
		stream.Close()
		stream = member.reopens(ctx, t, site, app)
		if world.run.Chaos {
			// and once more, no sooner than the visitor is back
			if err := world.World.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			if err := member.tries(stream, "over the edge restarted again"); err == nil {
				t.Fatal("a stream outlived the edge's second restart")
			}
			world.run.AddFaults(1)
			stream.Close()
			stream = member.reopens(ctx, t, site, app)
		}
		app.checkCookies(t)
		world.unpublish(ctx, t, site)
	})
}

// On Community a name on the web needs an account whose address Dana proved: until she enters the code ur.io mails her,
// her own yes publishes nothing and orders no certificate.
func TestE2eUserWeb1Unverified(t *testing.T) {
	settings := defaultUserWeb1Settings()
	settings.Unverified = true
	runUserWebWorld(t, newUserVariantRun(t, "WEB-1", userVariantStore), settings, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		app := newUserWeb1App(t, "Dana's laptop", world.privacy.Canary("app-page"), world.run.Seed, 1024)
		asking := world.ask(ctx, t, world.Laptop, userWeb1RefuseHost, app.target(), sidecar.TlsPublishAudienceMembers, "--expires=1h")
		world.approves(ctx, t, userWeb1RefuseHost, sidecar.TlsPublishAudienceMembers)
		screen := world.publishesNothing(ctx, t, asking, userWeb1RefuseHost)
		// her yes stands in her own log, which gives no name on the web
		world.closing.published(world.Laptop.Name)
		if record, err := world.certificate(ctx, world.Laptop.Name, world.Laptop.Binding.SidecarId); err == nil {
			t.Fatalf("an account nobody verified has a certificate that is %s: %s", record.State, screen)
		}

		account := &userTierPlanMail{world: world.World, root: "Bearer " + world.owner(ctx, t)}
		account.verifyAccount(ctx, t, world.unverifiedAddress)
		if err := s5Wait(ctx, func() error {
			if verified, loaded := world.stack.apiCertsAbuse.Verified(connect.Id(world.NetworkId())); !loaded || !verified {
				return errors.New("the certificate API has not heard that the account is verified")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		site := world.publish(ctx, t, world.Laptop, userWeb1AppHost, app.target(), sidecar.TlsPublishAudienceMembers)
		member := world.browser(t, "a member")
		member.signIn(ctx, t, site, world.member, "/")
		if world.run.Chaos {
			if err := world.World.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			world.run.AddFaults(1)
		}
		member.opens(ctx, t, site, app, "/")
		world.unpublish(ctx, t, site)
	})
}

// Dana's desktop publishes the name her laptop serves, with her yes and a certificate of its own. Visitors reach both,
// and when the desktop ends its publish the streams on the laptop go on and every visitor finds the laptop.
//
// Ending a publish closes the streams it holds (§9.9): only a listener of `ur socket listen` drains, which is WEB-3's. A
// publish asks the edge to keep no visitor with one device either (§9.7's affinity is opt-in), so the site is one
// anybody may open: a session is the device's that gave it.
func TestE2eUserWeb1SecondListener(t *testing.T) {
	runUserWeb1(t, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		canary := world.privacy.Canary("app-page")
		onLaptop := newUserWeb1App(t, "Dana's laptop", canary, world.run.Seed, 1024)
		onDesktop := newUserWeb1App(t, "Dana's desktop", canary, world.run.Seed, 1024)
		desktop := world.AddNative(ctx, t, "desktop")
		world.closing.joined(world, desktop)
		world.trustIssuer(ctx, t, desktop)
		desktop.AwaitConfig(ctx, t, world.Phone.app.Core().ConfigFollower().Client().Pin().GetVersion())
		world.openBridge(ctx, t, desktop)

		site := world.publish(ctx, t, world.Laptop, userWeb1AppHost, onLaptop.target(), sidecar.TlsPublishAudiencePublic)
		second := world.publish(ctx, t, desktop, userWeb1AppHost, onDesktop.target(), sidecar.TlsPublishAudiencePublic)
		if second.serverName != site.serverName {
			t.Fatalf("the two devices publish %s and %s", site.serverName, second.serverName)
		}
		if listeners := world.listeners(ctx, t, site.port, site.host); len(listeners) != 2 ||
			!slices.Contains(listeners, world.Laptop.Binding.SidecarId) || !slices.Contains(listeners, desktop.Binding.SidecarId) {
			t.Fatalf("the name is served by %v", listeners)
		}

		// visitors come until each device holds the stream of one
		const visitorMaxCount = 64
		visitors, streams := map[string]*userWeb1Browser{}, map[string]*websocket.Conn{}
		for index := 0; len(streams) < 2; index++ {
			if visitorMaxCount <= index {
				t.Fatalf("%d visitors reached one of the two devices alone", index)
			}
			address := [16]byte{0x20, 0x01, 0x0d, 0xb8, 0x01, byte(index), 15: 1}
			visitor := world.browserAt(t, fmt.Sprintf("visitor %d", index+1), netip.AddrFrom16(address))
			if page := visitor.publicPage(ctx, t, site, "/"); !bytes.Equal(page, onLaptop.page) && !bytes.Equal(page, onDesktop.page) {
				t.Fatalf("%s got a page of neither device", visitor.name)
			}
			stream := visitor.talk(ctx, t, site)
			defer stream.Close()
			who, err := visitor.hears(stream, "hello")
			if err != nil {
				t.Fatal(err)
			}
			if streams[who] == nil {
				visitors[who], streams[who] = visitor, stream
			}
		}

		world.unpublish(ctx, t, second)
		if err := visitors[onDesktop.name].tries(streams[onDesktop.name], "are you there"); err == nil {
			t.Fatal("a stream goes on at the desktop, which no longer publishes")
		}
		visitors[onLaptop.name].says(t, streams[onLaptop.name], "still here")
		served := onDesktop.served()
		for index := range 8 {
			world.browser(t, fmt.Sprintf("late visitor %d", index+1)).opensPublic(ctx, t, site, onLaptop, "/")
		}
		visitors[onDesktop.name].opensPublic(ctx, t, site, onLaptop, "/")
		if onDesktop.served() != served {
			t.Fatal("the desktop's app served a visitor after its publish ended")
		}
		if world.run.Chaos {
			// the device that stays is found again after the edge restarts
			if err := world.World.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			visitors[onDesktop.name].opensPublic(ctx, t, site, onLaptop, "/")
			world.run.AddFaults(1)
		}
		world.unpublish(ctx, t, site)
		world.namesNobody(ctx, t, site)
	})
}

// Closes the laptop's lid: its daemon stands still, with every connection it has, until the answered function opens it.
func (self *userVariantNative) sleep(t testing.TB) (wake func()) {
	t.Helper()
	pid := self.daemonPid(t)
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	wake = sync.OnceFunc(func() {
		if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
			t.Errorf("wake the %s: %v", self.Name, err)
		}
	})
	// a daemon left asleep would never hear that the case is over
	userVariantCleanup(t, wake)
	return wake
}

// The process of the one daemon the device runs.
func (self *userVariantNative) daemonPid(t testing.TB) int {
	t.Helper()
	entries, err := filepath.Glob("/proc/[0-9]*/exe")
	if err != nil {
		t.Fatal(err)
	}
	daemons := []int{}
	for _, entry := range entries {
		directory := filepath.Dir(entry)
		if target, err := os.Readlink(entry); err != nil || target != self.binary {
			continue
		}
		command, commandErr := os.ReadFile(filepath.Join(directory, "cmdline"))
		environ, environErr := os.ReadFile(filepath.Join(directory, "environ"))
		if commandErr != nil || environErr != nil {
			continue // it ended meanwhile
		}
		if !slices.Contains(strings.Split(string(command), "\x00"), "daemon") || !slices.Contains(strings.Split(string(environ), "\x00"), "XDG_STATE_HOME="+self.dir) {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(directory))
		if err != nil {
			t.Fatal(err)
		}
		daemons = append(daemons, pid)
	}
	if len(daemons) != 1 {
		t.Fatalf("the %s runs %d daemons", self.Name, len(daemons))
	}
	return daemons[0]
}

// The certificate authority asks for the device's certificate to be renewed now, and the certs worker renews it.
// Answers the new one.
func (self *userWeb1World) renew(ctx context.Context, t testing.TB, native *userVariantNative) *x509.Certificate {
	t.Helper()
	current, err := self.certificate(ctx, native.Name, native.Binding.SidecarId)
	if err != nil || current.State != sidecar.TlsCertStateIssued {
		t.Fatalf("the %s has no certificate to renew: %+v (%v)", native.Name, current, err)
	}
	start := time.Now().Add(-self.settings.Certs.RenewalWindowAge)
	if err := self.stack.Pebble.SetRenewalWindow(current.Chain[0], start, start.Add(self.settings.Certs.RenewalWindowLength)); err != nil {
		t.Fatal(err)
	}
	var renewal *sidecar.TlsCertRecord
	for _, pass := range []struct {
		chain string
		ended func() bool
	}{
		{chain: "tls_cert_renewals", ended: func() bool { return renewal.CertId != current.CertId }},
		{chain: "tls_cert_orders", ended: func() bool { return renewal.State == sidecar.TlsCertStateIssued }},
	} {
		if _, err := dnsCertsKick(ctx, pass.chain); err != nil {
			t.Fatal(err)
		}
		if err := s5Wait(ctx, func() error {
			var err error
			if renewal, err = self.certificate(ctx, native.Name, native.Binding.SidecarId); err != nil {
				return err
			}
			if !pass.ended() {
				return fmt.Errorf("the renewal of the %s's certificate is %s", native.Name, renewal.State)
			}
			return nil
		}); err != nil {
			t.Fatalf("%v\n%s", err, self.stack.DescribeCerts())
		}
	}
	renewed, err := x509.ParseCertificate(renewal.Chain[0])
	if err != nil {
		t.Fatal(err)
	}
	return renewed
}

// The certificate logs outside, as the two services a device reads them through answer: what the case logged there.
type userWeb1CtLog struct {
	server *httptest.Server

	stateLock sync.Mutex
	logged    []*x509.Certificate
	down      bool
}

// A certificate log on loopback, which the test's end closes.
func newUserWeb1CtLog(t testing.TB) *userWeb1CtLog {
	t.Helper()
	log := &userWeb1CtLog{}
	log.server = httptest.NewTLSServer(log)
	t.Cleanup(log.server.Close)
	return log
}

// A certificate the authority logged.
func (self *userWeb1CtLog) add(certificate *x509.Certificate) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.logged = append(self.logged, certificate)
}

// Takes the log down, or brings it back.
func (self *userWeb1CtLog) setDown(down bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.down = down
}

// The log's pages, as a person's browser looks a certificate up there, or nothing while it is down.
func (self *userWeb1CtLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	self.stateLock.Lock()
	logged, down := slices.Clone(self.logged), self.down
	self.stateLock.Unlock()
	if down {
		http.Error(w, "the log is away", http.StatusServiceUnavailable)
		return
	}
	query := r.URL.Query()
	if entry := query.Get("d"); entry != "" {
		index, err := strconv.Atoi(entry)
		if err != nil || index < 1 || len(logged) < index {
			http.NotFound(w, r)
			return
		}
		pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: logged[index-1].Raw})
		return
	}
	domain, within := query.Get("domain"), true
	if domain == "" {
		domain, within = strings.CutPrefix(query.Get("q"), "%.")
	}
	after, _ := strconv.Atoi(query.Get("after"))
	entries := []map[string]any{}
	for index, certificate := range logged {
		if index < after || !slices.ContainsFunc(certificate.DNSNames, func(name string) bool {
			return name == domain && (!within || query.Has("domain")) || within && strings.HasSuffix(name, "."+domain)
		}) {
			continue
		}
		if !query.Has("domain") {
			entries = append(entries, map[string]any{"id": index + 1})
			continue
		}
		certSha256, spkiSha256 := sha256.Sum256(certificate.Raw), sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
		entries = append(entries, map[string]any{
			"id": strconv.Itoa(index + 1), "cert_sha256": hex.EncodeToString(certSha256[:]), "pubkey_sha256": hex.EncodeToString(spkiSha256[:]),
			"dns_names": certificate.DNSNames, "not_before": certificate.NotBefore.UTC().Format(time.RFC3339), "not_after": certificate.NotAfter.UTC().Format(time.RFC3339),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(entries)
}

// The laptop that watches the certificate logs, as the close of WEB-1's alarm names it.
const userWeb1Laptop = "Dana's laptop"

// The laptop reads the certificate logs for its names while it publishes. Its own certificate there is no news, a log
// that is away is none either, and a certificate for the name that no device of Dana's ordered alarms her app, once,
// by that certificate's own fingerprint.
//
// `ur` reads the two public services with no setting for another address, so the laptop here is the core that `ur`
// composes, with its own component and arguments, its sources at the case's log and its passes seconds apart.
func TestE2eUserWeb1CtAlarm(t *testing.T) {
	run := newUserVariantRun(t, "WEB-1", userVariantHosted, userVariantStore)
	requireLoopbackOnly(t, "the certificate log's case")
	closing := newCaseClose(t, run.Case, defaultPebbleCaseCloseSettings(run.Case))
	closing.settings.Privacy.NoCanaryReason = "nobody writes or visits anything: Dana's laptop holds a certificate and reads the public logs"
	e2eTestEnv().Run(t, func(t testing.TB) {
		certs := defaultUserWeb1Settings().Certs
		certs.NetworkCount = 0
		worldSettings := DefaultWorldSettings()
		closing.join(worldSettings)
		worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		if run.Variant == userVariantStore {
			worldSettings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
		}
		stack := newDnsCertsStackForWorld(t, certs, worldSettings)
		world := stack.World
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))

		add := world.AddNetwork
		if run.Variant == userVariantStore {
			add = world.AddNetworkBeforeMove
		}
		network, err := add(ctx, "dana", 2, func(name string, settings *sidecar.SidecarSettings) {
			watch := *settings.Tls
			watch.CertsResource = world.T3().Api().ServiceOrigin("certs")
			watch.CtWatchInterval, watch.CtWatchJitter = 2*time.Second, 500*time.Millisecond
			// the laptop itself joined the network a moment ago, which on its first day is a warning of its own
			watch.CtIdentityPinMinAge = time.Nanosecond
			settings.Tls = &watch
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, network.NetworkId, certs.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, certs.Tls); err != nil {
			t.Fatal(err)
		}
		laptop := network.Owner()
		if _, err := world.SaveAclPolicy(ctx, network, laptop, `{"requests":[{"src":["autogroup:member"],"dst":["dns:app","sock:tls/443/app"],
			"allow":["publish","listen"],"maxExpiry":"24h","approver":["autogroup:self"],"evidence":["device"]}]}`); err != nil {
			t.Fatal(err)
		}
		if err := s5Wait(ctx, func() error {
			if standing, loaded := stack.apiCertsAbuse.Standing(connect.Id(network.NetworkId)); loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended {
				return nil
			}
			return errors.New("the certificate API has not loaded the network's standing")
		}); err != nil {
			t.Fatal(err)
		}

		// Dana's yes on her phone, and the laptop serves the name
		if err := world.StartSockets(ctx, laptop); err != nil {
			t.Fatal(err)
		}
		if _, err := world.InstallApprovalGate(ctx, laptop); err != nil {
			t.Fatal(err)
		}
		grants := sidecar.NewAclGrantFiler(laptop.Sidecar(), laptop.Follower().AclEngine())
		defer laptop.Sidecar().RegisterEffectLookup(sidecar.SidecarActionPublish, grants.Lookup)()
		if err := publishUserPay6HostAs(ctx, t, network, grants, userWeb1AppHost, time.Hour, protocol.AclAppMode_ACL_APP_MODE_HTTP); err != nil {
			t.Fatal(err)
		}
		log := newUserWeb1CtLog(t)
		log.setDown(true)
		// a name on the web is served by a device that holds its certificate (§13.9)
		publisher := certifyUserWeb1Watcher(ctx, t, stack, network, laptop, log)
		// an app of hers serves it, which is what has the laptop watch the logs for the name (D-TLS-8)
		var listener *sidecar.TlsListener
		if err := s5Wait(ctx, func() error {
			var err error
			listener, err = laptop.Sidecar().ListenTls(ctx, "tls/443/"+userWeb1AppHost, nil)
			if err != nil && !errors.Is(err, sidecar.ErrSocketUnavailable) {
				t.Fatal(err)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		defer listener.Close()

		app, closeApp := newUserWeb1DeviceApp(t, ctx, laptop.Sidecar())
		defer closeApp()
		// what the laptop itself raised, for the case's failure
		var raised atomic.Int64
		defer laptop.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
			if event.Kind == sidecar.SidecarEventCtAlarm {
				raised.Add(1)
			}
		})()
		alarms := make(chan *sdk.SidecarEvent, 16)
		sub := app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventCtAlarm) {
				alarms <- event
			}
		}))
		defer sub.Close()
		// a whole pass of the watch after now, in the state asked
		awaitPass := func(what string, degraded bool) sidecar.TlsCtWatchStatus {
			t.Helper()
			after := time.Now()
			var status sidecar.TlsCtWatchStatus
			if err := s5Wait(ctx, func() error {
				status = publisher.Component.CtWatchStatus()
				if status.PassTime.Before(after) || status.Degraded != degraded {
					return fmt.Errorf("%s: the last pass ended at %s, degraded %t", what, status.PassTime, status.Degraded)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return status
		}
		if status := awaitPass("while the logs are away", true); len(status.Alarms) != 0 {
			t.Fatalf("logs that do not answer alarmed the laptop: %+v", status.Alarms)
		}

		certificate, err := publisher.Order()
		if err != nil {
			t.Fatal(err)
		}
		own, err := x509.ParseCertificate(certificate.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		log.add(own)
		log.setDown(false)
		if status := awaitPass("the laptop's own certificate", false); len(status.Alarms) != 0 {
			t.Fatalf("the laptop's own certificate alarmed it: %+v", status.Alarms[0])
		}
		select {
		case event := <-alarms:
			t.Fatalf("Dana's app was alarmed by %s before anything was wrong", event.CtAlarm)
		default:
		}

		names, err := laptop.Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := names.Zone(ctx)
		if err != nil {
			t.Fatal(err)
		}
		foreign, err := x509.ParseCertificate(userWeb1OwnCertificate(t, worldTlsServerName(userWeb1AppHost, zone.Apex())).Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		log.add(foreign)
		fingerprint := sha256.Sum256(foreign.Raw)
		select {
		case event := <-alarms:
			shown, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			showUserNet(closing, userWeb1Laptop, "the alarm", string(shown), string(sidecar.SidecarCtAlarmUnattested), string(sidecar.SidecarEventCtAlarm))
			if event.CtAlarm != string(sidecar.SidecarCtAlarmUnattested) || !bytes.Equal(event.FirstEvidence, fingerprint[:]) {
				t.Fatalf("Dana's app was alarmed by %s over %x, not by the certificate nobody ordered", event.CtAlarm, event.FirstEvidence)
			}
		case <-ctx.Done():
			t.Fatalf("a certificate no device ordered alarmed nobody: %v; the laptop raised %d alarms and its watch holds %+v", ctx.Err(), raised.Load(), publisher.Component.CtWatchStatus())
		}
		if run.Chaos {
			// the logs go away once more, and what the watch found stands meanwhile
			log.setDown(true)
			if status := awaitPass("while the logs are away again", true); len(status.Alarms) != 1 || !bytes.Equal(status.Alarms[0].CertSha256, fingerprint[:]) {
				t.Fatalf("with the logs away the laptop's watch holds %+v", status.Alarms)
			}
			log.setDown(false)
			run.AddFaults(1)
		}
		// it stands until it expires, and is told once
		for range 2 {
			if status := awaitPass("the foreign certificate", false); len(status.Alarms) != 1 || !bytes.Equal(status.Alarms[0].CertSha256, fingerprint[:]) {
				t.Fatalf("the laptop's watch holds %+v", status.Alarms)
			}
		}
		select {
		case event := <-alarms:
			t.Fatalf("Dana's app was alarmed again, by %s", event.CtAlarm)
		default:
		}
		if err := closing.Surprises().Expect("the case is of this alarm: a certificate that no device of Dana's ordered", sidecartest.CaseSurpriseAlarm,
			"^"+string(sidecar.SidecarEventCtAlarm)+`\b`, 1, 1); err != nil {
			t.Fatal(err)
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(), reached: true,
			// the network's sealed configuration, with her policy, is a repo on evs, also on the store variant, whose
			// network has not moved to a store of its own yet (AddNetworkBeforeMove)
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			deviceNames: map[sidecar.Id]string{
				laptop.Sidecar().Identity().SidecarId: userWeb1Laptop, network.Devices()[1].Sidecar().Identity().SidecarId: "Dana's phone",
			},
			// Dana's yes to the publish is spent in the log
			statements: []string{"sidecar_admit by " + userWeb1Laptop, "grant_activate by " + userWeb1Laptop},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The laptop's certificate component as `ur` composes it, the certificate logs at log, with its certificate ordered and
// issued.
func certifyUserWeb1Watcher(ctx context.Context, t testing.TB, stack *dnsCertsStack, network *WorldNetwork, device *sidecart3.T3Device, log *userWeb1CtLog) *dnsCertsPublisher {
	t.Helper()
	args, err := device.Sidecar().TlsComponentArgs()
	if err != nil {
		t.Fatal(err)
	}
	client := sidecar.DefaultTlsCtClientSettings()
	origin, err := url.Parse(log.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client.CertSpotterUrl, client.CrtShUrl = origin.JoinPath("v1", "issuances").String(), origin.JoinPath("/").String()
	source, err := sidecar.NewTlsCtClient(&sidecar.TlsCtClientArgs{Transport: log.server.Client().Transport, Settings: client})
	if err != nil {
		t.Fatal(err)
	}
	args.CtWatch.Sources = source.Sources()
	component, err := sidecar.NewTlsComponent(stack.World.T3().Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := device.Sidecar().AddComponent(component); err != nil {
		component.Close()
		t.Fatal(err)
	}
	publisher := &dnsCertsPublisher{
		Network: &dnsCertsNetwork{WorldNetwork: network}, Device: device, Component: component, SidecarId: device.Sidecar().Identity().SidecarId,
	}
	orderCtx, cancel := context.WithTimeout(ctx, stack.settings.OrderTimeout)
	var order sync.WaitGroup
	defer func() { cancel(); order.Wait() }()
	order.Go(func() { publisher.ordered(dnsCertsEnsureCertificate(orderCtx, device, stack.settings)) })
	if err := dnsCertsAwaitRows(orderCtx, []*dnsCertsPublisher{publisher}, stack.settings, func(publisher *dnsCertsPublisher, rows []*sidecar.TlsCertRecord) bool {
		_, err := publisher.Order()
		return len(rows) != 0 || err != nil
	}); err != nil {
		t.Fatalf("order the laptop's certificate: %v (%s)", err, stack.DescribeCerts())
	}
	if _, err := dnsCertsKick(orderCtx, "tls_cert_orders"); err != nil {
		t.Fatal(err)
	}
	order.Wait()
	if _, err := publisher.Order(); err != nil {
		t.Fatalf("the laptop's certificate: %v (%s)", err, stack.DescribeCerts())
	}
	return publisher
}
